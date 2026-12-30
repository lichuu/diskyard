package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"diskyard/internal/domain"
)

const (
	sizeKeyID  = "KEYID-0123456789"
	sizeSecret = "SECRET-do-not-show"
)

func s3Creds() domain.RepoCredentials {
	return domain.RepoCredentials{Password: "repo-pass", Env: map[string]string{"AWS_ACCESS_KEY_ID": sizeKeyID, "AWS_SECRET_ACCESS_KEY": sizeSecret}}
}

func noRetryWait(t *testing.T) {
	saved := storageRetryWait
	storageRetryWait = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { storageRetryWait = saved })
}

func measure(t *testing.T, repo string, creds domain.RepoCredentials) (domain.RepoSize, error) {
	t.Helper()
	size, err := NewLinux().MeasureRepository(context.Background(), repo, creds, "")
	if err != nil {
		for _, secret := range []string{sizeKeyID, sizeSecret, "repo-pass", "temporary-token"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("the error shows a credential: %v", err)
			}
		}
	}
	return size, err
}

func wantSize(t *testing.T, got domain.RepoSize, err error, current, old int64, method string) {
	t.Helper()
	if err != nil || got.CurrentBytes != current || got.Method != method || (got.OldBytes == nil) != (old < 0) || got.OldBytes != nil && *got.OldBytes != old {
		t.Fatalf("got %s (%+v), %v; want %d current, %d old by %s", got, got, err, current, old, method)
	}
}

// The example "GET Bucket Lifecycle" in AWS's description of Signature
// Version 4 for Amazon S3: a parameter without a value, as versions is.
func TestS3SignsAParameterWithoutAValue(t *testing.T) {
	b := s3Bucket{region: "us-east-1", keyID: "AKIAIOSFODNN7EXAMPLE", key: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}
	req, _ := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/?lifecycle", nil)
	b.sign(req, "lifecycle=", time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	if got := req.Header.Get("Authorization"); !strings.HasSuffix(got, "Signature=fea454ca298b7da1c68078a5d1bdbfbbe0d65c699e0f91ac7a200a0136783543") {
		t.Fatal(got)
	}
}

// Every version is counted, over several pages: what a delete marker hides
// is old, and what is not the repository's own is left out.
func TestS3VersionsAreAddedUp(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path+"?"+r.URL.RawQuery)
		if r.Method != http.MethodGet || !strings.Contains(r.Header.Get("Authorization"), "Credential="+sizeKeyID+"/") || !strings.Contains(r.Header.Get("Authorization"), "/eu-test-1/s3/") {
			t.Errorf("%s with %q", r.Method, r.Header.Get("Authorization"))
		}
		if r.URL.Query().Get("key-marker") == "" {
			_, _ = io.WriteString(w, `<?xml version="1.0"?><ListVersionsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><IsTruncated>true</IsTruncated>
<NextKeyMarker>nas/r/data/a b</NextKeyMarker><NextVersionIdMarker>v+2</NextVersionIdMarker>
<Version><Key>nas/r/config</Key><IsLatest>true</IsLatest><Size>155</Size></Version>
<Version><Key>nas/r/data/00/aa</Key><IsLatest>true</IsLatest><Size>1000</Size></Version>
<DeleteMarker><Key>nas/r/data/00/bb</Key><IsLatest>true</IsLatest></DeleteMarker>
<Version><Key>nas/r/data/00/bb</Key><IsLatest>false</IsLatest><Size>20000</Size></Version></ListVersionsResult>`)
			return
		}
		_, _ = io.WriteString(w, `<ListVersionsResult><IsTruncated>false</IsTruncated>
<Version><Key>nas/r/index/i</Key><IsLatest>true</IsLatest><Size>5</Size></Version>
<Version><Key>nas/r/index/i</Key><IsLatest>false</IsLatest><Size>7</Size></Version>
<Version><Key>nas/r/second/data/00/cc</Key><IsLatest>true</IsLatest><Size>999999</Size></Version>
<Version><Key>nas/r/notes.txt</Key><IsLatest>true</IsLatest><Size>999999</Size></Version></ListVersionsResult>`)
	}))
	defer srv.Close()
	creds := s3Creds()
	creds.Env["AWS_DEFAULT_REGION"] = "eu-test-1"
	size, err := measure(t, "s3:"+srv.URL+"/bucket/nas/r/", creds)
	wantSize(t, size, err, 1160, 20007, domain.RepoMeasuredS3Versions)
	want := []string{"/bucket?prefix=nas%2Fr%2F&versions=", "/bucket?key-marker=nas%2Fr%2Fdata%2Fa%20b&prefix=nas%2Fr%2F&version-id-marker=v%2B2&versions="}
	if fmt.Sprint(asked) != fmt.Sprint(want) {
		t.Fatalf("asked %q\nwant  %q", asked, want)
	}
}

