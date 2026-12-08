package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"diskyard/internal/system"
)

// The SSH test: each pull source's ssh, run exactly as a backup run runs
// it (the same program, options and destination, as root with root's
// keys), with a harmless remote command, so a missing key or an unknown
// host key shows up before the night's run.

// timeoutSSHTest bounds one source's test; ssh's own ConnectTimeout is 10
// seconds.
const timeoutSSHTest = 20 * time.Second

// SSHResult is one pull source's test.
type SSHResult struct {
	// Source is the pull as configured, "[user@]host:/path".
	Source string `json:"source"`
	// Host is the ssh destination, "[user@]host".
	Host    string  `json:"host"`
	OK      bool    `json:"ok"`
	Seconds float64 `json:"seconds"`
	// Error says what failed and what to do; "" when OK.
	Error string `json:"error"`
}

// SSHTest is one test of every pull source of a job.
type SSHTest struct {
	Name     string      `json:"name"`
	Results  []SSHResult `json:"results"`
	TestedAt time.Time   `json:"testedAt"`
}

// ErrNoPull is a job without pull sources: there is nothing to test.
var ErrNoPull = errors.New("no pull sources")

// PullSources are the job's pull sources, as configured.
func (j *Job) PullSources() []string {
	var out []string
	for _, s := range j.cfg().Sources {
		if s.Kind() == system.SourcePull {
			out = append(out, s.Pull)
		}
	}
	return out
}

// testSSHArgs is the remote command for one source: for a pick, the same ls
// a run uses to find the newest match; otherwise test -e on the path, which
// reads nothing and changes nothing.
func testSSHArgs(s source) []string {
	if s.Pick == "latest" {
		return lsRemoteArgs(s)
	}
	dest, p := system.SplitPull(s.Pull)
	return append(append([]string{"ssh"}, sshOptions...), "--", dest, "test", "-e", p)
}

// TestSSH tests every pull source at once, each bounded to 20 seconds.
func (j *Job) TestSSH(ctx context.Context) (SSHTest, error) {
	t := SSHTest{Name: j.Entry.Name, Results: []SSHResult{}, TestedAt: j.now().UTC()}
	var srcs []source
	for _, s := range j.sources() {
		if s.Kind() == system.SourcePull {
			srcs = append(srcs, s)
		}
	}
	if len(srcs) == 0 {
		return t, ErrNoPull
	}
	t.Results = make([]SSHResult, len(srcs))
	var wg sync.WaitGroup
	for i, s := range srcs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t.Results[i] = j.testOne(ctx, s)
		}()
	}
	wg.Wait()
	return t, nil
}

func (j *Job) testOne(ctx context.Context, s source) SSHResult {
	dest, p := system.SplitPull(s.Pull)
	r := SSHResult{Source: s.Pull, Host: dest}
	ssh := j.Exec.Path("ssh")
	if ssh == "" {
		r.Error = "ssh is not installed on this host; install the OpenSSH client."
		return r
	}
	argv := testSSHArgs(s)
	var stderr []string
	start := time.Now()
	code, err := j.Exec.Run(ctx, system.JobCommand{Program: ssh, Args: argv[1:], Timeout: timeoutSSHTest,
		Stderr: func(line string) {
			if line = strings.TrimSpace(line); line != "" {
				stderr = keepLast(stderr, line, 8)
			}
		}})
	r.Seconds = float64(time.Since(start).Milliseconds()) / 1000
	switch {
	case err != nil && strings.Contains(err.Error(), "did not finish"):
		r.Error = fmt.Sprintf("%s did not answer within %d seconds; check that it is on and that its SSH port is reachable from this host.", hostOf(dest), int(timeoutSSHTest.Seconds()))
	case err != nil:
		r.Error = upperFirst(err.Error()) + "."
	case code == 0:
		r.OK = true
	default:
		r.Error = classifySSH(dest, p, s.Pick == "latest", code, stderr)
	}
	return r
}

