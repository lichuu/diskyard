package driver

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
)

// How big a repository is. A bucket with versioning or Object Lock keeps,
// and bills, files that a prune deleted, and neither restic nor Rustic can
// see them. So for S3 and B2 the agent lists every version of the
// repository's files itself, with the repository's own key; for a local
// folder it adds up the files, and for any other storage it asks the
// program. Nothing here writes.

const (
	// maxSizePages bounds a listing, a thousand files a page: ten million
	// files, or some 160 TB in packs of 16 MB.
	maxSizePages = 10_000
	// maxMeasureTime bounds a measurement whatever the caller allows.
	maxMeasureTime = time.Hour
)

// storageRetryWait is the wait before each retry of a request that the
// provider was too busy for.
var storageRetryWait = []time.Duration{time.Second, 4 * time.Second, 10 * time.Second}

// repoFolders and repoFiles are what a restic repository has at its top;
// key, lock and snapshot are the old S3 layout's names. Anything else in
// the folder is not the repository's, such as a second repository below it.
var (
	repoFolders = []string{"data", "index", "keys", "locks", "snapshots", "key", "lock", "snapshot"}
	repoFiles   = []string{"config"}
)

// inRepository says whether name, relative to the repository's folder, is
// one of its files.
func inRepository(name string) bool {
	top, _, below := strings.Cut(name, "/")
	if below {
		return slices.Contains(repoFolders, top)
	}
	return slices.Contains(repoFiles, name)
}

func (h *LinuxHost) MeasureRepository(ctx context.Context, repo string, creds domain.RepoCredentials, engineName string) (domain.RepoSize, error) {
	none := domain.RepoSize{}
	if _, err := engineNamed(engineName); err != nil {
		return none, err
	}
	if err := validateBackupRepo(repo); err != nil {
		return none, err
	}
	if err := domain.ValidateRepoCredentials("restic", repo, creds.Env); err != nil {
		return none, err
	}
	ctx, cancel := context.WithTimeout(ctx, maxMeasureTime)
	defer cancel()
	// What a server answers ends up in errors, and it may repeat the key.
	mask := &toolSession{repo: repo, secrets: []string{creds.Password}}
	for _, f := range domain.RepoCredentialFields("restic", repo) {
		if v := creds.Env[f.Key]; v != "" && f.Secret {
			mask.secrets = append(mask.secrets, v)
		}
	}
	size, err := none, errNoOwnListing
	switch domain.RepoBackend("restic", repo) {
	case "local":
		size, err = localRepoSize(ctx, strings.TrimPrefix(repo, "local:"))
	case "s3":
		size, err = s3RepoSize(ctx, repo, creds.Env)
	case "b2":
		size, err = b2RepoSize(ctx, repo, creds.Env)
	}
	if err == nil {
		return size, nil
	}
	if !errors.Is(err, errNoOwnListing) {
		return none, errors.New(oneLine(mask.mask(err.Error())))
	}
	r, _, _, err := openToRead(engineName, repo, creds)
	if err != nil {
		return none, err
	}
	defer r.Close()
	return r.Size(ctx)
}

// errNoOwnListing: the agent cannot list this repository itself.
var errNoOwnListing = errors.New("not a storage Diskyard lists itself")

// oneLine keeps an error a provider worded on one line of sensible length.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 500 {
		s = string(r[:500]) + "..."
	}
	return s
}

func addRepoBytes(size *domain.RepoSize, n int64, current bool) error {
	left := math.MaxInt64 - size.CurrentBytes
	if size.OldBytes != nil {
		left -= *size.OldBytes
	}
	if n < 0 || n > left {
		return errors.New("the repository listing gives an invalid size")
	}
	if current {
		size.CurrentBytes += n
	} else {
		*size.OldBytes += n
	}
	return nil
}

func localRepoSize(ctx context.Context, root string) (domain.RepoSize, error) {
	var none domain.RepoSize
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return none, err
	}
	if _, err := os.Lstat(filepath.Join(root, "config")); err != nil {
		return none, fmt.Errorf("%s is not a backup repository: %w", root, err)
	}
	var old int64
	size := domain.RepoSize{OldBytes: &old, Method: domain.RepoMeasuredFiles}
	for _, top := range slices.Concat(repoFiles, repoFolders) {
		err := filepath.WalkDir(filepath.Join(root, top), func(_ string, d fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// A running backup or prune removes files while they are counted.
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			fi, err := d.Info()
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			return addRepoBytes(&size, fi.Size(), true)
		})
		if err != nil {
			return none, fmt.Errorf("measuring %s: %w", root, err)
		}
	}
	return size, nil
}

