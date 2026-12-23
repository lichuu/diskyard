//go:build realtools

package driver

// Measures one repository, written by restic and by Rustic, as a local
// folder, through S3 (rclone serve s3) and with both programs, and compares
// the sizes with the files on the disk. See test/rustic_compare_realtools.sh:
//
//	DISKYARD_TEST=TestRealRepositorySize test/rustic_compare_realtools.sh

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"diskyard/internal/domain"
)

func TestRealRepositorySize(t *testing.T) {
	if os.Getenv("DISKYARD_RUSTIC_REALTOOLS") == "" {
		t.Skip("DISKYARD_RUSTIC_REALTOOLS is not set")
	}
	ctx := context.Background()
	buckets := t.TempDir()
	repo := filepath.Join(buckets, "bucket", "nas")
	src := filepath.Join(t.TempDir(), "src")
	creds := domain.RepoCredentials{Password: "size-pass"}
	writeData(t, filepath.Join(src, "a"), randomBytes(t, 30<<20), 0o644)
	mustOK(t, os.MkdirAll(repo, 0o755))
	runCmd(t, []string{"RESTIC_PASSWORD=size-pass"}, "restic", "-r", repo, "init")

	onDisk := func() (n int64) {
		mustOK(t, filepath.WalkDir(repo, func(_ string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			fi, err := d.Info()
			if err == nil {
				n += fi.Size()
			}
			return err
		}))
		return n
	}
	near := func(what string, got, want, within int64) {
		t.Helper()
		t.Logf("%s: %d, want %d", what, got, want)
		if got < want-within || got > want+within {
			t.Errorf("%s: %d is not within %d of %d", what, got, within, want)
		}
	}

	for i, engine := range []string{domain.BackupEngineRestic, domain.BackupEngineRustic} {
		before := onDisk()
		writeData(t, filepath.Join(src, engine), randomBytes(t, (5+i)<<20), 0o644)
		var log bytes.Buffer
		res, err := NewLinux().RunBackup(ctx, domain.BackupRequest{JobID: "j", Engine: engine, Repo: repo, Creds: creds, Paths: []string{src}}, &log)
		if err != nil || res.AddedBytes == nil {
			t.Fatalf("%s: %+v, %v\n%s", engine, res, err, &log)
		}
		// Indexes, snapshots and pack headers are not in what it says.
		near(engine+" added", *res.AddedBytes, onDisk()-before, 200<<10)
	}

	size, err := NewLinux().MeasureRepository(ctx, repo, creds, "")
	mustOK(t, err)
	if size.CurrentBytes != onDisk() || size.OldBytes == nil || *size.OldBytes != 0 {
		t.Errorf("local: %s, on disk %d", size, onDisk())
	}
	for _, engine := range []string{domain.BackupEngineRestic, domain.BackupEngineRustic} {
		size, err := openEngine(t, engine, realRepo{repo: repo, creds: creds}).Size(ctx)
		mustOK(t, err)
		near(engine+" size", size.CurrentBytes, onDisk(), 200<<10)
	}

	addr, env := serveS3(t, buckets)
	s3 := domain.RepoCredentials{Password: "size-pass", Env: env}
	size, err = NewLinux().MeasureRepository(ctx, "s3:http://"+addr+"/bucket/nas", s3, "")
	if err != nil || size.CurrentBytes != onDisk() {
		t.Errorf("S3: %s by %s, %v; on disk %d", size, size.Method, err, onDisk())
	}
	t.Logf("S3: %s by %s", size, size.Method)
	s3.Env["AWS_SECRET_ACCESS_KEY"] = "wrong"
	if _, err := NewLinux().MeasureRepository(ctx, "s3:http://"+addr+"/bucket/nas", s3, ""); err == nil {
		t.Error("measured with a wrong key")
	} else {
		t.Log(err)
	}
}
