//go:build linux

package driver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/render"
)

const gateOrigRaw = "/mnt/fast/imports=RW,16M:/mnt/slow/imports=RW,16M"

// fakeGateHost is a machine with one view and a share layer that renders
// the same files the real one does.
type fakeGateHost struct {
	t          *testing.T
	recordPath string
	raw        string
	mounted    bool
	files      map[string]string
	current    []domain.Share
	calls      []string
	// failures by step name; "set-closed" fails closing the view, "set-open"
	// fails reopening it, "apply-withdraw" / "apply-restore" the share layer.
	fail          map[string]error
	stuckSMB      bool // Samba keeps serving a withdrawn share
	v3            bool
	v3Err         error
	disconnected  []string
	recordAtClose bool // the record existed when the view was first changed
	// Other pools over the branches, the directories now covered, and what
	// the record said when they were covered. exports is what nfsd serves
	// beyond the share list (a pool's own export).
	pools         []placementPool
	covered       []string
	recordAtCover string
	exports       []string
	// NFSv4 delegations: nfsFiles maps a path in the view or a pool to the
	// file it shows, delegs are the files delegated now. A recalled
	// delegation comes back at the next reading of the states, unless
	// keepDelegs; onRead runs before each reading.
	nfsFiles   map[string]fileKey
	delegs     map[fileKey]bool
	keepDelegs bool
	recalling  map[fileKey]bool
	onRead     func(n int)
	reads      int
	recalled   []string
	// touches are the change-time moves, with what the machine showed at
	// each; "touch" and "touch-trees" in fail make them fail, and
	// touchPartial makes the walk stop early.
	touches      []gateTouch
	touchPartial bool
}

// gateTouch is one call that moved change times forward: kind "dirs"
// (beneath the covers) or "trees", the folder covered or the view closed at
// the time, the rule's shares published, the record still there.
type gateTouch struct {
	kind      string
	dirs      []string
	covered   bool
	closed    bool
	published bool
	record    bool
}

func (f *fakeGateHost) touch(kind string, dirs []string) error {
	_, err := os.Stat(f.recordPath)
	f.touches = append(f.touches, gateTouch{kind: kind, dirs: slices.Clone(dirs), covered: len(f.covered) > 0,
		closed: f.raw != gateOrigRaw, published: slices.ContainsFunc(f.current, func(sh domain.Share) bool { return sh.Name == "imports" }),
		record: err == nil})
	return f.fail["touch-"+kind]
}

func (f *fakeGateHost) touchDirs(dirs []string) error { return f.touch("dirs", dirs) }

func (f *fakeGateHost) touchTrees(_ context.Context, dirs []string, limit time.Duration) (int, bool, error) {
	if limit <= 0 {
		f.t.Errorf("the walk was given no time (%s)", limit)
	}
	err := f.touch("trees", dirs)
	return 3, !f.touchPartial, err
}

func (f *fakeGateHost) nfsDelegations() (map[fileKey]bool, error) {
	f.reads++
	if f.onRead != nil {
		f.onRead(f.reads)
	}
	for k := range f.recalling {
		if !f.keepDelegs {
			delete(f.delegs, k)
		}
	}
	f.recalling = nil
	if err := f.fail["delegations"]; err != nil {
		return nil, err
	}
	out := map[fileKey]bool{}
	for k, v := range f.delegs {
		out[k] = v
	}
	return out, nil
}

func (f *fakeGateHost) recallDelegation(root, rel string, delegs map[fileKey]bool) (fileKey, bool, error) {
	k, ok := f.nfsFiles[filepath.Join(root, rel)]
	if !ok {
		return fileKey{}, false, os.ErrNotExist
	}
	if !delegs[k] {
		return k, false, nil
	}
	f.calls = append(f.calls, "recall")
	f.recalled = append(f.recalled, filepath.Join(root, rel))
	if f.recalling == nil {
		f.recalling = map[fileKey]bool{}
	}
	f.recalling[k] = true
	return k, true, nil
}

