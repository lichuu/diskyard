# Diskyard on NixOS (Experimental, `x86_64-linux`)

This directory and the top-level [flake.nix](../../flake.nix) provide experimental, reproducible Nix packaging and an opt-in NixOS module for Diskyard on `x86_64-linux`.

## What is included

- **Reproducible package (`packages.x86_64-linux.diskyard`)**:
  1. Exports Diskyard's OpenAPI 3.1 schema (`diskyard openapi`).
  2. Builds the Svelte/Vite web UI offline via `buildNpmPackage` / `fetchNpmDeps` / `npm ci` directly from tracked `ui/package.json` and `ui/package-lock.json` (`npm run gen`, `npm run check`, `npm test`, `vite build`).
  3. Builds static (`CGO_ENABLED=0`) `diskyard` and `diskyardd` binaries with the built UI embedded via `//go:embed all:static` and trusted NixOS/Nix-store tool directories compiled in via `-ldflags` (`/run/current-system/sw/bin` followed by an immutable Nix-store tool bundle containing `samba`, `util-linux`, `smartmontools`, `nfs-utils`, `rsync`, and `openssh`). Caller `$PATH` is never inherited.
- **Opt-in NixOS module (`nixosModules.diskyard`)**:
  - Disabled by default (`services.diskyard.enable = false`).
  - Runs the privileged `diskyardd` agent (Unix socket only, `Type=notify`, root-owned Nix-store policy JSON, host mount namespace with no private mount namespace) and hardened unprivileged `diskyard-web` service (`User=_diskyard`, `Group=_diskyard`, `ExecStartPre=+.../diskyard serve copy-tls`).
  - Uses Nix store binary paths instead of `/usr/local/bin`.
  - Uses safe defaults: loopback-only listener (`127.0.0.1:8480`), `secureCookies = true`, `allowBackupHooks = false`, `allowLVMSnapshots = false`, and does not enable or mutate `services.samba` or `services.nfs`.
- **Checks (`checks.x86_64-linux`)**:
  - `package`: full reproducible UI + Go build directly from tracked `ui/package-lock.json`.
  - `nixos-module-eval`: evaluates NixOS configurations (disabled, default enabled, custom enabled, and declarative Samba include) and verifies systemd unit paths, hardening, absence of a private mount namespace on `diskyardd`, policy JSON, opt-in behavior, `services.samba.settings.global.include` warning, and `testparm -s` validation of `services.samba.settings.GLOBAL.include`.
  - `service-smoke`: launches `diskyardd` under an empty environment (`env -i`, no `PATH`) plus `diskyard serve` over a Unix socket; creates and validates a temporary Samba share through `diskyard share create` (exercising real `testparm` and `smbcontrol` discovery without altering host files); and checks `diskyard storage`, `diskyard status`, `setup-code`, `serve copy-tls`, `/api/health`, `/api/openapi.json`, `/api/docs`, embedded UI assets, and clean `SIGTERM` shutdown.
- **Rustic (`packages.x86_64-linux.rustic`)**: Rustic 0.12 from `nixos-unstable`. NixOS 26.11 has 0.11.4, which makes backups for Diskyard but cannot browse, restore, check or prune them. The module warns when it finds an older one in `environment.systemPackages`.
- **Booted NixOS VM tests** (not part of `checks.x86_64-linux`, so `nix flake check` works without KVM; CI boots them):

  | Output | Boots |
  | --- | --- |
  | `nixos-vm-test` | Samba: the declarative include, setup and login, guest read and write, across service restarts and a reboot. |
  | `nixos-vm-test-nfs` | `services.nfs.server` and a second machine: a share made in Diskyard is mounted, written to, made read-only and back, used after the server reboots, and deleted. |
  | `nixos-vm-test-storage` | Three Btrfs disks, mergerfs and SnapRAID with two parity disks, all declared in Nix: what the Storage page shows, the sync and scrub jobs, repair of a damaged file, an NFS share on the pool, refusal of plans that would write files NixOS makes, and backup, check and restore with Rustic alone. |
  | `nixos-vm-test-restore` | Diskyard's settings restored from a Rustic backup onto a second machine with `users.mutableUsers = false`: shares, a job, a share user and stored secrets. |

