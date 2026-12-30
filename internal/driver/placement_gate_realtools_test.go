//go:build realtools

package driver

// The exclusive-access gate on a real machine: a real mergerfs view over two
// filesystems mounted by systemd from its fstab line, a real Samba share and
// a real NFS v4.2 export of it, and a local process, a CIFS client and an NFS
// client each holding a file open and writing. Run it only as root in the
// Debian 13 test VM with test/placement_gate_realtools.sh, which mounts two
// spare disks, starts Samba and nfsd, mounts the clients and puts everything
// back afterwards. It needs DYGATE_PRIMARY and DYGATE_SECONDARY (folders on
// the two disks) and DYGATE_STATE (an empty state directory).

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

const (
	gtClient = "/srv/dygate-view"
	gtRuleID = "dygate1"
	gtAlias  = "/mnt/dygate-alias"
	gtNFS    = "/mnt/dygate-nfs"
	gtCIFS   = "/mnt/dygate-cifs"
	gtShare  = "dygate"
	gateKiB  = 1024
)

func gtSh(t *testing.T, cmd string) string {
	t.Helper()
	out, err := exec.Command("sh", "-c", cmd).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", cmd, err, out)
	}
	return string(out)
}

// gtTry runs cmd with a hard limit; a command still blocked after it is
// killed and counted as blocked.
func gtTry(cmd string) (ok bool, out string) {
	b, err := exec.Command("timeout", "-s", "KILL", "20", "sh", "-c", cmd).CombinedOutput()
	return err == nil, strings.TrimSpace(string(b))
}

// gateHolder is a separate process holding one file open: a client's writer.
type gateHolder struct {
	name string
	cmd  *exec.Cmd
	in   io.WriteCloser
	out  *bufio.Scanner
}

func startGateHolder(t *testing.T, name, path string) *gateHolder {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run", "^TestGateHelperHolder$")
	cmd.Env = append(os.Environ(), "DYGATE_HOLD="+path)
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h := &gateHolder{name: name, cmd: cmd, in: in, out: bufio.NewScanner(out)}
	h.do(t, "open")
	t.Cleanup(func() { _ = h.in.Close(); _ = h.cmd.Wait() })
	return h
}

// do sends one command and waits for "ok".
func (h *gateHolder) do(t *testing.T, cmd string) {
	t.Helper()
	fmt.Fprintln(h.in, cmd)
	done := make(chan string, 1)
	go func() {
		for h.out.Scan() {
			if l := h.out.Text(); l == "ok" || strings.HasPrefix(l, "ERR") {
				done <- l
				return
			}
		}
		done <- "ERR gateHolder ended"
	}()
	select {
	case l := <-done:
		if l != "ok" {
			t.Fatalf("%s writer, %q: %s", h.name, cmd, l)
		}
	case <-time.After(90 * time.Second):
		t.Fatalf("%s writer, %q: no answer in 90s", h.name, cmd)
	}
}

// TestGateHelperHolder is the writer process: "open", "write OFFSET KIB
// CHAR" (pwrite and fsync), "close".
func TestGateHelperHolder(t *testing.T) {
	path := os.Getenv("DYGATE_HOLD")
	if path == "" {
		t.Skip("helper process only")
	}
	var f *os.File
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		fl := strings.Fields(in.Text())
		var err error
		switch fl[0] {
		case "open":
			f, err = os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o666)
		case "write":
			off, _ := strconv.Atoi(fl[1])
			n, _ := strconv.Atoi(fl[2])
			if _, err = f.WriteAt(bytes.Repeat([]byte(fl[3]), n*gateKiB), int64(off*gateKiB)); err == nil {
				err = f.Sync()
			}
		case "close":
			err = f.Close()
		}
		if err != nil {
			fmt.Println("ERR", err)
		} else {
			fmt.Println("ok")
		}
	}
}

// TestGateHelperCrash acquires the window and waits to be killed: an agent
// that dies holding it.
func TestGateHelperCrash(t *testing.T) {
	if os.Getenv("DYGATE_CRASH") == "" {
		t.Skip("helper process only")
	}
	env := newGateRealEnv(t, false)
	held, err := env.gate.acquire(context.Background(), env.target, env.approval(true))
	if err != nil {
		t.Fatal(err)
	}
	_ = held
	fmt.Println("held")
	time.Sleep(10 * time.Minute)
}

