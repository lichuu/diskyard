# A NAS as NixOS declares it: three Btrfs data disks, a mergerfs pool over
# them and SnapRAID with two parity disks. Diskyard shows it, keeps parity,
# scrubs, repairs a damaged file, backs up with Rustic alone and restores.
{
  pkgs,
  diskyard,
  nixosModule,
  rustic,
}:

let
  inherit (pkgs) lib;

  dataDisks = [
    "data1"
    "data2"
    "data3"
  ];
  parityDisks = [
    "parity1"
    "parity2"
  ];

  # Found as /dev/disk/by-id/virtio-NAME.
  disk = name: size: {
    inherit size;
    driveConfig.deviceExtraOpts.serial = name;
  };

  mountOf = fsType: name: {
    name = "/mnt/${name}";
    value = {
      device = "/dev/disk/by-label/${name}";
      inherit fsType;
      options = [ "nofail" ];
    };
  };
in
pkgs.testers.runNixOSTest {
  name = "diskyard-nixos-storage";

  nodes.nas = {
    imports = [ nixosModule ];

    virtualisation = {
      memorySize = 1536;
      cores = 2;
      emptyDiskImages =
        map (n: disk n 1024) dataDisks
        ++ map (n: disk n 1280) parityDisks
        ++ [
          (disk "backup" 1024)
          (disk "spare" 512)
        ];

      # What fileSystems is on a real machine.
      fileSystems =
        lib.listToAttrs (
          map (mountOf "btrfs") dataDisks ++ map (mountOf "ext4") (parityDisks ++ [ "backup" ])
        )
        // {
          "/mnt/pool" = {
            device = lib.concatMapStringsSep ":" (n: "/mnt/${n}") dataDisks;
            fsType = "fuse.mergerfs";
            depends = map (n: "/mnt/${n}") dataDisks;
            options = [
              "allow_other"
              "cache.files=off"
              "category.create=mfs"
              "moveonenospc=true"
              "minfreespace=50M"
              "fsname=pool"
              "nofail"
            ];
          };
        };
    };

    # Not services.snapraid: its timers would sync beside Diskyard's jobs,
    # without Diskyard's check for missing files.
    environment.etc."snapraid.conf".text = ''
      parity /mnt/parity1/snapraid.parity
      2-parity /mnt/parity2/snapraid.2-parity
      content /var/lib/snapraid/snapraid.content
      ${lib.concatMapStringsSep "\n" (n: "content /mnt/${n}/snapraid.content") dataDisks}
      ${lib.concatMapStringsSep "\n" (n: "data ${n} /mnt/${n}/") dataDisks}
      exclude /lost+found/
    '';
    systemd.tmpfiles.rules = [ "d /var/lib/snapraid 0700 root root -" ];

    services.nfs.server.enable = true;

    services.diskyard = {
      enable = true;
      package = diskyard;
      secureCookies = false;
      policy.shareRoots = [ "/mnt" ];
    };

    environment.systemPackages = [
      pkgs.btrfs-progs
      pkgs.curl
      pkgs.mergerfs
      pkgs.snapraid
      rustic
    ];
  };

  testScript = builtins.readFile ./vm-test-lib.py + ''
    DATA = ["data1", "data2", "data3"]
    PARITY = ["parity1", "parity2"]
    MOUNTS = " ".join(f"mnt-{n}.mount" for n in DATA + PARITY + ["backup", "pool"])
    REPO = "/mnt/backup/nas"

    def check_storage(rep: Any) -> None:
      """Everything declared in Nix is shown, in good order."""
      disks = {d.get("byId", "").removeprefix("/dev/disk/by-id/virtio-"): d for d in rep["disks"]}
      for name in DATA + PARITY + ["backup"]:
        assert name in disks, f"no disk {name}: {json.dumps(rep['disks'], indent=1)}"
        fs = (disks[name].get("filesystems") or [{}])[0]
        want = "btrfs" if name in DATA else "ext4"
        assert fs.get("fsType") == want and fs.get("mountpoint") == f"/mnt/{name}" and fs.get("inFstab"), f"{name}: {disks[name]}"
        assert not disks[name]["available"], f"{name} is offered for a new pool: {disks[name]}"
      assert disks["spare"]["available"], f"the blank disk is not offered: {disks['spare']}"

      pools = {(p["kind"], p["name"]): p for p in rep["pools"]}
      for name in DATA:
        assert pools[("btrfs", name)]["state"] == "online", f"{pools}"
      pool = pools[("mergerfs", "pool")]
      assert pool["state"] == "online" and pool["mountpoint"] == "/mnt/pool", f"{pool}"
      assert sorted(m["path"] for m in pool["members"]) == [f"/mnt/{n}" for n in DATA], f"{pool}"
      array = pools[("snapraid", "snapraid")]
      assert array["layout"] == "3-data / 2-parity" and len(array["members"]) == 5, f"{array}"

    def snapraid_ok(rep: Any) -> bool:
      array = next(p for p in rep["pools"] if p["kind"] == "snapraid")
      return array["state"] == "online" and bool(array.get("lastScrub")) and not rep["problems"]

    nas.start()
    api = Console(nas)
    api.wait()
    api.setup()

    with subtest("format the disks the configuration names"):
      for name in DATA:
        nas.succeed(f"mkfs.btrfs -q -L {name} /dev/disk/by-id/virtio-{name}")
      for name in PARITY + ["backup"]:
        nas.succeed(f"mkfs.ext4 -q -m 0 -L {name} /dev/disk/by-id/virtio-{name}")
      nas.succeed("udevadm trigger --action=change --settle")
      nas.succeed(f"systemctl reset-failed; systemctl start {MOUNTS}")
      nas.succeed("findmnt -t fuse.mergerfs /mnt/pool")
      # Files on every disk: parity is not written for an empty one.
      for i in range(12):
        folder = f"/mnt/{DATA[i % 3]}/media"
        nas.succeed(f"mkdir -p -m 0777 {folder} && head -c 3000000 /dev/urandom >{folder}/file{i:02}")
      nas.succeed("cd /mnt/pool/media && sha256sum * >/root/media.sums && sync")

    sync_job = api.add_job("Sync parity", "maint.snapraid.sync", {})
    scrub_job = api.add_job("Scrub parity", "maint.scrub", {"kind": "snapraid", "pool": "snapraid"})

    with subtest("Diskyard shows the disks, the pool and SnapRAID"):
      # The report from before the disks were formatted is kept for a while.
      # No restart here: the page must also catch up by itself.
      check_storage(api.wait_storage("the disks in use", lambda rep: sum(d["available"] for d in rep["disks"]) == 1, restart=False))

    with subtest("the sync job writes both parities"):
      api.run_job(sync_job)
      nas.succeed("test -s /mnt/parity1/snapraid.parity && test -s /mnt/parity2/snapraid.2-parity", "snapraid diff")
      never = [f"Btrfs filesystem {n} has never been scrubbed" for n in DATA]
      check_storage(api.wait_storage("a synced array", lambda rep: rep["pools"] and sorted(rep["problems"]) == never))

    with subtest("the scrub jobs run, and nothing is wrong afterwards"):
      api.run_job(scrub_job)
      for name in DATA:
        run = api.run_job(api.add_job(f"Scrub {name}", "maint.scrub", {"kind": "btrfs", "pool": name}))
        assert "0 errors" in run["summary"], f"{run}"
      check_storage(api.wait_storage("a synced array without problems", snapraid_ok))
      assert not (api.call("GET", "/api/v1/status").get("problems") or []), "the overview shows problems"

    with subtest("a share on the pool is exported over NFS"):
      api.call("POST", "/api/v1/shares", {
        "name": "media", "path": "/mnt/pool/media", "smb": NO_SMB,
        # A FUSE filesystem has no ID of its own: NFS needs one.
        "nfs": {"enabled": True, "fsid": 1, "clients": [{"host": "192.168.1.0/24", "readOnly": False, "squash": "root", "async": False}]},
      })
      nas.succeed("exportfs -v | grep -q /mnt/pool/media")

    with subtest("silent damage is reported and repaired from parity"):
      victim = nas.succeed("ls /mnt/data*/media/file00").strip()
      # Same size and time, so only the content gives it away.
      nas.succeed(
        f"touch -r {victim} /root/time",
        f"dd if=/dev/zero of={victim} bs=1000 count=3 seek=5 conv=notrunc",
        f"touch -r /root/time {victim}",
        "sync",
      )
      # Diskyard's own scrub reads the oldest tenth; this reads everything.
      nas.fail("snapraid scrub -p full")
      api.run_job(scrub_job, status="failed")
      api.wait_storage(
        "the damage",
        lambda rep: any(p["kind"] == "snapraid" and p["state"] == "faulted" for p in rep["pools"])
        and any("error" in p for p in rep["problems"]),
      )
      plan = api.call("POST", "/api/v1/storage/plan", {"action": "fix_array", "kind": "snapraid", "pool": "snapraid"})
      op = api.call("POST", "/api/v1/storage/execute", {"planId": plan["planId"], "confirmPhrase": plan["confirmPhrase"]})["operation"]
      for _ in range(120):
        op = api.call("GET", f"/api/v1/storage/operations/{op['id']}")
        if op["status"] != "running":
          break
        time.sleep(1)
      assert op["status"] == "ok", f"{op}"
      nas.succeed("cd /mnt/pool/media && sha256sum -c --quiet /root/media.sums")
      api.wait_storage("a repaired array", snapraid_ok)

    with subtest("a plan that would write a file NixOS makes is refused before it touches a disk"):
      fstab = nas.succeed("readlink -f /etc/fstab")
      for req in (
        {"action": "create_pool", "kind": "btrfs", "pool": "extra", "layout": "single", "devices": ["/dev/disk/by-id/virtio-spare"]},
        {"action": "add_disk", "kind": "snapraid", "pool": "snapraid", "filesystem": "ext4", "devices": ["/dev/disk/by-id/virtio-spare"]},
      ):
        api.refused("POST", "/api/v1/storage/plan", req, "is made by the NixOS configuration", "nixos-rebuild switch")
      nas.succeed("test -z \"$(wipefs -n /dev/disk/by-id/virtio-spare)\"")
      assert nas.succeed("readlink -f /etc/fstab") == fstab

    with subtest("Rustic alone backs up, checks and restores"):
      nas.fail("command -v restic")
      nas.succeed(f"RUSTIC_PASSWORD=made-up-repo-password rustic -r {REPO} init")
      share_id = api.share("media")["id"]
      backup = api.add_job(
        "Backup", "backup.restic", {"repo": REPO, "shareId": share_id, "keepDaily": 2}, secret="made-up-repo-password"
      )
      assert api.job(backup)["spec"]["engine"] == "rustic", f"{api.job(backup)}"
      api.run_job(backup)
      nas.succeed("echo more >/mnt/pool/media/later")
      # The second run forgets and prunes too.
      api.run_job(backup)
      check = api.add_job(
        "Check", "backup.verify", {"repo": REPO, "readDataSubset": "100%"}, secret="made-up-repo-password"
      )
      api.run_job(check)

      nas.succeed("rm /mnt/pool/media/file03")
      snapshot = api.call("GET", f"/api/v1/jobs/{backup}/backups")["snapshots"][0]["id"]
      listed = api.call("GET", f"/api/v1/jobs/{backup}/backups/{snapshot}/files?path=/mnt/pool/media")["files"]
      assert "file03" in [f["name"] for f in listed], f"{listed}"
      started = api.call("POST", f"/api/v1/jobs/{backup}/backups/{snapshot}/restore", {"path": "/mnt/pool/media"})
      run, log_text = api.finished(backup, started["run"]["id"])
      assert run["status"] == "ok", f"{run}\n{log_text}"
      restored = nas.succeed(f"find {started['targetDir']} -name file03 -printf '%h'").strip()
      nas.succeed(f"cd {restored} && sha256sum -c --quiet /root/media.sums && grep -qx more later")
      nas.succeed(f"cp -p {restored}/file03 /mnt/pool/media/file03")

    with subtest("everything is there again after a restart"):
      nas.shutdown()
      nas.start()
      api.wait()
      for unit in MOUNTS.split():
        nas.wait_for_unit(unit)
      nas.wait_for_unit("nfs-server.service")
      nas.succeed("cd /mnt/pool/media && sha256sum -c --quiet /root/media.sums")
      nas.succeed("exportfs -v | grep -q /mnt/pool/media")
      api.login()
      api.in_sync(shares=1)
      check_storage(api.call("GET", "/api/v1/storage"))
      api.run_job(sync_job)
      api.wait_storage("a synced array without problems", snapraid_ok)
      api.run_job(backup)
  '';
}
