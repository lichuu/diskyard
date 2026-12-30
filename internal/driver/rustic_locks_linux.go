package driver

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Rustic neither takes nor respects the locks restic keeps in a repository.
// Diskyard's own runs on one repository wait for each other in the agent;
// before Rustic writes, Diskyard also looks for the lock of a restic that
// somebody else runs, on this machine or another, and waits for it to go.
//
// restic keeps a lock as a file in the repository's locks folder and writes
// it anew, under a new name, every five minutes. A lock older than half an
// hour is stale to restic itself. The names and times can be listed without
// restic, so this works where only Rustic is installed.

// repoLock is one lock file in a repository.
type repoLock struct {
	name string
	at   time.Time // zero when the storage gives no time
}

// lockLister lists a repository's lock files.
type lockLister func(ctx context.Context) ([]repoLock, error)

var (
	// resticLockStale is the age at which restic itself ignores a lock.
	resticLockStale = 30 * time.Minute
	// resticLockWait is how long a run waits for restic to finish: longer
	// than resticLockStale, so a crashed restic's lock never ends a run.
	resticLockWait = 35 * time.Minute
	resticLockPoll = 10 * time.Second
	// resticUnlockEvery is how often a waiting run has restic clear locks.
	resticUnlockEvery = 5 * time.Minute

	resticLockNameRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ReadyToWrite returns once no restic holds a lock in the repository, or
// fails when one still does after resticLockWait.
func (r *rusticRepo) ReadyToWrite(ctx context.Context, logOut io.Writer) error {
	start := time.Now()
	seen := map[string]time.Time{}
	var unlocked time.Time
	told := ""
	for {
		live, err := r.liveLocks(ctx, seen)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("rustic ignores restic's locks, so Diskyard looks for them first, and that failed: %w", errors.New(r.sess.mask(err.Error())))
		}
		if len(live) == 0 {
			return nil
		}
		if unlocked.IsZero() || time.Since(unlocked) >= resticUnlockEvery {
			// With restic here, a lock whose process is gone goes at once.
			first := unlocked.IsZero()
			unlocked = time.Now()
			if r.resticUnlock(ctx, logOut) && first {
				continue
			}
		}
		name := live[0].name[:8]
		if time.Since(start) >= resticLockWait {
			return fmt.Errorf("a restic process outside this run has held the repository for %s (lock %s); rustic does not respect restic's locks, so nothing more was written. "+
				"Try again when restic has ended. If none is running, remove the lock with: restic unlock", resticLockWait, name)
		}
		if told == "" {
			_, _ = fmt.Fprintf(logOut, "Waiting for a restic process that is using the repository (lock %s)\n", name)
			told = name
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(resticLockPoll):
		}
	}
}

// liveLocks lists the locks that are not stale. seen holds when each was
// first met: one that stays for resticLockStale is stale too, whatever its
// time says, since a live restic would have replaced it. That covers
// storage without file times and clocks that are off.
func (r *rusticRepo) liveLocks(ctx context.Context, seen map[string]time.Time) ([]repoLock, error) {
	all, err := r.listLocks(ctx)
	if err != nil {
		return nil, err
	}
	var live []repoLock
	for _, l := range all {
		if !resticLockNameRe.MatchString(l.name) {
			continue
		}
		first, ok := seen[l.name]
		if !ok {
			first = time.Now()
			seen[l.name] = first
		}
		if time.Since(first) >= resticLockStale || (!l.at.IsZero() && time.Since(l.at) >= resticLockStale) {
			continue
		}
		live = append(live, l)
	}
	return live, nil
}

// resticUnlock runs `restic unlock` where restic is installed, which
// removes the locks of processes that are gone and leaves the others.
func (r *rusticRepo) resticUnlock(ctx context.Context, logOut io.Writer) bool {
	rr, err := resticEngine{}.Open(r.repo, r.creds)
	if err != nil {
		return false
	}
	defer rr.Close()
	return rr.ReadyToWrite(ctx, logOut) == nil
}