func (f *fakeGateHost) poolsOver([]string, string, string) ([]placementPool, error) {
	return f.pools, f.fail["pools"]
}

func (f *fakeGateHost) cover(_ string, dirs []string, _ []placementPool) error {
	f.calls = append(f.calls, "cover")
	data, _ := os.ReadFile(f.recordPath)
	f.recordAtCover = string(data)
	if err := f.fail["cover"]; err != nil {
		return err
	}
	f.covered = slices.Clone(dirs)
	return nil
}

func (f *fakeGateHost) uncover(string) error {
	f.calls = append(f.calls, "uncover")
	if err := f.fail["uncover"]; err != nil {
		return err
	}
	f.covered = nil
	return nil
}

func (f *fakeGateHost) viewBranches(string) (string, error) {
	if err := f.fail["read-closed"]; err != nil && f.raw != gateOrigRaw {
		delete(f.fail, "read-closed") // once
		return "", err
	}
	return f.raw, f.fail["read"]
}

func (f *fakeGateHost) setViewBranches(_ string, raw string) error {
	step := "set-open"
	if raw == gateOrigRaw && len(f.covered) > 0 {
		f.t.Error("the view was given its branches back while the folder was still covered")
	}
	if raw != gateOrigRaw {
		step = "set-closed"
		if _, err := os.Stat(f.recordPath); err == nil {
			f.recordAtClose = true
		}
	}
	f.calls = append(f.calls, step)
	if err := f.fail[step]; err != nil {
		return err
	}
	f.raw = raw
	return nil
}

func (f *fakeGateHost) viewMounted(string, string) error {
	if !f.mounted {
		return errors.New("/srv/imports is not mounted: the view did not come up")
	}
	return nil
}

func (f *fakeGateHost) verifyView(_, _ string, want []string) error {
	if !f.mounted || f.raw != gateOrigRaw {
		return errors.New("the view at /srv/imports shows other branches")
	}
	if !slices.Equal(want, []string{"/mnt/fast/imports=RW", "/mnt/slow/imports=RW"}) {
		return errors.New("unexpected wanted branches " + strings.Join(want, ":"))
	}
	return nil
}

func (f *fakeGateHost) applyShares(_ context.Context, cfg domain.SystemConfig, shares []domain.Share) error {
	step := "apply-restore"
	if len(shares) < len(gateShares()) {
		step = "apply-withdraw"
	}
	f.calls = append(f.calls, step)
	if err := f.fail[step]; err != nil {
		return err
	}
	if len(f.covered) > 0 && step == "apply-restore" {
		f.t.Error("the shares were published again while the folder was still covered")
	}
	f.files[cfg.SambaInclude] = render.Samba(shares)
	f.files[cfg.NFSExports] = render.Exports(shares)
	f.current = slices.Clone(shares)
	return nil
}

func (f *fakeGateHost) disconnectShare(_ context.Context, name string) error {
	f.calls = append(f.calls, "disconnect")
	if err := f.fail["disconnect"]; err != nil {
		return err
	}
	f.disconnected = append(f.disconnected, name)
	return nil
}

func (f *fakeGateHost) shareFile(path string) (string, bool, error) {
	text, ok := f.files[path]
	return text, ok, nil
}

func (f *fakeGateHost) liveShares(context.Context, bool, bool) (map[string]string, []string, error) {
	if err := f.fail["live"]; err != nil {
		delete(f.fail, "live") // fails once
		return nil, nil, err
	}
	smb := map[string]string{}
	nfs := slices.Clone(f.exports)
	for _, sh := range f.current {
		if sh.SMB.Enabled {
			smb[strings.ToLower(sh.Name)] = sh.Path
		}
		if sh.NFS.Enabled {
			nfs = append(nfs, sh.Path)
		}
	}
	if f.stuckSMB {
		smb["imports"] = "/srv/imports"
	}
	return smb, nfs, nil
}

