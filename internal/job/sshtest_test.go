package job

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"diskyard/internal/system"
)

// sshExec answers ssh with the stderr and status set per destination.
type sshExec struct {
	mu     sync.Mutex
	calls  []string
	answer map[string]struct {
		code   int
		stderr string
	}
}

func (s *sshExec) Path(tool string) string { return "/usr/bin/" + tool }

func (s *sshExec) Run(_ context.Context, c system.JobCommand) (int, error) {
	line := strings.Join(append([]string{filepath.Base(c.Program)}, c.Args...), " ")
	s.mu.Lock()
	s.calls = append(s.calls, line)
	s.mu.Unlock()
	for dest, a := range s.answer {
		if strings.Contains(line, " -- "+dest+" ") {
			for _, l := range strings.Split(a.stderr, "\n") {
				c.Stderr(l)
			}
			return a.code, nil
		}
	}
	return 0, nil
}

func TestTestSSH(t *testing.T) {
	f := newFakeExec()
	j := testJob(t, f)
	j.cfg().Sources = append(j.cfg().Sources,
		system.JobSource{Pull: "pve.example.com:/var/lib/vz/dump/vzdump-*.zst", Pick: "latest", Into: "/srv/dumps"},
		system.JobSource{Pull: "root@gone.example.com:/etc/", Into: "/srv/gone"})
	ex := &sshExec{answer: map[string]struct {
		code   int
		stderr string
	}{"root@gone.example.com": {255, "No ED25519 host key is known for gone.example.com and you have requested strict checking.\nHost key verification failed."}}}
	j.Exec = ex
	got, err := j.TestSSH(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Results) != 3 || got.Name != "nightly" || !got.TestedAt.Equal(fixedTime) {
		t.Fatalf("%+v", got)
	}
	if r := got.Results[0]; !r.OK || r.Source != "backup@router.example.com:/etc/config" || r.Host != "backup@router.example.com" || r.Error != "" {
		t.Errorf("first %+v", r)
	}
	if r := got.Results[2]; r.OK || !strings.Contains(r.Error, `hasn't accepted the host key of gone.example.com yet. Run "ssh root@gone.example.com true"`) {
		t.Errorf("third %+v", r)
	}
	want := map[string]bool{
		"ssh -o BatchMode=yes -o ConnectTimeout=10 -- backup@router.example.com test -e /etc/config":            true,
		"ssh -o BatchMode=yes -o ConnectTimeout=10 -- pve.example.com ls -1dp -- /var/lib/vz/dump/vzdump-*.zst": true,
		"ssh -o BatchMode=yes -o ConnectTimeout=10 -- root@gone.example.com test -e /etc/":                      true,
	}
	for _, c := range ex.calls {
		if !want[c] {
			t.Errorf("unexpected command %q", c)
		}
		delete(want, c)
	}
	if len(want) != 0 {
		t.Errorf("not run: %v", want)
	}

	j.cfg().Sources = j.cfg().Sources[:2]
	if _, err := j.TestSSH(context.Background()); err != ErrNoPull {
		t.Errorf("no pull sources: %v", err)
	}
}

func TestClassifySSH(t *testing.T) {
	for _, tt := range []struct {
		code   int
		stderr string
		pick   bool
		want   string
	}{
		{255, "@@@@@@@@@@@\n@    WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!     @\nHost key verification failed.", false, `ssh-keygen -R h.example.com`},
		{255, "Host key verification failed.", false, "hasn't accepted the host key of h.example.com"},
		{255, "u@h.example.com: Permission denied (publickey,password).", false, "refused root's SSH key. Add root's public key"},
		{255, "ssh: Could not resolve hostname h.example.com: Name or service not known", false, "Couldn't find h.example.com (DNS)"},
		{255, "ssh: connect to host h.example.com port 22: Connection refused", false, "refused the connection on its SSH port"},
		{255, "ssh: connect to host h.example.com port 22: Connection timed out", false, "didn't answer"},
		{255, "ssh: connect to host h.example.com port 22: No route to host", false, "no route"},
		{255, "ssh: connect to host h.example.com port 22: Network is unreachable", false, "network unreachable"},
		{1, "", false, "Signed in to h.example.com, but /data doesn't exist there"},
		{2, "ls: cannot access '/data': No such file or directory", true, "nothing there matches /data"},
		{255, "kex_exchange_identification: read: Connection reset by peer", false, "ssh to h.example.com failed (exit status 255): kex_exchange_identification"},
	} {
		got := classifySSH("u@h.example.com", "/data", tt.pick, tt.code, strings.Split(tt.stderr, "\n"))
		if !strings.Contains(got, tt.want) {
			t.Errorf("%q: %q, want %q", tt.stderr, got, tt.want)
		}
	}
}

func TestSSHTestFile(t *testing.T) {
	dir := t.TempDir()
	if got, err := ReadSSHTest(dir); got != nil || err != nil {
		t.Fatalf("none: %v %v", got, err)
	}
	in := SSHTest{Name: "x", Results: []SSHResult{{Source: "h:/a", Host: "h", OK: true, Seconds: 0.5}}, TestedAt: fixedTime}
	if err := WriteSSHTest(dir, in); err != nil {
		t.Fatal(err)
	}
	got, err := ReadSSHTest(dir)
	if err != nil || got.Name != "x" || len(got.Results) != 1 || !got.TestedAt.Equal(fixedTime) {
		t.Fatalf("%+v %v", got, err)
	}
	if err := RemoveSSHTest(dir); err != nil {
		t.Fatal(err)
	}
	if got, _ := ReadSSHTest(dir); got != nil {
		t.Error("not removed")
	}
}
