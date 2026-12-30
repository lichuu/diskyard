package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/render"
	"diskyard/internal/store"

	"github.com/spf13/cobra"
)

type recordedReq struct {
	Method string
	Path   string
	Query  string
	Auth   string
	Body   []byte
}

func runRootCmd(t *testing.T, root *cobra.Command, args ...string) (string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs(args)
	err := root.Execute()
	return stdout.String(), err
}

func TestShareCreateAndDryRunPreview(t *testing.T) {
	var (
		mu   sync.Mutex
		reqs []recordedReq
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body bytes.Buffer
		_, _ = body.ReadFrom(r.Body)
		mu.Lock()
		reqs = append(reqs, recordedReq{
			Method: r.Method,
			Path:   r.URL.Path,
			Query:  r.URL.RawQuery,
			Auth:   r.Header.Get("Authorization"),
			Body:   body.Bytes(),
		})
		mu.Unlock()

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/shares/preview":
			var sh domain.Share
			if err := json.Unmarshal(body.Bytes(), &sh); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"smbText": render.Samba([]domain.Share{sh}),
				"nfsText": render.Exports([]domain.Share{sh}),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/shares":
			var sh domain.Share
			if err := json.Unmarshal(body.Bytes(), &sh); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			sh.ID = "sh_created01"
			sh.Revision = 1
			_ = json.NewEncoder(w).Encode(map[string]any{
				"share":    sh,
				"warnings": []string{},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. Dry-run preview via DISKYARD_URL and DISKYARD_TOKEN env vars (MUST NOT POST /api/v1/shares)
	t.Setenv("DISKYARD_URL", srv.URL)
	t.Setenv("DISKYARD_TOKEN", "dk_secret_token")

	root := &cobra.Command{Use: "diskyard", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(NewShareCommand())

	out, err := runRootCmd(t, root,
		"share", "create", "media",
		"--path", "/srv/media",
		"--comment", "Household media",
		"--access", "private",
		"--users", "alice:rw,bob:ro",
		"--smb=true",
		"--browseable=true",
		"--recycle=true",
		"--recycle-days", "30",
		"--nfs-client", "192.0.2.0/24:ro:root",
		"--dry-run",
	)
	if err != nil {
		t.Fatalf("dry-run create failed: %v", err)
	}
	if !strings.Contains(out, "[media]") || !strings.Contains(out, "/srv/media") {
		t.Fatalf("expected rendered Samba section in dry-run output, got:\n%s", out)
	}
	if !strings.Contains(out, "192.0.2.0/24(ro,") {
		t.Fatalf("expected rendered NFS export in dry-run output, got:\n%s", out)
	}

	mu.Lock()
	if len(reqs) != 1 || reqs[0].Method != http.MethodPost || reqs[0].Path != "/api/v1/shares/preview" {
		t.Fatalf("expected single POST /api/v1/shares/preview for dry-run, got %+v", reqs)
	}
	if reqs[0].Auth != "Bearer dk_secret_token" {
		t.Fatalf("expected Bearer auth from DISKYARD_TOKEN, got %q", reqs[0].Auth)
	}
	var previewBody domain.Share
	if err := json.Unmarshal(reqs[0].Body, &previewBody); err != nil {
		t.Fatalf("unmarshal preview body: %v", err)
	}
	mu.Unlock()

	if previewBody.Name != "media" || previewBody.Path != "/srv/media" || previewBody.Comment != "Household media" {
		t.Fatalf("unexpected share basics: %+v", previewBody)
	}
	if !previewBody.SMB.Enabled || !previewBody.SMB.Browseable || previewBody.SMB.Access != "private" {
		t.Fatalf("unexpected SMB settings: %+v", previewBody.SMB)
	}
	if !previewBody.SMB.RecycleBin || previewBody.SMB.RecycleRetentionDays != 30 {
		t.Fatalf("unexpected recycle settings: %+v", previewBody.SMB)
	}
	wantUsers := map[string]string{"alice": "rw", "bob": "ro"}
	if !reflect.DeepEqual(previewBody.SMB.Users, wantUsers) {
		t.Fatalf("users = %v, want %v", previewBody.SMB.Users, wantUsers)
	}
	wantNFS := []domain.NFSClient{{Host: "192.0.2.0/24", ReadOnly: true, Squash: "root"}}
	if !previewBody.NFS.Enabled || !reflect.DeepEqual(previewBody.NFS.Clients, wantNFS) {
		t.Fatalf("nfs = %+v, want enabled with %+v", previewBody.NFS, wantNFS)
	}

	// 2. Actual create with --json and explicit --url/--token flags
	root2 := &cobra.Command{Use: "diskyard", SilenceUsage: true, SilenceErrors: true}
	root2.AddCommand(NewShareCommand())
	out2, err := runRootCmd(t, root2,
		"shares", "create", "timemachine",
		"--url", srv.URL,
		"--token", "flag_tok",
		"--path", "/srv/tm",
		"--access", "private",
		"--users", "alice:rw",
		"--time-machine",
		"--json",
	)
	if err != nil {
		t.Fatalf("share create failed: %v", err)
	}
	var created shareMutationResponse
	if err := json.Unmarshal([]byte(out2), &created); err != nil {
		t.Fatalf("decode JSON output %q: %v", out2, err)
	}
	if created.Share.ID != "sh_created01" || created.Share.Revision != 1 || !created.Share.SMB.TimeMachine {
		t.Fatalf("unexpected created share JSON: %+v", created)
	}
	mu.Lock()
	last := reqs[len(reqs)-1]
	mu.Unlock()
	if last.Method != http.MethodPost || last.Path != "/api/v1/shares" || last.Auth != "Bearer flag_tok" {
		t.Fatalf("unexpected create request: %+v", last)
	}
}

func TestShareEditPreservesUntouchedFieldsAndNFSClients(t *testing.T) {
	existing := domain.Share{
		ID:       "sh_existing42",
		Name:     "media",
		Path:     "/srv/media",
		Comment:  "Original comment",
		Revision: 7,
		SMB: domain.SMBConfig{
			Enabled:              true,
			Browseable:           true,
			Access:               domain.AccessPrivate,
			Users:                map[string]string{"alice": "rw", "bob": "ro"},
			ForceUser:            "mediausr",
			RecycleBin:           true,
			RecycleRetentionDays: 21,
			WindowsACLs:          true,
			Audit:                true,
			Extra:                map[string]string{"follow symlinks": "no"},
		},
		NFS: domain.NFSConfig{
			Enabled: true,
			FSID:    42,
			Clients: []domain.NFSClient{
				{Host: "192.0.2.0/24", ReadOnly: true, Squash: domain.SquashRoot},
				{Host: "10.10.0.5", ReadOnly: false, Squash: domain.SquashNone, Async: true},
			},
		},
	}

	var (
		mu      sync.Mutex
		putBody domain.Share
		putHits int
		prevHit int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/shares":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"shares":  []domain.Share{existing},
				"smbText": render.Samba([]domain.Share{existing}),
				"nfsText": render.Exports([]domain.Share{existing}),
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/shares/media":
			mu.Lock()
			putHits++
			_ = json.NewDecoder(r.Body).Decode(&putBody)
			mu.Unlock()
			updated := putBody
			updated.Revision++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"share":    updated,
				"warnings": []string{},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/shares/preview":
			var sh domain.Share
			_ = json.NewDecoder(r.Body).Decode(&sh)
			mu.Lock()
			prevHit++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"smbText": render.Samba([]domain.Share{sh}),
				"nfsText": render.Exports([]domain.Share{sh}),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. Edit ONLY --comment with --dry-run first: must call preview, never PUT.
	rootDry := &cobra.Command{Use: "diskyard", SilenceUsage: true, SilenceErrors: true}
	rootDry.AddCommand(NewShareCommand())
	dryOut, err := runRootCmd(t, rootDry,
		"share", "edit", "media",
		"--url", srv.URL,
		"--comment", "Dry-run comment",
		"--dry-run",
		"--json",
	)
	if err != nil {
		t.Fatalf("share edit --dry-run failed: %v", err)
	}
	var prev sharePreviewResponse
	if err := json.Unmarshal([]byte(dryOut), &prev); err != nil {
		t.Fatalf("unmarshal dry-run JSON: %v", err)
	}
	if !strings.Contains(prev.SMBText, "Dry-run comment") || !strings.Contains(prev.NFSText, "192.0.2.0/24") {
		t.Fatalf("expected updated comment + preserved NFS in preview, got:\nSMB:\n%s\nNFS:\n%s", prev.SMBText, prev.NFSText)
	}
	mu.Lock()
	if prevHit != 1 || putHits != 0 {
		t.Fatalf("expected 1 preview hit and 0 PUT hits, got preview=%d put=%d", prevHit, putHits)
	}
	mu.Unlock()

	// 2. Real partial edit changing ONLY --comment: all other fields + NFS clients + ID + Revision must remain intact!
	root := &cobra.Command{Use: "diskyard", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(NewShareCommand())
	out, err := runRootCmd(t, root,
		"share", "edit", "media",
		"--url", srv.URL,
		"--comment", "New comment only",
		"--json",
	)
	if err != nil {
		t.Fatalf("share edit failed: %v", err)
	}
	var res shareMutationResponse
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("unmarshal edit response: %v", err)
	}
	if res.Share.Revision != 8 {
		t.Fatalf("expected bumped revision 8, got %d", res.Share.Revision)
	}

	mu.Lock()
	got := putBody
	mu.Unlock()

	if got.ID != existing.ID || got.Revision != existing.Revision {
		t.Fatalf("expected id=%q revision=%d sent in PUT, got id=%q revision=%d", existing.ID, existing.Revision, got.ID, got.Revision)
	}
	if got.Comment != "New comment only" {
		t.Fatalf("expected updated comment, got %q", got.Comment)
	}
	if got.Path != existing.Path {
		t.Fatalf("path clobbered: got %q want %q", got.Path, existing.Path)
	}
	if !reflect.DeepEqual(got.SMB, existing.SMB) {
		t.Fatalf("SMB config clobbered:\ngot:  %+v\nwant: %+v", got.SMB, existing.SMB)
	}
	if !reflect.DeepEqual(got.NFS, existing.NFS) {
		t.Fatalf("NFS config/clients clobbered:\ngot:  %+v\nwant: %+v", got.NFS, existing.NFS)
	}
}

func TestShareDeleteFetchesIDAndRevisionAndListJSON(t *testing.T) {
	existing := domain.Share{
		ID:       "sh_del99",
		Name:     "archive",
		Path:     "/srv/archive",
		Revision: 12,
		SMB:      domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
	}

	var (
		mu       sync.Mutex
		gotDelID string
		gotRev   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/shares":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"shares": []domain.Share{existing},
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/shares/archive":
			mu.Lock()
			gotDelID = r.URL.Query().Get("id")
			gotRev = r.URL.Query().Get("revision")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(domain.ApplyResult{Applied: true, Warnings: []string{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Test list --json
	rootList := &cobra.Command{Use: "diskyard", SilenceUsage: true, SilenceErrors: true}
	rootList.AddCommand(NewShareCommand())
	listOut, err := runRootCmd(t, rootList, "share", "list", "--url", srv.URL, "--json")
	if err != nil {
		t.Fatalf("share list --json failed: %v", err)
	}
	var listed []domain.Share
	if err := json.Unmarshal([]byte(listOut), &listed); err != nil {
		t.Fatalf("decode share list JSON: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != "sh_del99" {
		t.Fatalf("unexpected share list: %+v", listed)
	}

	// Test delete --json
	rootDel := &cobra.Command{Use: "diskyard", SilenceUsage: true, SilenceErrors: true}
	rootDel.AddCommand(NewShareCommand())
	delOut, err := runRootCmd(t, rootDel, "share", "delete", "archive", "--url", srv.URL, "--json")
	if err != nil {
		t.Fatalf("share delete failed: %v", err)
	}
	var applyRes domain.ApplyResult
	if err := json.Unmarshal([]byte(delOut), &applyRes); err != nil {
		t.Fatalf("decode delete JSON: %v", err)
	}
	if !applyRes.Applied {
		t.Fatalf("expected applied=true, got %+v", applyRes)
	}
	mu.Lock()
	if gotDelID != "sh_del99" || gotRev != "12" {
		t.Fatalf("DELETE query params mismatch: id=%q revision=%q", gotDelID, gotRev)
	}
	mu.Unlock()
}

func TestCompatCommandsSnapshotBackupDoctorAndMerge(t *testing.T) {
	var (
		mu             sync.Mutex
		createdSnap    string
		deletedSnap    string
		triggeredJobID string
		healthy        = true
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/shares/media/snapshots":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"snapshots": []domain.Snapshot{
					{Name: "daily-1", Share: "media", Backend: "zfs", CreatedAt: "2026-12-11T00:00:00Z", UsedBytes: 1024},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/shares/media/snapshots":
			var body struct {
				SnapName string `json:"snapName"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			createdSnap = body.SnapName
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(domain.Snapshot{Name: body.SnapName, Share: "media", Backend: "zfs"})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/shares/media/snapshots/"):
			mu.Lock()
			deletedSnap = strings.TrimPrefix(r.URL.Path, "/api/v1/shares/media/snapshots/")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/jobs":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jobs": []domain.Job{
					{ID: "job-b1", Name: "Nightly Docs", Kind: "backup.restic", Schedule: "0 2 * * *", Enabled: true},
					{ID: "job-s1", Name: "Scrub Pool", Kind: "maint.scrub", Schedule: "0 4 * * 0", Enabled: true},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/jobs/job-b1/trigger":
			mu.Lock()
			triggeredJobID = "job-b1"
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(domain.JobRun{ID: "run-99", JobID: "job-b1", Kind: "backup.restic", Status: "running"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/status":
			mu.Lock()
			isOK := healthy
			mu.Unlock()
			smb := domain.ServiceStatus{Name: "smbd", Installed: true, Active: true}
			if !isOK {
				smb = domain.ServiceStatus{Name: "smbd", Installed: false, Active: false, Message: "smbd missing"}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"host": domain.HostStatus{
					Hostname:      "nas-test",
					Mode:          "mock",
					SMB:           smb,
					NFS:           domain.ServiceStatus{Name: "nfs-server", Installed: true, Active: true},
					IncludeActive: true,
					InSync:        true,
				},
				"shareCount": 2,
				"problems":   []string{},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Verify RegisterCompatCommands works cleanly on top of registerOperationalCommands (zero collisions!).
	newMergedRoot := func() *cobra.Command {
		r := &cobra.Command{Use: "diskyard", SilenceUsage: true, SilenceErrors: true}
		registerOperationalCommands(r, cliOpener{
			openStore: func() (*store.Store, error) { return store.Open(":memory:", "") },
			openAll: func() (*store.Store, driver.Host, error) {
				st, err := store.Open(":memory:", "")
				return st, driver.NewMock(), err
			},
		})
		RegisterCompatCommands(r)
		return r
	}

	// Snapshot list / create / delete
	out, err := runRootCmd(t, newMergedRoot(), "snapshot", "list", "media", "--url", srv.URL, "--json")
	if err != nil {
		t.Fatalf("snapshot list failed: %v", err)
	}
	var snaps []domain.Snapshot
	if err := json.Unmarshal([]byte(out), &snaps); err != nil || len(snaps) != 1 || snaps[0].Name != "daily-1" {
		t.Fatalf("unexpected snapshot list: %q err=%v", out, err)
	}

	if _, err := runRootCmd(t, newMergedRoot(), "snapshot", "create", "media", "pre-upgrade", "--url", srv.URL, "--json"); err != nil {
		t.Fatalf("snapshot create failed: %v", err)
	}
	if _, err := runRootCmd(t, newMergedRoot(), "snapshot", "delete", "media", "pre-upgrade", "--url", srv.URL, "--json"); err != nil {
		t.Fatalf("snapshot delete failed: %v", err)
	}
	mu.Lock()
	if createdSnap != "pre-upgrade" || deletedSnap != "pre-upgrade" {
		t.Fatalf("expected snapshot create+delete for pre-upgrade, got create=%q delete=%q", createdSnap, deletedSnap)
	}
	mu.Unlock()

	// Backup list filters only backup.* jobs; backup run resolves by job Name!
	out, err = runRootCmd(t, newMergedRoot(), "backup", "list", "--url", srv.URL, "--json")
	if err != nil {
		t.Fatalf("backup list failed: %v", err)
	}
	var bjobs []domain.Job
	if err := json.Unmarshal([]byte(out), &bjobs); err != nil || len(bjobs) != 1 || bjobs[0].ID != "job-b1" {
		t.Fatalf("expected only backup.* jobs, got %q err=%v", out, err)
	}

	out, err = runRootCmd(t, newMergedRoot(), "backup", "run", "Nightly Docs", "--url", srv.URL, "--json")
	if err != nil {
		t.Fatalf("backup run failed: %v", err)
	}
	var run domain.JobRun
	if err := json.Unmarshal([]byte(out), &run); err != nil || run.ID != "run-99" {
		t.Fatalf("unexpected backup run output: %q err=%v", out, err)
	}
	mu.Lock()
	if triggeredJobID != "job-b1" {
		t.Fatalf("expected job-b1 triggered, got %q", triggeredJobID)
	}
	mu.Unlock()

	// Doctor healthy via API
	out, err = runRootCmd(t, newMergedRoot(), "doctor", "--url", srv.URL, "--json")
	if err != nil {
		t.Fatalf("doctor healthy returned error: %v\nout=%s", err, out)
	}
	var docRep DoctorReport
	if err := json.Unmarshal([]byte(out), &docRep); err != nil || !docRep.Healthy {
		t.Fatalf("expected healthy doctor JSON report, got %q err=%v", out, err)
	}

	// Doctor unhealthy via API -> non-nil error (non-zero exit code) + valid JSON report
	mu.Lock()
	healthy = false
	mu.Unlock()
	out, err = runRootCmd(t, newMergedRoot(), "doctor", "--url", srv.URL, "--json")
	if err == nil {
		t.Fatalf("expected non-nil error when doctor is unhealthy, got nil\nout=%s", out)
	}
	var badRep DoctorReport
	if err := json.Unmarshal([]byte(out), &badRep); err != nil || badRep.Healthy {
		t.Fatalf("expected unhealthy doctor JSON report, got %q err=%v", out, err)
	}

	// Doctor local check with missing DB & socket fails cleanly with structured JSON
	tmp := t.TempDir()
	out, err = runRootCmd(t, newMergedRoot(),
		"doctor",
		"--doctor-db", filepath.Join(tmp, "missing.db"),
		"--doctor-socket", filepath.Join(tmp, "missing.sock"),
		"--json",
	)
	if err == nil {
		t.Fatalf("expected local doctor failure for missing db/socket")
	}
	var localRep DoctorReport
	if err := json.Unmarshal([]byte(out), &localRep); err != nil || localRep.Healthy {
		t.Fatalf("expected local unhealthy JSON report, got %q err=%v", out, err)
	}
}

func TestParseNFSClientsAndUsersSpec(t *testing.T) {
	clients, err := parseNFSClients([]string{
		"192.0.2.0/24:ro:root",
		"10.0.0.10:rw:none",
		"backup.lan:ro",
		"[fd00::/8]:ro:all",
		"fd00::1:rw:root",
	})
	if err != nil {
		t.Fatalf("parseNFSClients failed: %v", err)
	}
	want := []domain.NFSClient{
		{Host: "192.0.2.0/24", ReadOnly: true, Squash: domain.SquashRoot},
		{Host: "10.0.0.10", ReadOnly: false, Squash: domain.SquashNone},
		{Host: "backup.lan", ReadOnly: true, Squash: domain.SquashRoot},
		{Host: "fd00::/8", ReadOnly: true, Squash: domain.SquashAll},
		{Host: "fd00::1", ReadOnly: false, Squash: domain.SquashRoot},
	}
	if !reflect.DeepEqual(clients, want) {
		t.Fatalf("got %+v, want %+v", clients, want)
	}

	for _, bad := range []string{"192.0.2.0/24:bad:root", "192.0.2.0/24:ro:bad", "bad host!!:ro:root"} {
		if _, err := parseNFSClients([]string{bad}); err == nil {
			t.Fatalf("expected error for invalid nfs client %q", bad)
		}
	}

	users, err := parseUsersSpec([]string{"alice:rw", "bob:ro"})
	if err != nil {
		t.Fatalf("parseUsersSpec failed: %v", err)
	}
	if users["alice"] != "rw" || users["bob"] != "ro" {
		t.Fatalf("unexpected users map: %v", users)
	}
	for _, bad := range []string{"alice", "alice:admin", "BAD USER:rw"} {
		if _, err := parseUsersSpec([]string{bad}); err == nil {
			t.Fatalf("expected error for invalid users entry %q", bad)
		}
	}
}

func TestResolveBackupJobIDOnlyStartsBackups(t *testing.T) {
	jobs := []domain.Job{
		{ID: "job-b1", Name: "Nightly", Kind: "backup.restic"},
		{ID: "job-s1", Name: "Scrub Pool", Kind: "maint.scrub"},
		{ID: "job-b2", Name: "Twin", Kind: "backup.restic"},
		{ID: "job-b3", Name: "twin", Kind: "backup.pull.ssh"},
		{ID: "Nightly", Name: "Other", Kind: "backup.restic"},
	}
	cases := []struct {
		target, want, errPart string
	}{
		{"job-b1", "job-b1", ""},
		{"Nightly", "Nightly", ""}, // exact id wins over a name
		{"nightly", "job-b1", ""},
		{"job-s1", "", "not a backup job"},
		{"Scrub Pool", "", "not a backup job"},
		{"twin", "", "pass the job id"},
		{"missing", "", "no backup job"},
	}
	for _, c := range cases {
		got, err := resolveBackupJobID(jobs, c.target)
		if c.errPart != "" {
			if err == nil || !strings.Contains(err.Error(), c.errPart) {
				t.Errorf("%q: expected error containing %q, got id=%q err=%v", c.target, c.errPart, got, err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%q: got %q err=%v, want %q", c.target, got, err, c.want)
		}
	}
}

// On the real command tree, share create/edit/delete without --url/--token
// work against the local database and host agent like `share list`/`rm`,
// instead of calling an API they hold no token for.
func TestCompatShareMutationsRunLocallyWithoutAPIFlags(t *testing.T) {
	t.Setenv("DISKYARD_URL", "")
	t.Setenv("DISKYARD_TOKEN", "")
	dbPath := filepath.Join(t.TempDir(), "diskyard.db")
	host := driver.NewMock()
	newRoot := func() *cobra.Command {
		r := &cobra.Command{Use: "diskyard", SilenceUsage: true, SilenceErrors: true}
		op := cliOpener{
			openStore: func() (*store.Store, error) { return store.Open(dbPath, "") },
			openAll: func() (*store.Store, driver.Host, error) {
				st, err := store.Open(dbPath, "")
				return st, host, err
			},
		}
		registerOperationalCommands(r, op)
		RegisterCompatCommands(r, op)
		return r
	}
	shares := func() []domain.Share {
		st, err := store.Open(dbPath, "")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		list, err := st.ListShares(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return list
	}

	out, err := runRootCmd(t, newRoot(), "share", "create", "media", "--path", "/srv/media", "--dry-run")
	if err != nil || !strings.Contains(out, "[media]") {
		t.Fatalf("local dry-run: out=%q err=%v", out, err)
	}
	if len(shares()) != 0 {
		t.Fatalf("dry-run stored a share")
	}
	if _, err := runRootCmd(t, newRoot(), "share", "create", "media", "--path", "/srv/media", "--comment", "Films"); err != nil {
		t.Fatalf("local create: %v", err)
	}
	if _, err := runRootCmd(t, newRoot(), "share", "edit", "media", "--recycle"); err != nil {
		t.Fatalf("local edit: %v", err)
	}
	list := shares()
	if len(list) != 1 || !list[0].SMB.RecycleBin || list[0].Comment != "Films" {
		t.Fatalf("edit did not apply or lost untouched fields: %+v", list)
	}
	if _, err := runRootCmd(t, newRoot(), "share", "create", "media", "--path", "/srv/media"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected duplicate create refused, got %v", err)
	}
	if _, err := runRootCmd(t, newRoot(), "share", "delete", "media"); err != nil {
		t.Fatalf("local delete: %v", err)
	}
	if len(shares()) != 0 {
		t.Fatalf("share not deleted")
	}
}

func TestDoctorNamesADatabaseItCannotRead(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "db.sqlite")
	st, err := store.Open(path, "")
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	report := runDoctorLocal(t.Context(), path, filepath.Join(tmp, "missing.sock"))
	if c := report.Checks[0]; c.Name != "db" || c.Status != "ok" {
		t.Errorf("sound database: %+v", c)
	}
	db, err := store.OpenRawForTest(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO config(key, value_json, updated_at) VALUES('system', '{', '') ON CONFLICT(key) DO UPDATE SET value_json = '{'`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	report = runDoctorLocal(t.Context(), path, filepath.Join(tmp, "missing.sock"))
	if c := report.Checks[0]; report.Healthy || c.Name != "db" || c.Status != "fail" || !strings.Contains(c.Message, "decode system config") {
		t.Errorf("damaged settings: %+v", c)
	}
}

func TestRevokeLastFolderEntry(t *testing.T) {
	t.Setenv("DISKYARD_URL", "")
	t.Setenv("DISKYARD_TOKEN", "")
	host := driver.NewMock()
	cmd := newFolderCmd(cliOpener{openAll: func() (*store.Store, driver.Host, error) {
		st, err := store.Open(":memory:", "")
		return st, host, err
	}})
	out, err := runRootCmd(t, cmd, "perms", "/srv/media", "--default", "--revoke", "@users")
	if err != nil {
		t.Fatal(err)
	}
	var got domain.FolderPerms
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got.DefaultACL) != 0 || len(got.ACL) != 2 {
		t.Fatalf("after revoking last default entry: %s, %v", out, err)
	}
}
