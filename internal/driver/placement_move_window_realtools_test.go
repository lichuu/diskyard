//go:build realtools

package driver

// A scheduled move that closes the folder, on a real machine: the mergerfs
// view stays mounted and served by a real Samba share and a real NFS v4.2
// export with clients connected, and the run closes the folder through the
// window (the gate a manual move uses), moves a file to the slow disk and
// opens it again. A file an NFS client read and closed, keeping a
// delegation on it, moves at the first run. A second run, with an SMB client holding a file open,
// waits the drain time, puts everything back and ends skipped. Run by
// test/placement_gate_realtools.sh after TestRealPlacementGate, on the view,
// shares and client mounts that test leaves, or on its own.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRealScheduledClosingMove(t *testing.T) {
	if os.Getenv("DYGATE_HOLD") != "" || os.Getenv("DYGATE_CRASH") != "" {
		t.Skip("helper process")
	}
	mounts, _ := os.ReadFile("/proc/mounts")
	e := newGateRealEnv(t, !strings.Contains(string(mounts), placementFSNamePrefix+gtRuleID))
	ctx := context.Background()
	mounts, _ = os.ReadFile("/proc/mounts")
	if !strings.Contains(string(mounts), " "+gtNFS+" ") {
		gtSh(t, "mkdir -p "+gtNFS+" && mount -t nfs -o vers=4.2 127.0.0.1:"+gtClient+" "+gtNFS)
	}
	if !strings.Contains(string(mounts), " "+gtCIFS+" ") {
		gtSh(t, "mkdir -p "+gtCIFS+" && mount -t cifs -o guest,vers=3.1.1,uid=0,closetimeo=0 //127.0.0.1/"+gtShare+" "+gtCIFS)
	}
	smbBefore, _ := os.ReadFile(e.cfg.SambaInclude)
	nfsBefore, _ := os.ReadFile(e.cfg.NFSExports)
	// The run moves every file it finds on the fast disk; start from none.
	gtEmptyBranch(t, e, e.branches[0])
	state := os.Getenv("DYGATE_STATE")
	job := placementMoveJob{RuleID: gtRuleID, Revision: 1, Rule: e.target.Rule.Rule,
		JournalDir: filepath.Join(state, "placement-handoffs", gtRuleID)}
	deps := placementMoveDeps{
		access: placementWindow{gate: e.gate, target: e.target, approval: e.approval(true)},
		closes: true,
		probe:  func(path string, fd int) (string, int64, error) { return placementMount(ctx, path, fd) },
		busy:   placementBusyNow,
	}
	run := func() (*PlacementMoveReport, string, error) {
		var log bytes.Buffer
		rep, err := runPlacementMove(ctx, job, deps)
		err = reportPlacementMove(&log, true, rep, err)
		t.Logf("run log:\n%s", log.String())
		return rep, log.String(), err
	}
	// sum is the file's sha256, or the error reading it: a client may see
	// one error while it reconnects after the window.
	sum := func(path string) string {
		b, err := os.ReadFile(path)
		if err != nil {
			return "error: " + err.Error()
		}
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}

	t.Run("nothing on the fast disk: the folder is not closed", func(t *testing.T) {
		rep, log, err := run()
		if err != nil || !strings.Contains(log, "Result: nothing to move; the folder was not closed") || rep.ClosedMs != 0 {
			t.Fatalf("err %v, closed %d ms, log %q", err, rep.ClosedMs, log)
		}
		e.asBefore(t, string(smbBefore), string(nfsBefore))
	})

	t.Run("a file an NFS client read and closed, holding a delegation: the first run moves it", func(t *testing.T) {
		name := gtCloseOverNFS(t, "read", gtClient, gtNFS, "sched-deleg")
		rep, log, err := run()
		if err != nil || rep.MovedFiles != 1 || rep.ClosedMs <= 0 {
			t.Fatalf("err %v, report %+v, log %q", err, rep, log)
		}
		if gtDelegated(name) {
			t.Errorf("the delegation on %s is still there after the run", name)
		}
		if _, err := os.Stat(filepath.Join(e.branches[1], name)); err != nil {
			t.Errorf("%s is not on the slow disk: %v", name, err)
		}
		e.asBefore(t, string(smbBefore), string(nfsBefore))
		var got string
		for i := 0; i < 6; i++ { // the client finds the moved file again on its own
			b, err := os.ReadFile(filepath.Join(gtNFS, name))
			if got = string(b); err == nil && got == "read\n" {
				break
			}
			t.Logf("%s over NFS, attempt %d: %q %v", name, i+1, got, err)
			time.Sleep(5 * time.Second)
		}
		if got != "read\n" {
			t.Errorf("%s over NFS after the run: %q", name, got)
		}
	})

	t.Run("view mounted, SMB and NFS clients connected: the file moves, clients read it at the same path", func(t *testing.T) {
		data := make([]byte, 3<<20)
		_, _ = rand.Read(data)
		if err := os.WriteFile(filepath.Join(gtClient, "sched.bin"), data, 0o644); err != nil {
			t.Fatal(err)
		}
		want := sha256.Sum256(data)
		wantHex := hex.EncodeToString(want[:])
		// The clients see it before the run, through the same mounts. The
		// SMB client's first open after the window above may fail once
		// while it reconnects.
		for _, p := range []string{gtCIFS, gtNFS} {
			got := sum(filepath.Join(p, "sched.bin"))
			for i := 0; i < 5 && strings.HasPrefix(got, "error: "); i++ {
				t.Logf("%s before the run, attempt %d: %s", p, i+1, got)
				time.Sleep(time.Second)
				got = sum(filepath.Join(p, "sched.bin"))
			}
			if got != wantHex {
				t.Fatalf("%s before the run: %s", p, got)
			}
		}
		rep, log, err := run()
		if err != nil || rep.MovedFiles != 1 || rep.ClosedMs <= 0 {
			t.Fatalf("err %v, report %+v, log %q", err, rep, log)
		}
		t.Logf("moved %d file(s), %d bytes; the folder was closed for %d ms", rep.MovedFiles, rep.MovedBytes, rep.ClosedMs)
		if _, err := os.Stat(filepath.Join(e.branches[0], "sched.bin")); !os.IsNotExist(err) {
			t.Errorf("still on the fast disk: %v", err)
		}
		if got := sum(filepath.Join(e.branches[1], "sched.bin")); got != wantHex {
			t.Errorf("on the slow disk: %s", got)
		}
		e.asBefore(t, string(smbBefore), string(nfsBefore))
		for _, p := range []string{gtClient, gtCIFS, gtNFS} {
			var got string
			for i := 0; i < 6; i++ { // clients reconnect on their own
				if got = sum(filepath.Join(p, "sched.bin")); got == wantHex {
					break
				}
				t.Logf("%s/sched.bin, attempt %d: %s", p, i+1, got)
				time.Sleep(5 * time.Second)
			}
			if got != wantHex {
				t.Errorf("%s after the run: %s, want %s", p, got, wantHex)
			} else {
				t.Logf("%s/sched.bin after the run: sha256 %s, as written", p, got)
			}
		}
	})

	t.Run("an SMB client holds a file open: the run ends skipped, the share still served", func(t *testing.T) {
		// The open file is not one the run would move; the idle one is, so
		// the run closes the folder and waits for the open one in vain.
		if err := os.WriteFile(filepath.Join(gtClient, "idle.bin"), []byte("idle"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gtClient, "busy.bin"), []byte("busy"), 0o666); err != nil {
			t.Fatal(err)
		}
		gtSh(t, "chmod 0666 "+filepath.Join(gtClient, "busy.bin")) // the SMB guest writes it
		h := startGateHolder(t, "SMB", filepath.Join(gtCIFS, "busy.bin"))
		h.do(t, "write 0 4 z")
		start := time.Now()
		rep, log, err := run()
		if err != nil || !strings.Contains(log, "Result: skipped, a file was still open") || rep.MovedFiles != 0 {
			t.Fatalf("err %v, report %+v, log %q", err, rep, log)
		}
		t.Logf("skipped after %s", time.Since(start).Round(time.Second))
		e.asBefore(t, string(smbBefore), string(nfsBefore))
		for _, n := range []string{"busy.bin", "idle.bin"} {
			if _, err := os.Stat(filepath.Join(e.branches[0], n)); err != nil {
				t.Errorf("%s left the fast disk: %v", n, err)
			}
		}
		// The client holding it keeps writing, and a new client connects.
		h.do(t, "write 4 4 y")
		h.do(t, "close")
		if ok, out := gtTry("smbclient -N //127.0.0.1/" + gtShare + " -c 'get busy.bin /dev/null'"); !ok {
			t.Errorf("a new SMB client after the skipped run: %s", out)
		}
		want := sha256.Sum256(gatePattern("z4", "y4"))
		// Read through the view: this subtest is about the SMB client.
		if got := sum(filepath.Join(gtClient, "busy.bin")); got != hex.EncodeToString(want[:]) {
			t.Errorf("busy.bin after the skipped run: %s", got)
		}
		// Next time, with the file closed, both move.
		rep, log, err = run()
		if err != nil || rep.MovedFiles != 2 {
			t.Fatalf("the next run: err %v, report %+v, log %q", err, rep, log)
		}
		e.asBefore(t, string(smbBefore), string(nfsBefore))
	})
}
