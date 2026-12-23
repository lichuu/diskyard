{
  nixpkgs,
  pkgs,
  system,
  diskyard,
  nixosModule,
}:

let
  inherit (nixpkgs) lib;

  evalConfig =
    moduleCfg:
    lib.nixosSystem {
      inherit system;
      modules = [
        nixosModule
        (
          { ... }:
          {
            fileSystems."/" = {
              device = "/dev/disk/by-label/nixos";
              fsType = "ext4";
            };
            boot.loader.grub.device = "nodev";
            system.stateVersion = "26.11";
          }
        )
        moduleCfg
      ];
    };

  disabledEval = evalConfig { };

  defaultEnabledEval = evalConfig {
    services.diskyard.enable = true;
  };

  customEnabledEval = evalConfig {
    users.mutableUsers = false;
    users.users.root.hashedPassword = "!";
    users.allowNoPasswordLogin = true;
    services.diskyard = {
      enable = true;
      listenAddress = "127.0.0.1:9443";
      secureCookies = true;
      trustedProxies = [
        "127.0.0.1"
        "::1"
      ];
      tlsCertFile = "/var/lib/acme/nas.example.com/fullchain.pem";
      tlsKeyFile = "/var/lib/acme/nas.example.com/key.pem";
      declarative = true;
      policy = {
        shareRoots = [ "/srv/nas" ];
        sambaInclude = "/var/lib/diskyardd/samba.conf";
        nfsExports = "/var/lib/diskyardd/diskyard.exports";
      };
    };
  };

  sambaBadIncludeEval = evalConfig {
    services.diskyard.enable = true;
    services.samba = {
      enable = true;
      settings.global = {
        "map to guest" = "Bad User";
        include = "/etc/samba/diskyard.conf";
      };
    };
  };

  sambaGoodIncludeEval = evalConfig {
    services.diskyard.enable = true;
    services.samba = {
      enable = true;
      settings = {
        global = {
          "workgroup" = "WORKGROUP";
          "server role" = "standalone server";
          "map to guest" = "Bad User";
        };
        GLOBAL.include = "/etc/samba/diskyard.conf";
      };
    };
  };

  oldRusticEval = evalConfig (
    { pkgs, ... }:
    {
      services.diskyard.enable = true;
      environment.systemPackages = [ (pkgs.writeShellScriptBin "rustic" "" // { name = "rustic-0.11.4"; }) ];
    }
  );

  sambaGoodConf = sambaGoodIncludeEval.config.environment.etc."samba/smb.conf".source;

  defaultAgentUnit = defaultEnabledEval.config.systemd.units."diskyardd.service".text;
  defaultWebUnit = defaultEnabledEval.config.systemd.units."diskyard-web.service".text;
  customAgentUnit = customEnabledEval.config.systemd.units."diskyardd.service".text;
  customWebUnit = customEnabledEval.config.systemd.units."diskyard-web.service".text;

  extractPolicyPath =
    unitText:
    let
      m = builtins.match ".*--policy ([^ \n]+).*" unitText;
    in
    if m == null then throw "Could not extract --policy path from diskyardd.service" else builtins.head m;

  defaultPolicyPath = extractPolicyPath defaultAgentUnit;
  customPolicyPath = extractPolicyPath customAgentUnit;
in
{
  nixos-module-eval =
    assert lib.assertMsg (!(disabledEval.config.systemd.services ? diskyardd))
      "diskyardd.service must not be defined when services.diskyard.enable = false";
    assert lib.assertMsg (!(disabledEval.config.systemd.services ? diskyard-web))
      "diskyard-web.service must not be defined when services.diskyard.enable = false";
    assert lib.assertMsg (!(disabledEval.config.users.users ? _diskyard))
      "_diskyard user must not be created when services.diskyard.enable = false";
    assert lib.assertMsg (defaultEnabledEval.config.users.users._diskyard.isSystemUser)
      "_diskyard must be created as a system user";
    assert lib.assertMsg (defaultEnabledEval.config.services.diskyard.listenAddress == "127.0.0.1:8480")
      "default listenAddress must remain loopback-only (127.0.0.1:8480)";
    assert lib.assertMsg (defaultEnabledEval.config.services.diskyard.secureCookies)
      "default secureCookies must be true";
    assert lib.assertMsg (!defaultEnabledEval.config.services.diskyard.policy.allowBackupHooks)
      "default allowBackupHooks must be false";
    assert lib.assertMsg (!defaultEnabledEval.config.services.diskyard.policy.allowLVMSnapshots)
      "default allowLVMSnapshots must be false";
    assert lib.assertMsg (!defaultEnabledEval.config.services.samba.enable)
      "enabling services.diskyard must not automatically enable or mutate services.samba";
    assert lib.assertMsg (defaultEnabledEval.config.warnings == [ ])
      "default enabled services.diskyard must not emit warnings";
    assert lib.assertMsg (sambaGoodIncludeEval.config.warnings == [ ])
      "services.samba.settings.GLOBAL.include must not emit warnings";
    assert lib.assertMsg (
      builtins.any (w: lib.hasInfix "services.samba.settings.GLOBAL.include" w) sambaBadIncludeEval.config.warnings
    ) "services.samba.settings.global.include targeting sambaInclude must emit a warning";
    assert lib.assertMsg (builtins.any (
      w: lib.hasInfix "Rustic older than 0.12" w
    ) oldRusticEval.config.warnings) "a Rustic that Diskyard cannot restore with must emit a warning";
    pkgs.runCommand "diskyard-nixos-module-eval"
      {
        nativeBuildInputs = [ pkgs.jq ];
      }
      ''
        set -euo pipefail

        cat > default-agent.service <<'EOF'
${defaultAgentUnit}
EOF
        cat > default-web.service <<'EOF'
${defaultWebUnit}
EOF
        cat > custom-agent.service <<'EOF'
${customAgentUnit}
EOF
        cat > custom-web.service <<'EOF'
${customWebUnit}
EOF

        # Ensure generated units reference Nix store binaries, never /usr/local/bin.
        grep -q 'ExecStart=${diskyard}/bin/diskyardd ' default-agent.service
        grep -q 'ExecStartPre=+${diskyard}/bin/diskyard serve copy-tls' default-web.service
        grep -q 'ExecStart=${diskyard}/bin/diskyard serve ' default-web.service
        if grep -q '/usr/local/bin' default-agent.service default-web.service custom-agent.service custom-web.service; then
          echo "unexpected /usr/local/bin path in generated NixOS systemd unit" >&2
          exit 1
        fi

        # Verify privilege separation and key hardening directives.
        grep -q 'Type=notify' default-agent.service
        grep -q 'User=_diskyard' default-web.service
        grep -q 'Group=_diskyard' default-web.service
        grep -q 'ProtectSystem=strict' default-web.service
        grep -q 'DISKYARD_LISTEN=127.0.0.1:8480' default-web.service
        grep -q 'DISKYARD_SECURE_COOKIES=true' default-web.service

        # Verify diskyardd has no private mount namespace (host mounts/datasets must stay visible).
        for forbidden in PrivateTmp ProtectSystem ProtectHome PrivateDevices PrivateMounts BindPaths; do
          if grep -q "^$forbidden=" default-agent.service custom-agent.service; then
            echo "unexpected mount-namespace directive $forbidden in diskyardd.service" >&2
            exit 1
          fi
        done

        # Verify custom options propagate cleanly.
        grep -q 'DISKYARD_LISTEN=127.0.0.1:9443' custom-web.service
        grep -q 'DISKYARD_TRUSTED_PROXIES=127.0.0.1,::1' custom-web.service
        grep -q 'DISKYARD_TLS_CERT=/var/lib/acme/nas.example.com/fullchain.pem' custom-web.service
        grep -q 'DISKYARD_TLS_KEY=/var/lib/acme/nas.example.com/key.pem' custom-web.service
        grep -q -- '--declarative' custom-web.service

        # Verify Nix-generated agent policy JSON structure and safe defaults.
        jq -e '
          .shareRoots == ["/srv", "/mnt"]
          and .sambaMain == "/etc/samba/smb.conf"
          and .sambaInclude == "/etc/samba/diskyard.conf"
          and .nfsExports == "/etc/exports.d/diskyard.exports"
          and (has("allowBackupHooks") | not)
          and (has("allowLVMSnapshots") | not)
          and (has("declarativeUsers") | not)
        ' ${defaultPolicyPath} >/dev/null

        jq -e '
          .shareRoots == ["/srv/nas"]
          and .sambaInclude == "/var/lib/diskyardd/samba.conf"
          and .nfsExports == "/var/lib/diskyardd/diskyard.exports"
          and .declarativeUsers == true
        ' ${customPolicyPath} >/dev/null

        # Verify NixOS-generated smb.conf with services.samba.settings.GLOBAL.include
        # places all [global] settings before [GLOBAL] and passes testparm with no
        # "Global parameter ... found in service section" warnings once a share is included.
        smb_work="$TMPDIR/smb-eval"
        mkdir -p "$smb_work/media"
        cat > "$smb_work/diskyard.conf" <<EOF
# Generated by diskyard v2. Do not edit by hand.

[media]
    path = $smb_work/media
    browseable = yes
    guest ok = yes
    read only = no
EOF
        sed "s|/etc/samba/diskyard.conf|$smb_work/diskyard.conf|g" ${sambaGoodConf} > "$smb_work/smb.conf"
        grep -q '^\[global\]$' "$smb_work/smb.conf"
        grep -q '^\[GLOBAL\]$' "$smb_work/smb.conf"
        "${diskyard.tools}/bin/testparm" -s \
          "--option=state directory=$smb_work" \
          "--option=cache directory=$smb_work" \
          "$smb_work/smb.conf" >"$smb_work/testparm.out" 2>"$smb_work/testparm.err"
        if grep -qi 'found in service section\|Global parameter' "$smb_work/testparm.err"; then
          cat "$smb_work/testparm.err" >&2
          echo "unexpected Samba section warning in testparm stderr" >&2
          exit 1
        fi
        awk '/^\[global\]/{f=1; next} /^\[/{f=0} f' "$smb_work/testparm.out" > "$smb_work/global-section.txt"
        awk '/^\[media\]/{f=1; next} /^\[/{f=0} f' "$smb_work/testparm.out" > "$smb_work/media-section.txt"
        grep -q 'invalid users = root' "$smb_work/global-section.txt"
        grep -q 'map to guest = Bad User' "$smb_work/global-section.txt"
        grep -q 'security = USER' "$smb_work/global-section.txt"
        grep -q 'server role = standalone server' "$smb_work/global-section.txt"
        grep -q 'passwd program = /run/wrappers/bin/passwd %u' "$smb_work/global-section.txt"
        if grep -q 'invalid users' "$smb_work/media-section.txt"; then
          echo "invalid users leaked into [media] section" >&2
          exit 1
        fi
        if grep -q '^\[GLOBAL\]$' "$smb_work/testparm.out"; then
          echo "unexpected dummy [GLOBAL] share section in testparm output" >&2
          exit 1
        fi

        mkdir -p "$out"
        cp default-agent.service default-web.service custom-agent.service custom-web.service "$out/"
        cp ${sambaGoodConf} "$out/smb-good.conf"
        cp "$smb_work/testparm.out" "$out/testparm.out"
      '';

  service-smoke =
    pkgs.runCommand "diskyard-service-smoke"
      {
        nativeBuildInputs = [
          pkgs.curl
          pkgs.jq
        ];
      }
      ''
        set -euo pipefail

        work="$TMPDIR/diskyard-smoke"
        mkdir -p "$work/run" "$work/state" "$work/agent-state" "$work/runtime" "$work/srv"

        # 1. Verify binaries execute and report version & OpenAPI schema, and
        # confirm the bundled Nix store tool directory contains real tools
        # while neither FHS nor /run/current-system provides testparm here.
        "${diskyard}/bin/diskyard" --version | grep -q 'diskyard'
        "${diskyard}/bin/diskyard" openapi | jq -e '.openapi | startswith("3.1")' >/dev/null
        for bin in testparm smbcontrol pdbedit smbpasswd smbstatus lsblk blkid smartctl rsync ssh ssh-keyscan; do
          test -x "${diskyard.tools}/bin/$bin" || test -x "${diskyard.tools}/sbin/$bin"
        done
        test -x "${diskyard.tools}/bin/exportfs" || test -x "${diskyard.tools}/sbin/exportfs"
        for absent in /usr/bin/testparm /usr/sbin/testparm /bin/testparm /sbin/testparm /run/current-system/sw/bin/testparm; do
          if [ -e "$absent" ]; then
            echo "unexpected ambient testparm at $absent in sandbox" >&2
            exit 1
          fi
        done

        # 2. Generate a policy file matching the NixOS module format.
        mkdir -p "$work/srv/media"
        cat > "$work/agent.json" <<EOF
{
  "shareRoots": ["$work/srv"],
  "sambaMain": "$work/smb.conf",
  "sambaInclude": "$work/diskyard.conf",
  "nfsExports": "$work/diskyard.exports"
}
EOF
        chmod 0644 "$work/agent.json"

        # 3. Start diskyardd (agent) with a completely empty environment (no PATH)
        # to prove real tool discovery uses only compiled-in trusted Nix paths.
        env -i \
          "${diskyard}/bin/diskyardd" \
          --socket "$work/run/agent.sock" \
          --allow-user _diskyard \
          --policy "$work/agent.json" \
          --state-dir "$work/agent-state" \
          >"$work/diskyardd.log" 2>&1 &
        agent_pid=$!

        cleanup() {
          for pid in "''${web_pid:-}" "''${agent_pid:-}"; do
            if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
              kill -TERM "$pid" 2>/dev/null || true
              wait "$pid" 2>/dev/null || true
            fi
          done
        }
        trap cleanup EXIT

        for _ in $(seq 1 50); do
          [ -S "$work/run/agent.sock" ] && break
          sleep 0.1
        done
        if [ ! -S "$work/run/agent.sock" ]; then
          cat "$work/diskyardd.log" >&2
          echo "diskyardd socket did not appear" >&2
          exit 1
        fi

        # 4. Exercise CLI -> diskyardd RPC, real Samba share creation/validation
        # (testparm + smbcontrol discovery under empty PATH), storage inspection,
        # and setup-code against SQLite store.
        "${diskyard}/bin/diskyard" \
          --db "$work/state/diskyard.db" \
          --master-key "$work/state/master.key" \
          --agent-socket "$work/run/agent.sock" \
          status | tee "$work/status.json" | jq -e '.mode == "linux" and .inSync == true' >/dev/null

        "${diskyard}/bin/diskyard" \
          --db "$work/state/diskyard.db" \
          --master-key "$work/state/master.key" \
          --agent-socket "$work/run/agent.sock" \
          share create smoke \
          --path "$work/srv/media" \
          --access public \
          --json | tee "$work/share-create.json" >/dev/null

        jq -e '
          .share.name == "smoke"
          and (.warnings | map(startswith("Samba config saved, reload warning:")) | any)
        ' "$work/share-create.json" >/dev/null
        grep -q '^\[smoke\]$' "$work/diskyard.conf"
        grep -q "path = $work/srv/media" "$work/diskyard.conf"
        "${diskyard.tools}/bin/testparm" -s \
          "--option=state directory=$work" \
          "--option=cache directory=$work" \
          "$work/diskyard.conf" | grep -q '^\[smoke\]$'

        "${diskyard}/bin/diskyard" \
          --db "$work/state/diskyard.db" \
          --master-key "$work/state/master.key" \
          --agent-socket "$work/run/agent.sock" \
          status | tee "$work/status-after-share.json" | jq -e '.mode == "linux" and .inSync == true' >/dev/null

        "${diskyard}/bin/diskyard" \
          --db "$work/state/diskyard.db" \
          --master-key "$work/state/master.key" \
          --agent-socket "$work/run/agent.sock" \
          storage | tee "$work/storage.json" | jq -e 'has("disks") and has("pools") and has("problems")' >/dev/null

        setup_code="$("${diskyard}/bin/diskyard" \
          --db "$work/state/diskyard.db" \
          --master-key "$work/state/master.key" \
          setup-code)"
        test -n "$setup_code"

        # 5. Exercise ExecStartPre (`copy-tls`) and start `diskyard serve`.
        DISKYARD_LISTEN="127.0.0.1:18480" \
        DISKYARD_SECURE_COOKIES="false" \
        RUNTIME_DIRECTORY="$work/runtime" \
          "${diskyard}/bin/diskyard" serve copy-tls

        DISKYARD_LISTEN="127.0.0.1:18480" \
        DISKYARD_SECURE_COOKIES="false" \
        RUNTIME_DIRECTORY="$work/runtime" \
          "${diskyard}/bin/diskyard" \
          --db "$work/state/diskyard.db" \
          --master-key "$work/state/master.key" \
          --agent-socket "$work/run/agent.sock" \
          serve \
          >"$work/diskyard-web.log" 2>&1 &
        web_pid=$!

        for _ in $(seq 1 50); do
          if curl -fsS http://127.0.0.1:18480/api/health >"$work/health.json" 2>/dev/null; then
            break
          fi
          sleep 0.1
        done

        if [ ! -s "$work/health.json" ]; then
          cat "$work/diskyard-web.log" >&2
          echo "diskyard-web did not respond on /api/health" >&2
          exit 1
        fi

        jq -e '.live == true' "$work/health.json" >/dev/null

        # 6. Verify the compiled Svelte UI is embedded and served (not placeholder).
        curl -fsS http://127.0.0.1:18480/ >"$work/index.html"
        if grep -q 'Run `make ui`' "$work/index.html"; then
          echo "embedded UI missing: served fallback placeholder" >&2
          exit 1
        fi
        grep -q '<script type="module"' "$work/index.html"

        asset_path="$(sed -n 's/.*src="\(\/assets\/[^"]*\)".*/\1/p' "$work/index.html" | head -n 1)"
        test -n "$asset_path"
        curl -fsS "http://127.0.0.1:18480$asset_path" >/dev/null

        # 7. Verify OpenAPI JSON and docs endpoints respond.
        curl -fsS http://127.0.0.1:18480/api/openapi.json | jq -e '.openapi | startswith("3.1")' >/dev/null
        curl -fsS http://127.0.0.1:18480/api/docs >/dev/null

        # 8. Verify clean shutdown on SIGTERM.
        kill -TERM "$web_pid"
        wait "$web_pid"
        web_pid=""
        kill -TERM "$agent_pid"
        wait "$agent_pid"
        agent_pid=""

        mkdir -p "$out"
        cp "$work/status.json" "$work/status-after-share.json" "$work/share-create.json" "$work/storage.json" "$work/health.json" "$out/"
      '';
}