## Usage

### Build or run locally

```bash
nix build .#diskyard
./result/bin/diskyard dev --listen 127.0.0.1:8480
```

### Enable in a NixOS flake configuration

```nix
{
  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.11";
    diskyard.url = "github:OWNER/diskyard";
  };

  outputs = { nixpkgs, diskyard, ... }: {
    nixosConfigurations.nas = nixpkgs.lib.nixosSystem {
      system = "x86_64-linux";
      modules = [
        diskyard.nixosModules.default
        {
          services.diskyard = {
            enable = true;
            # Defaults:
            # listenAddress = "127.0.0.1:8480";
            # secureCookies = true;
            # policy.shareRoots = [ "/srv" "/mnt" ];
          };
        }
      ];
    };
  };
}
```

After switching (`nixos-rebuild switch`), initialize the admin password:

```bash
sudo -u _diskyard diskyard passwd
# or generate a one-time browser setup code:
sudo -u _diskyard diskyard setup-code
```

### Configure Samba declaratively on NixOS

NixOS's `services.samba` manages `/etc/samba/smb.conf` as a read-only symlink into `/nix/store`. `diskyard setup` refuses to edit it. Do **not** put `include = "/etc/samba/diskyard.conf"` inside `services.samba.settings.global`: NixOS generates `[global]` with alphabetically sorted keys, so `include` is placed ahead of `invalid users`, `map to guest`, `passwd program`, `security`, `server role`, and `workgroup`. Once Diskyard writes a `[share]` stanza into `/etc/samba/diskyard.conf`, Samba stays in that share section when returning to `smb.conf`, attaching `invalid users = root` to that share and logging `Global parameter ... found in service section!` for subsequent global options.

Instead, place the include in a separate trailing `GLOBAL` section:

```nix
services.samba = {
  enable = true;
  openFirewall = true;
  settings = {
    global = {
      "workgroup" = "WORKGROUP";
      "server role" = "standalone server";
      "map to guest" = "Bad User";
    };
    # Stock NixOS emits `settings.global` first and concatenates all other
    # sections afterwards. Samba treats `[GLOBAL]` identically to `[global]`
    # (creating no dummy share), so every `[global]` parameter is applied
    # before Diskyard's share file is included.
    GLOBAL.include = "/etc/samba/diskyard.conf";
  };
};
```

`services.diskyard` stays opt-in and never enables or mutates `services.samba`. If `services.samba.enable = true` and `services.samba.settings.global.include` is set to Diskyard's `policy.sambaInclude`, the Diskyard NixOS module emits an evaluation warning pointing to `services.samba.settings.GLOBAL.include`.

### A whole NAS

Three Btrfs data disks joined by mergerfs, SnapRAID with two parity disks, Samba, NFS and Rustic. NixOS owns the disks, the pool and `snapraid.conf`; Diskyard owns the shares and the jobs. `nixos-vm-test-storage` boots this layout.

Format the disks once, with the labels used below (this erases them):

```bash
mkfs.btrfs -L data1 /dev/disk/by-id/...   # data2, data3
mkfs.ext4 -m 0 -L parity1 /dev/disk/by-id/...   # parity2, backup
```

`diskyard` in the module's arguments is the flake input: pass it with `specialArgs = { inherit diskyard; };` in `nixosSystem`.

