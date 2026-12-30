//go:build realtools

package driver

// The window with another pool over the same disks, on a real machine: a
// mergerfs pool over the two whole disks the rule's folders are on, shared
// over SMB and exported over NFS v4.2 by a share and an export of its own,
// and bind-mounted into a private mount namespace as a container would have
// it. The window keeps that pool out of the rule's folders by covering them
// (placement_cover_linux.go). Run by test/placement_gate_realtools.sh after
// TestRealPlacementGate and TestRealScheduledClosingMove, on the view,
// shares and clients they leave, or on its own.

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	gtPool      = "/mnt/dygate-pool"
	gtPoolShare = "dygatepool"
	gtPoolNFS   = "/mnt/dygate-pool-nfs"
	gtPoolCIFS  = "/mnt/dygate-pool-cifs"
	gtWhole     = "/mnt/dygate-whole"
	gtCtr       = "/run/dygate-ctr"
)

// gtMountTable is the mount table as a set of "mount point type source",
// what a window must leave as it found it.
func gtMountTable(t *testing.T) []string {
	t.Helper()
	mounts, err := parseAccessMounts("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range mounts {
		out = append(out, m.mountPoint+" "+m.fstype+" "+m.source+" "+m.root)
	}
	slices.Sort(out)
	return out
}

func gtPoolBranches(t *testing.T) string {
	t.Helper()
	b, err := mergerfsBranchEntries(gtPool)
	if err != nil {
		t.Fatalf("the pool's branches: %v", err)
	}
	return strings.Join(b, ":")
}