func (f *fakeGateHost) nfsServesV3() (bool, error) { return f.v3, f.v3Err }

func (f *fakeGateHost) syncfs(string) error {
	f.calls = append(f.calls, "syncfs")
	return f.fail["syncfs"]
}

// fakeAccess answers CheckExclusiveAccess from a script: the nth call gets
// reports[n], the last one repeats. host, when set, is told of every check
// that keeps pools out, as "check-kept".
type fakeAccess struct {
	reports []*AccessReport
	n       int
	err     error
	host    *fakeGateHost
	kept    []map[uint64]bool
}

func (a *fakeAccess) keeping(kept map[uint64]bool) accessChecker { return keptFakeAccess{a, kept} }

type keptFakeAccess struct {
	a    *fakeAccess
	kept map[uint64]bool
}

func (k keptFakeAccess) CheckExclusiveAccess(ctx context.Context, dirs []string) (*AccessReport, error) {
	k.a.kept = append(k.a.kept, k.kept)
	if k.a.host != nil {
		k.a.host.calls = append(k.a.host.calls, "check-kept")
	}
	return k.a.CheckExclusiveAccess(ctx, dirs)
}

func (k keptFakeAccess) keeping(kept map[uint64]bool) accessChecker { return keptFakeAccess{k.a, kept} }

func (a *fakeAccess) CheckExclusiveAccess(context.Context, []string) (*AccessReport, error) {
	if a.err != nil {
		return nil, a.err
	}
	r := a.reports[min(a.n, len(a.reports)-1)]
	a.n++
	return r, nil
}

func clearReport() *AccessReport {
	r := &AccessReport{Exclusive: true}
	for _, c := range r.categories() {
		c.Status, c.Items = AccessClear, []AccessItem{}
	}
	return r
}

func busyReport(cat func(*AccessReport) *AccessCategory, items ...AccessItem) *AccessReport {
	r := clearReport()
	r.Exclusive = false
	c := cat(r)
	c.Status, c.Items = AccessInUse, items
	return r
}

// viewReport is what the access check sees before the view is closed: the
// view itself over the branches and the rule's own export through it.
func viewReport() *AccessReport {
	r := busyReport(func(r *AccessReport) *AccessCategory { return &r.Mounts },
		AccessItem{Kind: "mergerfs_view", MountPoint: "/srv/imports", Detail: "fuse.mergerfs placement-r1"},
		AccessItem{Kind: "mergerfs_view", MountPoint: "/mnt/alias", Detail: "fuse.mergerfs placement-r1"})
	r.NFS.Status, r.NFS.Reason = AccessUnknown, "1 export(s) still cover the directories"
	r.NFS.Items = []AccessItem{{Kind: "nfs_export", Export: "/srv/imports", Client: "*"}}
	return r
}

func gateShares() []domain.Share {
	return []domain.Share{
		{ID: "sh_1", Name: "imports", Path: "/srv/imports", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic},
			NFS: domain.NFSConfig{Enabled: true, FSID: 7, Clients: []domain.NFSClient{{Host: "*", Squash: "root"}}}},
		{ID: "sh_2", Name: "other", Path: "/srv/other", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}},
	}
}

func gateTarget() PlacementGateTarget {
	return PlacementGateTarget{
		Rule: PlacementActivationRecord{ID: "r1", State: "active", Rule: domain.PlacementRule{
			ClientPath: "/srv/imports",
			Primary:    domain.PlacementTier{Directories: []string{"/mnt/fast/imports"}, ReserveBytes: 16 << 20},
			Secondary:  &domain.PlacementTier{Directories: []string{"/mnt/slow/imports"}, ReserveBytes: 16 << 20},
			Direction:  "to_secondary",
		}},
		Config: domain.SystemConfig{SambaInclude: "/etc/samba/diskyard.conf", NFSExports: "/etc/exports.d/diskyard.exports"},
		Shares: gateShares(),
	}
}

