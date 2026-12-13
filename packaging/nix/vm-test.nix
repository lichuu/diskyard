{
  pkgs,
  diskyard,
  nixosModule,
}:

pkgs.testers.runNixOSTest {
  name = "diskyard-nixos-samba";

  nodes.nas =
    { pkgs, ... }:
    {
      imports = [ nixosModule ];

      virtualisation = {
        memorySize = 1536;
        cores = 2;
      };

      services.diskyard = {
        enable = true;
        package = diskyard;
        listenAddress = "127.0.0.1:8480";
        secureCookies = false;
        policy.shareRoots = [ "/srv" ];
      };

      # Stock pinned NixOS Samba with declarative Diskyard include.
      # Place `include` in a trailing [GLOBAL] section (NOT `settings.global.include`)
      # so NixOS emits every [global] key first and Diskyard's share stanzas never
      # capture subsequent global parameters like `invalid users = root` or
      # `map to guest = Bad User`.
      services.samba = {
        enable = true;
        openFirewall = true;
        settings = {
          global = {
            "workgroup" = "WORKGROUP";
            "server role" = "standalone server";
            "map to guest" = "Bad User";
            "server string" = "Diskyard NixOS VM";
          };
          GLOBAL.include = "/etc/samba/diskyard.conf";
        };
      };

      # Create share root and guest-writable media directory.
      systemd.tmpfiles.rules = [
        "d /srv 0755 root root -"
        "d /srv/media 0777 root root -"
      ];

      environment.systemPackages = [
        pkgs.curl
        pkgs.jq
        pkgs.samba
      ];
    };

  testScript = ''
    import json

    def parse_testparm_sections(text: str) -> dict[str, list[str]]:
      sections: dict[str, list[str]] = {}
      current = None
      for raw in text.splitlines():
        line = raw.strip()
        if not line or line.startswith("#"):
          continue
        if line.startswith("[") and line.endswith("]"):
          current = line[1:-1]
          sections.setdefault(current, [])
        elif current is not None:
          sections[current].append(line)
      return sections

    def check_testparm_and_logs(stage: str) -> None:
      nas.succeed("testparm -s /etc/samba/smb.conf >/tmp/testparm.out 2>/tmp/testparm.err")
      out = nas.succeed("cat /tmp/testparm.out")
      err = nas.succeed("cat /tmp/testparm.err")

      for bad in ("Global parameter", "found in service section", "Unknown parameter", "Ignoring unknown"):
        assert bad not in err, f"[{stage}] unexpected testparm stderr warning {bad!r}:\n{err}"

      sections = parse_testparm_sections(out)
      assert "global" in sections, f"[{stage}] missing [global] in testparm output:\n{out}"
      assert "media" in sections, f"[{stage}] missing [media] in testparm output:\n{out}"
      assert "GLOBAL" not in sections, f"[{stage}] unexpected dummy [GLOBAL] share in testparm output:\n{out}"

      global_lines = "\n".join(sections["global"])
      media_lines = "\n".join(sections["media"])

      for expected in (
        "invalid users = root",
        "map to guest = Bad User",
        "passwd program = /run/wrappers/bin/passwd %u",
        "security = USER",
        "server role = standalone server",
        "server string = Diskyard NixOS VM",
        "include = /etc/samba/diskyard.conf",
      ):
        assert expected in global_lines, f"[{stage}] missing {expected!r} in [global]:\n{global_lines}"

      for expected in ("path = /srv/media", "guest ok = Yes", "read only = No"):
        assert expected in media_lines, f"[{stage}] missing {expected!r} in [media]:\n{media_lines}"

      for leaked in ("invalid users", "map to guest", "passwd program", "security", "server role", "server string"):
        assert leaked not in media_lines, f"[{stage}] global parameter {leaked!r} leaked into [media]:\n{media_lines}"

      journal = nas.succeed("journalctl -u samba-smbd.service --no-pager")
      for bad in ("Global parameter", "found in service section"):
        assert bad not in journal, f"[{stage}] unexpected smbd journal warning {bad!r}:\n{journal}"

      eff_global_invalid = nas.succeed(
        "testparm -s --section-name=global --parameter-name='invalid users' /etc/samba/smb.conf 2>/dev/null"
      ).strip()
      eff_media_invalid = nas.succeed(
        "testparm -s --section-name=media --parameter-name='invalid users' /etc/samba/smb.conf 2>/dev/null"
      ).strip()
      eff_map_to_guest = nas.succeed(
        "testparm -s --section-name=global --parameter-name='map to guest' /etc/samba/smb.conf 2>/dev/null"
      ).strip()
      assert eff_global_invalid == "root", f"[{stage}] unexpected [global] invalid users: {eff_global_invalid!r}"
      assert eff_media_invalid == "root", f"[{stage}] [media] did not inherit invalid users=root: {eff_media_invalid!r}"
      assert eff_map_to_guest == "Bad User", f"[{stage}] unexpected [global] map to guest: {eff_map_to_guest!r}"

    def login_admin(cookie_jar: str) -> None:
      nas.succeed(
        f"curl -fsS -c {cookie_jar} -H 'Content-Type: application/json' "
        "-d '{\"name\":\"admin\",\"password\":\"nixos-vm-admin-password\"}' "
        "http://127.0.0.1:8480/api/v1/auth/login >/tmp/login.json"
      )
      sess = json.loads(nas.succeed(f"curl -fsS -b {cookie_jar} http://127.0.0.1:8480/api/v1/session"))
      assert sess["authenticated"] is True, f"expected authenticated session, got {sess}"
      assert sess["setupRequired"] is False, f"expected setupRequired=false, got {sess}"
      assert sess["actor"] == "admin", f"expected actor=admin, got {sess}"

    def check_status(cookie_jar: str, expected_shares: int, stage: str) -> None:
      st = json.loads(nas.succeed(f"curl -fsS -b {cookie_jar} http://127.0.0.1:8480/api/v1/status"))
      host = st["host"]
      assert host["mode"] == "linux", f"[{stage}] unexpected host mode: {host}"
      assert host["smb"]["installed"] is True, f"[{stage}] expected host.smb.installed=true: {host}"
      assert host["smb"]["active"] is True, f"[{stage}] expected host.smb.active=true: {host}"
      assert host["smb"]["name"] == "samba-smbd", f"[{stage}] expected samba-smbd unit: {host}"
      assert host["includeActive"] is True, f"[{stage}] expected host.includeActive=true: {host}"
      assert host["inSync"] is True, f"[{stage}] expected host.inSync=true: {host}"
      assert st["shareCount"] == expected_shares, f"[{stage}] expected shareCount={expected_shares}: {st}"

      cli_st = json.loads(
        nas.succeed(
          "diskyard --db /var/lib/diskyard/diskyard.db "
          "--master-key /var/lib/diskyard/master.key "
          "--agent-socket /run/diskyard/agent.sock status"
        )
      )
      assert cli_st["smb"]["active"] is True, f"[{stage}] CLI expected smb.active=true: {cli_st}"
      assert cli_st["includeActive"] is True, f"[{stage}] CLI expected includeActive=true: {cli_st}"
      assert cli_st["inSync"] is True, f"[{stage}] CLI expected inSync=true: {cli_st}"

    def guest_smb_roundtrip(filename: str, payload: str, stage: str) -> None:
      nas.succeed(f"printf '%s' '{payload}' >/tmp/{filename}.in")
      nas.succeed(
        f"smbclient //127.0.0.1/media -U guest% -c 'put /tmp/{filename}.in {filename}; get {filename} /tmp/{filename}.out'"
      )
      got = nas.succeed(f"cat /tmp/{filename}.out")
      assert got == payload, f"[{stage}] SMB roundtrip mismatch for {filename}: got {got!r}, want {payload!r}"
      on_disk = nas.succeed(f"cat /srv/media/{filename}")
      assert on_disk == payload, f"[{stage}] on-disk content mismatch for {filename}: got {on_disk!r}, want {payload!r}"

    def guest_smb_read(filename: str, expected: str, stage: str) -> None:
      nas.succeed(
        f"smbclient //127.0.0.1/media -U guest% -c 'get {filename} /tmp/{filename}.read'"
      )
      got = nas.succeed(f"cat /tmp/{filename}.read")
      assert got == expected, f"[{stage}] SMB read mismatch for {filename}: got {got!r}, want {expected!r}"

    nas.start()
    nas.wait_for_unit("diskyardd.service")
    nas.wait_for_unit("diskyard-web.service")
    nas.wait_for_unit("samba-smbd.service")
    nas.wait_for_open_port(8480)
    nas.wait_for_open_port(445)

    # Confirm /etc/samba/smb.conf is a read-only Nix-managed symlink and record its target.
    nas.succeed("test -L /etc/samba/smb.conf")
    smb_conf_target = nas.succeed("readlink -f /etc/samba/smb.conf").strip()
    assert smb_conf_target.startswith("/nix/store/"), f"expected Nix store smb.conf, got {smb_conf_target}"

    # Verify health endpoint and embedded UI.
    health = json.loads(nas.succeed("curl -fsS http://127.0.0.1:8480/api/health"))
    assert health["live"] is True, f"unexpected health payload: {health}"
    index_html = nas.succeed("curl -fsS http://127.0.0.1:8480/")
    assert "Run `make ui`" not in index_html, "embedded UI missing (placeholder served)"
    assert '<script type="module"' in index_html, "embedded UI module script missing"

    # Console initial setup, logout, and explicit login.
    pre_sess = json.loads(nas.succeed("curl -fsS http://127.0.0.1:8480/api/v1/session"))
    assert pre_sess["setupRequired"] is True and pre_sess["authenticated"] is False, f"unexpected initial session: {pre_sess}"

    setup_code = nas.succeed(
      "runuser -u _diskyard -- diskyard "
      "--db /var/lib/diskyard/diskyard.db "
      "--master-key /var/lib/diskyard/master.key "
      "setup-code"
    ).strip()
    assert setup_code, "empty setup code"

    nas.succeed(
      "curl -fsS -c /tmp/setup-cookie.txt -H 'Content-Type: application/json' "
      f"-d '{{\"setupCode\":\"{setup_code}\",\"password\":\"nixos-vm-admin-password\"}}' "
      "http://127.0.0.1:8480/api/v1/auth/setup >/tmp/setup-out.json"
    )
    nas.succeed("curl -fsS -b /tmp/setup-cookie.txt -X POST http://127.0.0.1:8480/api/v1/auth/logout >/dev/null")
    login_admin("/tmp/admin-cookie.txt")

    # Initial host status must detect NixOS samba-smbd and active declarative include.
    check_status("/tmp/admin-cookie.txt", expected_shares=0, stage="initial")

    # Create a public guest SMB share via the authenticated console API.
    create_resp = json.loads(
      nas.succeed(
        "curl -fsS -b /tmp/admin-cookie.txt -H 'Content-Type: application/json' "
        "-d '{\"name\":\"media\",\"path\":\"/srv/media\",\"comment\":\"NixOS VM guest share\","
        "\"smb\":{\"enabled\":true,\"browseable\":true,\"access\":\"public\","
        "\"recycleBin\":false,\"timeMachine\":false,\"windowsAcls\":false,\"audit\":false},"
        "\"nfs\":{\"enabled\":false}}' "
        "http://127.0.0.1:8480/api/v1/shares"
      )
    )
    assert create_resp["share"]["name"] == "media", f"unexpected create response: {create_resp}"
    assert not create_resp.get("warnings"), f"unexpected warnings on share create: {create_resp}"

    # Verify Nix-managed /etc/samba/smb.conf was never modified and /etc/samba/diskyard.conf exists.
    assert nas.succeed("readlink -f /etc/samba/smb.conf").strip() == smb_conf_target
    nas.succeed("grep -q '^\\[media\\]$' /etc/samba/diskyard.conf")

    # Verify share import preview does not treat [GLOBAL] as an importable share.
    imp = json.loads(nas.succeed("curl -fsS -b /tmp/admin-cookie.txt http://127.0.0.1:8480/api/v1/shares/import/preview"))
    imp_names = [item["share"]["name"].lower() for item in imp.get("importable", [])]
    assert "global" not in imp_names, f"[GLOBAL] leaked into import preview: {imp}"

    # Verify testparm output, smbd logs, status flags, and guest SMB read/write.
    check_testparm_and_logs("after-share-create")
    check_status("/tmp/admin-cookie.txt", expected_shares=1, stage="after-share-create")
    guest_smb_roundtrip("before-restart.txt", "diskyard-nixos-guest-ok-1", "before-restart")

    # Restart Samba and Diskyard services and verify everything stays healthy.
    nas.succeed("systemctl restart samba-smbd.service diskyardd.service diskyard-web.service")
    nas.wait_for_unit("samba-smbd.service")
    nas.wait_for_unit("diskyardd.service")
    nas.wait_for_unit("diskyard-web.service")
    nas.wait_for_open_port(8480)
    nas.wait_for_open_port(445)

    check_testparm_and_logs("after-service-restart")
    login_admin("/tmp/admin-cookie-2.txt")
    check_status("/tmp/admin-cookie-2.txt", expected_shares=1, stage="after-service-restart")
    guest_smb_read("before-restart.txt", "diskyard-nixos-guest-ok-1", "after-service-restart")
    guest_smb_roundtrip("after-service-restart.txt", "diskyard-nixos-guest-ok-2", "after-service-restart")

    # Full VM reboot: verify persistence across complete reboot.
    nas.shutdown()
    nas.start()
    nas.wait_for_unit("diskyardd.service")
    nas.wait_for_unit("diskyard-web.service")
    nas.wait_for_unit("samba-smbd.service")
    nas.wait_for_open_port(8480)
    nas.wait_for_open_port(445)

    assert nas.succeed("readlink -f /etc/samba/smb.conf").strip() == smb_conf_target
    check_testparm_and_logs("after-vm-reboot")
    login_admin("/tmp/admin-cookie-3.txt")
    check_status("/tmp/admin-cookie-3.txt", expected_shares=1, stage="after-vm-reboot")
    guest_smb_read("before-restart.txt", "diskyard-nixos-guest-ok-1", "after-vm-reboot")
    guest_smb_read("after-service-restart.txt", "diskyard-nixos-guest-ok-2", "after-vm-reboot")
    guest_smb_roundtrip("after-vm-reboot.txt", "diskyard-nixos-guest-ok-3", "after-vm-reboot")
  '';
}