func TestRealPlacementGatePool(t *testing.T) {
	if os.Getenv("DYGATE_HOLD") != "" || os.Getenv("DYGATE_CRASH") != "" {
		t.Skip("helper process")
	}
	t.Setenv("DYGATE_POOL", "1")
	mounts, _ := os.ReadFile("/proc/mounts")
	e := newGateRealEnv(t, !strings.Contains(string(mounts), placementFSNamePrefix+gtRuleID))
	ctx := context.Background()
	disks := []string{filepath.Dir(e.branches[0]), filepath.Dir(e.branches[1])}
	folder := filepath.Join(gtPool, filepath.Base(e.branches[0]))
	if filepath.Base(e.branches[0]) != filepath.Base(e.branches[1]) {
		t.Fatal("the test wants both folders at the same place on their disks")
	}
	rel := filepath.Base(e.branches[0])

	// The pool, its share and export, its clients, the namespace.
	for _, d := range disks {
		gtSh(t, "mkdir -p "+d+"/other && chmod 0777 "+d+"/other "+d+"/"+rel)
	}
	gtSh(t, fmt.Sprintf("mkdir -p %s %s %s && mergerfs -o allow_other,noforget,inodecalc=path-hash,category.create=ff,minfreespace=16M,fsname=dygate-pool %s %s",
		gtPool, gtPoolNFS, gtPoolCIFS, strings.Join(disks, ":"), gtPool))
	if _, err := e.h.ApplyShares(ctx, e.cfg, e.target.Shares); err != nil {
		t.Fatal(err)
	}
	gtSh(t, "mount -t nfs -o vers=4.2 127.0.0.1:"+gtPool+" "+gtPoolNFS)
	gtSh(t, "mount -t cifs -o guest,vers=3.1.1,uid=0,closetimeo=0 //127.0.0.1/"+gtPoolShare+" "+gtPoolCIFS)
	ns := exec.Command("unshare", "-m", "--propagation", "private", "sh", "-c",
		// A container has the pool, not the disks or the rule's view.
		"umount -l "+gtClient+" "+gtAlias+" "+disks[0]+" "+disks[1]+" 2>/dev/null; mkdir -p "+gtCtr+" && mount --bind "+gtPool+" "+gtCtr+" && echo ready && exec sleep 3601")
	nsOut, _ := ns.StdoutPipe()
	ns.Stderr = os.Stderr
	if err := ns.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ns.Process.Kill(); _ = ns.Wait() })
	if sc := bufio.NewScanner(nsOut); !sc.Scan() || sc.Text() != "ready" {
		t.Fatal("the namespace did not come up")
	}
	inNS := func(cmd string) (bool, string) {
		return gtTry("nsenter -t " + strconv.Itoa(ns.Process.Pid) + " -m -- sh -c '" + cmd + "'")
	}
	// Every way into the pool, and where each shows the rule's folder.
	pool := map[string]string{"pool": gtPool, "SMB": gtPoolCIFS, "NFS": gtPoolNFS}
	// The one in the folder is on the slow disk: a move leaves it there.
	for d, p := range map[string]string{rel: e.branches[1], "other": filepath.Join(gtPool, "other")} {
		if err := os.WriteFile(filepath.Join(p, "seen.txt"), []byte(d), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	smbBefore, _ := os.ReadFile(e.cfg.SambaInclude)
	nfsBefore, _ := os.ReadFile(e.cfg.NFSExports)
	branchesBefore := gtPoolBranches(t)
	tableBefore := gtMountTable(t)
	asBefore := func(t *testing.T) {
		t.Helper()
		e.asBefore(t, string(smbBefore), string(nfsBefore))
		if got := gtPoolBranches(t); got != branchesBefore {
			t.Errorf("the pool serves %q, before %q", got, branchesBefore)
		}
		if got := gtMountTable(t); !slices.Equal(got, tableBefore) {
			t.Errorf("the mount table changed:\n%s\nbefore:\n%s", strings.Join(got, "\n"), strings.Join(tableBefore, "\n"))
		}
		if !strings.Contains(gtSh(t, "testparm -s 2>/dev/null"), "["+gtPoolShare+"]") || !strings.Contains(gtSh(t, "exportfs -s"), gtPool) {
			t.Error("the pool's share or export is gone")
		}
		// The pool itself shows the folder at once. Its network clients
		// may not: one that looked up a file while the folder was closed
		// caches that it is missing until it next checks the folder's
		// attributes, which the window changed when it ended (the Linux
		// NFS client checks after acdirmin to acdirmax, 30 to 60 s by
		// default), so they get up to 90 s, and how long each took is
		// logged.
		read := func(p string) error {
			b, err := os.ReadFile(filepath.Join(p, rel, "seen.txt"))
			if err == nil && string(b) != rel {
				err = fmt.Errorf("it reads %q", b)
			}
			return err
		}
		if err := read(gtPool); err != nil {
			t.Errorf("the pool does not show the folder again at once: %v", err)
		}
		for _, name := range []string{"SMB", "NFS"} {
			start := time.Now()
			err := read(pool[name])
			for err != nil && time.Since(start) < 90*time.Second {
				time.Sleep(time.Second)
				err = read(pool[name])
			}
			switch took := time.Since(start).Round(time.Second); {
			case err != nil:
				t.Errorf("%s does not show the folder again after %s: %v", name, took, err)
			case took > 0:
				t.Logf("%s showed the folder again after %s", name, took)
			}
		}
	}
	t.Logf("pool %s over %s; table of %d mounts", gtPool, branchesBefore, len(tableBefore))

	t.Run("a pool whose branch is the folder itself is refused", func(t *testing.T) {
		gtSh(t, fmt.Sprintf("mkdir -p %s && mergerfs -o allow_other,fsname=dygate-whole %s %s", gtWhole, e.branches[0], gtWhole))
		defer gtSh(t, "umount "+gtWhole+" && rmdir "+gtWhole)
		_, err := e.gate.acquire(ctx, e.target, e.approval(true))
		if err == nil || !strings.Contains(err.Error(), "is built on "+e.branches[0]+" itself") || !strings.Contains(err.Error(), "Nothing was changed") {
			t.Fatalf("got %v", err)
		}
		t.Logf("refused: %v", err)
	})

	t.Run("a file open through the pool keeps the window shut until it is closed", func(t *testing.T) {
		for _, c := range []string{"pool", "SMB", "NFS"} {
			h := startGateHolder(t, c, filepath.Join(pool[c], rel, "open-"+c+".bin"))
			h.do(t, "write 0 16 a")
			_, err := e.gate.acquire(ctx, e.target, e.approval(true))
			var r *PlacementGateRefusal
			if !errors.As(err, &r) || !r.Busy || r.RestoreErr != nil || !strings.Contains(err.Error(), "put back as it was") {
				t.Fatalf("%s: got %v, want a busy refusal that put everything back", c, err)
			}
			t.Logf("%s: refused while open: %v", c, err)
			asBefore(t)
			h.do(t, "write 16 16 b")
			h.do(t, "close")
			var held *heldPlacementGate
			for i := 0; i < 4; i++ { // a client lets go of its state on its own time
				if held, err = e.gate.acquire(ctx, e.target, e.approval(true)); err == nil {
					break
				}
				t.Logf("%s: after the close, attempt %d: %v", c, i+1, err)
				time.Sleep(5 * time.Second)
			}
			if err != nil {
				t.Fatalf("%s: the window did not open after the file was closed: %v", c, err)
			}
			if err := held.release(); err != nil {
				t.Fatal(err)
			}
			asBefore(t)
			e.onBranch(t, "open-"+c+".bin", gatePattern("a16", "b16"))
		}
	})

	// A delegation taken through the pool's export keeps the file open in
	// the pool; the window recalls it through the pool before covering.
	for _, how := range []string{"read", "wrote"} {
		t.Run("an NFS client of the pool "+how+" a file and closed it: the window opens at the first attempt", func(t *testing.T) {
			name := gtCloseOverNFS(t, how, filepath.Join(gtPool, rel), filepath.Join(gtPoolNFS, rel), "pool-deleg-"+how)
			held := gtWindowAtOnce(t, e.gate, e.target, e.approval(true))
			gtDelegationGone(t, name)
			if err := held.release(); err != nil {
				t.Fatal(err)
			}
			asBefore(t)
			if b, err := os.ReadFile(filepath.Join(gtPool, rel, name)); err != nil || string(b) != how+"\n" {
				t.Errorf("%s reads %q (%v) after the window", name, b, err)
			}
		})
	}

	t.Run("held: the folder is empty and read-only through the pool, the rest of it is not", func(t *testing.T) {
		// NFS state on another file of the pool does not keep the window shut.
		other := startGateHolder(t, "NFS other", filepath.Join(gtPoolNFS, "other", "held.bin"))
		other.do(t, "write 0 4 o")
		held, err := e.gate.acquire(ctx, e.target, e.approval(true))
		if err != nil {
			_, diag := gtTry("cat /proc/fs/nfsd/clients/*/states; ls -l /proc/[0-9]*/fd 2>/dev/null | grep dygate")
			t.Fatalf("%v\n%s", err, diag)
		}
		t.Logf("held with NFS state on another file of the pool; unverified: %v", held.Unverified)
		defer func() {
			if err := held.release(); err != nil {
				t.Fatal(err)
			}
			asBefore(t)
			other.do(t, "write 4 4 p")
			other.do(t, "close")
		}()
		if got := gtPoolBranches(t); got != branchesBefore {
			t.Errorf("the pool serves %q during the window, before %q", got, branchesBefore)
		}
		for _, d := range e.branches {
			if opts := gtSh(t, "findmnt -rn -o OPTIONS --mountpoint "+d); !strings.HasPrefix(opts, "ro,") {
				t.Errorf("%s is not covered read-only: %s", d, opts)
			}
		}
		ways := map[string]func(string) (bool, string){}
		for name, p := range pool {
			ways[name] = func(cmd string) (bool, string) { return gtTry(strings.ReplaceAll(cmd, "@", p)) }
		}
		ways["namespace"] = func(cmd string) (bool, string) { return inNS(strings.ReplaceAll(cmd, "@", gtCtr)) }
		for name, try := range ways {
			if ok, _ := try("cat @/" + rel + "/seen.txt"); ok {
				t.Errorf("%s reached a file in the folder during the window", name)
			}
			// A network client may list what it cached; the pool itself and
			// the namespace go to mergerfs every time.
			ok, out := try("ls -A @/" + rel)
			switch {
			case (name == "pool" || name == "namespace") && (!ok || out != ""):
				t.Errorf("%s shows the folder as %q (%v)", name, out, ok)
			default:
				t.Logf("%s lists the folder as %q", name, out)
			}
			if ok, _ := try("echo x > @/" + rel + "/new-" + name); ok {
				t.Errorf("%s wrote into the folder during the window", name)
			}
			if ok, out := try("cat @/other/seen.txt && echo x > @/other/new-" + name + " && rm @/other/new-" + name); !ok {
				t.Errorf("%s cannot use another folder of the pool: %s", name, out)
			}
		}
		for _, b := range e.branches {
			if m, _ := filepath.Glob(filepath.Join(placementDirPath(b), "new-*")); len(m) > 0 {
				t.Errorf("created during the window: %v", m)
			}
		}
	})

	t.Run("a real move with the pool kept out", func(t *testing.T) {
		gtEmptyBranch(t, e, e.branches[0])
		data := make([]byte, 2<<20)
		_, _ = rand.Read(data)
		if err := os.WriteFile(filepath.Join(gtClient, "pool-move.bin"), data, 0o644); err != nil {
			t.Fatal(err)
		}
		s := sha256.Sum256(data)
		want := hex.EncodeToString(s[:])
		job := placementMoveJob{RuleID: gtRuleID, Revision: 1, Rule: e.target.Rule.Rule,
			JournalDir: filepath.Join(os.Getenv("DYGATE_STATE"), "placement-handoffs", gtRuleID)}
		rep, err := runPlacementMove(ctx, job, placementMoveDeps{
			access: placementWindow{gate: e.gate, target: e.target, approval: e.approval(true)},
			closes: true,
			probe:  func(path string, fd int) (string, int64, error) { return placementMount(ctx, path, fd) },
			busy:   placementBusyNow,
		})
		if err != nil || rep.MovedFiles != 1 || len(rep.Blocked) != 0 {
			t.Fatalf("err %v, report %+v", err, rep)
		}
		t.Logf("moved with the pool kept out; the folder was closed for %d ms", rep.ClosedMs)
		if _, err := os.Stat(filepath.Join(e.branches[0], "pool-move.bin")); !os.IsNotExist(err) {
			t.Errorf("still on the fast disk: %v", err)
		}
		for _, p := range []string{filepath.Join(e.branches[1], "pool-move.bin"), filepath.Join(gtClient, "pool-move.bin"), filepath.Join(folder, "pool-move.bin")} {
			b, err := os.ReadFile(p)
			got := sha256.Sum256(b)
			if err != nil || hex.EncodeToString(got[:]) != want {
				t.Errorf("%s: %v, sha256 %x, want %s", p, err, got, want)
			}
		}
		asBefore(t)
	})

	t.Run("an NFS client of the pool that looks while the folder closes shows it again after the window", func(t *testing.T) {
		gtCachedWhileClosed(t, e, filepath.Join(gtPoolNFS, rel), folder, "seen.txt")
		asBefore(t)
	})

	t.Run("agent killed while holding: the next start takes the covers off", func(t *testing.T) {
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
		if ok, out := gtTry("ls -A " + folder); !ok || out != "" {
			t.Fatalf("the pool showed the folder as %q while the dead agent's window was held", out)
		}
		t.Log("agent killed with the folder covered")
		NewLinux().UseStateDir(os.Getenv("DYGATE_STATE")) // diskyardd's start
		asBefore(t)
	})
}