func gateApproval() PlacementGateApproval {
	return PlacementGateApproval{RuleID: "r1", ClientPath: "/srv/imports", Shares: []string{"imports"},
		DisconnectClients: true, ApprovedBy: "admin", ApprovedAt: time.Date(2026, 12, 14, 3, 0, 0, 0, time.UTC)}
}

func newTestGate(t *testing.T, access ...*AccessReport) (*placementGate, *fakeGateHost, *fakeAccess) {
	t.Helper()
	dir := t.TempDir()
	tg := gateTarget()
	host := &fakeGateHost{t: t, recordPath: filepath.Join(dir, placementGateFile), raw: gateOrigRaw, mounted: true,
		files: map[string]string{
			tg.Config.SambaInclude: render.Samba(tg.Shares),
			tg.Config.NFSExports:   render.Exports(tg.Shares),
		}, current: tg.Shares, fail: map[string]error{}}
	if len(access) == 0 {
		access = []*AccessReport{viewReport(), clearReport()}
	}
	acc := &fakeAccess{reports: access, host: host}
	g := &placementGate{stateDir: dir, host: host, access: acc, drain: 60 * time.Millisecond, poll: 5 * time.Millisecond, recallWait: 40 * time.Millisecond, now: time.Now}
	placementBulk = &bulkReadGate{}
	t.Cleanup(func() {
		placementGateMu.Lock()
		delete(placementGateLive, dir)
		placementGateMu.Unlock()
		placementBulk = &bulkReadGate{}
	})
	return g, host, acc
}

// assertAsBefore checks the machine is exactly as it was before the window.
func assertAsBefore(t *testing.T, g *placementGate, host *fakeGateHost) {
	t.Helper()
	tg := gateTarget()
	if host.raw != gateOrigRaw {
		t.Errorf("the view serves %q, want %q", host.raw, gateOrigRaw)
	}
	if host.files[tg.Config.SambaInclude] != render.Samba(tg.Shares) || host.files[tg.Config.NFSExports] != render.Exports(tg.Shares) {
		t.Errorf("the share files are not what they were:\n%s\n%s", host.files[tg.Config.SambaInclude], host.files[tg.Config.NFSExports])
	}
	if _, err := os.Stat(g.recordPath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the window record is still there: %v", err)
	}
	if placementGateLive[g.stateDir] {
		t.Error("the window is still marked held")
	}
}

func auditEvents(t *testing.T, g *placementGate) []string {
	t.Helper()
	data, _ := os.ReadFile(filepath.Join(g.stateDir, placementGateAudit))
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var e struct{ Event, Outcome string }
		if json.Unmarshal([]byte(line), &e) == nil {
			out = append(out, e.Event)
		}
	}
	return out
}