// hostOf is the host of "[user@]host".
func hostOf(dest string) string {
	if i := strings.LastIndex(dest, "@"); i >= 0 {
		return dest[i+1:]
	}
	return dest
}

func userOf(dest string) string {
	if i := strings.LastIndex(dest, "@"); i >= 0 {
		return dest[:i]
	}
	return "root"
}

// classifySSH turns ssh's exit status and last lines into what failed and
// what to do. ssh exits 255 for its own errors; anything else is the
// remote command's status.
func classifySSH(dest, p string, pick bool, code int, stderr []string) string {
	all := strings.ToLower(strings.Join(stderr, "\n"))
	host := hostOf(dest)
	has := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(all, s) {
				return true
			}
		}
		return false
	}
	switch {
	case has("remote host identification has changed", "host key for", "offending"):
		return fmt.Sprintf("The host key of %s has changed since root last connected. If the server was reinstalled, run \"ssh-keygen -R %s\" as root and connect once (\"ssh %s true\") to accept the new key; otherwise find out why first.", host, host, dest)
	case has("host key verification failed", "no ed25519 host key is known", "no rsa host key is known", "no ecdsa host key is known", "host key is known for"):
		return fmt.Sprintf("Root on this host has not accepted the host key of %s yet. Run \"ssh %s true\" once as root, check the fingerprint and answer yes.", host, dest)
	case has("permission denied"):
		return fmt.Sprintf("%s refused root's SSH key. Add root's public key (such as /root/.ssh/id_ed25519.pub; make one with ssh-keygen -t ed25519 if there is none) to ~/.ssh/authorized_keys of %s on %s.", host, userOf(dest), host)
	case has("could not resolve hostname", "name or service not known", "temporary failure in name resolution", "nodename nor servname"):
		return fmt.Sprintf("%s could not be found (DNS); check the name in the job's pull, or use the address.", host)
	case has("connection refused"):
		return fmt.Sprintf("%s refused the connection on its SSH port; check that its SSH server is running.", host)
	case has("connection timed out", "operation timed out", "timed out"):
		return fmt.Sprintf("%s did not answer; check that it is on and that its SSH port is reachable from this host.", host)
	case has("no route to host", "network is unreachable"):
		return fmt.Sprintf("%s cannot be reached from this host (%s); check the network.", host, map[bool]string{true: "no route", false: "network unreachable"}[has("no route to host")])
	case code != 255 && pick:
		return fmt.Sprintf("Signed in to %s, but nothing there matches %s; fix the job's pull, or check that the backups it copies exist.", host, p)
	case code != 255:
		return fmt.Sprintf("Signed in to %s, but %s does not exist there; fix the job's pull.", host, p)
	}
	msg := "no message"
	if len(stderr) > 0 {
		msg = stderr[len(stderr)-1]
	}
	if len(msg) > 200 {
		msg = msg[:200] + "..."
	}
	return fmt.Sprintf("ssh to %s failed (exit status %d): %s", host, code, strings.TrimSuffix(msg, "."))
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

const sshTestFile = "ssh-test.json"

// WriteSSHTest keeps a test for the web service to read.
func WriteSSHTest(dir string, t SSHTest) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	return system.WriteAtomic(filepath.Join(dir, sshTestFile), append(data, '\n'), 0o600)
}

// ReadSSHTest returns the last test kept, nil when there is none.
func ReadSSHTest(dir string) (*SSHTest, error) {
	data, err := os.ReadFile(filepath.Join(dir, sshTestFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read the SSH test: %v", err)
	}
	if len(data) > 1<<20 {
		return nil, errors.New("the SSH test file is larger than 1 MiB")
	}
	var t SSHTest
	if err := json.Unmarshal(data, &t); err != nil {
		return nil, fmt.Errorf("the SSH test file is damaged: %v", err)
	}
	return &t, nil
}

// RemoveSSHTest removes a kept test, so an old one is never read as new.
func RemoveSSHTest(dir string) error {
	err := os.Remove(filepath.Join(dir, sshTestFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
