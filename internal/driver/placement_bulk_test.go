//go:build linux

package driver

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// Backups and windows exclude each other.
func TestGateAndBulkReadersExcludeEachOther(t *testing.T) {
	g, host, _ := newTestGate(t)
	done, err := placementBulk.read(context.Background(), nil, "backup")
	if err != nil {
		t.Fatal(err)
	}
	_, err = g.acquire(context.Background(), gateTarget(), gateApproval())
	var r *PlacementGateRefusal
	if !errors.As(err, &r) || !r.Busy || r.Changed || len(host.calls) != 0 || !strings.Contains(err.Error(), "backup") {
		t.Fatalf("got %v with steps %v", err, host.calls)
	}
	done()
	done() // twice is harmless

	held, err := g.acquire(context.Background(), gateTarget(), gateApproval())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	var log bytes.Buffer
	if _, err := placementBulk.read(ctx, &log, "backup"); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(log.String(), "Waiting") {
		t.Fatalf("a backup during a window: %v, log %q", err, log.String())
	}

	started := make(chan error, 1)
	go func() {
		done, err := placementBulk.read(context.Background(), io.Discard, "backup")
		if err == nil {
			done()
		}
		started <- err
	}()
	select {
	case err := <-started:
		t.Fatalf("the backup started while the window was held: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	if err := held.release(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-started:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the backup did not start after the window ended")
	}
}

// crashed forgets what the process that held a window knew. The view goes on
// serving the empty folder: mergerfs is a process of its own.
func crashed(g *placementGate) {
	placementGateMu.Lock()
	delete(placementGateLive, g.stateDir)
	placementGateMu.Unlock()
	placementBulk = &bulkReadGate{}
}

func reconcileGate(g *placementGate) error {
	placementGateMu.Lock()
	defer placementGateMu.Unlock()
	return g.reconcile(context.Background())
}