// Servers without versions, or that refuse them to this key: the plain
// list, by token or by the last key, and old versions unknown.
func TestS3WithoutVersionsIsListedPlainly(t *testing.T) {
	list := func(rest, key string, size int) string {
		return fmt.Sprintf(`<ListBucketResult>%s<Contents><Key>%s</Key><Size>%d</Size></Contents></ListBucketResult>`, rest, key, size)
	}
	for name, versions := range map[string]func(http.ResponseWriter){
		"refused": func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "<Error><Code>AccessDenied</Code></Error>")
		},
		"unknown": func(w http.ResponseWriter) { w.WriteHeader(http.StatusNotImplemented) },
		"ignored": func(w http.ResponseWriter) { _, _ = io.WriteString(w, list("", "data/00/a", 1)) },
		"endless": func(w http.ResponseWriter) {
			_, _ = io.WriteString(w, "<ListVersionsResult><IsTruncated>true</IsTruncated></ListVersionsResult>")
		},
		"repeated": func(w http.ResponseWriter) {
			_, _ = io.WriteString(w, "<ListVersionsResult><IsTruncated>true</IsTruncated><NextKeyMarker>k</NextKeyMarker></ListVersionsResult>")
		},
	} {
		for _, tokens := range []bool{true, false} {
			t.Run(fmt.Sprint(name, tokens), func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					q := r.URL.Query()
					switch {
					case q.Has("versions"):
						versions(w)
					case tokens && q.Get("continuation-token") == "" && !q.Has("marker"):
						_, _ = io.WriteString(w, list("<IsTruncated>true</IsTruncated><NextContinuationToken>t</NextContinuationToken>", "data/00/a", 10))
					case !tokens && q.Get("marker") == "":
						_, _ = io.WriteString(w, list("<IsTruncated>true</IsTruncated>", "data/00/a", 10))
					default:
						_, _ = io.WriteString(w, list("<IsTruncated>false</IsTruncated>", "snapshots/s", 3))
					}
				}))
				defer srv.Close()
				size, err := measure(t, "s3:"+srv.URL+"/bucket", s3Creds())
				wantSize(t, size, err, 13, -1, domain.RepoMeasuredS3List)
			})
		}
	}
}

func TestS3FailuresAreErrorsWithoutCredentials(t *testing.T) {
	noRetryWait(t)
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	defer other.Close()
	for name, c := range map[string]struct {
		answer func(http.ResponseWriter)
		want   string
	}{
		"bad signature": {func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprintf(w, "<Error><Code>SignatureDoesNotMatch</Code><Message>%s signed\nwith %s and repo-pass</Message></Error>", sizeKeyID, sizeSecret)
		}, "SignatureDoesNotMatch"},
		"redirect": {func(w http.ResponseWriter) {
			w.Header().Set("Location", other.URL+"/bucket?versions=")
			w.WriteHeader(http.StatusTemporaryRedirect)
		}, "307"},
		"busy":           {func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) }, "503"},
		"error with 200": {func(w http.ResponseWriter) { _, _ = io.WriteString(w, "<Error><Code>InternalError</Code></Error>") }, "reading the S3 listing"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { c.answer(w) }))
			defer srv.Close()
			if _, err := measure(t, "s3:"+srv.URL+"/bucket/r", s3Creds()); err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "\n") {
				t.Fatalf("got %v, want %q", err, c.want)
			}
		})
	}
	if elsewhere.Load() != 0 {
		t.Error("a redirect to another server was followed")
	}

	t.Run("too slow", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
		defer srv.Close()
		defer close(release)
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		if _, err := NewLinux().MeasureRepository(ctx, "s3:"+srv.URL+"/bucket", s3Creds(), ""); err == nil || time.Since(start) > 5*time.Second {
			t.Fatalf("%v after %s", err, time.Since(start))
		}
	})
	if _, err := measure(t, "s3:https://s3.example.com/bucket", domain.RepoCredentials{}); err == nil {
		t.Error("measured without a key")
	}
}

