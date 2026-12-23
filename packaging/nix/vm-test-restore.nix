# Moving to a new machine: Diskyard's settings come out of a Rustic backup
# of the old one, and its shares, jobs, users and secrets work on the new.
# The new machine declares its accounts (users.mutableUsers = false).
{
  pkgs,
  diskyard,
  nixosModule,
  rustic,
}:

let
  nas = {
    imports = [ nixosModule ];

    virtualisation = {
      memorySize = 1024;
      cores = 1;
    };

    services.diskyard = {
      enable = true;
      package = diskyard;
      secureCookies = false;
      policy.shareRoots = [ "/srv" ];
    };

    services.samba = {
      enable = true;
      settings = {
        global = {
          "server role" = "standalone server";
          "map to guest" = "Bad User";
        };
        GLOBAL.include = "/etc/samba/diskyard.conf";
      };
    };

    systemd.tmpfiles.rules = [
      "d /srv 0755 root root -"
      "d /srv/media 0777 root root -"
      "d /srv/documents 0777 root root -"
      "d /srv/backup 0700 root root -"
    ];

    environment.systemPackages = [
      pkgs.curl
      pkgs.samba
      rustic
    ];
  };
in
pkgs.testers.runNixOSTest {
  name = "diskyard-nixos-restore";

  nodes = {
    old = nas;
    new = {
      imports = [ nas ];
      users.mutableUsers = false;
      users.allowNoPasswordLogin = true;
      users.users.alice = {
        isNormalUser = true;
        createHome = false;
      };
    };
  };

  testScript = builtins.readFile ./vm-test-lib.py + ''
    REPO = "/srv/backup/nas"
    REPO_PASSWORD = "made-up-repo-password"
    ALICE = "alice%made-up-alice-password"

    def smbclient(machine: QemuMachine, share: str, user: str, command: str) -> str:
      return machine.succeed(f"smbclient //127.0.0.1/{share} -U '{user}' -c '{command}'")

    old.start()
    before = Console(old)
    before.wait()
    old.wait_for_unit("samba-smbd.service")
    before.setup()

    with subtest("a share user gets an account that nobody can log in to"):
      before.call("POST", "/api/v1/users", {"name": "alice", "password": "made-up-alice-password"})
      shell = old.succeed("getent passwd alice").strip().split(":")[-1]
      assert shell.endswith("/nologin"), f"shell {shell!r}"
      old.succeed(f"test -x {shell}")
      # Deleting removes the account again.
      before.call("POST", "/api/v1/users", {"name": "carol", "password": "made-up-carol-password"})
      before.call("DELETE", "/api/v1/users/carol")
      old.fail("getent passwd carol")

    with subtest("diskyard setup has nothing to do, as NixOS includes the file"):
      old.succeed("cd / && runuser -u _diskyard -- diskyard setup")
      old.succeed("readlink -f /etc/samba/smb.conf | grep -q '^/nix/store/'")

    with subtest("shares, a user and a job on the old machine"):
      before.call("POST", "/api/v1/shares", {
        "name": "media", "path": "/srv/media", "smb": smb("public"), "nfs": {"enabled": False},
      })
      before.call("POST", "/api/v1/shares", {
        "name": "documents", "path": "/srv/documents", "smb": smb("private", users={"alice": "rw"}), "nfs": {"enabled": False},
      })
      old.succeed("echo private >/tmp/letter")
      smbclient(old, "documents", ALICE, "put /tmp/letter letter")
      old.succeed(f"RUSTIC_PASSWORD={REPO_PASSWORD} rustic -r {REPO} init")
      job = before.add_job(
        "Nightly", "backup.restic",
        {"repo": REPO, "paths": ["/srv/documents"], "settings": True, "keepDaily": 7},
        secret=REPO_PASSWORD, schedule="30 2 * * *",
      )
      before.run_job(job)
      old.succeed("tar -C /srv/backup -cf /tmp/shared/repo.tar nas")
    old.shutdown()

    new.start()
    after = Console(new)
    after.wait()
    new.wait_for_unit("samba-smbd.service")

    with subtest("restore the settings the way the documentation says"):
      new.succeed(
        "tar -C /srv/backup -xf /tmp/shared/repo.tar",
        "systemctl stop diskyard-web diskyardd",
        f"RUSTIC_PASSWORD={REPO_PASSWORD} rustic -r {REPO} restore latest /root/restored",
      )
      found = new.succeed("find /root/restored -name diskyard.db -printf '%h'").strip()
      new.succeed(
        "rm -f /var/lib/diskyard/diskyard.db*",
        f"cp {found}/diskyard.db {found}/master.key /var/lib/diskyard/",
        "chown -R _diskyard:_diskyard /var/lib/diskyard",
        "systemctl start diskyardd diskyard-web",
      )
      after.wait()
      # The admin's password came along.
      after.login()

    with subtest("share users come first; accounts NixOS does not declare are refused"):
      after.refused("POST", "/api/v1/shares/apply", None, "alice")
      after.refused(
        "POST", "/api/v1/users", {"name": "bob", "password": "made-up-bob-password"}, 'users.users."bob"', "nixos-rebuild switch"
      )
      new.fail("getent passwd bob")
      after.call("POST", "/api/v1/users", {"name": "alice", "password": "made-up-alice-password"})

    with subtest("the shares are served"):
      after.call("POST", "/api/v1/shares/apply")
      host = after.in_sync(shares=2)
      assert host["includeActive"] and host["smb"]["active"], f"{host}"
      new.succeed("echo hello >/tmp/hello")
      smbclient(new, "media", "guest%", "put /tmp/hello hello")
      letter = new.succeed("find /root/restored -name letter").strip()
      new.succeed(f"cp {letter} /srv/documents/letter && chmod 0666 /srv/documents/letter")
      smbclient(new, "documents", ALICE, "get letter /tmp/letter")
      assert new.succeed("cat /tmp/letter") == "private\n"

    with subtest("the job is there and its stored password still opens the repository"):
      restored = after.job(job)
      assert restored["name"] == "Nightly" and restored["schedule"] == "30 2 * * *", f"{restored}"
      after.run_job(job)
      assert len(after.call("GET", f"/api/v1/jobs/{job}/backups")["snapshots"]) == 2
  '';
}