// --- S3 ---

var (
	s3RegionRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	// s3HostRegionRe finds the region in the addresses of providers that
	// refuse a signature for another one.
	s3HostRegionRe = regexp.MustCompile(`^s3[.-](?:dualstack\.)?([a-z0-9-]+)\.(?:amazonaws\.com|backblazeb2\.com|wasabisys\.com)$`)
)

func s3RepoSize(ctx context.Context, repo string, env map[string]string) (domain.RepoSize, error) {
	// restic also takes s3://host/bucket.
	if rest, ok := strings.CutPrefix(repo, "s3://"); ok {
		repo = "s3:" + rest
	}
	endpoint, bucket, root, err := s3Address(repo)
	if err != nil {
		return domain.RepoSize{}, errNoOwnListing
	}
	b := s3Bucket{endpoint: endpoint, bucket: bucket, region: env["AWS_DEFAULT_REGION"], keyID: env["AWS_ACCESS_KEY_ID"], key: env["AWS_SECRET_ACCESS_KEY"]}
	if b.keyID == "" || b.key == "" {
		return domain.RepoSize{}, errors.New("the S3 repository needs its access key ID and secret access key")
	}
	if b.region == "" {
		b.region = "us-east-1"
		if u, err := url.Parse(endpoint); err == nil {
			if m := s3HostRegionRe.FindStringSubmatch(strings.ToLower(u.Hostname())); m != nil {
				b.region = m[1]
			}
		}
	}
	// "nas/" for a folder, "" for a whole bucket.
	prefix := ""
	if root != "/" {
		prefix = strings.TrimPrefix(root, "/") + "/"
	}
	l := &s3Listing{bucket: b, prefix: prefix}
	size, err := l.versions(ctx)
	if errors.Is(err, errNoVersions) {
		size, err = l.objects(ctx)
	}
	return size, err
}

// errNoVersions: the server does not list object versions, or not to this
// key.
var errNoVersions = errors.New("no object versions")

// s3Listing lists what is under prefix in a bucket.
type s3Listing struct {
	bucket s3Bucket
	prefix string
	moved  bool // the region has been corrected once
}

// page asks for one page, again after a while when the server is busy, and
// once more for the region the server names.
func (l *s3Listing) page(ctx context.Context, q url.Values) ([]byte, error) {
	q.Set("prefix", l.prefix)
	return retryStorage(ctx, func() ([]byte, error) {
		data, err := l.bucket.get(ctx, q, time.Now())
		var e *s3Error
		if !errors.As(err, &e) || l.moved || e.region == l.bucket.region || !s3RegionRe.MatchString(e.region) {
			return data, err
		}
		l.moved = true
		l.bucket.region = e.region
		// AWS answers for a bucket elsewhere with a redirect. Only its own
		// general address is replaced, by the one of the region.
		if u, perr := url.Parse(l.bucket.endpoint); perr == nil && strings.EqualFold(u.Host, "s3.amazonaws.com") {
			l.bucket.endpoint = u.Scheme + "://s3." + e.region + ".amazonaws.com"
		}
		return l.bucket.get(ctx, q, time.Now())
	})
}

