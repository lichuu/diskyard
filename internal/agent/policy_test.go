package agent_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"diskyard/internal/agent"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

func writePolicy(t *testing.T, body string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "agent.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadPolicyRefusesUnsafeOrMisspeltFiles(t *testing.T) {
	ok := writePolicy(t, `{"shareRoots":["/data"]}`, 0o644)
	pol, err := agent.LoadPolicy(ok)
	if err != nil {
		t.Fatalf("LoadPolicy: %v", err)
	}
	if pol.Source != ok || len(pol.ShareRoots) != 1 || pol.ShareRoots[0] != "/data" {
		t.Fatalf("policy = %+v", pol)
	}

	missing := filepath.Join(t.TempDir(), "agent.json")
	if pol, err := agent.LoadPolicy(missing); err != nil || pol.Source != missing || len(pol.ShareRoots) != 2 {
		t.Fatalf("missing file: %+v, %v (want the defaults, from %s)", pol, err, missing)
	}

	for name, tc := range map[string]struct {
		body string
		mode os.FileMode
		want string
	}{
		// _diskyard (or anyone) able to write the file could let root
		// create shares anywhere.
		"group writable": {`{"shareRoots":["/srv"]}`, 0o664, "chmod 644"},
		"world writable": {`{"shareRoots":["/srv"]}`, 0o646, "chmod 644"},
		// V1's key: silently ignoring it would keep the default roots.
		"V1 key name": {`{"share_roots":["/data"]}`, 0o644, "share_roots"},
	} {
		t.Run(name, func(t *testing.T) {
			p := writePolicy(t, tc.body, tc.mode)
			_, err := agent.LoadPolicy(p)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), p) {
				t.Fatalf("LoadPolicy(%s) = %v, want an error naming the file and %q", name, err, tc.want)
			}
		})
	}
}

// An unknown key is refused with the list of keys the file may hold.
func TestLoadPolicyUnknownKeyListsEveryKey(t *testing.T) {
	_, err := agent.LoadPolicy(writePolicy(t, `{"backup_roots":["/etc"]}`, 0o644))
	if err == nil {
		t.Fatal("LoadPolicy accepted an unknown key")
	}
	typ := reflect.TypeFor[agent.Policy]()
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" && !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not name the key %s", err, name)
		}
	}
}

func TestOutsideShareRootsErrorNamesPolicyFile(t *testing.T) {
	policyFile := writePolicy(t, `{"shareRoots":["/srv","/mnt"]}`, 0o644)
	pol, err := agent.LoadPolicy(policyFile)
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(t.TempDir(), "agent.sock")
	ctx, cancel := context.WithCancel(context.Background())
	srv := &agent.Server{
		Host:        driver.NewMock(),
		AllowedUIDs: map[uint32]bool{uint32(os.Getuid()): true},
		Policy:      pol,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx, sock, -1) }()
	waitSocket(t, sock)
	defer func() { cancel(); <-errCh }()
	cli := agent.NewClient(sock)

	// The web console's own setting says /data is fine: the agent decides.
	cfg := domain.DefaultConfig()
	cfg.ShareRoots = []string{"/data"}
	share := domain.Share{Name: "media", Path: "/data/media", SMB: domain.SMBConfig{Enabled: true, Access: "public"}}
	_, shareErr := cli.ApplyShares(ctx, cfg, []domain.Share{share})
	folderErr := cli.CreateFolder(ctx, []string{"/data"}, "/data/media", "", "", "")
	_, previewErr := cli.PlanStorageOp(ctx, domain.StorageOpRequest{Kind: "placement", Action: "preview", Placement: &domain.PlacementRequest{Proposed: &domain.PlacementRule{ClientPath: "/srv/view", Direction: "off", Primary: domain.PlacementTier{Directories: []string{"/data/media"}}}}})
	for name, err := range map[string]error{"share": shareErr, "folder": folderErr, "preview": previewErr} {
		if err == nil {
			t.Fatalf("%s under /data was accepted", name)
		}
		for _, want := range []string{"/data/media", policyFile, "shareRoots", "/srv, /mnt", "restart diskyardd"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%s error %q does not mention %q", name, err, want)
			}
		}
	}
}

// The agent's own policy decides where a disk that is taken over may show,
// whatever the web console's settings allow: a root itself or below one.
func TestAdoptedDiskMountFollowsAgentPolicy(t *testing.T) {
	pol, err := agent.LoadPolicy(writePolicy(t, `{"shareRoots":["/mnt/disk3","/mnt/user"]}`, 0o644))
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(t.TempDir(), "agent.sock")
	ctx, cancel := context.WithCancel(context.Background())
	srv := &agent.Server{Host: driver.NewMock(), AllowedUIDs: map[uint32]bool{uint32(os.Getuid()): true}, Policy: pol}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx, sock, -1) }()
	waitSocket(t, sock)
	defer func() { cancel(); <-errCh }()
	cli := agent.NewClient(sock)

	look := func(mp string) error {
		_, err := cli.PlanStorageOp(ctx, domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Layout: "readonly", Devices: []string{"/dev/sdh"}, Mountpoint: mp})
		return err
	}
	if err := look("/mnt/disk3"); err != nil {
		t.Fatalf("a share root itself: %v", err)
	}
	for _, mp := range []string{"/mnt/media", "/mnt", "/srv/disk3"} {
		if err := look(mp); err == nil || !strings.Contains(err.Error(), "shareRoots") {
			t.Fatalf("%s: got %v, want a refusal naming shareRoots", mp, err)
		}
	}
}