func TestGateAcquireHoldsAndReleaseRestores(t *testing.T) {
	g, host, _ := newTestGate(t)
	held, err := g.acquire(context.Background(), gateTarget(), gateApproval())
	if err != nil {
		t.Fatal(err)
	}
	if host.raw != g.closedDir()+"=RO" {
		t.Errorf("the view serves %q, want the closed placeholder", host.raw)
	}
	if !host.recordAtClose {
		t.Error("the record of what the window changes was not on disk before the view was closed")
	}
	if strings.Contains(host.files["/etc/samba/diskyard.conf"], "[imports]") || strings.Contains(host.files["/etc/exports.d/diskyard.exports"], "/srv/imports") {
		t.Error("the rule's share and export are still published")
	}
	if !strings.Contains(host.files["/etc/samba/diskyard.conf"], "[other]") {
		t.Error("an unrelated share was withdrawn")
	}
	if !slices.Equal(host.disconnected, []string{"imports"}) {
		t.Errorf("disconnected %v, want imports", host.disconnected)
	}
	// Withdrawn only after the drain: closing the view comes first, the
	// share layer after, the barrier last.
	if want := []string{"set-closed", "apply-withdraw", "disconnect", "syncfs", "syncfs"}; !slices.Equal(host.calls, want) {
		t.Errorf("steps %v, want %v", host.calls, want)
	}
	var rec placementGateRecord
	data, _ := os.ReadFile(g.recordPath())
	if json.Unmarshal(data, &rec) != nil || rec.Phase != "held" || rec.ViewRaw != gateOrigRaw || rec.Approval.ApprovedBy != "admin" {
		t.Errorf("record %s", data)
	}
	if len(held.Unverified) != 0 {
		t.Errorf("unverified %v on an NFSv4-only server", held.Unverified)
	}
	if err := held.release(); err != nil {
		t.Fatal(err)
	}
	assertAsBefore(t, g, host)
	if err := held.release(); err != nil {
		t.Errorf("a second release: %v", err)
	}
	if ev := auditEvents(t, g); !slices.Equal(ev, []string{"approved", "held", "released"}) {
		t.Errorf("audit %v", ev)
	}
}

func TestGateRefusesWithoutChanging(t *testing.T) {
	foreignBind := busyReport(func(r *AccessReport) *AccessCategory { return &r.Mounts },
		AccessItem{Kind: "bind_mount", MountPoint: "/mnt/copy", Detail: "ext4 /dev/sdb1"})
	otherShare := busyReport(func(r *AccessReport) *AccessCategory { return &r.Samba },
		AccessItem{Kind: "smb_session", Share: "fastroot", Client: "laptop"})
	loop := busyReport(func(r *AccessReport) *AccessCategory { return &r.Block },
		AccessItem{Kind: "loop_backed", Path: "/mnt/fast/imports/disk.img", Device: "/dev/loop0"})
	unknown := clearReport()
	unknown.Exclusive, unknown.Samba.Status, unknown.Samba.Reason = false, AccessUnknown, "testparm unavailable"

	cases := []struct {
		name     string
		approval func(*PlacementGateApproval)
		target   func(*PlacementGateTarget)
		host     func(*fakeGateHost)
		report   *AccessReport
		want     string
	}{
		{name: "no approval", approval: func(a *PlacementGateApproval) { *a = PlacementGateApproval{} }, want: "no recorded approval"},
		{name: "no disconnect consent", approval: func(a *PlacementGateApproval) { a.DisconnectClients = false }, want: "clients are disconnected"},
		{name: "share not named", approval: func(a *PlacementGateApproval) { a.Shares = nil }, want: "does not name the share(s) imports"},
		{name: "stale share named", approval: func(a *PlacementGateApproval) { a.Shares = []string{"imports", "old"} }, want: "names old"},
		{name: "other rule", approval: func(a *PlacementGateApproval) { a.RuleID = "r2" }, want: "approval is for rule"},
		{name: "share list not live", target: func(tg *PlacementGateTarget) { tg.Shares[1].Comment = "changed" }, want: "not the one this machine serves"},
		{name: "nfsv3 served", host: func(h *fakeGateHost) { h.v3 = true }, want: "serves NFSv3"},
		{name: "nfsv3 unknown", host: func(h *fakeGateHost) { h.v3Err = errors.New("permission denied") }, want: "cannot be told whether the NFS server serves NFSv3"},
		{name: "view not serving", host: func(h *fakeGateHost) { h.mounted = false }, want: "not serving as recorded"},
		{name: "rule not active", target: func(tg *PlacementGateTarget) { tg.Rule.ID = "bad id" }, want: "not a placement rule id"},
		{name: "bind of a branch", report: foreignBind, want: "bind_mount mount /mnt/copy"},
		{name: "another share", report: otherShare, want: "smb_session client laptop share fastroot"},
		{name: "loop device", report: loop, want: "loop_backed path /mnt/fast/imports/disk.img"},
		{name: "cannot observe", report: unknown, want: "cannot be told who reaches the branches (samba: testparm unavailable)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			reports := []*AccessReport{viewReport(), clearReport()}
			if c.report != nil {
				reports = []*AccessReport{c.report}
			}
			g, host, _ := newTestGate(t, reports...)
			tg, a := gateTarget(), gateApproval()
			if c.target != nil {
				c.target(&tg)
			}
			if c.approval != nil {
				c.approval(&a)
			}
			if c.host != nil {
				c.host(host)
			}
			_, err := g.acquire(context.Background(), tg, a)
			var r *PlacementGateRefusal
			if !errors.As(err, &r) {
				t.Fatalf("got %v, want a refusal", err)
			}
			if !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "Nothing was changed") || r.Changed {
				t.Errorf("refusal %q, want it to say %q and that nothing changed", err, c.want)
			}
			if len(host.calls) != 0 {
				t.Errorf("the machine was changed: %v", host.calls)
			}
			host.mounted = true
			assertAsBefore(t, g, host)
			if ev := auditEvents(t, g); !slices.Equal(ev, []string{"refused"}) {
				t.Errorf("audit %v", ev)
			}
		})
	}
}