type gateRealEnv struct {
	h        *LinuxHost
	gate     *placementGate
	target   PlacementGateTarget
	branches []string
	cfg      domain.SystemConfig
}

func (e gateRealEnv) approval(v3 bool) PlacementGateApproval {
	return PlacementGateApproval{RuleID: gtRuleID, ClientPath: gtClient, Shares: []string{gtShare},
		DisconnectClients: true, StopNFSv3Exports: v3, ApprovedBy: "realtools", ApprovedAt: time.Now()}
}

func newGateRealEnv(t *testing.T, setup bool) gateRealEnv {
	t.Helper()
	primary, secondary, state := os.Getenv("DYGATE_PRIMARY"), os.Getenv("DYGATE_SECONDARY"), os.Getenv("DYGATE_STATE")
	if primary == "" || secondary == "" || state == "" {
		t.Skip("DYGATE_PRIMARY, DYGATE_SECONDARY and DYGATE_STATE must be set (test/placement_gate_realtools.sh)")
	}
	rule := domain.PlacementRule{ClientPath: gtClient,
		Primary:   domain.PlacementTier{Directories: []string{primary}, ReserveBytes: 16 << 20},
		Secondary: &domain.PlacementTier{Directories: []string{secondary}, ReserveBytes: 16 << 20},
		Direction: "to_secondary"}
	cfg := domain.SystemConfig{ShareRoots: []string{"/srv"}, SambaMain: "/etc/samba/smb.conf",
		SambaInclude: "/etc/samba/dygate.conf", NFSExports: "/etc/exports.d/dygate.exports"}
	shares := []domain.Share{{ID: "sh_dygate", Name: gtShare, Path: gtClient,
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
		NFS: domain.NFSConfig{Enabled: true, FSID: 4711, Clients: []domain.NFSClient{{Host: "127.0.0.1", Squash: domain.SquashNone}}}}}
	if os.Getenv("DYGATE_POOL") != "" {
		// The pool over both whole disks has a share and an export of its
		// own (placement_gate_pool_realtools_test.go).
		cfg.ShareRoots = append(cfg.ShareRoots, "/mnt")
		shares = append(shares, domain.Share{ID: "sh_dygatepool", Name: gtPoolShare, Path: gtPool,
			SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
			NFS: domain.NFSConfig{Enabled: true, FSID: 4712, Clients: []domain.NFSClient{{Host: "127.0.0.1", Squash: domain.SquashNone}}}})
	}
	h := NewLinux()
	if setup {
		mounts, _ := os.ReadFile("/proc/mounts")
		view, err := placementViewFor(rule, gtRuleID, "mergerfs v2.40.2", string(mounts))
		if err != nil {
			t.Fatal(err)
		}
		gtSh(t, "mkdir -p "+gtClient+" && printf '%s\\n' '"+view.fstabLine()+"' >> /etc/fstab && systemctl daemon-reload && systemctl start '"+view.mountUnit()+"'")
		gtSh(t, "chmod 0777 "+primary+" "+secondary)
		// The pool is mounted, and its share published, by its own test.
		if _, err := h.ApplyShares(context.Background(), cfg, shares[:1]); err != nil {
			t.Fatal(err)
		}
	}
	h.UseStateDir(state)
	g := h.placementGate()
	g.drain = 15 * time.Second
	return gateRealEnv{h: h, gate: g, cfg: cfg, branches: []string{primary, secondary},
		target: PlacementGateTarget{Rule: PlacementActivationRecord{ID: gtRuleID, State: "active", Rule: rule}, Config: cfg, Shares: shares}}
}

