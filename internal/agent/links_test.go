package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

// datasetHost is a mock host whose ZFS datasets are mounted as given.
type datasetHost struct {
	*driver.MockHost
	mounts map[string]string
}

func (h datasetHost) DatasetMountpoint(_ context.Context, ds string) (string, error) {
	return h.mounts[ds], nil
}

// A share folder replaced by a link must not take root out of the share roots,
// whichever request names it.
func TestAgentFollowsLinksBeforeThePolicy(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv, etc := filepath.Join(dir, "srv"), filepath.Join(dir, "etc")
	for _, d := range []string{filepath.Join(srv, "docs"), filepath.Join(srv, "repo"), etc} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, to := range map[string]string{"out": etc, "in": filepath.Join(srv, "docs")} {
		if err := os.Symlink(to, filepath.Join(srv, name)); err != nil {
			t.Fatal(err)
		}
	}
	out, docs, repo := srv+"/out", srv+"/docs", srv+"/repo"
	s := &Server{
		Policy: Policy{ShareRoots: []string{srv}},
		Host: datasetHost{driver.NewMock(), map[string]string{
			"tank": srv + "/tank", "tank/own": "/usr", "tank/hidden": "none", "rpool": "/rpool", "rpool/root": "/",
		}},
	}
	mount := func(p string) mountReq {
		return mountReq{Mount: domain.RemoteMount{ID: "m1", Name: "m", Protocol: "nfs", Source: "nas:/x", Mountpoint: p}}
	}
	restore := func(repo, target string) backupRestoreReq {
		return backupRestoreReq{Req: domain.BackupRestoreRequest{Repo: repo, TargetDir: target}}
	}
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		body    any
		refused bool
	}{
		{"snapshots of a link", s.handleListSnapshots, snapReq{ShareName: "x", SharePath: out}, true},
		{"snapshot a link", s.handleCreateSnapshot, snapReq{ShareName: "x", SharePath: out, SnapName: "a"}, true},
		{"delete a link's snapshot", s.handleDeleteSnapshot, snapReq{ShareName: "x", SharePath: out, SnapName: "a"}, true},
		{"snapshots of a share", s.handleListSnapshots, snapReq{ShareName: "x", SharePath: docs}, false},
		{"mirror a link", s.handleRunCloudMirror, domain.CloudMirrorRequest{SrcPath: out}, true},
		{"mount on a link out", s.handleMountRemote, mount(out), true},
		{"mount on a link inside", s.handleMountRemote, mount(srv + "/in"), true},
		{"mount below a link", s.handleMountRemote, mount(out + "/new/deep"), true},
		{"mount on a folder", s.handleMountRemote, mount(srv + "/new"), false},
		{"unmount a link", s.handleUnmountRemote, pathOnlyReq{Path: out}, true},
		{"ask about a link", s.handleIsMounted, pathOnlyReq{Path: out}, true},
		{"back up a link", s.handleRunBackup, domain.BackupRequest{Repo: repo, Paths: []string{out}}, true},
		{"back up to a repository outside", s.handleRunBackup, domain.BackupRequest{Repo: etc, Paths: []string{docs}}, true},
		{"back up to a linked repository", s.handleRunBackup, domain.BackupRequest{Repo: out, Paths: []string{docs}}, true},
		{"back up a share", s.handleRunBackup, domain.BackupRequest{JobID: "j", Repo: repo, Paths: []string{docs}}, false},
		{"back up elsewhere", s.handleRunBackup, domain.BackupRequest{JobID: "j", Repo: "s3:https://host/b", Paths: []string{docs}}, false},
		{"list a repository outside", s.handleListBackupSnapshots, backupRepoReq{Repo: etc}, true},
		{"measure a repository outside", s.handleMeasureRepository, backupRepoReq{Repo: etc}, true},
		{"measure a linked repository", s.handleMeasureRepository, backupRepoReq{Repo: out}, true},
		{"measure through rclone's own disk", s.handleMeasureRepository, backupRepoReq{Repo: "rclone::local:/etc"}, true},
		{"measure a repository", s.handleMeasureRepository, backupRepoReq{Repo: repo}, false},
		{"measure a repository elsewhere", s.handleMeasureRepository, backupRepoReq{Repo: "b2:bucket:nas"}, false},
		{"files of a repository outside", s.handleListBackupFiles, backupFilesReq{Repo: etc, SnapshotID: "latest"}, true},
		{"restore from a repository outside", s.handleRestoreBackup, restore(etc, docs), true},
		{"restore into a link", s.handleRestoreBackup, restore(repo, out), true},
		{"replicate a link", s.handleRunReplication, replRunReq{JobID: "j", SharePath: out, Target: "tank/copy"}, true},
		{"replicate to a folder outside", s.handleRunReplication, replRunReq{JobID: "j", SharePath: docs, Target: etc + "/copy"}, true},
		{"replicate to a folder inside", s.handleRunReplication, replRunReq{JobID: "j", SharePath: docs, Target: srv + "/copy"}, false},
		{"replicate to another machine", s.handleRunReplication, replRunReq{JobID: "j", SharePath: docs, Target: "/backup", SSHHost: "nas2"}, false},
		{"replicate to a dataset inside", s.handleRunReplication, replRunReq{JobID: "j", SharePath: docs, Target: "tank/a/b"}, false},
		{"replicate to an unmounted dataset", s.handleRunReplication, replRunReq{JobID: "j", SharePath: docs, Target: "tank/hidden/b"}, false},
		{"replicate to a dataset mounted elsewhere", s.handleRunReplication, replRunReq{JobID: "j", SharePath: docs, Target: "tank/own"}, true},
		{"replicate into the system's pool", s.handleRunReplication, replRunReq{JobID: "j", SharePath: docs, Target: "rpool/root/etc"}, true},
		{"replicate to a missing pool", s.handleRunReplication, replRunReq{JobID: "j", SharePath: docs, Target: "nope/copy"}, true},
	} {
		body, err := json.Marshal(tc.body)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		tc.handler(w, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)))
		if (w.Code == http.StatusForbidden) != tc.refused {
			t.Errorf("%s: status %d: %s", tc.name, w.Code, w.Body)
		}
	}
}