func localLocks(repo string) lockLister {
	return func(context.Context) ([]repoLock, error) {
		entries, err := os.ReadDir(filepath.Join(repo, "locks"))
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil // not a repository: Rustic says so
		}
		if err != nil {
			return nil, err
		}
		var locks []repoLock
		for _, e := range entries {
			if !resticLockNameRe.MatchString(e.Name()) {
				continue
			}
			fi, err := e.Info()
			if errors.Is(err, fs.ErrNotExist) {
				continue // released during the listing
			}
			if err != nil {
				return nil, err
			}
			locks = append(locks, repoLock{e.Name(), fi.ModTime()})
		}
		return locks, nil
	}
}

// rcloneLocks lists the locks of target, <remote>:<path>, a remote of the
// config file conf that may need the variables env.
func rcloneLocks(target, conf string, env []string, mask func(string) string) lockLister {
	dir := target + "/locks"
	if strings.HasSuffix(target, ":") || strings.HasSuffix(target, "/") {
		dir = target + "locks"
	}
	return func(ctx context.Context) ([]repoLock, error) {
		p := findTool("rclone")
		if p == "" {
			return nil, errors.New("rclone is not installed")
		}
		cmd := stopGently(exec.CommandContext(ctx, p, "lsjson", "--config", conf, "--files-only", "--no-mimetype", "--", dir))
		cmd.Env = append(backupToolBaseEnv(), env...)
		stdout := &cappedBuffer{max: maxBackupToolOutput}
		var stderr tailBuffer
		cmd.Stdout, cmd.Stderr = stdout, &stderr
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) && ee.ExitCode() == 3 {
				return nil, nil // rclone: directory not found
			}
			return nil, fmt.Errorf("rclone lsjson: %w: %s", err, stderr.masked(mask))
		}
		if stdout.overflow {
			return nil, errors.New("rclone lock listing exceeded the output limit")
		}
		var files []struct {
			Name    string
			ModTime string
		}
		if err := json.Unmarshal(stdout.Bytes(), &files); err != nil {
			return nil, fmt.Errorf("reading rclone's listing: %w", err)
		}
		if files == nil {
			return nil, errors.New("rclone returned a null lock listing")
		}
		var locks []repoLock
		for _, f := range files {
			if f.Name == "" {
				return nil, errors.New("rclone returned a lock entry without a name")
			}
			at, _ := time.Parse(time.RFC3339Nano, f.ModTime)
			if at.Year() < 2001 {
				at = time.Time{} // rclone's stand-in for storage without times
			}
			locks = append(locks, repoLock{f.Name, at})
		}
		return locks, nil
	}
}

// maxLockPages bounds a listing: a thousand locks a page.
const maxLockPages = 20

func (b *b2Bucket) locks(root string) lockLister {
	prefix := strings.TrimPrefix(path.Join(root, "locks")+"/", "/")
	return func(ctx context.Context) ([]repoLock, error) {
		s, err := b.signIn(ctx)
		if err != nil {
			return nil, err
		}
		id, err := b.find(ctx, s)
		if err != nil {
			return nil, err
		}
		var locks []repoLock
		next := ""
		for range maxLockPages {
			var out struct {
				Files []struct {
					FileName        string `json:"fileName"`
					UploadTimestamp int64  `json:"uploadTimestamp"`
				} `json:"files"`
				NextFileName string `json:"nextFileName"`
			}
			req := map[string]any{"bucketId": id, "prefix": prefix, "maxFileCount": 1000}
			if next != "" {
				req["startFileName"] = next
			}
			if err := s.call(ctx, "b2_list_file_names", req, &out); err != nil {
				return nil, err
			}
			if out.Files == nil {
				return nil, errors.New("B2 returned no file list for repository locks")
			}
			for _, f := range out.Files {
				if f.FileName == "" {
					return nil, errors.New("B2 returned a lock entry without a file name")
				}
				l := repoLock{name: path.Base(f.FileName)}
				if f.UploadTimestamp > 0 {
					l.at = time.UnixMilli(f.UploadTimestamp)
				}
				locks = append(locks, l)
			}
			if next = out.NextFileName; next == "" {
				return locks, nil
			}
		}
		return nil, errors.New("the repository holds too many locks to list")
	}
}

// storageCallTimeout bounds one request to a storage provider, and
// maxStorageAnswer what is read of the answer: a listing of a thousand
// files is under a megabyte.
var storageCallTimeout = 30 * time.Second

const maxStorageAnswer = 8 << 20