// A folder that could not be opened again fails backups, in the process that
// closed it and in the next one, until it is open.
func TestBackupsFailWhileAFolderStaysClosed(t *testing.T) {
	for _, how := range []string{"refused", "released", "crashed", "crashed, view not mounted", "record damaged"} {
		t.Run(how, func(t *testing.T) {
			g, host, _ := newTestGate(t)
			if how == "refused" {
				host.fail["syncfs"] = errors.New("I/O error")
				host.fail["set-open"] = errors.New("control file busy")
			}
			held, err := g.acquire(context.Background(), gateTarget(), gateApproval())
			if (err == nil) == (how == "refused") {
				t.Fatal(err)
			}
			host.fail["set-open"] = errors.New("control file busy")
			why := "control file busy"
			waiting := make(chan error, 1)
			if how == "refused" || how == "released" {
				go func() {
					_, err := placementBulk.read(context.Background(), io.Discard, "backup")
					waiting <- err
				}()
			} else {
				crashed(g)
			}
			record, _ := os.ReadFile(g.recordPath())
			switch how {
			case "released":
				err = held.release()
			case "crashed, view not mounted":
				host.mounted, why = false, "not mounted"
				err = reconcileGate(g)
			case "record damaged":
				if err := os.WriteFile(g.recordPath(), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
				why = "cannot be read"
				err = reconcileGate(g)
			case "crashed":
				err = reconcileGate(g)
			}
			if err == nil {
				t.Fatal("the folder was opened")
			}
			if how == "refused" || how == "released" {
				select {
				case err := <-waiting:
					if err == nil || !strings.Contains(err.Error(), why) {
						t.Fatalf("the backup that waited: %v", err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("the backup still waits")
				}
			}
			if _, err := placementBulk.read(context.Background(), nil, "backup"); err == nil || !strings.Contains(err.Error(), why) || !strings.Contains(err.Error(), "still closed") {
				t.Fatalf("a backup while the folder is closed: %v", err)
			}

			delete(host.fail, "set-open")
			host.mounted = true
			if err := os.WriteFile(g.recordPath(), record, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := reconcileGate(g); err != nil {
				t.Fatal(err)
			}
			done, err := placementBulk.read(context.Background(), nil, "backup")
			if err != nil {
				t.Fatal(err)
			}
			done()
			assertAsBefore(t, g, host)
		})
	}
}

// slowTouch is a machine that takes a while to go through the directories of a
// folder just opened again.
type slowTouch struct {
	*fakeGateHost
	walking, goOn chan bool
}

func (s slowTouch) touchTrees(ctx context.Context, dirs []string, limit time.Duration) (int, bool, error) {
	s.walking <- true
	<-s.goOn
	return s.fakeGateHost.touchTrees(ctx, dirs, limit)
}

// A window that opens while the one before it still walks the folder it opened
// again keeps its mark, so a share change does not open its folder.
func TestAWindowIsNotForgottenWithTheOneBefore(t *testing.T) {
	a, hostA, _ := newTestGate(t)
	slow := slowTouch{hostA, make(chan bool), make(chan bool)}
	a.host = slow
	b, hostB, _ := newTestGate(t)
	b.stateDir, hostB.recordPath = a.stateDir, a.recordPath() // the same agent
	heldA, err := a.acquire(context.Background(), gateTarget(), gateApproval())
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan error)
	go func() { released <- heldA.release() }()
	<-slow.walking
	heldB, err := b.acquire(context.Background(), gateTarget(), gateApproval())
	if err != nil {
		t.Fatal(err)
	}
	slow.goOn <- true
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	if err := reconcileGate(b); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(b.recordPath()); err != nil || hostB.raw == gateOrigRaw {
		t.Fatalf("a share change opened the folder of the second window: record %v, view %q", err, hostB.raw)
	}
	if err := heldB.release(); err != nil {
		t.Fatal(err)
	}
	assertAsBefore(t, b, hostB)
}

// A window asked for while one left by a crash is put back is still counted.
func TestPuttingAWindowBackDoesNotUncountTheNext(t *testing.T) {
	g, host, _ := newTestGate(t)
	if _, err := g.acquire(context.Background(), gateTarget(), gateApproval()); err != nil {
		t.Fatal(err)
	}
	crashed(g)
	slow := slowTouch{host, make(chan bool), make(chan bool)}
	left, next := *g, *g
	left.host = slow
	next.access = &fakeAccess{reports: []*AccessReport{viewReport(), clearReport()}}
	putBack := make(chan error)
	go func() { putBack <- reconcileGate(&left) }()
	<-slow.walking
	opened := make(chan *heldPlacementGate)
	go func() {
		h, err := next.acquire(context.Background(), gateTarget(), gateApproval())
		if err != nil {
			t.Error(err)
		}
		opened <- h
	}()
	for placementBulk.count() == 0 { // it waits for the lock
		time.Sleep(time.Millisecond)
	}
	slow.goOn <- true
	if err := <-putBack; err != nil {
		t.Fatal(err)
	}
	held := <-opened
	if held == nil {
		t.FailNow()
	}
	if placementBulk.count() != 1 {
		t.Fatal("a backup may start while the folder is closed")
	}
	if err := held.release(); err != nil {
		t.Fatal(err)
	}
}

func (b *bulkReadGate) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.windows
}

// Shares that lost their folder or a user, before a window or during it, keep
// neither the folder closed nor share changes locked. exportfs fails when the
// folder of any export is missing.
func TestADeadShareDoesNotKeepAWindowFromEnding(t *testing.T) {
	for _, when := range []string{"before", "during", "after a crash"} {
		t.Run(when, func(t *testing.T) {
			dir := t.TempDir()
			for _, d := range []string{"bin", "etc/exports.d", "srv/imports", "srv/old"} {
				if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			tool := strings.ReplaceAll("#!/bin/sh\n[ \"$1\" = -s ] && exec cat $D/etab\ncat $D/etc/exports.d/*.exports >$D/etab\n[ -d $D/srv/old ] || { echo no such folder >&2; exit 1; }\n", "$D", dir)
			if err := os.WriteFile(filepath.Join(dir, "bin/exportfs"), []byte(tool), 0o755); err != nil {
				t.Fatal(err)
			}
			tools := toolDirs
			t.Cleanup(func() { toolDirs = tools })
			toolDirs = []string{filepath.Join(dir, "bin")}

			g, host, _ := newTestGate(t, clearReport())
			nfs := domain.NFSConfig{Enabled: true, Clients: []domain.NFSClient{{Host: "desk.example", Squash: "root"}}}
			tg := gateTarget()
			tg.Rule.Rule.ClientPath = filepath.Join(dir, "srv/imports")
			tg.Config = exportsTestConfig(dir)
			tg.Shares = []domain.Share{
				{ID: "sh_i", Name: "imports", Path: tg.Rule.Rule.ClientPath, NFS: nfs},
				{ID: "sh_o", Name: "old", Path: filepath.Join(dir, "srv/old"), NFS: nfs, SMB: domain.SMBConfig{Enabled: true, ForceUser: "nobody-has-this-name"}},
			}
			real := linuxGateHost{NewLinux()}
			if err := real.applyShares(context.Background(), tg.Config, tg.Shares); err != nil {
				t.Fatal(err)
			}
			exports, _ := os.ReadFile(tg.Config.NFSExports)
			samba, _ := os.ReadFile(tg.Config.SambaInclude)
			g.host = realShares{host, real}
			lose := func() {
				if err := os.Remove(filepath.Join(dir, "srv/old")); err != nil {
					t.Fatal(err)
				}
			}
			if when == "before" {
				lose()
			}
			a := gateApproval()
			a.ClientPath = tg.Rule.Rule.ClientPath
			held, err := g.acquire(context.Background(), tg, a)
			if err != nil {
				t.Fatal(err)
			}
			if text, _ := os.ReadFile(filepath.Join(dir, "etab")); strings.Contains(string(text), "srv/imports") || !strings.Contains(string(text), "srv/old") {
				t.Fatalf("exported during the window: %s", text)
			}
			if when != "before" {
				lose()
			}
			if when == "after a crash" {
				crashed(g)
				err = reconcileGate(g)
			} else {
				err = held.release()
			}
			if err != nil {
				t.Fatal(err)
			}
			if e, _ := os.ReadFile(tg.Config.NFSExports); string(e) != string(exports) {
				t.Errorf("the exports are now %s", e)
			}
			if s, _ := os.ReadFile(tg.Config.SambaInclude); string(s) != string(samba) {
				t.Errorf("the Samba shares are now %s", s)
			}
			if _, err := os.Stat(g.recordPath()); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the record is still there: %v", err)
			}
		})
	}
}

// realShares is the made-up machine with the real share files.
type realShares struct {
	*fakeGateHost
	real linuxGateHost
}

func (r realShares) applyShares(ctx context.Context, cfg domain.SystemConfig, shares []domain.Share) error {
	return r.real.applyShares(ctx, cfg, shares)
}
func (r realShares) shareFile(path string) (string, bool, error) { return r.real.shareFile(path) }
func (r realShares) liveShares(ctx context.Context, _, nfs bool) (map[string]string, []string, error) {
	return r.real.liveShares(ctx, false, nfs)
}

// A backup tries once more to open a folder that stayed closed.
func TestABackupOpensAFolderThatStayedClosed(t *testing.T) {
	newTestGate(t)
	h := NewLinux()
	h.opsFile = filepath.Join(t.TempDir(), storageOpsFile)
	placementBulk.setLeft(filepath.Dir(h.opsFile), errors.New("control file busy"))
	record := h.placementGate().recordPath()
	if err := os.WriteFile(record, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.bulkRead(context.Background(), nil, "backup"); err == nil || !strings.Contains(err.Error(), "cannot be read") {
		t.Fatalf("a backup beside a damaged record: %v", err)
	}
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	done, err := h.bulkRead(context.Background(), nil, "backup")
	if err != nil {
		t.Fatal(err)
	}
	done()
}
