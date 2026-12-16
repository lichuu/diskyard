//go:build linux

package driver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
	"diskyard/internal/render"
)

// gatePool is one pool over both whole disks the test rule is on.
func gatePool() placementPool {
	return placementPool{Mount: "/mnt/pool", Dev: unix.Mkdev(0, 77),
		Dirs:  []string{"/mnt/fast/imports", "/mnt/slow/imports"},
		Shown: []string{"/mnt/pool/imports", "/mnt/pool/imports"}}
}

func TestGateKeepsAPoolOutByCoveringTheFolder(t *testing.T) {
	g, host, acc := newTestGate(t)
	host.pools = []placementPool{gatePool()}
	held, err := g.acquire(context.Background(), gateTarget(), gateApproval())
	if err != nil {
		t.Fatal(err)
	}
	// Covered after the view is closed and before the drain; every check
	// keeps the pool out.
	want := []string{"check-kept", "set-closed", "cover", "check-kept", "apply-withdraw", "disconnect", "syncfs", "syncfs", "check-kept"}
	if !slices.Equal(host.calls, want) {
		t.Errorf("steps %v, want %v", host.calls, want)
	}
	if !slices.Equal(host.covered, []string{"/mnt/fast/imports", "/mnt/slow/imports"}) {
		t.Errorf("covered %v", host.covered)
	}
	var rec placementGateRecord
	if err := json.Unmarshal([]byte(host.recordAtCover), &rec); err != nil || len(rec.Covered) != 2 || len(rec.Pools) != 1 {
		t.Errorf("the record did not name the covered directories before they were covered: %q", host.recordAtCover)
	}
	for _, k := range acc.kept {
		if !k[unix.Mkdev(0, 77)] || len(k) != 1 {
			t.Errorf("a check kept %v out, want the pool", k)
		}
	}
	if len(held.Unverified) != 0 {
		t.Errorf("unverified %v on an NFSv4-only server", held.Unverified)
	}

	host.calls = nil
	if err := held.release(); err != nil {
		t.Fatal(err)
	}
	if len(host.calls) == 0 || host.calls[0] != "uncover" {
		t.Errorf("release steps %v: the covers must come off first", host.calls)
	}
	if host.covered != nil {
		t.Error("still covered after release")
	}
	assertAsBefore(t, g, host)
}

// Without another pool nothing is covered and no check keeps anything out.
func TestGateWithoutAPoolCoversNothing(t *testing.T) {
	g, host, acc := newTestGate(t)
	held, err := g.acquire(context.Background(), gateTarget(), gateApproval())
	if err != nil {
		t.Fatal(err)
	}
	if err := held.release(); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(host.calls, "cover") || slices.Contains(host.calls, "uncover") || len(acc.kept) != 0 {
		t.Errorf("steps %v, kept %v", host.calls, acc.kept)
	}
	data, _ := json.Marshal(placementGateRecord{})
	if strings.Contains(string(data), "pools") || strings.Contains(string(data), "covered") {
		t.Errorf("a record without pools carries them: %s", data)
	}
}

func TestGateRefusesAPoolBuiltOnTheFolder(t *testing.T) {
	g, host, _ := newTestGate(t)
	p := gatePool()
	p.Open = []string{"/mnt/fast/imports"}
	host.pools = []placementPool{p}
	_, err := g.acquire(context.Background(), gateTarget(), gateApproval())
	var r *PlacementGateRefusal
	if !errors.As(err, &r) || r.Changed || len(host.calls) != 0 {
		t.Fatalf("got %v with steps %v", err, host.calls)
	}
	if want := "the pool at /mnt/pool is built on /mnt/fast/imports itself, so files cannot move while it is mounted. Use a folder inside its disks"; !strings.Contains(err.Error(), want) {
		t.Errorf("refusal %q", err)
	}
	assertAsBefore(t, g, host)
}

func TestGatePoolLookupFailureChangesNothing(t *testing.T) {
	g, host, _ := newTestGate(t)
	host.fail["pools"] = errors.New("mountinfo unreadable")
	_, err := g.acquire(context.Background(), gateTarget(), gateApproval())
	if err == nil || !strings.Contains(err.Error(), "cannot tell which other pools show the folder") || len(host.calls) != 0 {
		t.Fatalf("got %v with steps %v", err, host.calls)
	}
	assertAsBefore(t, g, host)
}

// Every new step that can fail puts everything back, the covers included.
func TestGateWithAPoolRestoresOnFailure(t *testing.T) {
	stillOpen := busyReport(func(r *AccessReport) *AccessCategory { return &r.Processes },
		AccessItem{Kind: "process_open", PID: 4242, Command: "mergerfs", Path: "/mnt/fast/imports/movie.mkv"})
	cases := []struct {
		name    string
		fail    string
		reports []*AccessReport
		want    string
	}{
		{name: "covering", fail: "cover", want: "cannot keep the pool at /mnt/pool out of the folder"},
		{name: "the pool still has a file open", reports: []*AccessReport{clearReport(), stillOpen}, want: "command mergerfs path /mnt/fast/imports/movie.mkv"},
		{name: "withdrawing", fail: "apply-withdraw", want: "cannot withdraw the shares"},
		{name: "durability barrier", fail: "syncfs", want: "cannot flush"},
		{name: "final check", reports: []*AccessReport{clearReport(), clearReport(), stillOpen}, want: "after every way in was shut"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g, host, _ := newTestGate(t, c.reports...)
			host.pools = []placementPool{gatePool()}
			if c.fail != "" {
				host.fail[c.fail] = errors.New("injected failure")
			}
			_, err := g.acquire(context.Background(), gateTarget(), gateApproval())
			var r *PlacementGateRefusal
			if !errors.As(err, &r) || !r.Changed || r.RestoreErr != nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want a refusal saying %q that put everything back", err, c.want)
			}
			if !slices.Contains(host.calls, "uncover") || host.covered != nil {
				t.Errorf("steps %v, still covered %v", host.calls, host.covered)
			}
			assertAsBefore(t, g, host)
		})
	}
}