// A busy server is asked again, and a server that wants another region's
// signature gets it, once.
func TestS3RetriesAndRegion(t *testing.T) {
	noRetryWait(t)
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch n.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		case 2:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "<Error><Code>AuthorizationHeaderMalformed</Code><Region>eu-west-3</Region></Error>")
			return
		}
		if !strings.Contains(r.Header.Get("Authorization"), "/eu-west-3/s3/") {
			t.Error(r.Header.Get("Authorization"))
		}
		_, _ = io.WriteString(w, `<ListVersionsResult><Version><Key>config</Key><IsLatest>true</IsLatest><Size>9</Size></Version></ListVersionsResult>`)
	}))
	defer srv.Close()
	size, err := measure(t, "s3:"+srv.URL+"/bucket", s3Creds())
	wantSize(t, size, err, 9, 0, domain.RepoMeasuredS3Versions)

	for host, want := range map[string]string{
		"s3.us-west-004.backblazeb2.com": "us-west-004", "s3.eu-central-1.amazonaws.com": "eu-central-1", "s3-eu-west-1.amazonaws.com": "eu-west-1",
		"s3.eu-central-2.wasabisys.com": "eu-central-2", "s3.amazonaws.com": "", "minio.example.com": "", "s3.x.backblazeb2.com.example.net": "",
	} {
		got := ""
		if m := s3HostRegionRe.FindStringSubmatch(host); m != nil {
			got = m[1]
		}
		if got != want {
			t.Errorf("%s: region %q, want %q", host, got, want)
		}
	}
}

func TestB2VersionsAreAddedUp(t *testing.T) {
	noRetryWait(t)
	saved, local := b2AuthorizeURL, b2LocalAPI
	t.Cleanup(func() { b2AuthorizeURL, b2LocalAPI = saved, local })
	var srv *httptest.Server
	var asked []map[string]any
	busy, api := true, ""
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "b2_authorize_account"):
			_, _ = fmt.Fprintf(w, `{"accountId":"acc","apiUrl":%q,"authorizationToken":"temporary-token","allowed":{"bucketId":"b1","bucketName":"nas-backups"}}`, api)
		case strings.HasSuffix(r.URL.Path, "b2_list_file_versions") && r.Header.Get("Authorization") == "temporary-token":
			if busy {
				busy = false
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			asked = append(asked, req)
			switch {
			case req["prefix"] == "denied/":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprintf(w, `{"code":"unauthorized","message":"key %s temporary-token repo-pass"}`, sizeSecret)
			case req["prefix"] == "overflow/":
				_, _ = io.WriteString(w, `{"files":[{"fileName":"overflow/config","action":"upload","contentLength":9223372036854775807},{"fileName":"overflow/config","action":"upload","contentLength":1}]}`)
			case req["prefix"] == "null/":
				_, _ = io.WriteString(w, "{}")
			case req["startFileName"] == nil:
				_, _ = io.WriteString(w, `{"files":[{"fileName":"r/config","action":"upload","contentLength":155},
{"fileName":"r/data/00/a","action":"upload","contentLength":1000},{"fileName":"r/data/00/a","action":"upload","contentLength":10},
{"fileName":"r/data/00/b","action":"start","contentLength":0},
{"fileName":"r/data/00/c","action":"hide","contentLength":0}],"nextFileName":"r/data/00/c","nextFileId":"id9"}`)
			default:
				_, _ = io.WriteString(w, `{"files":[{"fileName":"r/data/00/c","action":"upload","contentLength":20000},
{"fileName":"r/other/data/x","action":"upload","contentLength":999999},{"fileName":"r/snapshots/s","action":"upload","contentLength":3}],"nextFileName":null,"nextFileId":null}`)
			}
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()
	api = srv.URL
	b2AuthorizeURL, b2LocalAPI = srv.URL+"/b2api/v2/b2_authorize_account", true
	creds := domain.RepoCredentials{Password: "repo-pass", Env: map[string]string{"B2_ACCOUNT_ID": sizeKeyID, "B2_ACCOUNT_KEY": sizeSecret}}
	size, err := measure(t, "b2:nas-backups:r", creds)
	// c is hidden: its version on the next page is an old one.
	wantSize(t, size, err, 1158, 20010, domain.RepoMeasuredB2Versions)
	if len(asked) != 2 || asked[0]["prefix"] != "r/" || asked[0]["bucketId"] != "b1" || asked[1]["startFileName"] != "r/data/00/c" || asked[1]["startFileId"] != "id9" {
		t.Fatalf("asked %v", asked)
	}
	for _, repo := range []string{"b2:nas-backups:denied", "b2:nas-backups:null", "b2:nas-backups:overflow"} {
		if _, err := measure(t, repo, creds); err == nil {
			t.Errorf("%s was measured", repo)
		}
	}
	// The token goes to B2's own hosts alone.
	api = "https://api.example.com"
	before := len(asked)
	if _, err := measure(t, "b2:nas-backups:r", creds); err == nil || len(asked) != before {
		t.Errorf("used another API address: %v", err)
	}
}