// versions adds up every version of every object. A delete marker has no
// size; what it hides is an old version like any other.
func (l *s3Listing) versions(ctx context.Context) (domain.RepoSize, error) {
	var none domain.RepoSize
	var old int64
	size := domain.RepoSize{OldBytes: &old, Method: domain.RepoMeasuredS3Versions}
	key, version := "", ""
	for n := range maxSizePages {
		q := url.Values{"versions": {""}}
		if key != "" {
			q.Set("key-marker", key)
			if version != "" {
				q.Set("version-id-marker", version)
			}
		}
		data, err := l.page(ctx, q)
		if err != nil {
			var e *s3Error
			if n == 0 && errors.As(err, &e) && !busyStatus(e.status) {
				return none, errNoVersions
			}
			return none, err
		}
		var out struct {
			XMLName xml.Name
			Version []struct {
				Key      string
				IsLatest bool
				Size     int64
			}
			IsTruncated         bool
			NextKeyMarker       string
			NextVersionIdMarker string
		}
		if err := xml.Unmarshal(data, &out); err != nil {
			return none, fmt.Errorf("reading the S3 listing: %w", err)
		}
		// A server without versions may ignore the question and list the
		// objects.
		if out.XMLName.Local != "ListVersionsResult" {
			return none, errNoVersions
		}
		for _, v := range out.Version {
			name, ok := strings.CutPrefix(v.Key, l.prefix)
			if !ok || !inRepository(name) {
				continue
			}
			if err := addRepoBytes(&size, v.Size, v.IsLatest); err != nil {
				return none, err
			}
		}
		if !out.IsTruncated {
			return size, nil
		}
		if out.NextKeyMarker == "" || out.NextKeyMarker == key && out.NextVersionIdMarker == version {
			return none, errNoVersions // it cannot be listed to its end
		}
		key, version = out.NextKeyMarker, out.NextVersionIdMarker
	}
	return none, errTooManyFiles
}

var errTooManyFiles = errors.New("the repository holds too many files to list")

// objects adds up the current objects.
func (l *s3Listing) objects(ctx context.Context) (domain.RepoSize, error) {
	var none domain.RepoSize
	size := domain.RepoSize{Method: domain.RepoMeasuredS3List}
	token, after := "", ""
	for range maxSizePages {
		q := url.Values{"list-type": {"2"}}
		switch {
		case token != "":
			q.Set("continuation-token", token)
		case after != "":
			// A server that only knows the first listing call reads marker.
			q.Set("start-after", after)
			q.Set("marker", after)
		}
		data, err := l.page(ctx, q)
		if err != nil {
			return none, err
		}
		var out struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Contents []struct {
				Key  string
				Size int64
			}
			IsTruncated           bool
			NextContinuationToken string
		}
		if err := xml.Unmarshal(data, &out); err != nil {
			return none, fmt.Errorf("reading the S3 listing: %w", err)
		}
		last := after
		for _, o := range out.Contents {
			if name, ok := strings.CutPrefix(o.Key, l.prefix); ok && inRepository(name) {
				if err := addRepoBytes(&size, o.Size, true); err != nil {
					return none, err
				}
			}
			last = o.Key
		}
		if !out.IsTruncated {
			return size, nil
		}
		if out.NextContinuationToken != "" && out.NextContinuationToken == token || out.NextContinuationToken == "" && last == after {
			return none, errors.New("the S3 server repeats a page of its listing")
		}
		token, after = out.NextContinuationToken, last
	}
	return none, errTooManyFiles
}

// --- B2 ---

func b2RepoSize(ctx context.Context, repo string, env map[string]string) (domain.RepoSize, error) {
	var none domain.RepoSize
	bucket, root, err := b2Address(repo)
	if err != nil {
		return none, errNoOwnListing
	}
	prefix := ""
	if root != "/" {
		prefix = strings.TrimPrefix(root, "/") + "/"
	}
	b := &b2Bucket{name: bucket, keyID: env["B2_ACCOUNT_ID"], key: env["B2_ACCOUNT_KEY"]}
	s, err := retryStorage(ctx, func() (b2Session, error) { return b.signIn(ctx) })
	if err != nil {
		return none, err
	}
	id, err := retryStorage(ctx, func() (string, error) { return b.find(ctx, s) })
	if err != nil {
		return none, err
	}
	type page struct {
		Files []struct {
			FileName      string `json:"fileName"`
			Action        string `json:"action"`
			ContentLength int64  `json:"contentLength"`
		} `json:"files"`
		NextFileName string `json:"nextFileName"`
		NextFileID   string `json:"nextFileId"`
	}
	var old int64
	size := domain.RepoSize{OldBytes: &old, Method: domain.RepoMeasuredB2Versions}
	// Versions come by name, the newest first: the first one is what the
	// file is now, unless it says that the file is hidden (deleted).
	seen, nextName, nextID := "", "", ""
	for range maxSizePages {
		req := map[string]any{"bucketId": id, "prefix": prefix, "maxFileCount": 1000}
		if nextName != "" {
			req["startFileName"] = nextName
			if nextID != "" {
				req["startFileId"] = nextID
			}
		}
		out, err := retryStorage(ctx, func() (page, error) {
			var p page
			return p, s.call(ctx, "b2_list_file_versions", req, &p)
		})
		if err != nil {
			return none, fmt.Errorf("listing B2 bucket %s: %w", bucket, err)
		}
		if out.Files == nil {
			return none, fmt.Errorf("listing B2 bucket %s: B2 returned no file list", bucket)
		}
		for _, f := range out.Files {
			if f.Action != "upload" && f.Action != "hide" {
				continue // an unfinished upload, or a folder
			}
			newest := f.FileName != seen
			seen = f.FileName
			name, ok := strings.CutPrefix(f.FileName, prefix)
			if f.Action == "hide" || !ok || !inRepository(name) {
				continue
			}
			if err := addRepoBytes(&size, f.ContentLength, newest); err != nil {
				return none, err
			}
		}
		if out.NextFileName == "" {
			return size, nil
		}
		if out.NextFileName == nextName && out.NextFileID == nextID {
			return none, fmt.Errorf("listing B2 bucket %s: B2 repeats a page of its listing", bucket)
		}
		nextName, nextID = out.NextFileName, out.NextFileID
	}
	return none, errTooManyFiles
}