// A cover that will not come off keeps the record; the next reconciliation
// takes it off first and puts the rest back.
func TestGateUncoverFailureKeepsRecord(t *testing.T) {
	g, host, _ := newTestGate(t)
	host.pools = []placementPool{gatePool()}
	held, err := g.acquire(context.Background(), gateTarget(), gateApproval())
	if err != nil {
		t.Fatal(err)
	}
	host.fail["uncover"] = errors.New("device busy")
	if err := held.release(); err == nil || !strings.Contains(err.Error(), "cannot take the covers off") {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(g.recordPath()); err != nil {
		t.Fatalf("record gone: %v", err)
	}
	if host.raw == gateOrigRaw {
		t.Error("the view got its branches back while the covers were on")
	}
	delete(host.fail, "uncover")
	host.calls = nil
	placementGateMu.Lock()
	err = g.reconcile(context.Background())
	placementGateMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if host.calls[0] != "uncover" {
		t.Errorf("steps %v", host.calls)
	}
	assertAsBefore(t, g, host)
}

func TestGateReconcileAfterCrashUncoversFirst(t *testing.T) {
	g, host, _ := newTestGate(t)
	host.pools = []placementPool{gatePool()}
	if _, err := g.acquire(context.Background(), gateTarget(), gateApproval()); err != nil {
		t.Fatal(err)
	}
	placementGateMu.Lock()
	delete(placementGateLive, g.stateDir)
	placementGateMu.Unlock()
	placementBulk.closeWindow() // the process that held it is gone

	host.calls = nil
	restarted := &placementGate{stateDir: g.stateDir, host: host, access: &fakeAccess{reports: []*AccessReport{clearReport()}}, now: time.Now}
	placementGateMu.Lock()
	err := restarted.reconcile(context.Background())
	placementGateMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if len(host.calls) < 2 || host.calls[0] != "uncover" || host.calls[1] != "set-open" {
		t.Errorf("steps %v, want the covers off before the view reopens", host.calls)
	}
	assertAsBefore(t, g, host)
}

// poolNFSGate is a gate whose rule is shared over SMB only: NFS reaches the
// folder only through the pool's own export.
func poolNFSGate(t *testing.T) (*placementGate, *fakeGateHost, PlacementGateTarget) {
	g, host, _ := newTestGate(t)
	tg := gateTarget()
	tg.Shares[0].NFS = domain.NFSConfig{}
	host.files[tg.Config.SambaInclude] = render.Samba(tg.Shares)
	host.files[tg.Config.NFSExports] = render.Exports(tg.Shares)
	host.current = tg.Shares
	host.pools = []placementPool{gatePool()}
	return g, host, tg
}

func TestGatePoolExportOverNFSv3(t *testing.T) {
	t.Run("refused without approval", func(t *testing.T) {
		g, host, tg := poolNFSGate(t)
		host.v3, host.exports = true, []string{"/mnt/pool"}
		_, err := g.acquire(context.Background(), tg, gateApproval())
		var r *PlacementGateRefusal
		if !errors.As(err, &r) || r.Changed || len(host.calls) != 0 {
			t.Fatalf("got %v with steps %v", err, host.calls)
		}
		for _, want := range []string{"serves NFSv3", "export of /mnt/pool", "stays published"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal %q, want %q", err, want)
			}
		}
	})
	t.Run("cannot be told", func(t *testing.T) {
		g, host, tg := poolNFSGate(t)
		host.v3Err, host.exports = errors.New("permission denied"), []string{"/mnt/pool/imports"}
		if _, err := g.acquire(context.Background(), tg, gateApproval()); err == nil || !strings.Contains(err.Error(), "cannot be told whether the NFS server serves NFSv3") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("approved", func(t *testing.T) {
		g, host, tg := poolNFSGate(t)
		host.v3, host.exports = true, []string{"/mnt/pool"}
		a := gateApproval()
		a.StopNFSv3Exports = true
		held, err := g.acquire(context.Background(), tg, a)
		if err != nil {
			t.Fatal(err)
		}
		if len(held.Unverified) != 1 || !strings.Contains(held.Unverified[0], "NFSv3 clients of /mnt/pool") || !strings.Contains(held.Unverified[0], "only the folder in it is closed") {
			t.Errorf("unverified %v", held.Unverified)
		}
		if !slices.Contains(host.exports, "/mnt/pool") {
			t.Error("the pool's export was withdrawn")
		}
		if err := held.release(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(g.recordPath()); !errors.Is(err, os.ErrNotExist) || host.raw != gateOrigRaw || host.covered != nil {
			t.Errorf("not put back: %v %q %v", err, host.raw, host.covered)
		}
	})
	t.Run("export elsewhere or v4 only", func(t *testing.T) {
		for _, h := range []func(*fakeGateHost){
			func(h *fakeGateHost) { h.v3, h.exports = true, []string{"/mnt/pool/photos"} },
			func(h *fakeGateHost) { h.exports = []string{"/mnt/pool"} },
		} {
			g, host, tg := poolNFSGate(t)
			h(host)
			held, err := g.acquire(context.Background(), tg, gateApproval())
			if err != nil {
				t.Fatal(err)
			}
			if len(held.Unverified) != 0 {
				t.Errorf("unverified %v", held.Unverified)
			}
			if err := held.release(); err != nil {
				t.Fatal(err)
			}
		}
	})
}
