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
  - `nixos-module-eval`: evaluates NixOS configurations (disabled, default enabled, custom enabled) and verifies systemd unit paths, hardening, absence of a private mount namespace on `diskyardd`, policy JSON, and opt-in behavior.
  - `service-smoke`: launches `diskyardd` under an empty environment (`env -i`, no `PATH`) plus `diskyard serve` over a Unix socket; creates and validates a temporary Samba share through `diskyard share create` (exercising real `testparm` and `smbcontrol` discovery without altering host files); and checks `diskyard storage`, `diskyard status`, `setup-code`, `serve copy-tls`, `/api/health`, `/api/openapi.json`, `/api/docs`, embedded UI assets, and clean `SIGTERM` shutdown.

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
| `policy.allowBackupHooks` | `false` | Keep `false` unless root backup hooks are explicitly required. |
| `policy.allowLVMSnapshots` | `false` | Keep `false` unless LVM snapshots outside `shareRoots` are required. |

## Known limitations on NixOS

NixOS support is **experimental** and does **not** have full host-management parity with Debian or Arch Linux. Do **not** use Diskyard to edit Nix-managed system files.

1. **Tool discovery and optional host packages**:
   - The Nix-built `diskyard` and `diskyardd` binaries search strict, trusted absolute paths only (never inheriting `$PATH` and never searching user-writable directories): standard FHS directories, then `/run/current-system/sw/bin` (NixOS's root-managed system profile), then Diskyard's immutable Nix-store tool bundle (`samba`, `util-linux`, `smartmontools`, `nfs-utils`, `rsync`, `openssh`).
   - Host-matching tools in `/run/current-system/sw/bin` (such as `systemctl`, `services.samba`'s Samba binaries, and kernel-matched `zfs`/`zpool`) take precedence over the fallback bundle.
   - Optional tools (`zfs`/`zpool`, `btrfs`, `snapraid`, `restic`, `rclone`, `borg`, `kopia`, `proxmox-backup-client`, `lvm2`, `mdadm`, `mergerfs`) are **not** bundled by Diskyard. Add the ones you use declaratively in your NixOS configuration so they appear in `/run/current-system/sw/bin`.
2. **Read-only NixOS-managed `/etc` files (no unsafe host config mutation)**:
   - NixOS's `services.samba` manages `/etc/samba/smb.conf` as a read-only symlink into `/nix/store`. Do **not** run `diskyard setup` against it. Instead, include Diskyard's mutable share file declaratively in your NixOS configuration (for example `services.samba.settings.global.include = "/etc/samba/diskyard.conf";`).
   - NixOS's `services.nfs.server` manages `/etc/exports` declaratively. Diskyard only writes its configured mutable `policy.nfsExports` file (default `/etc/exports.d/diskyard.exports`); configure NixOS NFS accordingly rather than letting Diskyard overwrite Nix-managed `/etc/exports`.
   - Diskyard's storage planner assumes mutable `/etc/fstab`, `/etc/mdadm.conf`, `/etc/snapraid.conf`, and `update-initramfs`, which conflict with declarative NixOS `fileSystems` and `boot.initrd`. Do **not** use Diskyard's storage planner to rewrite NixOS-managed storage configs; manage persistent mounts and arrays declaratively in NixOS.
3. **Imperative Unix user management**:
   - `diskyardd` invokes `useradd --shell /usr/sbin/nologin` and `userdel`, which is incompatible with declarative NixOS users (`users.mutableUsers = false`) and assumes `/usr/sbin/nologin`. Manage Unix accounts declaratively in NixOS rather than via Diskyard's imperative user creation.
4. **Architecture & verification scope**:
   - Only `x86_64-linux` is currently defined and tested.
   - Automated flake checks verify reproducible builds, NixOS module evaluation, and sandboxed `diskyardd` + `diskyard-web` integration (including real `testparm`/`smbcontrol` discovery on a temporary share); they do not boot a full NixOS VM with live `smbd`, `nfs-server`, or real block devices.

## Updating hashes

When `go.mod`/`go.sum` or `ui/package-lock.json` change, update `goVendorHash` and `uiNpmDepsHash` in `packaging/nix/package.nix`, and run:

```bash
nix flake check -L
```