func TestGateRefusesWhileAnotherWindowIsRecorded(t *testing.T) {
	g, host, _ := newTestGate(t)
	if err := os.WriteFile(g.recordPath(), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := g.acquire(context.Background(), gateTarget(), gateApproval())
	if err == nil || !strings.Contains(err.Error(), "another maintenance window") || len(host.calls) != 0 {
		t.Fatalf("got %v with steps %v", err, host.calls)
	}
}

// A record that may not survive a crash refuses the window, and must not stay
// behind: it would refuse every later one.
func TestGateRecordThatCannotBeSyncedIsTakenAway(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every folder")
	}
	g, host, _ := newTestGate(t)
	if err := os.Chmod(g.stateDir, 0o300); err != nil {
		t.Fatal(err)
	}
	_, err := g.acquire(context.Background(), gateTarget(), gateApproval())
	if cerr := os.Chmod(g.stateDir, 0o700); cerr != nil {
		t.Fatal(cerr)
	}
	if err == nil || !strings.Contains(err.Error(), "cannot be saved") || !strings.Contains(err.Error(), "Nothing was changed") || len(host.calls) != 0 {
		t.Fatalf("got %v with steps %v", err, host.calls)
	}
	held, err := g.acquire(context.Background(), gateTarget(), gateApproval())
	if err != nil {
		t.Fatalf("the next window: %v", err)
	}
	raw, err := os.ReadFile(g.recordPath())
	if err != nil {
		t.Fatal(err)
	}
	var rec placementGateRecord
	if err := json.Unmarshal(raw, &rec); err != nil || time.Since(rec.Since) > time.Minute {
		t.Errorf("recorded as open since %v (%v)", rec.Since, err)
	}
	if err := held.release(); err != nil {
		t.Fatal(err)
	}
}

func TestGateNFSv3NeedsApprovalAndSaysWhatItCannotProve(t *testing.T) {
	g, host, _ := newTestGate(t)
	host.v3 = true
	a := gateApproval()
	a.StopNFSv3Exports = true
	held, err := g.acquire(context.Background(), gateTarget(), a)
	if err != nil {
		t.Fatal(err)
	}
	if len(held.Unverified) != 1 || !strings.Contains(held.Unverified[0], "NFSv3") {
		t.Errorf("unverified %v", held.Unverified)
	}
	if err := held.release(); err != nil {
		t.Fatal(err)
	}
	assertAsBefore(t, g, host)
}

