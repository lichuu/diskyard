package migrate

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/agent"
	"diskyard/internal/store"
)

func TestMigrateServerSettingsAndAgentPolicy(t *testing.T) {
	ctx := context.Background()
	v1Dir := t.TempDir()
	dbDir := t.TempDir()
	etcDir := t.TempDir()

	sharePath := filepath.Join(t.TempDir(), "data", "media")
	if err := os.MkdirAll(sharePath, 0o755); err != nil {
		t.Fatal(err)
	}
	customRoot := filepath.Dir(sharePath)

	cfg := map[string]any{
		"listen":          "192.168.1.50:8443",
		"tls_cert":        "/etc/diskyard/tls/fullchain.pem",
		"tls_key":         "/etc/diskyard/tls/privkey.pem",
		"secure_cookies":  false,
		"trusted_proxies": []string{"127.0.0.1", "10.0.0.0/8"},
		"share_roots":     []string{"/srv", customRoot},
		"samba_main":      "/etc/samba/smb.conf",
		"samba_include":   filepath.Join(etcDir, "diskyard.conf"),
		"nfs_exports":     filepath.Join(etcDir, "diskyard.exports"),
	}
	cfgRaw, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(v1Dir, "config.json"), cfgRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	stateRaw := []byte(`{"revision":1,"shares":[]}`)
	if err := os.WriteFile(filepath.Join(v1Dir, "state.json"), stateRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	envTarget := filepath.Join(etcDir, "diskyard.env")
	agentTarget := filepath.Join(etcDir, "agent.json")
	// The file the package installs, with its comments and examples.
	origEnv, err := os.ReadFile("../../packaging/diskyard.env")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envTarget, origEnv, 0o644); err != nil {
		t.Fatal(err)
	}

	opts := Options{
		V1Dir:             v1Dir,
		ConfigPath:        filepath.Join(v1Dir, "config.json"),
		SambaInclude:      filepath.Join(etcDir, "diskyard.conf"),
		NFSExports:        filepath.Join(etcDir, "diskyard.exports"),
		EnvTarget:         envTarget,
		AgentPolicyTarget: agentTarget,
	}

	// Dry run must report the migrated settings and touch nothing on disk.
	rep, err := AnalyzeV1WithOptions(opts)
	if err != nil {
		t.Fatalf("AnalyzeV1WithOptions: %v", err)
	}
	if len(rep.BlockingErrors) > 0 {
		t.Fatalf("blocking errors: %v", rep.BlockingErrors)
	}
	notes := strings.Join(rep.CompatNotes, "\n")
	for _, want := range []string{
		"DISKYARD_LISTEN=192.168.1.50:8443",
		"DISKYARD_TRUSTED_PROXIES=127.0.0.1,10.0.0.0/8",
		"DISKYARD_SECURE_COOKIES=false",
		envTarget,
		agentTarget,
	} {
		if !strings.Contains(notes, want) {
			t.Fatalf("dry-run CompatNotes missing %q:\n%s", want, notes)
		}
	}
	if _, err := os.Stat(agentTarget); !os.IsNotExist(err) {
		t.Fatalf("dry-run created %s", agentTarget)
	}

	// Apply must write diskyard.env and agent.json.
	st, err := store.Open(filepath.Join(dbDir, "diskyard.db"), filepath.Join(dbDir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := ApplyV1WithOptions(ctx, ApplyOptions{
		Options:   opts,
		Store:     st,
		BackupDir: filepath.Join(dbDir, "backups"),
		DBPath:    filepath.Join(dbDir, "diskyard.db"),
	})
	_ = st.Close()
	if err != nil {
		t.Fatalf("ApplyV1WithOptions: %v", err)
	}
	if res.EnvWritten != envTarget {
		t.Fatalf("EnvWritten = %q, want %q", res.EnvWritten, envTarget)
	}
	if res.AgentPolicyWritten != agentTarget {
		t.Fatalf("AgentPolicyWritten = %q, want %q", res.AgentPolicyWritten, agentTarget)
	}

	envBytes, err := os.ReadFile(envTarget)
	if err != nil {
		t.Fatalf("read %s: %v", envTarget, err)
	}
	envStr := string(envBytes)
	// The packaged comments stay, and each setting is set once, in place.
	if !strings.HasPrefix(envStr, "# Diskyard web console settings") || strings.Count(envStr, "\nDISKYARD_LISTEN=") != 1 || strings.Count(envStr, "\nDISKYARD_TLS_KEY=") != 1 {
		t.Fatalf("migrated diskyard.env lost its comments or repeats a setting:\n%s", envStr)
	}
	for _, line := range []string{
		"DISKYARD_LISTEN=192.168.1.50:8443",
		"DISKYARD_TLS_CERT=/etc/diskyard/tls/fullchain.pem",
		"DISKYARD_TLS_KEY=/etc/diskyard/tls/privkey.pem",
		"DISKYARD_SECURE_COOKIES=false",
		"DISKYARD_TRUSTED_PROXIES=127.0.0.1,10.0.0.0/8",
	} {
		if !strings.Contains(envStr, line) {
			t.Fatalf("migrated diskyard.env missing %q:\n%s", line, envStr)
		}
	}

	pol, err := agent.LoadPolicy(agentTarget)
	if err != nil {
		t.Fatalf("LoadPolicy(%s): %v", agentTarget, err)
	}
	if len(pol.ShareRoots) != 2 || pol.ShareRoots[0] != "/srv" || pol.ShareRoots[1] != customRoot {
		t.Fatalf("migrated agent.json ShareRoots = %v, want [/srv %s]", pol.ShareRoots, customRoot)
	}

	// Rollback must restore original diskyard.env and remove newly created agent.json.
	if _, err := Rollback(res.BackupDir); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	restoredEnv, err := os.ReadFile(envTarget)
	if err != nil {
		t.Fatalf("read restored env: %v", err)
	}
	if string(restoredEnv) != string(origEnv) {
		t.Fatalf("restored env = %q, want %q", string(restoredEnv), string(origEnv))
	}
	if _, err := os.Stat(agentTarget); !os.IsNotExist(err) {
		t.Fatalf("rollback did not remove newly created %s", agentTarget)
	}
}

func TestMigrateHostSettingsOnlyWhatDiffers(t *testing.T) {
	write := func(cfg map[string]any) Options {
		dir := t.TempDir()
		raw, _ := json.Marshal(cfg)
		if err := os.WriteFile(filepath.Join(dir, "config.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(`{"revision":1,"shares":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		return Options{V1Dir: dir, ConfigPath: filepath.Join(dir, "config.json"), EnvTarget: filepath.Join(dir, "diskyard.env"), AgentPolicyTarget: filepath.Join(dir, "agent.json")}
	}

	// V1's own defaults (share roots in V1's order): nothing to write.
	rep, err := AnalyzeV1WithOptions(write(map[string]any{
		"listen": "127.0.0.1:8480", "share_roots": []string{"/mnt", "/srv"}, "secure_cookies": true,
		"samba_main": "/etc/samba/smb.conf", "samba_include": "/etc/samba/diskyard.conf", "nfs_exports": "/etc/exports.d/diskyard.exports",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if ps := rep.plan.hostSettings; ps.writesEnv() || ps.writesAgentPolicy() {
		t.Fatalf("a default V1 install would write %+v", ps)
	}

	// V1's ":443" listened on every interface: V2 is told so explicitly.
	rep, err = AnalyzeV1WithOptions(write(map[string]any{"listen": ":443"}))
	if err != nil {
		t.Fatal(err)
	}
	if got := rep.plan.hostSettings.envValues; len(got) != 1 || got[0] != [2]string{"DISKYARD_LISTEN", "0.0.0.0:443"} {
		t.Fatalf("env values = %v, want DISKYARD_LISTEN=0.0.0.0:443", got)
	}
}

func TestSetEnvValuesKeepsCommentsAndReplacesInPlace(t *testing.T) {
	old := "# a comment\nDISKYARD_LISTEN=127.0.0.1:8480\n# DISKYARD_TLS_CERT=/example\n"
	got := string(setEnvValues([]byte(old), [][2]string{
		{"DISKYARD_LISTEN", "0.0.0.0:443"}, {"DISKYARD_TLS_CERT", "/etc/c.pem"}, {"DISKYARD_TRUSTED_PROXIES", "::1"},
	}))
	want := "# a comment\nDISKYARD_LISTEN=0.0.0.0:443\nDISKYARD_TLS_CERT=/etc/c.pem\nDISKYARD_TRUSTED_PROXIES=::1\n"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}