func TestLocalAndProgramSizes(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, n int) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("data/00/a", 1000)
	if _, err := measure(t, dir, domain.RepoCredentials{}); err == nil {
		t.Error("a folder that is no repository was measured")
	}
	write("config", 155)
	write("snapshots/s", 5)
	write("second/data/x", 9999)
	outside := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(outside, make([]byte, 5000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(dir, "index")); err != nil {
		t.Fatal(err)
	}
	size, err := measure(t, "local:"+dir, domain.RepoCredentials{})
	wantSize(t, size, err, 1160, 0, domain.RepoMeasuredFiles)

	tools := fakeTools(t, map[string]string{
		"restic": `echo "$*" > "@DIR@/restic.args"; echo '{"total_size":3091376,"snapshots_count":2}'`,
		"rustic": `echo "$*" > "@DIR@/rustic.args"; echo '{"files":{"repo":[{"tpe":"key","count":1,"size":450},{"tpe":"pack","count":2,"size":3091694}]}}'`,
	})
	size, err = measure(t, "rest:https://backup.example.com/nas", domain.RepoCredentials{Password: "repo-pass"})
	wantSize(t, size, err, 3091376, -1, domain.RepoMeasuredRestic)
	size, err = NewLinux().MeasureRepository(context.Background(), "rclone:offsite:nas", domain.RepoCredentials{Password: "repo-pass"}, "rustic")
	wantSize(t, size, err, 3092144, -1, domain.RepoMeasuredRustic)
	for file, want := range map[string]string{"restic.args": "stats --mode raw-data --json --no-lock", "rustic.args": "repoinfo --only-files --json"} {
		if got := readLines(t, filepath.Join(tools, file))[0]; !strings.HasSuffix(got, want) {
			t.Errorf("%s: %q", file, got)
		}
	}
	fakeTools(t, map[string]string{"restic": `echo '{}'`})
	if _, err := measure(t, "rest:https://backup.example.com/nas", domain.RepoCredentials{Password: "repo-pass"}); err == nil {
		t.Error("an answer without a size was taken for one")
	}
}

func TestResticSaysWhatABackupAdded(t *testing.T) {
	for out, want := range map[string]int64{
		"Added to the repository: 4.091 MiB (2.948 MiB stored)\n":       3091202,
		"Added to the repository: 0 B   (0 B   stored)\n":               0,
		"Added to the repo: 1.500 KiB\n":                                1536,
		"Added to the repository: 1.000 GiB (512.000 MiB stored)":       512 << 20,
		"/srv/Added to the repository: 9 B\nprocessed 2 files, 4 MiB\n": -1,
	} {
		var log strings.Builder
		a := &resticAdded{w: &log}
		for _, c := range []byte("Files: 2 new\n" + strings.Repeat("x", 500) + "\n" + out) {
			_, _ = a.Write([]byte{c})
		}
		got := a.bytes()
		if (got == nil) != (want < 0) || got != nil && *got != want {
			t.Errorf("%q: %v, want %d", out, got, want)
		}
		if !strings.HasSuffix(log.String(), out) {
			t.Errorf("the log lost %q", out)
		}
	}
}

func TestOwnFilesystem(t *testing.T) {
	const mounts = `21 1 8:1 / / rw - ext4 /dev/sda1 rw
30 21 0:30 / /srv/media rw - zfs tank/media rw
31 21 0:31 / /srv/docs rw - zfs tank/docs rw
32 31 0:32 / /srv/docs/old rw - zfs tank/docs/old rw
33 21 8:1 /data/pics /srv/pics rw - ext4 /dev/sda1 rw
34 21 0:34 /@photos /srv/photos rw - btrfs /dev/sdb rw
35 21 8:3 / /srv/video rw - xfs /dev/sdc1 rw`
	for path, want := range map[string]bool{
		"/srv/media": true, "/srv/video": true, "/srv/docs": false, "/srv/docs/old": true,
		"/srv/pics": false, "/srv/photos": false, "/srv/media/films": false, "/": false,
	} {
		if got := ownFilesystem(mounts, path); got != want {
			t.Errorf("%s: %v", path, got)
		}
	}
}

func TestRepositorySizeRejectsImpossibleTotals(t *testing.T) {
	for _, reply := range []string{
		`<ListVersionsResult><Version><Key>config</Key><Size>9223372036854775807</Size></Version><Version><Key>data/a</Key><Size>1</Size></Version></ListVersionsResult>`,
		`<ListBucketResult><Contents><Key>config</Key><Size>-1</Size></Contents></ListBucketResult>`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, reply)
		}))
		size, err := measure(t, "s3:"+srv.URL+"/bucket", s3Creds())
		srv.Close()
		if err == nil {
			t.Errorf("accepted %s for %s", size, reply)
		}
	}
	if size, err := parseRusticRepoSize([]byte(`{"files":{"repo":[{"size":9223372036854775807},{"size":1}]}}`)); err == nil {
		t.Errorf("accepted %s from Rustic", size)
	}
}
