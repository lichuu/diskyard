# NFS on NixOS: a share made in Diskyard, used by a second machine, changed,
# and still there after the server restarts.
{
  pkgs,
  diskyard,
  nixosModule,
}:

pkgs.testers.runNixOSTest {
  name = "diskyard-nixos-nfs";

  nodes = {
    server = {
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

      services.nfs.server.enable = true;
      # NFS 4 needs only this port.
      networking.firewall.allowedTCPPorts = [ 2049 ];

      systemd.tmpfiles.rules = [
        "d /srv 0755 root root -"
        "d /srv/documents 0777 root root -"
      ];

      environment.systemPackages = [ pkgs.curl ];
    };

    client = {
      virtualisation = {
        memorySize = 768;
        cores = 1;
      };
      boot.supportedFilesystems.nfs = true;
    };
  };

  testScript = builtins.readFile ./vm-test-lib.py + ''
    MOUNT = "mount -t nfs4 -o soft,timeo=100 server:/srv/documents /mnt"
    EXPORTS = "/etc/exports.d/diskyard.exports"

    start_all()
    api = Console(server)
    api.wait()
    server.wait_for_unit("nfs-server.service")
    client.wait_for_unit("multi-user.target")
    api.setup()
    client.succeed("mkdir -p /mnt")

    with subtest("Diskyard finds the running NFS server"):
      nfs = api.in_sync(shares=0)["nfs"]
      assert nfs["installed"] and nfs["active"], f"NFS server not found: {nfs}"
      server.succeed(f"test ! -e {EXPORTS}")

    with subtest("a share is exported and a second machine writes to it"):
      share = {
        "name": "documents", "path": "/srv/documents", "smb": NO_SMB,
        "nfs": {"enabled": True, "clients": [{"host": "192.168.1.0/24", "readOnly": False, "squash": "root", "async": False}]},
      }
      created = api.call("POST", "/api/v1/shares", share)
      assert not created.get("warnings"), f"warnings: {created}"
      server.succeed(f"grep -q '^/srv/documents 192.168.1.0/24(rw,' {EXPORTS}")
      # /etc/exports stays NixOS's own.
      server.succeed("readlink -f /etc/exports | grep -q '^/nix/store/'")
      server.succeed("exportfs -v | grep -q /srv/documents")
      client.succeed(MOUNT, "echo from-client >/mnt/one", "sync")
      assert server.succeed("cat /srv/documents/one") == "from-client\n"
      server.succeed("echo from-server >/srv/documents/two")
      client.wait_until_succeeds("grep -q from-server /mnt/two", timeout=60)

    with subtest("a change reaches the running server"):
      current = api.share("documents")
      current["nfs"]["clients"][0]["readOnly"] = True
      api.call("PUT", "/api/v1/shares/documents", current)
      client.succeed("umount /mnt", MOUNT)
      client.fail("echo no >/mnt/three")
      current = api.share("documents")
      current["nfs"]["clients"][0]["readOnly"] = False
      api.call("PUT", "/api/v1/shares/documents", current)
      client.succeed("umount /mnt", MOUNT, "echo yes >/mnt/three", "umount /mnt")

    with subtest("the share is served again after the server restarts"):
      server.shutdown()
      server.start()
      api.wait()
      server.wait_for_unit("nfs-server.service")
      server.wait_for_open_port(2049)
      server.succeed("exportfs -v | grep -q /srv/documents")
      client.wait_until_succeeds(MOUNT, timeout=120)
      assert client.succeed("cat /mnt/one") == "from-client\n"
      # The server may hold writes back for its grace period of 90 seconds.
      client.wait_until_succeeds("echo after >/mnt/four", timeout=180)
      assert server.succeed("cat /srv/documents/four") == "after\n"
      client.succeed("umount /mnt")
      api.login()
      host = api.in_sync(shares=1)
      assert host["nfs"]["active"], f"NFS server not active: {host}"

    with subtest("a deleted share is no longer exported"):
      gone = api.share("documents")
      api.call("DELETE", f"/api/v1/shares/documents?id={gone['id']}&revision={gone['revision']}")
      server.fail("exportfs -v | grep -q /srv/documents")
      client.fail(MOUNT)
  '';
}
