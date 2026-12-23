{ defaultPackage ? null }:

{
  config,
  lib,
  pkgs,
  ...
}:

let
  cfg = config.services.diskyard;

  policyData = {
    shareRoots = cfg.policy.shareRoots;
    sambaMain = cfg.policy.sambaMain;
    sambaInclude = cfg.policy.sambaInclude;
    nfsExports = cfg.policy.nfsExports;
    backupRoots = cfg.policy.backupRoots;
  }
  // lib.optionalAttrs cfg.policy.allowBackupHooks {
    allowBackupHooks = true;
  }
  // lib.optionalAttrs cfg.policy.allowLVMSnapshots {
    allowLVMSnapshots = true;
  }
  # NixOS removes accounts it does not declare: diskyardd then creates none.
  // lib.optionalAttrs (!config.users.mutableUsers) {
    declarativeUsers = true;
  };

  # Written to the Nix store: owned by root:root (uid 0) and mode 0444,
  # satisfying diskyardd's strict root-owned, non-group/world-writable check.
  policyFile = pkgs.writeText "diskyard-agent.json" (builtins.toJSON policyData);

  diskyardBin = lib.getExe' cfg.package "diskyard";
  diskyarddBin = lib.getExe' cfg.package "diskyardd";

  webArgs = [
    "serve"
    "--db"
    "/var/lib/diskyard/diskyard.db"
    "--master-key"
    "/var/lib/diskyard/master.key"
    "--agent-socket"
    cfg.socketPath
  ]
  ++ lib.optionals cfg.declarative [ "--declarative" ]
  ++ lib.optionals (cfg.declarativeConfigFile != null) [
    "--config"
    (toString cfg.declarativeConfigFile)
  ];

  webEnv = {
    DISKYARD_LISTEN = cfg.listenAddress;
    DISKYARD_SECURE_COOKIES = lib.boolToString cfg.secureCookies;
  }
  // lib.optionalAttrs (cfg.trustedProxies != [ ]) {
    DISKYARD_TRUSTED_PROXIES = lib.concatStringsSep "," cfg.trustedProxies;
  }
  // lib.optionalAttrs (cfg.tlsCertFile != null) {
    DISKYARD_TLS_CERT = toString cfg.tlsCertFile;
  }
  // lib.optionalAttrs (cfg.tlsKeyFile != null) {
    DISKYARD_TLS_KEY = toString cfg.tlsKeyFile;
  };