// planHost keeps the storage request the agent hands on.
type planHost struct {
	*driver.MockHost
	got *domain.StorageOpRequest
}

func (h *planHost) PlanStorageOp(_ context.Context, req domain.StorageOpRequest) (domain.StoragePlan, error) {
	h.got = &req
	return domain.StoragePlan{}, nil
}

// A move carries the saved rule, the shares and the settings the web service
// recorded. The agent holds them to its own policy like any others.
func TestAgentHoldsMovesToThePolicy(t *testing.T) {
	policy := Policy{ShareRoots: []string{"/srv"}, SambaMain: "/etc/samba/smb.conf", SambaInclude: "/etc/samba/diskyard.conf", NFSExports: "/etc/exports.d/diskyard.exports"}
	tier := func(dir string) domain.PlacementTier {
		return domain.PlacementTier{Directories: []string{dir}, ReserveBytes: 16 << 20}
	}
	plan := func(branch, share string) *domain.StorageOpRequest {
		h := &planHost{MockHost: driver.NewMock()}
		archive := tier("/srv/hdd/media")
		req := domain.StorageOpRequest{Kind: "placement", Action: "move", Placement: &domain.PlacementRequest{
			RuleID: "media", Revision: 1, DisconnectClients: true,
			Saved: &domain.SavedPlacement{State: "active", Rule: domain.PlacementRule{
				ClientPath: "/srv/media", Direction: "to_secondary", Primary: tier(branch), Secondary: &archive,
			}},
			Window: &domain.PlacementWindow{
				Config: domain.SystemConfig{SambaInclude: "/etc/cron.d/x", NFSExports: "/etc/passwd", ShareRoots: []string{"/"}},
				Shares: []domain.Share{{Name: "media", Path: share}},
			},
		}}
		if err := req.Validate(); err != nil {
			t.Fatal(err)
		}
		// The window is the server's own and is not in the public request.
		body, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		(&Server{Policy: policy, Host: h}).handlePlanStorage(w, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)))
		return h.got
	}
	if plan("/opt/ssd/media", "/srv/media") != nil {
		t.Error("planned a move from a folder outside the share roots")
	}
	if plan("/srv/ssd/media", "/opt/media") != nil {
		t.Error("planned a move with a share outside the share roots")
	}
	got := plan("/srv/ssd/media", "/srv/media")
	if got == nil {
		t.Fatal("refused a move inside the share roots")
	}
	if c := got.Placement.Window.Config; c.SambaInclude != policy.SambaInclude || c.NFSExports != policy.NFSExports || len(c.ShareRoots) != 1 || c.ShareRoots[0] != "/srv" {
		t.Errorf("the move would write the files the caller named: %+v", c)
	}
}