// Every step that can fail after the first change puts everything back.
func TestGateRestoresOnFailureAtEachStep(t *testing.T) {
	stillOpen := busyReport(func(r *AccessReport) *AccessCategory { return &r.Processes },
		AccessItem{Kind: "process_open", PID: 4242, Command: "mergerfs", Path: "/mnt/fast/imports/movie.mkv"})
	nfsState := busyReport(func(r *AccessReport) *AccessCategory { return &r.NFS },
		AccessItem{Kind: "nfs_client", Client: "192.0.2.7", Detail: "holds 1 open/lock/delegation state(s)"})
	cases := []struct {
		name    string
		fail    string
		stuck   bool
		reports []*AccessReport
		want    string
		// keepShares: a client with a handle open is never disconnected.
		keepShares bool
	}{
		{name: "closing the view", fail: "set-closed", want: "cannot close the view"},
		{name: "reading the closed view", fail: "read-closed", want: "it cannot be told whether the view closed: injected failure"},
		{name: "drain times out", reports: []*AccessReport{viewReport(), stillOpen}, want: "process_open pid 4242 command mergerfs path /mnt/fast/imports/movie.mkv", keepShares: true},
		{name: "nfs state stays", reports: []*AccessReport{viewReport(), nfsState}, want: "nfs_client client 192.0.2.7", keepShares: true},
		{name: "withdrawing", fail: "apply-withdraw", want: "cannot withdraw the shares"},
		{name: "withdrawal not effective", stuck: true, want: "Samba still serves imports"},
		{name: "confirming withdrawal", fail: "live", want: "cannot confirm the shares were withdrawn"},
		{name: "disconnecting", fail: "disconnect", want: "cannot disconnect the clients of imports"},
		{name: "durability barrier", fail: "syncfs", want: "cannot flush the filesystem"},
		{name: "final check", reports: []*AccessReport{viewReport(), clearReport(), stillOpen}, want: "after every way in was shut"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g, host, _ := newTestGate(t, c.reports...)
			if c.fail != "" {
				host.fail[c.fail] = errors.New("injected failure")
			}
			host.stuckSMB = c.stuck
			_, err := g.acquire(context.Background(), gateTarget(), gateApproval())
			var r *PlacementGateRefusal
			if !errors.As(err, &r) || !r.Changed || r.RestoreErr != nil {
				t.Fatalf("got %v, want a refusal that put everything back", err)
			}
			if !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "put back as it was") {
				t.Errorf("refusal %q, want it to say %q", err, c.want)
			}
			host.stuckSMB = false
			if c.keepShares && (slices.Contains(host.calls, "apply-withdraw") || slices.Contains(host.calls, "disconnect")) {
				t.Errorf("shares were withdrawn or clients disconnected while handles were open: %v", host.calls)
			}
			assertAsBefore(t, g, host)
			if ev := auditEvents(t, g); !slices.Equal(ev, []string{"approved", "refused"}) {
				t.Errorf("audit %v", ev)
			}
		})
	}
}

func TestGateRestoresWhenCancelledDuringDrain(t *testing.T) {
	busy := busyReport(func(r *AccessReport) *AccessCategory { return &r.Processes }, AccessItem{Kind: "process_open", PID: 1})
	g, host, _ := newTestGate(t, viewReport(), busy)
	g.drain = time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := g.acquire(ctx, gateTarget(), gateApproval())
	if err == nil || !strings.Contains(err.Error(), "deadline exceeded") {
		t.Fatalf("got %v", err)
	}
	assertAsBefore(t, g, host)
}