```nix
{ lib, pkgs, diskyard, ... }:
let
  dataDisks = [ "data1" "data2" "data3" ];
  disk = fsType: name: {
    name = "/mnt/${name}";
    value = {
      device = "/dev/disk/by-label/${name}";
      inherit fsType;
      # The machine still starts when a disk is missing.
      options = [ "nofail" "noatime" ];
    };
  };
in
{
  fileSystems =
    lib.listToAttrs (map (disk "btrfs") dataDisks ++ map (disk "ext4") [ "parity1" "parity2" "backup" ])
    // {
      "/mnt/pool" = {
        device = lib.concatMapStringsSep ":" (n: "/mnt/${n}") dataDisks;
        fsType = "fuse.mergerfs";
        # Only once every disk is mounted.
        depends = map (n: "/mnt/${n}") dataDisks;
        options = [
          "allow_other"
          "cache.files=off"
          "category.create=mfs"
          "moveonenospc=true"
          "minfreespace=20G"
          "fsname=pool"
          "nofail"
        ];
      };
    };

  environment.etc."snapraid.conf".text = ''
    parity /mnt/parity1/snapraid.parity
    2-parity /mnt/parity2/snapraid.2-parity
    content /var/lib/snapraid/snapraid.content
    ${lib.concatMapStringsSep "\n" (n: "content /mnt/${n}/snapraid.content") dataDisks}
    ${lib.concatMapStringsSep "\n" (n: "data ${n} /mnt/${n}/") dataDisks}
    exclude /lost+found/
  '';
  systemd.tmpfiles.rules = [ "d /var/lib/snapraid 0700 root root -" ];

  # What Diskyard's agent runs.
  environment.systemPackages = [
    pkgs.btrfs-progs
    pkgs.mergerfs
    pkgs.snapraid
    diskyard.packages.x86_64-linux.rustic
  ];

  services.samba = {
    enable = true;
    openFirewall = true;
    settings = {
      global = {
        "server role" = "standalone server";
        "map to guest" = "Bad User";
      };
      GLOBAL.include = "/etc/samba/diskyard.conf";
    };
  };

  services.nfs.server.enable = true;
  networking.firewall.allowedTCPPorts = [ 2049 ]; # NFS 4

  services.diskyard = {
    enable = true;
    policy.shareRoots = [ "/mnt" ];
  };
}
```

- Do not use `services.snapraid`: it adds its own sync and scrub timers, which run beside Diskyard's jobs and skip Diskyard's check for missing files before a sync. Add a **SnapRAID sync** and a **Scrub** job in Diskyard instead.
- An NFS share on a mergerfs pool needs an **fsid** (a number, different for each share): a FUSE filesystem has no ID of its own.
- Create a backup repository once with `rustic -r /mnt/backup/nas init`, then add the job.
- With `users.mutableUsers = false`, declare the account of each share user, for example `users.users.alice = { isNormalUser = true; createHome = false; };`, then add the user in Diskyard to set the Samba password.

### Run the booted NixOS VM tests

On a Linux host with `/dev/kvm` available inside the Nix sandbox (at most 2 cores and about 2 GB of memory for the machines of one test):

```bash
nix build .#nixos-vm-test -L
nix build .#nixos-vm-test-nfs -L
nix build .#nixos-vm-test-storage -L
nix build .#nixos-vm-test-restore -L
```

To build a test driver and run it directly (for example in an unprivileged container with `--device /dev/kvm`, no `--privileged`, and no `--cap-add`):

```bash
nix build .#nixos-vm-test-storage.driver -L
./result/bin/nixos-test-driver
```

> Note: When running `nixos-test-driver` inside Docker (such as `nixos/nix:latest`), NixOS 26.11's `virtiofsd` fails capability synchronization if invoked as container `root` without elevated capabilities. Run the built `nixos-test-driver` binary as an unprivileged user with access to `/dev/kvm` instead (for example `--device /dev/kvm --user 65534:65534 --group-add "$(stat -c %g /dev/kvm)"`).

### Key module options (`services.diskyard.*`)