// asBefore checks the view serves its branches and the share is published.
func (e gateRealEnv) asBefore(t *testing.T, smbBefore, nfsBefore string) {
	t.Helper()
	if err := verifyPlacementView(domain.StorageStep{File: gtClient, Text: placementFSNamePrefix + gtRuleID,
		NewText: e.branches[0] + "=RW:" + e.branches[1] + "=RW"}); err != nil {
		t.Errorf("view: %v", err)
	}
	if b, _ := os.ReadFile(e.cfg.SambaInclude); string(b) != smbBefore {
		t.Errorf("Samba include changed:\n%s", b)
	}
	if b, _ := os.ReadFile(e.cfg.NFSExports); string(b) != nfsBefore {
		t.Errorf("exports changed:\n%s", b)
	}
	if !strings.Contains(gtSh(t, "testparm -s 2>/dev/null"), "["+gtShare+"]") {
		t.Error("Samba does not serve the share")
	}
	if !strings.Contains(gtSh(t, "exportfs -s"), gtClient) {
		t.Error("nfsd does not export the view")
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("DYGATE_STATE"), placementGateFile)); !os.IsNotExist(err) {
		t.Errorf("window record still there: %v", err)
	}
}

// onBranch checks a file by name on the authoritative (primary) branch and
// that no other branch has it.
func (e gateRealEnv) onBranch(t *testing.T, name string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(e.branches[0], name))
	if err != nil {
		t.Fatalf("%s on the primary branch: %v", name, err)
	}
	gs, ws := sha256.Sum256(got), sha256.Sum256(want)
	if len(got) != len(want) || gs != ws {
		t.Errorf("%s: %d bytes sha256 %s, want %d bytes sha256 %s", name, len(got), hex.EncodeToString(gs[:8]), len(want), hex.EncodeToString(ws[:8]))
	} else {
		t.Logf("%s on %s: %d KiB, sha256 %s, as written", name, e.branches[0], len(got)/gateKiB, hex.EncodeToString(gs[:]))
	}
	if _, err := os.Stat(filepath.Join(e.branches[1], name)); err == nil {
		t.Errorf("%s is on the secondary branch too", name)
	}
}

// gtNFSStates logs the NFSv4 state nfsd holds and says whether any of it is
// a delegation.
func gtNFSStates(t *testing.T, when string) bool {
	t.Helper()
	_, out := gtTry("cat /proc/fs/nfsd/clients/*/states 2>/dev/null")
	t.Logf("NFSv4 states %s:\n%s", when, orNone(out, "(none)"))
	return strings.Contains(out, "type: deleg")
}

// gtDelegated says whether nfsd names a delegation on a file called name.
// A states line names the file by its last two components.
func gtDelegated(name string) bool {
	_, out := gtTry("cat /proc/fs/nfsd/clients/*/states 2>/dev/null")
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "type: deleg,") && (strings.Contains(l, `/`+name+`"`) || strings.Contains(l, `"`+name+`"`)) {
			return true
		}
	}
	return false
}

// gtCloseOverNFS has an NFS client read ("read", the file written in
// localDir first) or write ("wrote") a file in nfsDir and close it, until
// nfsd has kept the client a delegation on it, and returns that file's
// name. Each try uses a new name (nfsd will not delegate a file it recalled
// within the last minute or so), and a client whose callback channel is not
// up yet, just after a mount or an export change, gets none, so it tries for
// up to about 90 seconds. The writer opens the file read-write: some kernels
// delegate writes only for such opens. A try that got no delegation is
// removed again through localDir.
func gtCloseOverNFS(t *testing.T, how, localDir, nfsDir, prefix string) string {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for i := 1; ; i++ {
		name := fmt.Sprintf("%s-%d.txt", prefix, i)
		local, nfs := filepath.Join(localDir, name), filepath.Join(nfsDir, name)
		if how == "read" {
			if err := os.WriteFile(local, []byte("read\n"), 0o666); err != nil {
				t.Fatal(err)
			}
			gtSh(t, "cat "+nfs+" >/dev/null")
		} else {
			gtSh(t, "echo wrote 1<> "+nfs)
		}
		for j := 0; j < 3 && !gtDelegated(name); j++ {
			time.Sleep(time.Second)
		}
		if gtDelegated(name) {
			gtNFSStates(t, fmt.Sprintf("after the client %s and closed %s (try %d)", how, name, i))
			return name
		}
		t.Logf("try %d: nfsd kept no delegation on %s", i, name)
		if err := os.Remove(local); err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			gtNFSStates(t, "at the last try")
			t.Fatalf("nfsd kept the client no delegation on a file it %s and closed in %d tries over 90 s, so the recall cannot be tested", how, i)
		}
		time.Sleep(10 * time.Second)
	}
}

