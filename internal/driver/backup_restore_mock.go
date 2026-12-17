package driver

import (
	"context"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"strings"
	"time"

	"diskyard/internal/domain"
)

// The demo's restic snapshots hold the same small tree under each backed-up
// folder. Browsing and restoring check what the real driver checks: the
// snapshot exists, the path is in it, folders are folders. A restore takes a
// moment, like a real one, and can be canceled.

// mockRestoreTime is how long a demo restore runs.
const mockRestoreTime = 1500 * time.Millisecond

type mockBackupEntry struct {
	dir  bool
	size int64
}

// mockBackupTree is each backed-up folder's content, by path relative to it.
var mockBackupTree = map[string]map[string]mockBackupEntry{
	"": {
		"Documents":        {dir: true},
		"Photos":           {dir: true},
		"Projects":         {dir: true},
		"notes.txt":        {size: 2_048},
		"budget-2026.xlsx": {size: 48_512},
	},
	"Documents": {
		"Contracts":   {dir: true},
		"report.pdf":  {size: 182_044},
		"letter.docx": {size: 23_890},
	},
	"Documents/Contracts": {"lease.pdf": {size: 410_112}},
	"Photos":              {"2026": {dir: true}},
	"Photos/2026": {
		"IMG_0001.jpg": {size: 3_204_112},
		"IMG_0002.jpg": {size: 2_987_005},
		"IMG_0003.jpg": {size: 3_118_440},
	},
	"Projects": {},
}

func (m *MockHost) mockBackupSnapshot(snapshotID string) (domain.BackupSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, sn := range m.ensureExtra().bSnaps {
		if strings.HasPrefix(sn.ID, snapshotID) || strings.HasPrefix(snapshotID, sn.ID) {
			return sn, nil
		}
	}
	return domain.BackupSnapshot{}, fmt.Errorf("no snapshot %s in the repository", snapshotID)
}

// mockBackupChildren lists dir in sn; found is false when dir is not a
// folder in the snapshot (isFile tells a file from nothing at all).
func mockBackupChildren(sn domain.BackupSnapshot, dir string) (files []domain.SnapshotFile, found, isFile bool) {
	files = []domain.SnapshotFile{}
	seen := map[string]bool{}
	for _, root := range sn.Paths {
		root = filepath.Clean(root)
		switch {
		case domain.PathWithin(dir, root) && dir != root:
			// dir is above a backed-up folder: show the next folder down.
			rest := strings.TrimPrefix(strings.TrimPrefix(root, dir), "/")
			name := strings.SplitN(rest, "/", 2)[0]
			if !seen[name] {
				seen[name] = true
				files = append(files, domain.SnapshotFile{Name: name, Path: path.Join(dir, name), IsDir: true, ModTime: sn.Time})
			}
			found = true
		case domain.PathWithin(root, dir):
			rel := strings.TrimPrefix(strings.TrimPrefix(dir, root), "/")
			entries, ok := mockBackupTree[rel]
			if !ok {
				parentRel := path.Dir(rel)
				if parentRel == "." {
					parentRel = ""
				}
				parent, ok := mockBackupTree[parentRel]
				if rel != "" && ok {
					if e, ok := parent[path.Base(rel)]; ok && !e.dir {
						isFile = true
					}
				}
				continue
			}
			found = true
			for name, e := range entries {
				files = append(files, domain.SnapshotFile{Name: name, Path: path.Join(dir, name), IsDir: e.dir, SizeBytes: e.size, ModTime: sn.Time})
			}
		}
	}
	domain.SortSnapshotFiles(files)
	return files, found, isFile
}

func (m *MockHost) ListBackupFiles(_ context.Context, repo string, creds domain.RepoCredentials, engine, snapshotID, dir string) (domain.BackupFilesResponse, error) {
	res := domain.BackupFilesResponse{Path: dir, Files: []domain.SnapshotFile{}}
	if err := domain.ValidateBackupEngine(engine); err != nil {
		return res, err
	}
	if err := domain.ValidateBackupSnapshotID(snapshotID); err != nil {
		return res, err
	}
	if err := domain.ValidateBackupPath(dir); err != nil {
		return res, err
	}
	if err := domain.ValidateRepoCredentials("restic", repo, creds.Env); err != nil {
		return res, err
	}
	sn, err := m.mockBackupSnapshot(snapshotID)
	if err != nil {
		return res, err
	}
	files, found, isFile := mockBackupChildren(sn, dir)
	switch {
	case isFile:
		return res, fmt.Errorf("%s is a file, not a folder", dir)
	case !found:
		return res, fmt.Errorf("%s is not in snapshot %s", dir, snapshotID)
	}
	if len(files) > domain.MaxBackupFiles {
		files, res.Truncated = files[:domain.MaxBackupFiles], true
	}
	res.Files = files
	return res, nil
}

func (m *MockHost) RestoreBackup(ctx context.Context, req domain.BackupRestoreRequest, creds domain.RepoCredentials, logOut io.Writer) (string, error) {
	if err := req.Validate(); err != nil {
		return "", err
	}
	if err := domain.ValidateRepoCredentials("restic", req.Repo, creds.Env); err != nil {
		return "", err
	}
	sn, err := m.mockBackupSnapshot(req.SnapshotID)
	if err != nil {
		return "", err
	}
	if req.Path != "" {
		if _, found, isFile := mockBackupChildren(sn, req.Path); !found && !isFile {
			return "", fmt.Errorf("%s is not in snapshot %s", req.Path, req.SnapshotID)
		}
	}
	if logOut == nil {
		logOut = io.Discard
	}
	stamp := time.Now().UTC().Format("20060102-150405")
	work := filepath.Join(req.TargetDir, "diskyard-restore-"+stamp+"-mock")
	_, _ = fmt.Fprintf(logOut, "Restoring %s from snapshot %s\n", orWhole(req.Path), req.SnapshotID)
	select {
	case <-ctx.Done():
		_, _ = fmt.Fprintf(logOut, "Removed the unfinished restore folder %s\n", work)
		return "", fmt.Errorf("restore stopped: %w", ctx.Err())
	case <-time.After(mockRestoreTime):
	}
	_, _ = fmt.Fprintln(logOut, "Summary: Restored 12 files/dirs (4.1 MiB) in 0:01")
	switch {
	case req.Path == "":
		return fmt.Sprintf("Restored snapshot %s into %s", req.SnapshotID, work), nil
	case !req.InPlace:
		return fmt.Sprintf("Restored %s from snapshot %s into %s", req.Path, req.SnapshotID, filepath.Join(work, filepath.Base(req.Path))), nil
	}
	kept := filepath.Join(req.TargetDir, filepath.Base(req.Path)+".before-restore-"+stamp)
	return fmt.Sprintf("Restored %s from snapshot %s over the original; the previous version is kept as %s", req.Path, req.SnapshotID, kept), nil
}