// A restore that fails keeps the record, and the window is put back once
// the cause is gone: here by the reconciliation a share change runs.
func TestGateFailedRestoreKeepsRecordForReconciliation(t *testing.T) {
	g, host, _ := newTestGate(t)
	host.fail["syncfs"] = errors.New("I/O error")
	host.fail["set-open"] = errors.New("control file busy")
	_, err := g.acquire(context.Background(), gateTarget(), gateApproval())
	var r *PlacementGateRefusal
	if !errors.As(err, &r) || r.RestoreErr == nil || !strings.Contains(err.Error(), "Putting access back failed too") {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(g.recordPath()); err != nil {
		t.Fatalf("the record is gone after a failed restore: %v", err)
	}
	if placementGateLive[g.stateDir] {
		t.Error("a window nobody holds is marked held, so nothing would put it back")
	}
	delete(host.fail, "set-open")
	placementGateMu.Lock()
	err = g.reconcile(context.Background())
	placementGateMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	assertAsBefore(t, g, host)
}

// The agent dies while the window is held: the next start finds the record
// and puts the view and the shares back.
func TestGateReconcileAfterCrash(t *testing.T) {
	g, host, _ := newTestGate(t)
	if _, err := g.acquire(context.Background(), gateTarget(), gateApproval()); err != nil {
		t.Fatal(err)
	}
	placementGateMu.Lock()
	delete(placementGateLive, g.stateDir) // the process that held it is gone
	placementGateMu.Unlock()

	restarted := &placementGate{stateDir: g.stateDir, host: host, access: &fakeAccess{reports: []*AccessReport{clearReport()}}, now: time.Now}
	placementGateMu.Lock()
	err := restarted.reconcile(context.Background())
	placementGateMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	assertAsBefore(t, g, host)
	if ev := auditEvents(t, g); ev[len(ev)-1] != "restored after a crash" {
		t.Errorf("audit %v", ev)
	}
}

// After a reboot with the view not mounted, the shares are not published
// over the empty folder under its mount point.
func TestGateReconcileKeepsSharesOffWithoutTheView(t *testing.T) {
	g, host, _ := newTestGate(t)
	if _, err := g.acquire(context.Background(), gateTarget(), gateApproval()); err != nil {
		t.Fatal(err)
	}
	placementGateMu.Lock()
	delete(placementGateLive, g.stateDir)
	host.mounted = false
	host.calls = nil
	err := g.reconcile(context.Background())
	placementGateMu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "shares stay withdrawn") {
		t.Fatalf("got %v", err)
	}
	if len(host.calls) != 0 {
		t.Errorf("steps %v with no view mounted", host.calls)
	}
	if _, err := os.Stat(g.recordPath()); err != nil {
		t.Errorf("record gone: %v", err)
	}
}

// Share changes wait for the window: rendering every share would publish
// the withdrawn ones again.
func TestShareChangesRefusedWhileWindowHeld(t *testing.T) {
	dir := t.TempDir()
	h := &LinuxHost{opsFile: filepath.Join(dir, storageOpsFile)}
	placementGateMu.Lock()
	placementGateLive[dir] = true
	placementGateMu.Unlock()
	t.Cleanup(func() { placementGateMu.Lock(); delete(placementGateLive, dir); placementGateMu.Unlock() })
	if _, err := h.ApplyShares(context.Background(), domain.SystemConfig{}, nil); err == nil || !strings.Contains(err.Error(), "maintenance window") {
		t.Fatalf("got %v", err)
	}

	// A window left by a crash that cannot be put back (its view is not
	// mounted here) keeps refusing, with the reason.
	placementGateMu.Lock()
	delete(placementGateLive, dir)
	placementGateMu.Unlock()
	rec, _ := json.Marshal(placementGateRecord{RuleID: "r1", ClientPath: "/srv/dy-gate-test-not-mounted", FSName: "placement-r1"})
	if err := os.WriteFile(filepath.Join(dir, placementGateFile), rec, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.ApplyShares(context.Background(), domain.SystemConfig{}, nil); err == nil || !strings.Contains(err.Error(), "shares stay withdrawn") {
		t.Fatalf("got %v", err)
	}
}

func TestPlacementWindowAcquireRelease(t *testing.T) {
	g, host, _ := newTestGate(t)
	var w exclusiveAccess = placementWindow{gate: g, target: gateTarget(), approval: gateApproval()}
	release, err := w.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	assertAsBefore(t, g, host)
}