// gtDelegationGone checks, with the window held, that the delegation on
// name was recalled.
func gtDelegationGone(t *testing.T, name string) {
	t.Helper()
	if gtDelegated(name) {
		t.Errorf("the delegation on %s is still there with the window held", name)
	} else {
		t.Logf("the delegation on %s was recalled", name)
	}
}

// gtEmptyBranch removes every file on branch. A file an NFS client holds a
// delegation on stays open in the mount it was taken through, the view or
// the pool; removed on the branch it would stay open there, unlinked, with
// no path left to recall the delegation by, and keep every window shut. So
// the delegations on the files of both branches are recalled first, through
// the view and every pool over the disks (the closing run's own recall),
// and the files removed through the view (which recalls any on the view's
// file once more). Then it waits until mergerfs holds nothing open under
// the branches.
func gtEmptyBranch(t *testing.T, e gateRealEnv, branch string) {
	t.Helper()
	var files []placementBranchFile
	for _, b := range e.branches { // the wait below is for both
		_ = filepath.WalkDir(b, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				rel, _ := filepath.Rel(b, p)
				files = append(files, placementBranchFile{b, rel})
			}
			return nil
		})
	}
	if e.gate.recallIdle(context.Background(), e.target, files) {
		t.Logf("recalled delegations before emptying %s", branch)
	}
	gtSh(t, "cd "+branch+" && find . -mindepth 1 ! -type d -print0 | (cd "+gtClient+" && xargs -0r rm -f --) && find "+branch+" -mindepth 1 -depth -type d -delete")
	start := time.Now()
	for {
		r, err := NewAccessObserver().CheckExclusiveAccess(context.Background(), e.branches)
		if err != nil {
			t.Fatal(err)
		}
		var left []string
		for _, it := range r.Processes.Items {
			for _, b := range e.branches {
				if (it.Kind == "process_open" || it.Kind == "process_deleted") && strings.HasPrefix(it.Path, b+"/") {
					left = append(left, describeAccessItem(it))
				}
			}
		}
		if len(left) == 0 {
			t.Logf("%s is empty and nothing under the branches is open (%s)", branch, time.Since(start).Round(time.Millisecond))
			return
		}
		if time.Since(start) > 90*time.Second {
			gtNFSStates(t, "with files still open")
			t.Fatalf("files are still open under the branches 90 s after %s was emptied: %s", branch, strings.Join(left, "; "))
		}
		time.Sleep(time.Second)
	}
}

// gtWindowAtOnce acquires the window, which must open at the first attempt.
func gtWindowAtOnce(t *testing.T, g *placementGate, target PlacementGateTarget, a PlacementGateApproval) *heldPlacementGate {
	t.Helper()
	start := time.Now()
	held, err := g.acquire(context.Background(), target, a)
	if err != nil {
		_, diag := gtTry("cat /proc/fs/nfsd/clients/*/states; ls -l /proc/[0-9]*/fd 2>/dev/null | grep dygate")
		t.Fatalf("the window did not open at the first attempt: %v\nwho holds it:\n%s", err, diag)
	}
	t.Logf("the window opened in %s", time.Since(start).Round(time.Millisecond))
	gtNFSStates(t, "with the window held")
	return held
}

