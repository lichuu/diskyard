package domain

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Restoring from a restic backup: what may be asked for, checked the same
// way by the API, the mock and the root agent.

// RunKindBackupRestore is the kind of the run record a restore leaves in its
// backup job's run history. It is not the job's own kind, so a restore never
// counts as the job's last run (alerts and readiness read that).
const RunKindBackupRestore = "backup.restore"

// MaxBackupFiles bounds one folder listing inside a backup, so a folder of
// millions of files cannot exhaust memory or the browser.
const MaxBackupFiles = 2000

// BackupSnapshotIDRe is a restic snapshot id, short (8) or full (64 hex).
var BackupSnapshotIDRe = regexp.MustCompile(`^[0-9a-f]{8,64}$`)

// ValidateBackupSnapshotID refuses anything but a hex snapshot id, so a value
// like "latest" or "-o..." is never handed to restic.
func ValidateBackupSnapshotID(id string) error {
	if !BackupSnapshotIDRe.MatchString(id) {
		return fmt.Errorf("invalid backup snapshot id %q", id)
	}
	return nil
}

// ValidateBackupPath checks a path inside a backup snapshot: a clean absolute
// path with no control characters.
func ValidateBackupPath(p string) error {
	if err := ValidateAbsPath(p); err != nil {
		return fmt.Errorf("path inside the backup: %w", err)
	}
	return nil
}

// PathWithin reports whether p is base or inside it. Both must be clean.
func PathWithin(base, p string) bool {
	if base == "/" {
		return strings.HasPrefix(p, "/")
	}
	return p == base || strings.HasPrefix(p, base+"/")
}

// BackupFilesResponse is one folder of a backup snapshot.
type BackupFilesResponse struct {
	Path      string         `json:"path" doc:"The folder listed, an absolute path inside the backup"`
	Files     []SnapshotFile `json:"files" doc:"Folders first, then files, by name"`
	Truncated bool           `json:"truncated" doc:"The folder holds more entries than were listed"`
}

// BackupRestoreOptions is what an admin asks for when restoring from one of a
// backup job's snapshots.
type BackupRestoreOptions struct {
	Path string `json:"path,omitempty" doc:"File or folder inside the snapshot (absolute, as backed up); empty restores the whole snapshot"`
	// TargetDir is the folder a new restore folder is created in. Empty means
	// beside the original: the folder that held Path.
	TargetDir string `json:"targetDir,omitempty" doc:"Folder to create the restore folder in; empty puts it beside the original"`
	// InPlace writes the backup's copy over the original location.
	InPlace bool `json:"inPlace,omitempty" doc:"Write over the original file or folder instead of into a new folder"`
	// ConfirmOverwrite must be set with InPlace: without it an in-place
	// restore is refused.
	ConfirmOverwrite bool `json:"confirmOverwrite,omitempty" doc:"Required with inPlace: confirms that current files at the original location will be overwritten"`
	// Engine is the program that reads the repository.
	Engine string `json:"engine,omitempty" enum:"restic,rustic" doc:"Program that reads the backup: restic (the default) or rustic, which only reads"`
}

// ErrOverwriteNotConfirmed refuses an in-place restore nobody confirmed.
var ErrOverwriteNotConfirmed = errors.New("restoring over the original overwrites current files; confirm the overwrite (confirmOverwrite) to go ahead")

// ResolveBackupRestore turns an admin's options into the request a driver
// runs, for a snapshot that backed up snapPaths. It fills in the defaults
// (beside the original), and refuses a path outside the snapshot, an
// in-place restore that was not confirmed, and anything it cannot express
// safely.
func ResolveBackupRestore(repo, snapshotID string, snapPaths []string, opt BackupRestoreOptions) (BackupRestoreRequest, error) {
	// Spaces are part of the filename. Only an empty path selects the whole backup.
	req := BackupRestoreRequest{Repo: repo, SnapshotID: snapshotID, Path: opt.Path, TargetDir: opt.TargetDir, InPlace: opt.InPlace, Engine: opt.Engine}
	if err := ValidateBackupSnapshotID(snapshotID); err != nil {
		return req, err
	}
	if req.Path == "" && len(snapPaths) == 1 {
		// The whole snapshot of one folder is that folder.
		req.Path = snapPaths[0]
	}
	if req.Path != "" {
		if err := ValidateBackupPath(req.Path); err != nil {
			return req, err
		}
		inside := false
		for _, sp := range snapPaths {
			if PathWithin(filepath.Clean(sp), req.Path) {
				inside = true
				break
			}
		}
		if !inside {
			return req, fmt.Errorf("%s is not in this backup (it holds %s)", req.Path, strings.Join(snapPaths, ", "))
		}
	}
	if req.InPlace {
		if !opt.ConfirmOverwrite {
			return req, ErrOverwriteNotConfirmed
		}
		if req.Path == "" {
			return req, errors.New("this snapshot holds several folders; restore them over the originals one at a time")
		}
		if req.TargetDir != "" && req.TargetDir != filepath.Dir(req.Path) {
			return req, errors.New("an in-place restore goes back to where the file was; leave the destination empty")
		}
		req.TargetDir = filepath.Dir(req.Path)
	} else if req.TargetDir == "" {
		if req.Path == "" {
			return req, errors.New("choose a folder to restore this snapshot into")
		}
		req.TargetDir = filepath.Dir(req.Path)
	}
	return req, req.Validate()
}

// Validate is the check every driver makes before restoring.
func (r BackupRestoreRequest) Validate() error {
	if strings.TrimSpace(r.Repo) == "" {
		return errors.New("repository is required")
	}
	if err := ValidateBackupSnapshotID(r.SnapshotID); err != nil {
		return err
	}
	if err := ValidateBackupEngine(r.Engine); err != nil {
		return err
	}
	if r.Path != "" {
		if err := ValidateBackupPath(r.Path); err != nil {
			return err
		}
		if r.Path == "/" {
			return errors.New("restore a folder inside the backup, not /")
		}
	}
	if err := ValidateAbsPath(r.TargetDir); err != nil {
		return fmt.Errorf("restore destination: %w", err)
	}
	if r.InPlace && (r.Path == "" || r.TargetDir != filepath.Dir(r.Path)) {
		return errors.New("an in-place restore needs the path and its own folder as destination")
	}
	return nil
}

// SortSnapshotFiles puts folders first, then files, each by name: the order
// both snapshot browsers show.
func SortSnapshotFiles(files []SnapshotFile) {
	sort.SliceStable(files, func(i, j int) bool {
		if files[i].IsDir != files[j].IsDir {
			return files[i].IsDir
		}
		return files[i].Name < files[j].Name
	})
}