in
{
  options.services.diskyard = {
    enable = lib.mkEnableOption "Diskyard privileged host agent and unprivileged web console (experimental)";

    package = lib.mkOption {
      type = lib.types.package;
      default =
        if defaultPackage != null then
          defaultPackage
        else
          throw "services.diskyard.package must be set when importing packaging/nix/module.nix outside the flake";
      defaultText = lib.literalExpression "inputs.diskyard.packages.\${pkgs.stdenv.hostPlatform.system}.diskyard";
      description = "The Diskyard package providing both diskyard and diskyardd binaries.";
    };

    user = lib.mkOption {
      type = lib.types.str;
      default = "_diskyard";
      description = "Unprivileged system user for diskyard-web and SO_PEERCRED allowlisting in diskyardd.";
    };

    group = lib.mkOption {
      type = lib.types.str;
      default = "_diskyard";
      description = "Unprivileged system group for diskyard-web.";
    };

    socketPath = lib.mkOption {
      type = lib.types.str;
      default = "/run/diskyard/agent.sock";
      description = "Unix domain socket path shared between diskyardd and diskyard-web.";
    };

    listenAddress = lib.mkOption {
      type = lib.types.str;
      default = "127.0.0.1:8480";
      description = "Explicit host:port address for diskyard-web (loopback only by default).";
    };

    secureCookies = lib.mkOption {
      type = lib.types.bool;
      default = true;
      description = "Mark session cookies as HTTPS-only. Disable only on a trusted plain-HTTP network.";
    };

    trustedProxies = lib.mkOption {
      type = lib.types.listOf lib.types.str;
      default = [ ];
      example = [
        "127.0.0.1"
        "::1"
      ];
      description = "Reverse proxy IPs or CIDRs whose X-Forwarded-For headers diskyard-web trusts.";
    };

    tlsCertFile = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = "Absolute path to a TLS certificate PEM file for direct HTTPS. Must be paired with tlsKeyFile.";
    };

    tlsKeyFile = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = "Absolute path to a TLS private key PEM file for direct HTTPS (may be root-only; copied into RuntimeDirectory at startup).";
    };

    environmentFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = "Optional systemd EnvironmentFile loaded by diskyard-web (for example, to override DISKYARD_* settings at runtime).";
    };

    declarative = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = "Lock UI configuration edits (--declarative).";
    };

    declarativeConfigFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = "Optional Diskyard declarative JSON config file passed to `diskyard serve --config`.";
    };

    policy = {
      shareRoots = lib.mkOption {
        type = lib.types.listOf lib.types.str;
        default = [
          "/srv"
          "/mnt"
        ];
        description = "Root directories under which diskyardd permits shares and storage paths.";
      };

      sambaMain = lib.mkOption {
        type = lib.types.str;
        default = "/etc/samba/smb.conf";
        description = ''
          Path inspected by diskyardd for the Samba include directive. On NixOS,
          `/etc/samba/smb.conf` is normally a read-only symlink managed by
          `services.samba`; configure Samba's include declaratively via
          `services.samba.settings.GLOBAL.include` (not `settings.global.include`,
          which NixOS sorts mid-`[global]`) instead of running `diskyard setup`.
        '';
      };

      sambaInclude = lib.mkOption {
        type = lib.types.str;
        default = "/etc/samba/diskyard.conf";
        description = "Mutable path where diskyardd writes rendered Samba share stanzas.";
      };

      nfsExports = lib.mkOption {
        type = lib.types.str;
        default = "/etc/exports.d/diskyard.exports";
        description = "Mutable path where diskyardd writes rendered NFS exports.";
      };

      backupRoots = lib.mkOption {
        type = lib.types.listOf lib.types.str;
        default = [ "/var/lib/diskyard/settings-backup" ];
        description = "Folders outside shareRoots that backup jobs may read. Nothing is written or restored there.";
      };

      allowBackupHooks = lib.mkOption {
        type = lib.types.bool;
        default = false;
        description = "Allow backup jobs to run pre/post hook commands as root (disabled by default for safety).";
      };

      allowLVMSnapshots = lib.mkOption {
        type = lib.types.bool;
        default = false;
        description = "Allow backup jobs to snapshot LVM volumes outside shareRoots (disabled by default for safety).";
      };
    };
  };

  config = lib.mkIf cfg.enable {
    assertions = [
      {
        assertion = (cfg.tlsCertFile == null) == (cfg.tlsKeyFile == null);
        message = "services.diskyard.tlsCertFile and services.diskyard.tlsKeyFile must either both be set or both be null.";
      }
      {
        assertion = cfg.policy.shareRoots != [ ];
        message = "services.diskyard.policy.shareRoots must contain at least one absolute directory path.";
      }
      {
        assertion = builtins.all (p: lib.hasPrefix "/" p && p != "/") cfg.policy.shareRoots;
        message = "Every entry in services.diskyard.policy.shareRoots must be an absolute path other than '/'.";
      }
      {
        assertion = lib.hasPrefix "/" cfg.socketPath;
        message = "services.diskyard.socketPath must be an absolute path.";
      }
    ];

    warnings = lib.optional (
      config.services.samba.enable
      && (config.services.samba.settings.global.include or null) == cfg.policy.sambaInclude
    ) ''
      services.samba.settings.global.include is set to "${cfg.policy.sambaInclude}", which NixOS sorts alphabetically inside [global].
      Once Diskyard writes a [share] section into "${cfg.policy.sambaInclude}", subsequent [global] parameters (such as "invalid users", "map to guest", "passwd program", and "security") attach to that share instead of [global].
      Move the include into a separate trailing [GLOBAL] section instead:
        services.samba.settings.GLOBAL.include = "${cfg.policy.sambaInclude}";
    ''
    ++ lib.optional
      (lib.any (
        p: lib.isDerivation p && lib.getName p == "rustic" && lib.versionOlder (lib.getVersion p) "0.12"
      ) config.environment.systemPackages)
      ''
        environment.systemPackages has Rustic older than 0.12. Diskyard makes backups with it but cannot browse, restore, check or prune them.
        Use the rustic package of Diskyard's flake instead: inputs.diskyard.packages.''${pkgs.stdenv.hostPlatform.system}.rustic
      '';

    users.groups = lib.mkIf (cfg.group == "_diskyard") {
      _diskyard = { };
    };

    users.users = lib.mkIf (cfg.user == "_diskyard") {
      _diskyard = {
        isSystemUser = true;
        group = cfg.group;
        home = "/var/lib/diskyard";
        description = "Diskyard unprivileged web console user";
      };
    };

    environment.systemPackages = [ cfg.package ];

    systemd.services.diskyardd = {
      description = "diskyardd: privileged Linux host agent (Unix socket only)";
      after = [
        "local-fs.target"
        "network-online.target"
        "zfs.target"
      ];
      before = [ "diskyard-web.service" ];
      wants = [ "network-online.target" ];
      wantedBy = [ "multi-user.target" ];

      serviceConfig = {
        Type = "notify";
        NotifyAccess = "main";
        ExecStart = lib.escapeShellArgs [
          diskyarddBin
          "--socket"
          cfg.socketPath
          "--allow-user"
          cfg.user
          "--policy"
          (toString policyFile)
          "--state-dir"
          "/var/lib/diskyardd"
        ];
        Restart = "on-failure";
        RuntimeDirectory = lib.mkIf (builtins.dirOf cfg.socketPath == "/run/diskyard") "diskyard";
        RuntimeDirectoryMode = lib.mkIf (builtins.dirOf cfg.socketPath == "/run/diskyard") "0750";
        StateDirectory = "diskyardd";
        StateDirectoryMode = "0700";

        # Intentionally no PrivateNetwork or PrivateTmp/mount namespace:
        # remote mounts and datasets must remain in the host mount namespace.
        RestrictAddressFamilies = [
          "AF_UNIX"
          "AF_INET"
          "AF_INET6"
          "AF_NETLINK"
        ];
        NoNewPrivileges = true;
        LockPersonality = true;
        MemoryDenyWriteExecute = true;
        SystemCallArchitectures = "native";
        UMask = "0022";
      };
    };

    systemd.services.diskyard-web = {
      description = "diskyard-web: unprivileged web console, API and job scheduler";
      after = [
        "network-online.target"
        "diskyardd.service"
      ];
      wants = [
        "network-online.target"
        "diskyardd.service"
      ];
      wantedBy = [ "multi-user.target" ];

      environment = webEnv;

      serviceConfig = {
        Type = "simple";
        User = cfg.user;
        Group = cfg.group;
        # Pull jobs write into the share roots.
        ReadWritePaths = map (p: "-${p}") cfg.policy.shareRoots;
        RuntimeDirectory = "diskyard-web";
        RuntimeDirectoryMode = "0700";
        StateDirectory = "diskyard";
        StateDirectoryMode = "0700";
        ExecStartPre = "+${diskyardBin} serve copy-tls";
        ExecStart = lib.escapeShellArgs ([ diskyardBin ] ++ webArgs);
        Restart = "on-failure";
        KillMode = "mixed";
        TimeoutStopSec = 90;

        CapabilityBoundingSet = [ "CAP_NET_BIND_SERVICE" ];
        AmbientCapabilities = [ "CAP_NET_BIND_SERVICE" ];
        NoNewPrivileges = true;
        ProtectSystem = "strict";
        ProtectHome = true;
        PrivateTmp = true;
        PrivateDevices = true;
        ProtectKernelTunables = true;
        ProtectKernelModules = true;
        ProtectKernelLogs = true;
        ProtectControlGroups = true;
        ProtectClock = true;
        ProtectHostname = true;
        RestrictNamespaces = true;
        RestrictRealtime = true;
        RestrictSUIDSGID = true;
        LockPersonality = true;
        MemoryDenyWriteExecute = true;
        SystemCallArchitectures = "native";
        SystemCallFilter = [ "@system-service" ];
        RestrictAddressFamilies = [
          "AF_UNIX"
          "AF_INET"
          "AF_INET6"
        ];
        UMask = "0077";
      }
      // lib.optionalAttrs (cfg.environmentFile != null) {
        EnvironmentFile = cfg.environmentFile;
      };
    };
  };
}