// gtCachedWhileClosed is the NFS client that looks into the folder while a
// window closes it. Its mount nfs shows the folder that local shows on this
// machine (the view, or the folder in a pool); top is a file in it. A file
// sub/x.txt is made in a subfolder. Each round, the client lists the folder
// and reads both files just before the window is asked for. In the first
// rounds it looks once more as soon as the window is held, in a different
// way each, and the window is released at once: a file opened then is
// missing, and the client may keep that under the attributes it has of the
// real folder, or that nfsd still has cached. In the last two it goes on
// looking while the window closes and for 2 s after it is held. After the
// release, with nothing in the folder changed, the client must show both
// files again, listed and
// readable, within 90 s; how long each took is logged. A round that fails
// changes the change time of every directory of the folder on the branches
// before the next, so rounds stay apart. It uses nothing but acquire and
// release, so it runs on a gate without the fix too.
func gtCachedWhileClosed(t *testing.T, e gateRealEnv, nfs, local, top string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(local, "sub"), 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(local, top)); err != nil { // run on its own
		if err := os.WriteFile(filepath.Join(local, top), []byte(top+"\n"), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(local, "sub", "x.txt"), []byte("x\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(local, "sub")) })
	files := []struct{ name, dir, file string }{
		{top, nfs, top},
		{"sub/x.txt", filepath.Join(nfs, "sub"), "x.txt"},
	}
	list := "ls -A " + nfs + " " + nfs + "/sub; "
	open := "cat " + nfs + "/" + top + " " + nfs + "/sub/x.txt; "
	here := "stat " + local + " " + local + "/sub; "
	// What the client does in the first six rounds once the window is held.
	// Opening a file asks the server nothing about the folder; listing it
	// fetches its attributes too.
	quickLooks := []string{open, open + list, list + open, here + open, here + open + list, here + list + open}
	shows := func(dir, file string) bool {
		// Opened first: a listing would make the client look afresh.
		if ok, _ := gtTry("cat " + filepath.Join(dir, file) + " >/dev/null"); !ok {
			return false
		}
		ok, out := gtTry("ls -A " + dir)
		return ok && slices.Contains(strings.Fields(out), file)
	}
	for round := 1; round <= len(quickLooks)+2; round++ {
		quick := round <= len(quickLooks)
		look := open + list
		if quick {
			look = quickLooks[round-1]
		}
		for _, f := range files {
			start := time.Now()
			for !shows(f.dir, f.file) {
				if time.Since(start) > 90*time.Second {
					t.Fatalf("round %d: the client does not show %s before the window", round, f.name)
				}
				time.Sleep(time.Second)
			}
		}
		stop, done := make(chan struct{}), make(chan int)
		go func() {
			n := 0
			for {
				select {
				case <-stop:
					done <- n
					return
				default:
				}
				if quick {
					time.Sleep(10 * time.Millisecond)
					continue
				}
				gtTry(look)
				n++
			}
		}()
		held, err := e.gate.acquire(context.Background(), e.target, e.approval(true))
		switch {
		case err != nil:
		case quick:
			_, out := gtTry(look)
			t.Logf("round %d, with the window held: %s\n%s", round, look, out)
		default:
			time.Sleep(2 * time.Second)
		}
		close(stop)
		looks := <-done
		if err != nil {
			t.Fatalf("round %d: the window did not open: %v", round, err)
		}
		if err := held.release(); err != nil {
			t.Fatal(err)
		}
		released := time.Now()
		var took []string
		failed := false
		for _, f := range files {
			for !shows(f.dir, f.file) && time.Since(released) < 90*time.Second {
				time.Sleep(500 * time.Millisecond)
			}
			if !shows(f.dir, f.file) {
				_, out := gtTry("ls -A " + f.dir)
				t.Errorf("round %d: %s is still missing over NFS %s after the window (the client lists %q)", round, f.name, time.Since(released).Round(time.Second), out)
				failed = true
				continue
			}
			took = append(took, fmt.Sprintf("%s after %s", f.name, time.Since(released).Round(100*time.Millisecond)))
		}
		t.Logf("round %d: the client looked %d times while the window closed; back: %s", round, looks, orNone(strings.Join(took, ", "), "none"))
		if failed {
			// The folder is the branch directories, in the view and in
			// the pool alike.
			for _, b := range e.branches {
				gtTry("find " + b + " -xdev -type d -exec chmod u+rwx {} +")
			}
		}
	}
}

func gatePattern(parts ...string) []byte {
	var b []byte
	for _, p := range parts {
		n, _ := strconv.Atoi(p[1:])
		b = append(b, bytes.Repeat([]byte(p[:1]), n*gateKiB)...)
	}
	return b
}

func TestRealPlacementGate(t *testing.T) {
	if os.Getenv("DYGATE_HOLD") != "" || os.Getenv("DYGATE_CRASH") != "" {
		t.Skip("helper process")
	}
	e := newGateRealEnv(t, true)
	ctx := context.Background()
	smbBefore, _ := os.ReadFile(e.cfg.SambaInclude)
	nfsBefore, _ := os.ReadFile(e.cfg.NFSExports)
	gtSh(t, fmt.Sprintf("mkdir -p %s %s %s && mount --bind %s %s", gtAlias, gtNFS, gtCIFS, gtClient, gtAlias))
	gtSh(t, "mount -t nfs -o vers=4.2 127.0.0.1:"+gtClient+" "+gtNFS)
	gtSh(t, "mount -t cifs -o guest,vers=3.1.1,uid=0,closetimeo=0 //127.0.0.1/"+gtShare+" "+gtCIFS)
	paths := map[string]string{"local": gtClient, "SMB": gtCIFS, "NFS": gtNFS}
	chans := []string{"local", "SMB", "NFS"}

	t.Run("refused without approval or NFSv3 consent, nothing changed", func(t *testing.T) {
		for _, a := range []PlacementGateApproval{{}, e.approval(false)} {
			_, err := e.gate.acquire(ctx, e.target, a)
			if err == nil || !strings.Contains(err.Error(), "Nothing was changed") {
				t.Fatalf("got %v", err)
			}
			t.Logf("refused: %v", err)
			e.asBefore(t, string(smbBefore), string(nfsBefore))
		}
	})

	t.Run("64 KiB then 32 KiB append on each channel, expect 96 KiB", func(t *testing.T) {
		hs := map[string]*gateHolder{}
		for _, c := range chans {
			hs[c] = startGateHolder(t, c, filepath.Join(paths[c], "solo-"+c+".bin"))
			hs[c].do(t, "write 0 64 a")
		}
		_, err := e.gate.acquire(ctx, e.target, e.approval(true))
		if err == nil {
			t.Fatal("the window opened while three writers held files open")
		}
		t.Logf("refused while writers hold files: %v", err)
		for _, want := range []string{"process_open", "nfs_client", "put back as it was"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal does not mention %s", want)
			}
		}
		e.asBefore(t, string(smbBefore), string(nfsBefore))
		for _, c := range chans {
			hs[c].do(t, "write 64 32 b")
			hs[c].do(t, "close")
		}
		for _, c := range chans {
			e.onBranch(t, "solo-"+c+".bin", gatePattern("a64", "b32"))
		}
	})

	t.Run("local, SMB and NFS writers together at distinct offsets, expect 160 KiB", func(t *testing.T) {
		w := startGateHolder(t, "seed", filepath.Join(gtClient, "multi.bin"))
		w.do(t, "write 0 64 a")
		w.do(t, "close")
		gtSh(t, "chmod 0666 "+filepath.Join(e.branches[0], "multi.bin")) // the SMB guest writes it too
		hs := map[string]*gateHolder{}
		for _, c := range chans {
			hs[c] = startGateHolder(t, c, filepath.Join(paths[c], "multi.bin"))
		}
		if _, err := e.gate.acquire(ctx, e.target, e.approval(true)); err == nil {
			t.Fatal("the window opened while three writers held the file open")
		} else {
			t.Logf("refused: %v", err)
		}
		e.asBefore(t, string(smbBefore), string(nfsBefore))
		for i, c := range chans {
			hs[c].do(t, fmt.Sprintf("write %d 32 %s", 64+32*i, strings.ToLower(c[:1])))
			hs[c].do(t, "close")
		}
		e.onBranch(t, "multi.bin", gatePattern("a64", "l32", "s32", "n32"))
	})

	// An NFSv4 client may keep a delegation on a file it has closed, which
	// keeps the file open in the view; the window recalls it before closing.
	for _, how := range []string{"read", "wrote"} {
		t.Run("an NFS client "+how+" a file and closed it: the window opens at the first attempt", func(t *testing.T) {
			name := gtCloseOverNFS(t, how, gtClient, gtNFS, "deleg-"+how)
			held := gtWindowAtOnce(t, e.gate, e.target, e.approval(true))
			gtDelegationGone(t, name)
			if err := held.release(); err != nil {
				t.Fatal(err)
			}
			e.asBefore(t, string(smbBefore), string(nfsBefore))
			gtNFSStates(t, "after the window")
			if b, err := os.ReadFile(filepath.Join(gtClient, name)); err != nil || string(b) != how+"\n" {
				t.Errorf("%s reads %q (%v) after the window", name, b, err)
			}
		})
	}

	t.Run("an application keeping a file open over NFS keeps the window shut", func(t *testing.T) {
		h := startGateHolder(t, "NFS", filepath.Join(gtNFS, "deleg-open.bin"))
		h.do(t, "write 0 16 a")
		gtNFSStates(t, "with the file open")
		_, err := e.gate.acquire(ctx, e.target, e.approval(true))
		var r *PlacementGateRefusal
		if !errors.As(err, &r) || !r.Busy || r.RestoreErr != nil {
			t.Fatalf("got %v, want a busy refusal that put everything back", err)
		}
		t.Logf("refused while open: %v", err)
		e.asBefore(t, string(smbBefore), string(nfsBefore))
		h.do(t, "write 16 16 b")
		h.do(t, "close")
		gtNFSStates(t, "after the close")
		held := gtWindowAtOnce(t, e.gate, e.target, e.approval(true))
		if err := held.release(); err != nil {
			t.Fatal(err)
		}
		e.asBefore(t, string(smbBefore), string(nfsBefore))
		e.onBranch(t, "deleg-open.bin", gatePattern("a16", "b16"))
	})

	tryAll := func(t *testing.T, mustWork bool) {
		t.Helper()
		attempts := map[string]string{
			"local read":   "cat " + gtClient + "/multi.bin >/dev/null",
			"local create": "echo x > " + gtClient + "/new-local",
			"alias read":   "cat " + gtAlias + "/multi.bin >/dev/null",
			"alias create": "echo x > " + gtAlias + "/new-alias",
			"SMB read":     "cat " + gtCIFS + "/multi.bin >/dev/null",
			"SMB create":   "echo x > " + gtCIFS + "/new-smb",
			"SMB connect":  "smbclient -N //127.0.0.1/" + gtShare + " -c 'get multi.bin /dev/null'",
			"NFS read":     "cat " + gtNFS + "/multi.bin >/dev/null",
			"NFS create":   "echo x > " + gtNFS + "/new-nfs",
		}
		for name, cmd := range attempts {
			start := time.Now()
			ok, out := gtTry(cmd)
			// Clients reconnect on their own, and an NFS client may have
			// cached a lookup it made while the folder was closed.
			for mustWork && !ok && time.Since(start) < 90*time.Second {
				time.Sleep(time.Second)
				ok, out = gtTry(cmd)
			}
			if mustWork && ok && time.Since(start) > time.Second {
				t.Logf("%s worked again after %s", name, time.Since(start).Round(time.Second))
			}
			switch {
			case mustWork && !ok:
				t.Errorf("%s does not work after the window: %s", name, out)
			case !mustWork && ok:
				t.Errorf("%s reached the files during the window", name)
			case !mustWork:
				t.Logf("%s during the window: refused (%s)", name, orNone(out, "blocked"))
			}
		}
		for _, b := range e.branches {
			if m, _ := filepath.Glob(filepath.Join(b, "new-*")); !mustWork && len(m) > 0 {
				t.Errorf("created during the window: %v", m)
			}
		}
	}

	t.Run("held: nobody reaches the files; released: everybody does", func(t *testing.T) {
		held, err := e.gate.acquire(ctx, e.target, e.approval(true))
		if err != nil {
			_, diag := gtTry("smbstatus -L; smbstatus -b; cat /proc/fs/nfsd/clients/*/states; grep -c . /proc/fs/nfsd/filecache 2>/dev/null; cat /proc/fs/nfsd/filecache 2>/dev/null | head; ls -l /proc/[0-9]*/fd 2>/dev/null | grep dygate")
			t.Fatalf("%v\nwho holds it:\n%s", err, diag)
		}
		t.Logf("held; unverified: %v", held.Unverified)
		r, err := NewAccessObserver().CheckExclusiveAccess(ctx, e.branches)
		if err != nil || !r.Exclusive {
			t.Errorf("CheckExclusiveAccess during the window: %v %+v", err, r)
		}
		tryAll(t, false)
		if _, err := e.h.ApplyShares(ctx, e.cfg, e.target.Shares); err == nil {
			t.Error("a share change was accepted during the window")
		}
		if err := held.release(); err != nil {
			t.Fatal(err)
		}
		e.asBefore(t, string(smbBefore), string(nfsBefore))
		tryAll(t, true)
		e.onBranch(t, "multi.bin", gatePattern("a64", "l32", "s32", "n32"))
		gtSh(t, "rm -f "+gtClient+"/new-*")
	})

	// The export is withdrawn once the drain is over, so the client sees
	// the closed view only for that long; after that it gets errors.
	t.Run("an NFS client that looks while the folder closes shows it again after the window", func(t *testing.T) {
		gtCachedWhileClosed(t, e, gtNFS, gtClient, "multi.bin")
		e.asBefore(t, string(smbBefore), string(nfsBefore))
	})

	t.Run("another share loses its folder during the window: access comes back, and that share can be removed", func(t *testing.T) {
		other := "/srv/dygate-dead"
		gtSh(t, "mkdir "+other)
		defer func() { _ = os.Remove(other) }()
		target := e.target
		target.Shares = append(slices.Clone(target.Shares), domain.Share{ID: "sh_dygatedead", Name: "dygatedead", Path: other,
			SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic},
			NFS: domain.NFSConfig{Enabled: true, FSID: 4713, Clients: []domain.NFSClient{{Host: "127.0.0.1", Squash: domain.SquashNone}}}})
		if _, err := e.h.ApplyShares(ctx, e.cfg, target.Shares); err != nil {
			t.Fatal(err)
		}
		held, err := e.gate.acquire(ctx, target, e.approval(true))
		if err != nil {
			t.Fatal(err)
		}
		gtSh(t, "rmdir "+other)
		if ok, _ := gtTry("exportfs -ra"); ok {
			t.Error("exportfs took a missing folder: this test shows nothing")
		}
		if err := held.release(); err != nil {
			t.Fatal(err)
		}
		tryAll(t, true)
		gtSh(t, "rm -f "+gtClient+"/new-*")
		if _, err := e.h.ApplyShares(ctx, e.cfg, e.target.Shares); err != nil {
			t.Fatal(err)
		}
		e.asBefore(t, string(smbBefore), string(nfsBefore))
	})

	t.Run("agent killed while holding: the next start puts access back", func(t *testing.T) {
		cmd := exec.Command(os.Args[0], "-test.run", "^TestGateHelperCrash$", "-test.v")
		cmd.Env = append(os.Environ(), "DYGATE_CRASH=1")
		out, _ := cmd.StdoutPipe()
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(out)
		for sc.Scan() && sc.Text() != "held" {
			t.Log("helper:", sc.Text())
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if _, err := os.Stat(filepath.Join(os.Getenv("DYGATE_STATE"), placementGateFile)); err != nil {
			t.Fatalf("no window record after the kill: %v", err)
		}
		if ok, _ := gtTry("cat " + gtClient + "/multi.bin >/dev/null"); ok {
			t.Fatal("the folder was reachable while the dead agent's window was held")
		}
		t.Log("agent killed with the window held; the folder is offline")
		NewLinux().UseStateDir(os.Getenv("DYGATE_STATE")) // diskyardd's start
		e.asBefore(t, string(smbBefore), string(nfsBefore))
		tryAll(t, true)
		gtSh(t, "rm -f "+gtClient+"/new-*")
		e.onBranch(t, "multi.bin", gatePattern("a64", "l32", "s32", "n32"))
	})
}