// s3Bucket is a bucket and the key to it, for the S3 requests Diskyard
// makes itself: listings. The address has the bucket in its path, as Rustic uses it.
type s3Bucket struct {
	endpoint, bucket, region, keyID, key string
}

func (b s3Bucket) locks(root string) lockLister {
	prefix := strings.TrimPrefix(path.Join(root, "locks")+"/", "/")
	return func(ctx context.Context) ([]repoLock, error) {
		var locks []repoLock
		next := ""
		for range maxLockPages {
			q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
			if next != "" {
				q.Set("continuation-token", next)
			}
			data, err := b.get(ctx, q, time.Now())
			if err != nil {
				return nil, err
			}
			var out struct {
				XMLName  xml.Name `xml:"ListBucketResult"`
				Contents []struct {
					Key          string
					LastModified time.Time
				}
				IsTruncated           bool
				NextContinuationToken string
			}
			if err := xml.Unmarshal(data, &out); err != nil {
				return nil, fmt.Errorf("reading the S3 listing: %w", err)
			}
			for _, o := range out.Contents {
				if o.Key == "" {
					return nil, errors.New("S3 returned a lock entry without a key")
				}
				locks = append(locks, repoLock{path.Base(o.Key), o.LastModified})
			}
			if !out.IsTruncated {
				return locks, nil
			}
			if next = out.NextContinuationToken; next == "" {
				return nil, errors.New("S3 truncated the lock listing without a continuation token")
			}
		}
		return nil, errors.New("the repository holds too many locks to list")
	}
}

// s3Error is an answer other than 200.
type s3Error struct {
	bucket        string
	status        int
	code, message string
	region        string // where the server says the bucket is
}

func (e *s3Error) Error() string {
	return strings.TrimSpace(fmt.Sprintf("listing the S3 bucket %s: %d %s %s", e.bucket, e.status, e.code, e.message))
}

// get sends a signed GET for the bucket with the query q. It follows no
// redirect: the server it leads to would get a signed request.
func (b s3Bucket) get(ctx context.Context, q url.Values, now time.Time) ([]byte, error) {
	// Signing wants a space as %20.
	query := strings.ReplaceAll(q.Encode(), "+", "%20")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.endpoint+"/"+b.bucket+"?"+query, nil)
	if err != nil {
		return nil, err
	}
	b.sign(req, query, now)
	client := &http.Client{Timeout: storageCallTimeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("listing the S3 bucket %s: %w", b.bucket, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxStorageAnswer))
	if err != nil {
		return nil, fmt.Errorf("listing the S3 bucket %s: %w", b.bucket, err)
	}
	if resp.StatusCode != http.StatusOK {
		var e struct{ Code, Message, Region string }
		_ = xml.NewDecoder(bytes.NewReader(data)).Decode(&e)
		return nil, &s3Error{bucket: b.bucket, status: resp.StatusCode, code: e.Code, message: strings.TrimSpace(e.Message),
			region: cmp.Or(resp.Header.Get("X-Amz-Bucket-Region"), e.Region)}
	}
	return data, nil
}

// sign adds AWS Signature Version 4 to a GET without a body.
func (b s3Bucket) sign(req *http.Request, query string, now time.Time) {
	mac := func(key []byte, s string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(s))
		return h.Sum(nil)
	}
	sum := func(s string) string {
		h := sha256.Sum256([]byte(s))
		return hex.EncodeToString(h[:])
	}
	stamp := now.UTC().Format("20060102T150405Z")
	day, empty := stamp[:8], sum("")
	const signed = "host;x-amz-content-sha256;x-amz-date"
	canonical := strings.Join([]string{req.Method, req.URL.EscapedPath(), query,
		"host:" + req.URL.Host, "x-amz-content-sha256:" + empty, "x-amz-date:" + stamp, "", signed, empty}, "\n")
	scope := day + "/" + b.region + "/s3/aws4_request"
	toSign := strings.Join([]string{"AWS4-HMAC-SHA256", stamp, scope, sum(canonical)}, "\n")
	key := mac(mac(mac(mac([]byte("AWS4"+b.key), day), b.region), "s3"), "aws4_request")
	req.Header.Set("X-Amz-Date", stamp)
	req.Header.Set("X-Amz-Content-Sha256", empty)
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		b.keyID, scope, signed, hex.EncodeToString(mac(key, toSign))))
}