| Option | Default | Notes |
| --- | --- | --- |
| `enable` | `false` | Opt-in; creates `_diskyard`, `diskyardd.service`, `diskyard-web.service`. |
| `listenAddress` | `"127.0.0.1:8480"` | Explicit `host:port`; loopback-only by default. |
| `secureCookies` | `true` | Keep `true` for HTTPS or reverse-proxied HTTPS. |
| `trustedProxies` | `[]` | Reverse proxy IPs/CIDRs for `X-Forwarded-For`. |
| `tlsCertFile` / `tlsKeyFile` | `null` | Direct HTTPS PEM paths (both or neither). |
| `environmentFile` | `null` | Optional runtime `EnvironmentFile` for `DISKYARD_*` overrides. |
| `declarative` | `false` | Pass `--declarative` to lock UI config edits. |
| `declarativeConfigFile` | `null` | Optional declarative JSON file passed via `--config`. |
| `policy.shareRoots` | `[ "/srv" "/mnt" ]` | Directories allowed by `diskyardd`. |
| `policy.sambaMain` | `"/etc/samba/smb.conf"` | Inspected for include status (see limitations below). |
| `policy.sambaInclude` | `"/etc/samba/diskyard.conf"` | Mutable file where `diskyardd` renders SMB shares. |
| `policy.nfsExports` | `"/etc/exports.d/diskyard.exports"` | Mutable file where `diskyardd` renders NFS exports. |
| `policy.backupRoots` | `[ "/var/lib/diskyard/settings-backup" ]` | Folders outside `shareRoots` that backup jobs may read. |
| `policy.allowBackupHooks` | `false` | Keep `false` unless root backup hooks are explicitly required. |
| `policy.allowLVMSnapshots` | `false` | Keep `false` unless LVM snapshots outside `shareRoots` are required. |

## Known limitations on NixOS

NixOS support is **experimental**. Diskyard manages shares, share users, jobs, backups, scrubs and repairs. It does not change files the NixOS configuration makes: it refuses before it changes anything, and names the file and the option to set instead.

1. **Tool discovery and optional host packages**:
   - The Nix-built `diskyard` and `diskyardd` binaries search strict, trusted absolute paths only (never inheriting `$PATH` and never searching user-writable directories): standard FHS directories, then `/run/current-system/sw/bin` (NixOS's root-managed system profile), then Diskyard's immutable Nix-store tool bundle (`samba`, `util-linux`, `smartmontools`, `nfs-utils`, `rsync`, `openssh`).
   - Host-matching tools in `/run/current-system/sw/bin` (such as `systemctl`, `services.samba`'s Samba binaries, and kernel-matched `zfs`/`zpool`) take precedence over the fallback bundle.
   - Optional tools (`zfs`/`zpool`, `btrfs`, `snapraid`, `rustic` or `restic` for backups, `rclone`, `borg`, `kopia`, `proxmox-backup-client`, `lvm2`, `mdadm`, `mergerfs`) are **not** bundled by Diskyard. Add the ones you use declaratively in your NixOS configuration so they appear in `/run/current-system/sw/bin`.
2. **Files the NixOS configuration makes** (links into `/nix/store`):
   - `/etc/fstab`: creating, adding, mounting or removing disks and pools that need a line there, and folder rules that write mounts, are refused. Use `fileSystems`.
   - `/etc/snapraid.conf` and `/etc/mdadm.conf`: refused when declared. Use `environment.etc."snapraid.conf"` and `boot.swraid.mdadmConf`.
   - `/etc/samba/smb.conf`: `diskyard setup` is refused unless the include is already there. Use `services.samba.settings.GLOBAL.include`.
   - `/etc/exports` belongs to `services.nfs.server.exports`. Diskyard writes only `/etc/exports.d/diskyard.exports`, which NixOS's NFS server reads too.
   - Scrub, sync, fix and other work on existing pools is not affected. A ZFS pool can be created or imported, but NixOS imports it at boot only if `boot.zfs.extraPools` names it.
3. **Accounts**:
   - With `users.mutableUsers = true` (the default) Diskyard creates and deletes the accounts of share users itself.
   - With `users.mutableUsers = false` it creates and deletes none, and says which `users.users` entry to add. It still sets the Samba password of accounts that exist.
4. **Architecture**: only `x86_64-linux` is defined and tested.
5. **Not tested on NixOS**: ZFS, Linux RAID, LVM, SMART on real disks, NFS 3, the Unraid import, and backup programs other than Rustic.

## Updating hashes

When `go.mod`/`go.sum` or `ui/package-lock.json` change, update `goVendorHash` and `uiNpmDepsHash` in `packaging/nix/package.nix`, and run:

```bash
nix flake check -L
```