// busyStatus is an answer that says to try again later.
func busyStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// retryStorage asks again when a provider was too busy to answer.
func retryStorage[T any](ctx context.Context, ask func() (T, error)) (T, error) {
	for _, wait := range storageRetryWait {
		out, err := ask()
		var s3 *s3Error
		var b2 *b2Error
		busy := errors.As(err, &s3) && busyStatus(s3.status) || errors.As(err, &b2) && busyStatus(b2.status)
		if !busy {
			return out, err
		}
		select {
		case <-ctx.Done():
			return out, err
		case <-time.After(wait):
		}
	}
	return ask()
}

// --- A share's size ---

// ownFilesystems are those whose used space is what the mount shows. Btrfs
// counts every subvolume and snapshot.
var ownFilesystems = []string{"zfs", "ext4", "ext3", "xfs"}

func (h *LinuxHost) OwnFilesystemUsed(path string) int64 { return OwnFilesystemUsed(path) }

// OwnFilesystemUsed asks the kernel, which any user may: see Host.
func OwnFilesystemUsed(path string) int64 {
	raw, err := os.ReadFile(sourceMountinfoPath)
	if err != nil || !ownFilesystem(string(raw), filepath.Clean(path)) {
		return 0
	}
	return usedSpace.ask(path, func() int64 {
		var st unix.Statfs_t
		if unix.Statfs(path, &st) != nil || st.Blocks < st.Bfree {
			return 0
		}
		return int64(st.Blocks-st.Bfree) * st.Bsize
	}, 2*time.Second)
}

// usedSpace has one question about a path open at a time. A failing disk may
// never answer, and every question it leaves open holds a thread.
var usedSpace questions

type questions struct {
	mu   sync.Mutex
	open map[string]*question
}

type question struct {
	answered chan struct{}
	answer   int64
}

// ask waits up to limit for what look finds, or for what the open question
// about the path does, and returns 0 when nothing came.
func (q *questions) ask(path string, look func() int64, limit time.Duration) int64 {
	q.mu.Lock()
	one, asked := q.open[path]
	if !asked {
		one = &question{answered: make(chan struct{})}
		if q.open == nil {
			q.open = map[string]*question{}
		}
		q.open[path] = one
		go func() {
			one.answer = look()
			q.mu.Lock()
			delete(q.open, path)
			q.mu.Unlock()
			close(one.answered)
		}()
	}
	q.mu.Unlock()
	select {
	case <-one.answered:
		return one.answer
	case <-time.After(limit):
		return 0
	}
}

// ownFilesystem: path is where a whole filesystem is mounted, and nothing
// else is mounted below it.
func ownFilesystem(mountinfo, path string) bool {
	own := false
	for _, m := range parseMountinfo(mountinfo) {
		switch {
		case m.point == path:
			// The last mount on a folder is the one on top.
			own = m.root == "/" && slices.Contains(ownFilesystems, m.fsType)
		case pathUnder(m.point, path):
			return false
		}
	}
	return own && path != "/"
}
