//go:build linux

package driver

// The exclusive-access gate: what makes "nobody can use this folder" true for
// a maintenance window, so the mover can work on an active placement rule's
// branches (issue #14, "Safe movement" step 1).
//
// Order of the steps, and why. Every step before the window is held is taken
// back if a later one fails, and the record of what was changed is written
// to the agent's state directory before the first change.
//
//  1. Approval. Nothing happens without a recorded approval that names the
//     rule, its client path, exactly the shares that serve it, and says their
//     clients will be disconnected. It is written to the audit log.
//  2. Read-only checks: the view is mounted and serves exactly the rule's
//     branches in their modes (activation's own verification), the share
//     list the caller gave is the one the machine serves (rendering it gives
//     the files on disk byte for byte), and CheckExclusiveAccess shows nobody
//     the gate could not remove anyway (a bind of a branch, a loop device, a
//     share or export that is not the rule's). Those refuse here, before
//     anything changes.
//  3. Recall NFSv4 delegations on the folder's files (see "Delegations"
//     below), which changes nothing; then close the view. Its branch list
//     is swapped, through the mergerfs control file, for one empty
//     read-only directory of the agent's. From that moment no new open,
//     create, rename or delete reaches the files from any path: the client
//     path, any bind of the view, the container mounts of it, Samba and
//     nfsd all go through the same mergerfs process.
//     Handles already open keep working (mergerfs holds their branch files),
//     which is what lets them finish and be seen to finish.
//  4. Drain, bounded: CheckExclusiveAccess on the branches until every
//     category is clear. A handle that stays open past the limit refuses the
//     window; nothing is ever killed.
//  5. Withdraw the rule's shares and exports (the files are rendered as the
//     share layer does), check they are gone, close the shares' SMB sessions.
//     The other shares are not checked again, here or when the shares are
//     put back: one that lost its folder or a user must not keep this folder
//     closed.
//  6. Durability barrier: syncfs on every branch filesystem, so everything
//     Samba and nfsd acknowledged (including through async exports) is on
//     disk before the mover reads it.
//  7. Final CheckExclusiveAccess: it is a snapshot, so it is taken after
//     every way in is shut. Anything not clear puts everything back.
//
// Why the export is withdrawn after the drain and not before. On the real
// kernel (6.12, nfs-utils 2.8) withdrawing an export strands the NFSv4 open
// state of a client that had a file open: its CLOSE no longer takes effect
// and the state stays until nfsd restarts. With the view closed and the
// export still published, the same client's CLOSE released the state at
// once in every case tried on a test VM, and new NFS opens already fail at
// the view. Samba is withdrawn at the same point for the same reason: its
// clients disconnect only once they have closed, and flushed,
// their files. So the gate never disconnects a client with a file open; it
// refuses instead, and that client never notices more than new opens failing
// for the drain time.
//
// Why closing the view and not one of the alternatives.
//   - Stopping the mount unit: umount refuses while anyone has a file or a
//     working directory in the view (correct, but then the window can never
//     open on a busy share), a bind of the view keeps the mergerfs process
//     and the files reachable after the original is gone, and the empty
//     folder under the mount point is then writable: a writer there puts
//     files on the OS disk that the view hides again when it returns.
//   - Remounting read-only: new readers still open files, so handles never
//     drain, and the view still reaches the branches, so the access check
//     can never be clear.
//   - Closing the view keeps the mount point covered (nothing falls through
//     to the OS disk), blocks every alias at once, leaves the physical
//     branches untouched for the mover, and is undone by writing the
//     recorded branch list back. It is runtime state only: a reboot mounts
//     the view from /etc/fstab with its real branches.
// The placeholder is an empty, read-only directory, not an empty branch
// list: with no branch at all mergerfs stops answering for its own control
// file once the kernel's cache of it expires, and the view could then not
// be opened again without a remount. What clients see in the window is an
// empty, read-only folder; the approval says the folder is offline.
//
// NFSv3 and async exports. NFSv3 keeps no open state on the server, so no
// observation shows a v3 client has stopped. A share whose export the
// running nfsd serves over v3 refuses the window unless the approval also
// says that export is stopped for the window. Then the gate guarantees:
// no v3 request reaches the files during the window (the view is closed and
// the export withdrawn), and every write nfsd acknowledged before the
// window, through sync or async exports, is on disk (the syncfs barrier). It
// cannot guarantee that a v3 client has nothing buffered: data a client has
// not yet sent, or sent UNSTABLE and not committed, stays on the client; its
// later WRITE or COMMIT fails during the window and the client reports the
// error at close or fsync, or, after the window, lands wherever the name
// leads then. The held window carries that sentence in Unverified. An async
// export is otherwise covered by the barrier; what async itself risks (a
// server crash losing acknowledged data) is outside the window.
//
// Handles a client caches. An SMB client may keep a file open on the server
// after its application closed it (a leased handle; the Linux CIFS client's
// deferred close). On the test VM a CIFS mount with the default closetimeo
// kept a RWH-leased handle of a closed file open in smbd for longer than the
// drain, so the window refused; with closetimeo=0 it opened. The server
// cannot tell such a handle from one an application still writes through,
// so the gate does not disconnect it: it refuses, naming the file.
//
// Delegations. An NFSv4 client that closed a file may keep a delegation on
// it for minutes, and nfsd keeps the file open in the mount it exports
// meanwhile: the view, or a pool over the disks. mergerfs then keeps the
// branch file open, and the drain would wait out its limit for a file no
// application uses. So, once the checks have passed and before the view is
// closed or anything covered (after that no path leads to the file), the
// gate asks for them back (placement_gate_recall.go): each file a mergerfs
// process of the view or a kept pool holds open under the rule's directories
// whose inode in that mount nfsd names in a delegation is opened for writing
// without blocking, through that mount. The open conflicts with nfsd's lease
// and fails at once without reaching mergerfs, and nfsd recalls the
// delegation. A client that no longer uses the file gives it back; one where
// an application still has it open keeps an ordinary open state, and the
// drain refuses as before. The gate waits a few seconds for them, looks once
// more for a delegation taken meanwhile, and goes on; the drain decides.
//
// Lingering NFSv4 state. If a client's state stays after the drain (a
// client that does not answer the recall, or one that closed while an
// earlier withdrawal stranded its state), the window refuses. The only way
// to drop such state is to restart nfsd or expire the client, both of which
// cut every export of every client, not just this folder's; the gate does
// neither, and has no approval for it.
//
// After a crash. The record is written before the view is closed. At start
// (UseStateDir), and before any later share change, a record left by a
// process that no longer holds it is reconciled: the view gets its recorded
// branch list back and is verified, the recorded share list is applied and
// verified, then the record goes. If the view is not mounted at all the
// shares are not published over the empty folder under it; the record
// stays and says what to do.
//
// After the window. NFS clients that looked into the folder while it was
// closed may have cached it empty, or a name in it missing, under the change
// attribute its directories had all along. So when the window is put back,
// by release, by a refusal after something was changed, or from the record
// after a crash or reboot, the change time of the rule's directories is
// moved forward beneath the covers before the folder is shown again, and
// once more for them and every directory below them after it is shown
// (placement_gate_touch.go). A failure there is logged and audited; it never
// keeps the folder closed.
//
// Share changes during a window are refused: the share layer renders every
// share at once, so an edit would publish the withdrawn shares again and the
// release would then overwrite the edit.
//
// Other pools over the same disks. A mergerfs pool over whole disks (one
// pool over every data disk) shows the rule's folders too, and neither
// closing the view nor withdrawing the rule's shares closes that way in; the
// pool itself cannot be closed, since everything else lives in it. So while
// the window is held each of the rule's directories such a pool shows is
// covered: an empty read-only directory of the agent's is mounted on top of
// it (placement_cover_linux.go). The pool finds files by path, so it reaches
// the cover from then on, whichever mount, container, share or export a
// request came in by; what it already has open shows as open files of its
// mergerfs process, which the drain waits for. Its mounts, shares and
// exports are then no way in for the access check (AccessObserver.kept). The
// covers go on after the view is closed and before the drain, and come off
// first when access is given back, before the view gets its branches back.
// The record names the covered directories before they are covered; after a
// crash the covers are found by what they show, and are taken off. Limits:
//   - A pool built on one of the rule's directories itself, or on a folder
//     inside one, cannot be kept out (a read-only branch is marked so by
//     mergerfs for good): the window refuses while it is mounted.
//   - A container or bind mount of the disks themselves still refuses the
//     window, as before; only mergerfs pools are kept out.
//   - An export of the pool stays published: only the folder in it is
//     closed. Served over NFSv3, it needs the same approval as the rule's own
//     export, and the same sentence goes into Unverified.
//   - Tools outside Diskyard that read the pool or the disks meanwhile (a
//     backup, snapraid from cron) see the folder empty. Diskyard's own
//     backups, copies and parity runs wait for the window (placement_bulk.go).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
	"diskyard/internal/render"
)

// PlacementGateApproval is an admin's consent to take one rule's folder
// offline for a window. Every field is required except StopNFSv3Exports,
// which is required when a share is exported over NFSv3.
type PlacementGateApproval struct {
	RuleID     string `json:"ruleId"`
	ClientPath string `json:"clientPath"`
	// Shares names every share at or under the client path, exactly.
	Shares []string `json:"shares"`
	// DisconnectClients acknowledges that the folder is unavailable during
	// the window and the shares' clients are disconnected.
	DisconnectClients bool `json:"disconnectClients"`
	// StopNFSv3Exports acknowledges that an export served over NFSv3 is
	// withdrawn, or, for an export of another pool over the disks, that the
	// folder in it is closed, and that buffered v3 client writes cannot be
	// verified.
	StopNFSv3Exports bool      `json:"stopNfsv3Exports,omitempty"`
	ApprovedBy       string    `json:"approvedBy"`
	ApprovedAt       time.Time `json:"approvedAt"`
}

// PlacementGateTarget is the rule a window is for and the shares the machine
// serves, as the server last applied them.
type PlacementGateTarget struct {
	Rule   PlacementActivationRecord
	Config domain.SystemConfig
	Shares []domain.Share
}

// exclusiveAccess is what the mover depends on: hold the window, then
// release it.
type exclusiveAccess interface {
	Acquire(ctx context.Context) (release func() error, err error)
}

// accessChecker is CheckExclusiveAccess.
type accessChecker interface {
	CheckExclusiveAccess(ctx context.Context, dirs []string) (*AccessReport, error)
	// keeping is the same check for a window that keeps the pools in kept
	// (by device) out of the directories.
	keeping(kept map[uint64]bool) accessChecker
}

// placementGateHost is the machine as the gate changes it.
type placementGateHost interface {
	viewBranches(clientPath string) (string, error)
	setViewBranches(clientPath, raw string) error
	viewMounted(clientPath, fsname string) error
	verifyView(clientPath, fsname string, want []string) error
	applyShares(ctx context.Context, cfg domain.SystemConfig, shares []domain.Share) error
	disconnectShare(ctx context.Context, name string) error
	// shareFile reads a rendered share file; found is false when it is absent.
	shareFile(path string) (text string, found bool, err error)
	// liveShares lists what Samba (name → path) and nfsd (paths) serve.
	liveShares(ctx context.Context, smb, nfs bool) (map[string]string, []string, error)
	nfsServesV3() (bool, error)
	syncfs(dir string) error
	// poolsOver finds the mergerfs pools that show dirs, other than the
	// rule's view at clientPath named fsname and its binds.
	poolsOver(dirs []string, clientPath, fsname string) ([]placementPool, error)
	// cover keeps pools out of dirs; uncover takes every cover off, whoever
	// put it on, and does nothing when there is none.
	cover(coverDir string, dirs []string, pools []placementPool) error
	uncover(coverDir string) error
	// nfsDelegations lists the files NFSv4 clients hold delegations on;
	// recallDelegation asks for the one on rel under root back, when that
	// file is in delegs (placement_gate_recall.go).
	nfsDelegations() (map[fileKey]bool, error)
	recallDelegation(root, rel string, delegs map[fileKey]bool) (fileKey, bool, error)
	// touchDirs moves the change time of each of dirs forward, beneath its
	// cover while it has one; touchTrees does so for dirs and every
	// directory below them until limit has passed, and says whether it got
	// through (placement_gate_touch.go).
	touchDirs(dirs []string) error
	touchTrees(ctx context.Context, dirs []string, limit time.Duration) (n int, complete bool, err error)
}

const (
	placementGateFile   = "placement-gate.json"
	placementGateAudit  = "placement-gate-audit.log"
	placementGateClosed = "placement-gate-closed"
	placementGateCover  = "placement-gate-cover"
)

// placementGateMu orders share-layer changes against windows in this
// process; placementGateLive names the state directories whose window this
// process holds (a record without an entry was left by a crash).
var (
	placementGateMu   sync.Mutex
	placementGateLive = map[string]bool{}
)

type placementGate struct {
	stateDir string
	host     placementGateHost
	access   accessChecker
	drain    time.Duration
	poll     time.Duration
	// recallWait bounds the wait for NFSv4 delegations to come back.
	recallWait time.Duration
	// touchLimit bounds the walk that moves the change time of the folder's
	// directories forward after a window (placementTouchLimit when zero).
	touchLimit time.Duration
	now        func() time.Time
}

// placementGateRecord is what a window changed, written before the change.
type placementGateRecord struct {
	RuleID     string                `json:"ruleId"`
	ClientPath string                `json:"clientPath"`
	FSName     string                `json:"fsname"`
	Branches   []string              `json:"branches"`
	ViewWant   []string              `json:"viewWant"`
	ViewRaw    string                `json:"viewRaw"`
	Config     domain.SystemConfig   `json:"config"`
	Shares     []domain.Share        `json:"shares"`
	Withdrawn  []string              `json:"withdrawn"`
	SambaText  string                `json:"sambaText"`
	SambaFound bool                  `json:"sambaFound"`
	NFSText    string                `json:"nfsText"`
	NFSFound   bool                  `json:"nfsFound"`
	Approval   PlacementGateApproval `json:"approval"`
	// Pools are the other pools over the branches the window keeps out, and
	// Covered the directories it covers to do so; PoolExports the NFS
	// exports that reach the folder through them, when nfsd may serve v3.
	Pools       []placementPool `json:"pools,omitempty"`
	Covered     []string        `json:"covered,omitempty"`
	PoolExports []string        `json:"poolExports,omitempty"`
	Phase       string          `json:"phase"` // closing | held
	Since       time.Time       `json:"since"`
}

// PlacementGateRefusal says why a window was not opened and who is in the
// way. Changed is true when something had been changed and was put back.
type PlacementGateRefusal struct {
	ClientPath string
	Reason     string
	InTheWay   []AccessItem
	Changed    bool
	RestoreErr error
	RecordPath string
	// Busy: something still held the folder when the window gave up
	// waiting; nothing was forced, and trying later may work.
	Busy bool
}

func (e *PlacementGateRefusal) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "exclusive access to %s was not established: %s", e.ClientPath, e.Reason)
	if len(e.InTheWay) > 0 {
		b.WriteString(". In the way: ")
		for i, it := range e.InTheWay {
			if i > 0 {
				b.WriteString("; ")
			}
			b.WriteString(describeAccessItem(it))
		}
	}
	switch {
	case e.RestoreErr != nil:
		fmt.Fprintf(&b, ". Putting access back failed too: %v. What was changed is recorded in %s; diskyardd puts it back at its next start or share change", e.RestoreErr, e.RecordPath)
	case e.Changed:
		b.WriteString(". Everything was put back as it was")
	default:
		b.WriteString(". Nothing was changed")
	}
	return b.String()
}

func describeAccessItem(it AccessItem) string {
	parts := []string{it.Kind}
	add := func(k, v string) {
		if v != "" {
			parts = append(parts, k+" "+v)
		}
	}
	if it.PID > 0 {
		add("pid", fmt.Sprint(it.PID))
	}
	add("command", it.Command)
	add("path", it.Path)
	add("mount", it.MountPoint)
	add("client", it.Client)
	add("share", it.Share)
	add("export", it.Export)
	add("", it.Detail)
	return strings.Join(parts, " ")
}

// heldPlacementGate is an open window.
type heldPlacementGate struct {
	g    *placementGate
	rec  placementGateRecord
	once sync.Once
	err  error
	// Unverified lists what the window could not prove (NFSv3 clients).
	Unverified []string
}

func (h *heldPlacementGate) release() error {
	h.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		h.err = h.g.end(ctx, h.rec)
		h.g.audit("released", h.rec, h.err)
	})
	return h.err
}

// placementWindow binds a gate to one rule and approval for the mover.
type placementWindow struct {
	gate     *placementGate
	target   PlacementGateTarget
	approval PlacementGateApproval
}

func (w placementWindow) Acquire(ctx context.Context) (func() error, error) {
	h, err := w.gate.acquire(ctx, w.target, w.approval)
	if err != nil {
		return nil, err
	}
	return h.release, nil
}

// recallIdle asks NFSv4 clients for their delegations on files back before
// the window is asked for (placement_gate_recall.go).
func (w placementWindow) recallIdle(ctx context.Context, files []placementBranchFile) bool {
	return w.gate.recallIdle(ctx, w.target, files)
}

// end puts a window this process holds back. When that fails no process holds
// it any more: its record stays, and the next share change, backup or start
// tries again. When it worked, the mark went with the record, and one there now
// is that of a later window.
func (g *placementGate) end(ctx context.Context, rec placementGateRecord) error {
	err := g.restore(ctx, rec, false)
	placementBulk.closeWindow(g.stateDir, err)
	if err != nil {
		placementGateMu.Lock()
		delete(placementGateLive, g.stateDir)
		placementGateMu.Unlock()
	}
	return err
}

func (g *placementGate) recordPath() string { return filepath.Join(g.stateDir, placementGateFile) }
func (g *placementGate) closedDir() string  { return filepath.Join(g.stateDir, placementGateClosed) }
func (g *placementGate) coverDir() string   { return filepath.Join(g.stateDir, placementGateCover) }

// kept are the pools a window keeps out, by device.
func (rec placementGateRecord) kept() map[uint64]bool {
	if len(rec.Pools) == 0 {
		return nil
	}
	kept := map[uint64]bool{}
	for _, p := range rec.Pools {
		kept[p.Dev] = true
	}
	return kept
}

// check is CheckExclusiveAccess on the branches, the kept pools kept out.
func (g *placementGate) check(ctx context.Context, rec placementGateRecord) (*AccessReport, error) {
	a := g.access
	if kept := rec.kept(); kept != nil {
		a = a.keeping(kept)
	}
	return a.CheckExclusiveAccess(ctx, rec.Branches)
}

// acquire opens the window or refuses with who is in the way, leaving the
// machine as it was.
func (g *placementGate) acquire(ctx context.Context, t PlacementGateTarget, a PlacementGateApproval) (*heldPlacementGate, error) {
	if !placementBulk.openWindow() {
		rec := placementGateRecord{RuleID: t.Rule.ID, ClientPath: t.Rule.Rule.ClientPath, Approval: a}
		r := g.refuse(rec.ClientPath, "a backup, copy or parity run of diskyardd is reading files, and would find the folder empty; try again when it has finished", nil)
		r.Busy = true
		g.audit("refused", rec, r)
		return nil, r
	}
	placementGateMu.Lock()
	rec, seen, err := g.prepare(ctx, t, a)
	if err == nil {
		rec.Since = g.now().UTC()
		err = g.writeRecord(rec)
		if err == nil {
			placementGateLive[g.stateDir] = true
		} else {
			// It may be there although it was not saved for sure, and would
			// refuse every later window. prepare found none, so it is ours.
			_ = os.Remove(g.recordPath())
			err = g.refuse(rec.ClientPath, "the record of what the window changes cannot be saved: "+err.Error(), nil)
		}
	}
	placementGateMu.Unlock()
	if err != nil {
		placementBulk.closeWindow(g.stateDir, nil)
		g.audit("refused", rec, err)
		return nil, err
	}
	g.audit("approved", rec, nil)

	held, err := g.close(ctx, &rec, seen)
	if err == nil {
		g.audit("held", rec, nil)
		return held, nil
	}
	var r *PlacementGateRefusal
	if !errors.As(err, &r) {
		r = &PlacementGateRefusal{ClientPath: rec.ClientPath, Reason: err.Error()}
	}
	r.Changed = true
	r.RecordPath = g.recordPath()
	restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	r.RestoreErr = g.end(restoreCtx, rec)
	g.audit("refused", rec, r)
	return nil, r
}

func (g *placementGate) refuse(clientPath, reason string, items []AccessItem) *PlacementGateRefusal {
	return &PlacementGateRefusal{ClientPath: clientPath, Reason: reason, InTheWay: items, RecordPath: g.recordPath()}
}

// prepare checks everything that can be checked without changing anything
// and returns the record of what the window will change, with what its
// access check saw.
func (g *placementGate) prepare(ctx context.Context, t PlacementGateTarget, a PlacementGateApproval) (placementGateRecord, *AccessReport, error) {
	rec, err := g.prepareRecord(ctx, t, a)
	if err != nil {
		return rec, nil, err
	}
	report, err := g.check(ctx, rec)
	if err != nil {
		return rec, nil, g.refuse(rec.ClientPath, "cannot check who can reach the branches: "+err.Error(), nil)
	}
	if items, why := gateBlockers(report, rec.ClientPath, rec.FSName, gateAffected(t.Shares, rec.ClientPath)); len(items) > 0 || why != "" {
		if why == "" {
			why = "something reaches the branches that the window cannot take away"
		}
		return rec, nil, g.refuse(rec.ClientPath, why, items)
	}
	if err := ctx.Err(); err != nil {
		return rec, nil, g.refuse(rec.ClientPath, err.Error(), nil)
	}
	return rec, report, nil
}

// gateAffected are the shares at or under the client path, by lower-case
// name.
func gateAffected(shares []domain.Share, cp string) map[string]domain.Share {
	affected := map[string]domain.Share{}
	for _, sh := range shares {
		if (sh.SMB.Enabled || sh.NFS.Enabled) && gateUnder(filepath.Clean(sh.Path), cp) {
			affected[strings.ToLower(sh.Name)] = sh
		}
	}
	return affected
}

// prepareRecord is prepare up to the access check.
func (g *placementGate) prepareRecord(ctx context.Context, t PlacementGateTarget, a PlacementGateApproval) (placementGateRecord, error) {
	rule := t.Rule
	cp, err := placementPath(rule.Rule.ClientPath, "client path")
	rec := placementGateRecord{RuleID: rule.ID, ClientPath: cp, Approval: a, Phase: "closing", Config: t.Config, Shares: t.Shares}
	if err != nil {
		return rec, g.refuse(rule.Rule.ClientPath, err.Error(), nil)
	}
	no := func(format string, args ...any) error { return g.refuse(cp, fmt.Sprintf(format, args...), nil) }
	if g.stateDir == "" {
		return rec, no("diskyardd has no state directory, so a window could not be put back after a crash")
	}
	if _, err := os.Stat(g.recordPath()); err == nil || !errors.Is(err, os.ErrNotExist) {
		return rec, no("another maintenance window is held, or one left by a crash has not been put back yet (%s)", g.recordPath())
	}
	if !placementIDRe.MatchString(rule.ID) {
		return rec, no("the rule id %q is not a placement rule id", rule.ID)
	}
	rec.FSName = placementFSNamePrefix + rule.ID
	branches, err := placementViewBranches(rule.Rule)
	if err != nil {
		return rec, no("%v", err)
	}
	view := placementView{Branches: branches}
	if rule.State == "draining" {
		view = placementDrainView(view, rule.KeepTier)
	}
	rec.ViewWant = view.branchModes()
	for _, b := range branches {
		rec.Branches = append(rec.Branches, b.Dir)
	}

	// The approval.
	affected := gateAffected(t.Shares, cp)
	for _, sh := range affected {
		rec.Withdrawn = append(rec.Withdrawn, sh.Name)
	}
	sort.Strings(rec.Withdrawn)
	switch {
	case a.ApprovedBy == "" || a.ApprovedAt.IsZero():
		return rec, no("the window has no recorded approval: say who approved it and when")
	case a.RuleID != rule.ID || filepath.Clean(a.ClientPath) != cp:
		return rec, no("the approval is for rule %q at %q, not rule %q at %s", a.RuleID, a.ClientPath, rule.ID, cp)
	case !a.DisconnectClients:
		return rec, no("the approval does not say that the folder goes offline and its clients are disconnected")
	}
	approved := map[string]bool{}
	for _, n := range a.Shares {
		approved[strings.ToLower(n)] = true
	}
	var missing, extra []string
	for n, sh := range affected {
		if !approved[n] {
			missing = append(missing, sh.Name)
		}
	}
	for n := range approved {
		if _, ok := affected[n]; !ok {
			extra = append(extra, n)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 {
		return rec, no("the approval does not name the share(s) %s, which serve this folder and would be taken offline", strings.Join(missing, ", "))
	}
	if len(extra) > 0 {
		return rec, no("the approval names %s, which do not serve this folder now: approve the window again for the shares it really takes offline", strings.Join(extra, ", "))
	}

	// The share list must be the one the machine serves.
	smbText, smbFound, err := g.host.shareFile(t.Config.SambaInclude)
	if err != nil {
		return rec, no("cannot read %s: %v", t.Config.SambaInclude, err)
	}
	nfsText, nfsFound, err := g.host.shareFile(t.Config.NFSExports)
	if err != nil {
		return rec, no("cannot read %s: %v", t.Config.NFSExports, err)
	}
	if (smbFound && smbText != render.Samba(t.Shares)) || (!smbFound && hasSMB(t.Shares)) ||
		(nfsFound && nfsText != render.Exports(t.Shares)) || (!nfsFound && hasNFS(t.Shares)) {
		return rec, no("the share list given is not the one this machine serves (%s, %s): apply the shares again and approve the window afresh", t.Config.SambaInclude, t.Config.NFSExports)
	}
	rec.SambaText, rec.SambaFound, rec.NFSText, rec.NFSFound = smbText, smbFound, nfsText, nfsFound

	// NFSv3.
	var nfsShares []string
	for _, sh := range affected {
		if sh.NFS.Enabled {
			nfsShares = append(nfsShares, sh.Name)
		}
	}
	if len(nfsShares) > 0 && !a.StopNFSv3Exports {
		if v3, err := g.host.nfsServesV3(); err != nil || v3 {
			why := "the NFS server serves NFSv3"
			if err != nil {
				why = "it cannot be told whether the NFS server serves NFSv3 (" + err.Error() + ")"
			}
			sort.Strings(nfsShares)
			return rec, no("%s, which keeps no open state, so no observation can show its clients have stopped writing to %s. Approve stopping that export for the window, or serve NFSv4 only", why, strings.Join(nfsShares, ", "))
		}
	}

	// The view must be the rule's, serving exactly its branches.
	if err := g.host.verifyView(cp, rec.FSName, rec.ViewWant); err != nil {
		return rec, no("the rule's view is not serving as recorded: %v", err)
	}
	if rec.ViewRaw, err = g.host.viewBranches(cp); err != nil {
		return rec, no("cannot read the view's branches: %v", err)
	}
	if err := ensureClosedDir(g.closedDir()); err != nil {
		return rec, no("%v", err)
	}

	// Other pools over the disks: kept out by covering the directories they
	// show, unless one is built on a directory itself.
	pools, err := g.host.poolsOver(rec.Branches, cp, rec.FSName)
	if err != nil {
		return rec, no("cannot tell which other pools show the folder: %v", err)
	}
	for _, p := range pools {
		if len(p.Open) > 0 {
			return rec, no("the pool at %s is built on %s itself, so files cannot move while it is mounted. Use a folder inside its disks", p.Mount, joinWords(p.Open))
		}
	}
	if len(pools) > 0 {
		rec.Pools = pools
		for _, d := range rec.Branches {
			if slices.ContainsFunc(pools, func(p placementPool) bool { return slices.Contains(p.Dirs, d) }) {
				rec.Covered = append(rec.Covered, d)
			}
		}
		if err := g.poolExportsV3(ctx, &rec); err != nil {
			return rec, err
		}
	}
	return rec, nil
}

// poolExportsV3 finds the live NFS exports that reach the folder through a
// kept pool, when nfsd serves NFSv3 or that cannot be told, and refuses
// without the approval for it: the same reasoning as for the rule's own
// exports, except that a pool's export is not withdrawn, only the folder in
// it is closed.
func (g *placementGate) poolExportsV3(ctx context.Context, rec *placementGateRecord) error {
	v3, err := g.host.nfsServesV3()
	if err == nil && !v3 {
		return nil
	}
	why := "the NFS server serves NFSv3"
	if err != nil {
		why = "it cannot be told whether the NFS server serves NFSv3 (" + err.Error() + ")"
	}
	_, live, lerr := g.host.liveShares(ctx, false, true)
	if lerr != nil {
		if rec.Approval.StopNFSv3Exports {
			rec.PoolExports = []string{"every export of " + joinWords(poolMounts(rec.Pools))}
			return nil
		}
		return g.refuse(rec.ClientPath, fmt.Sprintf("%s, and the exports cannot be listed (%v), so it cannot be told whether NFSv3 clients reach the folder through the pool at %s. Approve stopping NFSv3 access to the folder for the window, or serve NFSv4 only", why, lerr, joinWords(poolMounts(rec.Pools))), nil)
	}
	for _, e := range live {
		for _, p := range rec.Pools {
			if slices.ContainsFunc(p.Shown, func(s string) bool { return gateUnder(s, e) || gateUnder(e, s) }) && !slices.Contains(rec.PoolExports, e) {
				rec.PoolExports = append(rec.PoolExports, e)
			}
		}
	}
	sort.Strings(rec.PoolExports)
	if len(rec.PoolExports) > 0 && !rec.Approval.StopNFSv3Exports {
		return g.refuse(rec.ClientPath, fmt.Sprintf("%s, which keeps no open state, so no observation can show its clients have stopped writing to the folder through the export of %s. That export stays published, only the folder in it is closed for the window: approve that, or serve NFSv4 only", why, joinWords(rec.PoolExports)), nil)
	}
	return nil
}

func poolMounts(pools []placementPool) []string {
	var out []string
	for _, p := range pools {
		out = append(out, p.Mount)
	}
	return out
}

// gateBlockers are the items closing the view and withdrawing the rule's
// shares cannot remove: mounts other than the view and its aliases, loop
// devices and swap files, other shares and exports; plus any category that
// could not be observed at all.
func gateBlockers(r *AccessReport, clientPath, fsname string, affected map[string]domain.Share) ([]AccessItem, string) {
	var out []AccessItem
	var unknown []string
	for _, it := range r.Mounts.Items {
		f := strings.Fields(it.Detail)
		ours := it.Kind == "mergerfs_view" && (it.MountPoint == clientPath || (len(f) > 0 && f[len(f)-1] == fsname))
		if !ours {
			out = append(out, it)
		}
	}
	out = append(out, r.Block.Items...)
	for _, it := range r.Samba.Items {
		if _, ok := affected[strings.ToLower(it.Share)]; !ok {
			out = append(out, it)
		}
	}
	for _, it := range r.NFS.Items {
		if it.Kind == "nfs_client" || (it.Kind == "nfs_export" && gateUnder(it.Export, clientPath)) {
			continue
		}
		out = append(out, it)
	}
	for name, c := range map[string]AccessCategory{"processes": r.Processes, "mounts": r.Mounts, "block devices": r.Block, "samba": r.Samba, "nfs": r.NFS} {
		if c.Status == AccessUnknown && len(c.Items) == 0 {
			unknown = append(unknown, name+": "+c.Reason)
		}
	}
	sort.Strings(unknown)
	why := ""
	if len(unknown) > 0 {
		why = "it cannot be told who reaches the branches (" + strings.Join(unknown, "; ") + ")"
	}
	return out, why
}

// close shuts every way in, drains, withdraws, flushes and verifies. seen is
// what prepare's access check saw.
func (g *placementGate) close(ctx context.Context, rec *placementGateRecord, seen *AccessReport) (*heldPlacementGate, error) {
	// While the files can still be reached by their names.
	g.recallDelegations(ctx, *rec, seen)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	closed := g.closedDir() + "=RO"
	if err := g.host.setViewBranches(rec.ClientPath, closed); err != nil {
		return nil, fmt.Errorf("cannot close the view: %w", err)
	}
	got, err := g.host.viewBranches(rec.ClientPath)
	if err != nil {
		return nil, fmt.Errorf("it cannot be told whether the view closed: %w", err)
	}
	if got != closed {
		return nil, fmt.Errorf("the view did not close: it serves %q", got)
	}
	if len(rec.Covered) > 0 {
		if err := g.host.cover(g.coverDir(), rec.Covered, rec.Pools); err != nil {
			return nil, fmt.Errorf("cannot keep the pool at %s out of the folder: %w", joinWords(poolMounts(rec.Pools)), err)
		}
	}

	// Drain.
	deadline := g.now().Add(g.drain)
	var report *AccessReport
	for {
		var err error
		if report, err = g.check(ctx, *rec); err != nil {
			return nil, fmt.Errorf("cannot check who can reach the branches: %w", err)
		}
		if report.Exclusive || !g.now().Before(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(g.poll):
		}
	}
	if !report.Exclusive {
		r := g.refuse(rec.ClientPath, fmt.Sprintf("handles were still open after waiting %s; nothing is closed by force, close them and try again", g.drain), reportItems(report))
		r.Busy = true
		return nil, r
	}

	// Withdraw the rule's shares and exports, then close their sessions.
	placementGateMu.Lock()
	err = g.withdraw(ctx, rec)
	placementGateMu.Unlock()
	if err != nil {
		return nil, err
	}

	for _, d := range rec.Branches {
		if err := g.host.syncfs(d); err != nil {
			return nil, fmt.Errorf("cannot flush the filesystem of %s to disk: %w", d, err)
		}
	}
	report, err = g.check(ctx, *rec)
	if err != nil {
		return nil, fmt.Errorf("cannot check who can reach the branches: %w", err)
	}
	if !report.Exclusive {
		r := g.refuse(rec.ClientPath, "something could still reach the branches after every way in was shut", reportItems(report))
		r.Busy = true
		return nil, r
	}
	rec.Phase = "held"
	if err := g.writeRecord(*rec); err != nil {
		return nil, fmt.Errorf("cannot record the held window: %w", err)
	}
	h := &heldPlacementGate{g: g, rec: *rec}
	if v3, err := g.host.nfsServesV3(); (err != nil || v3) && rec.Approval.StopNFSv3Exports && withdrawnNFS(*rec) {
		h.Unverified = append(h.Unverified, "NFSv3 clients may still hold writes they have not sent or committed; those fail during the window and the client reports them at close or fsync")
	}
	if len(rec.PoolExports) > 0 {
		h.Unverified = append(h.Unverified, fmt.Sprintf("NFSv3 clients of %s may still hold writes to the folder they have not sent or committed; those fail during the window and the client reports them at close or fsync. That export stays published: only the folder in it is closed", joinWords(rec.PoolExports)))
	}
	return h, nil
}

func withdrawnNFS(rec placementGateRecord) bool {
	for _, sh := range rec.Shares {
		if sh.NFS.Enabled && slices.Contains(rec.Withdrawn, sh.Name) {
			return true
		}
	}
	return false
}

func reportItems(r *AccessReport) []AccessItem {
	var out []AccessItem
	for _, c := range []AccessCategory{r.Processes, r.Mounts, r.Block, r.Samba, r.NFS} {
		out = append(out, c.Items...)
		if c.Status == AccessUnknown && len(c.Items) == 0 {
			out = append(out, AccessItem{Kind: "unknown", Detail: c.Reason})
		}
	}
	return out
}

// withdraw takes the rule's shares off and checks they are gone. The caller
// holds placementGateMu.
func (g *placementGate) withdraw(ctx context.Context, rec *placementGateRecord) error {
	if len(rec.Withdrawn) == 0 {
		return nil
	}
	var keep []domain.Share
	smb, nfs := false, false
	for _, sh := range rec.Shares {
		if slices.Contains(rec.Withdrawn, sh.Name) {
			smb = smb || sh.SMB.Enabled
			nfs = nfs || sh.NFS.Enabled
			continue
		}
		keep = append(keep, sh)
	}
	if err := g.host.applyShares(ctx, rec.Config, keep); err != nil {
		return fmt.Errorf("cannot withdraw the shares: %w", err)
	}
	liveSMB, liveNFS, err := g.host.liveShares(ctx, smb, nfs)
	if err != nil {
		return fmt.Errorf("cannot confirm the shares were withdrawn: %w", err)
	}
	for _, sh := range rec.Shares {
		if !slices.Contains(rec.Withdrawn, sh.Name) {
			continue
		}
		if _, ok := liveSMB[strings.ToLower(sh.Name)]; ok && sh.SMB.Enabled {
			return fmt.Errorf("Samba still serves %s after it was withdrawn", sh.Name)
		}
		if sh.NFS.Enabled && slices.Contains(liveNFS, filepath.Clean(sh.Path)) {
			return fmt.Errorf("nfsd still exports %s after it was withdrawn", sh.Path)
		}
	}
	for _, sh := range rec.Shares {
		if sh.SMB.Enabled && slices.Contains(rec.Withdrawn, sh.Name) {
			if err := g.host.disconnectShare(ctx, sh.Name); err != nil {
				return fmt.Errorf("cannot disconnect the clients of %s: %w", sh.Name, err)
			}
		}
	}
	return nil
}

// restore puts back what rec says the window changed: the view first, then
// the shares, each verified; then the record goes. Around that it moves the
// change time of the folder's directories forward for NFS clients. It is
// safe to run on any phase and more than once. locked says the caller holds
// placementGateMu.
func (g *placementGate) restore(ctx context.Context, rec placementGateRecord, locked bool) error {
	// NFS clients may have cached the folder empty: the change time of its
	// directories moves forward while it still looks so, and once more,
	// with every directory below them, once it is shown again
	// (placement_gate_touch.go).
	nfs := g.nfsMayShow(ctx, rec)
	if nfs {
		g.touchBeneath(rec)
	}
	if err := g.reopen(ctx, rec, locked); err != nil {
		return err
	}
	if nfs {
		g.touchShown(ctx, rec)
	}
	return nil
}

// reopen is restore without the change times.
func (g *placementGate) reopen(ctx context.Context, rec placementGateRecord, locked bool) error {
	// The covers first: a view given its branches back while they are on
	// would show the covers in place of the files.
	if len(rec.Covered) > 0 {
		if err := g.host.uncover(g.coverDir()); err != nil {
			return fmt.Errorf("cannot take the covers off %s: %w", joinWords(rec.Covered), err)
		}
	}
	if err := g.host.viewMounted(rec.ClientPath, rec.FSName); err != nil {
		// Publishing the shares now would serve the empty folder under the
		// mount point, and its writes would land on the OS disk.
		return fmt.Errorf("the view is not mounted, so the shares stay withdrawn: %v. Mount it again (it is in /etc/fstab) and restart diskyardd", err)
	}
	raw, err := g.host.viewBranches(rec.ClientPath)
	if err != nil {
		return fmt.Errorf("cannot read the view's branches: %w", err)
	}
	if raw != rec.ViewRaw {
		if err := g.host.setViewBranches(rec.ClientPath, rec.ViewRaw); err != nil {
			return fmt.Errorf("cannot give the view its branches back: %w", err)
		}
		if raw, err = g.host.viewBranches(rec.ClientPath); err != nil || raw != rec.ViewRaw {
			return fmt.Errorf("the view serves %q instead of %q after being given its branches back (%v)", raw, rec.ViewRaw, err)
		}
	}
	if err := g.host.verifyView(rec.ClientPath, rec.FSName, rec.ViewWant); err != nil {
		return err
	}
	if !locked {
		placementGateMu.Lock()
		defer placementGateMu.Unlock()
	}
	if err := g.restoreShares(ctx, rec); err != nil {
		return err
	}
	if err := os.Remove(g.recordPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("access is back, but the record %s cannot be removed: %w", g.recordPath(), err)
	}
	_ = syncDir(g.stateDir)
	delete(placementGateLive, g.stateDir)
	return nil
}

func (g *placementGate) restoreShares(ctx context.Context, rec placementGateRecord) error {
	if len(rec.Withdrawn) == 0 {
		return nil
	}
	if err := g.host.applyShares(ctx, rec.Config, rec.Shares); err != nil {
		return fmt.Errorf("cannot publish the shares again: %w", err)
	}
	// Rendered here and not taken from the record, which an earlier version
	// of diskyardd may have written before it was replaced.
	for _, f := range []struct {
		path, text string
		found      bool
	}{{rec.Config.SambaInclude, render.Samba(rec.Shares), rec.SambaFound}, {rec.Config.NFSExports, render.Exports(rec.Shares), rec.NFSFound}} {
		text, found, err := g.host.shareFile(f.path)
		if err != nil {
			return fmt.Errorf("cannot read %s back: %w", f.path, err)
		}
		if found != f.found || found && text != f.text {
			return fmt.Errorf("%s is not what it was before the window", f.path)
		}
	}
	smb, nfs := false, false
	for _, sh := range rec.Shares {
		if slices.Contains(rec.Withdrawn, sh.Name) {
			smb, nfs = smb || sh.SMB.Enabled, nfs || sh.NFS.Enabled
		}
	}
	liveSMB, liveNFS, err := g.host.liveShares(ctx, smb, nfs)
	if err != nil {
		return fmt.Errorf("cannot confirm the shares are served again: %w", err)
	}
	for _, sh := range rec.Shares {
		if !slices.Contains(rec.Withdrawn, sh.Name) {
			continue
		}
		if p, ok := liveSMB[strings.ToLower(sh.Name)]; sh.SMB.Enabled && (!ok || p != filepath.Clean(sh.Path)) {
			return fmt.Errorf("Samba does not serve %s at %s again", sh.Name, sh.Path)
		}
		if sh.NFS.Enabled && !slices.Contains(liveNFS, filepath.Clean(sh.Path)) {
			return fmt.Errorf("nfsd does not export %s again", sh.Path)
		}
	}
	return nil
}

// reconcile puts back a window whose record no process here holds: one left
// by a crash. Backups may start only once that worked. The caller holds
// placementGateMu.
func (g *placementGate) reconcile(ctx context.Context) error {
	if g.stateDir == "" || placementGateLive[g.stateDir] {
		return nil
	}
	err := g.putBackLeft(ctx)
	placementBulk.setLeft(g.stateDir, err)
	return err
}

func (g *placementGate) putBackLeft(ctx context.Context) error {
	data, err := os.ReadFile(g.recordPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot read the maintenance window record %s: %w", g.recordPath(), err)
	}
	var rec placementGateRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return fmt.Errorf("the maintenance window record %s cannot be read (%v): put the view and shares back by hand, then remove it", g.recordPath(), err)
	}
	err = g.restore(ctx, rec, true)
	g.audit("restored after a crash", rec, err)
	if err != nil {
		return fmt.Errorf("a maintenance window of %s left by a stopped diskyardd could not be put back: %w", rec.ClientPath, err)
	}
	return nil
}

// --- files ---

func (g *placementGate) writeRecord(rec placementGateRecord) error {
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(g.stateDir, 0o700); err != nil {
		return err
	}
	tmp := g.recordPath() + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, g.recordPath())
	}
	if err == nil {
		err = syncDir(g.stateDir)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// audit appends one line per approval and outcome. A failure to write it is
// not allowed to keep a folder offline, so it is not returned.
func (g *placementGate) audit(event string, rec placementGateRecord, outcome error) {
	if g.stateDir == "" {
		return
	}
	line := struct {
		Time     time.Time             `json:"time"`
		Event    string                `json:"event"`
		RuleID   string                `json:"ruleId"`
		Path     string                `json:"clientPath"`
		Shares   []string              `json:"shares"`
		Approval PlacementGateApproval `json:"approval"`
		Outcome  string                `json:"outcome,omitempty"`
	}{g.now().UTC(), event, rec.RuleID, rec.ClientPath, rec.Withdrawn, rec.Approval, ""}
	if outcome != nil {
		line.Outcome = outcome.Error()
	}
	data, _ := json.Marshal(line)
	f, err := os.OpenFile(filepath.Join(g.stateDir, placementGateAudit), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(append(data, '\n'))
	_ = f.Sync()
	_ = f.Close()
}

// ensureClosedDir makes the empty read-only directory a closed view serves.
func ensureClosedDir(dir string) error {
	if err := os.Mkdir(dir, 0o555); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("cannot make %s: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("%s must be empty: it is what a closed view shows", dir)
	}
	return nil
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func gateUnder(child, parent string) bool {
	c, p := filepath.Clean(child), filepath.Clean(parent)
	return c == p || strings.HasPrefix(c, p+"/")
}

// --- the real machine ---

type linuxGateHost struct{ h *LinuxHost }

func (linuxGateHost) viewBranches(clientPath string) (string, error) {
	buf := make([]byte, 64<<10)
	n, err := unix.Getxattr(filepath.Join(clientPath, ".mergerfs"), "user.mergerfs.branches", buf)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(buf[:n]), "\x00"), nil
}

func (linuxGateHost) setViewBranches(clientPath, raw string) error {
	return unix.Setxattr(filepath.Join(clientPath, ".mergerfs"), "user.mergerfs.branches", []byte(raw), 0)
}

func (linuxGateHost) viewMounted(clientPath, fsname string) error {
	mi, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	return placementViewMountProblem(string(mi), clientPath, fsname)
}

func (linuxGateHost) verifyView(clientPath, fsname string, want []string) error {
	return verifyPlacementView(domain.StorageStep{File: clientPath, Text: fsname, NewText: strings.Join(want, ":")})
}

// applyShares writes the share files without the checks a share change gets:
// every share in them was served before the window. exportfs also fails when
// any one folder is missing, although it takes over all the others, so what the
// tools say is only logged. The caller looks at what is served.
func (l linuxGateHost) applyShares(ctx context.Context, cfg domain.SystemConfig, shares []domain.Share) error {
	l.h.exported = nil // a window never takes the exports for granted
	for _, f := range []struct {
		path, text string
		any        bool
	}{{cfg.NFSExports, render.Exports(shares), hasNFS(shares)}, {cfg.SambaInclude, render.Samba(shares), hasSMB(shares)}} {
		if !f.any && !fileExists(f.path) {
			continue
		}
		if err := refuseNixManaged(f.path); err != nil {
			return err
		}
		if err := writeAtomic(f.path, []byte(f.text), 0o644); err != nil {
			return err
		}
	}
	for _, c := range [][]string{{"exportfs", "-ra"}, {"smbcontrol", "all", "reload-config"}} {
		if findTool(c[0]) == "" {
			continue
		}
		if _, stderr, code, err := runTool(ctx, c[0], c[1:], ""); err != nil || code != 0 {
			log.Printf("placement maintenance window: %s: %s", c[0], toolFailure(stderr, code, err))
		}
	}
	return nil
}

func (l linuxGateHost) disconnectShare(ctx context.Context, name string) error {
	return l.h.DisconnectShareClients(ctx, name)
}

func (linuxGateHost) shareFile(path string) (string, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	return string(data), err == nil, err
}

func (linuxGateHost) liveShares(ctx context.Context, smb, nfs bool) (map[string]string, []string, error) {
	shares := map[string]string{}
	var exports []string
	if smb {
		out, stderr, code, err := runTool(ctx, "testparm", []string{"-s"}, "")
		if err != nil || code != 0 {
			return nil, nil, fmt.Errorf("testparm -s: %s", toolFailure(stderr, code, err))
		}
		section := ""
		for _, line := range strings.Split(out, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
				section = strings.ToLower(strings.Trim(line, "[]"))
				continue
			}
			if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "path" && section != "" {
				shares[section] = filepath.Clean(strings.TrimSpace(v))
			}
		}
	}
	if nfs {
		out, stderr, code, err := runTool(ctx, "exportfs", []string{"-s"}, "")
		if err != nil || code != 0 {
			return nil, nil, fmt.Errorf("exportfs -s: %s", toolFailure(stderr, code, err))
		}
		for _, line := range strings.Split(out, "\n") {
			if f := strings.Fields(line); len(f) > 0 && strings.HasPrefix(f[0], "/") {
				exports = append(exports, filepath.Clean(f[0]))
			}
		}
	}
	return shares, exports, nil
}

func (linuxGateHost) nfsServesV3() (bool, error) {
	data, err := os.ReadFile("/proc/fs/nfsd/versions")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil // nfsd is not running: nothing is served at all
	}
	if err != nil {
		return true, err
	}
	return strings.Contains(string(data), "+3"), nil
}

func (linuxGateHost) syncfs(dir string) error {
	// Beneath its cover: syncing the cover would flush the agent's own disk.
	fd, err := unix.Open(placementDirPath(dir), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.Syncfs(fd)
}

func (linuxGateHost) poolsOver(dirs []string, clientPath, fsname string) ([]placementPool, error) {
	return hostPlacementPools(dirs, clientPath, fsname)
}

func (linuxGateHost) cover(coverDir string, dirs []string, pools []placementPool) error {
	return coverPlacementDirs(coverDir, dirs, pools)
}

func (linuxGateHost) uncover(coverDir string) error { return uncoverPlacementDirs(coverDir) }

// placementGate is the gate over this machine, kept in the agent's state
// directory.
func (h *LinuxHost) placementGate() *placementGate {
	dir := ""
	if h.opsFile != "" {
		dir = filepath.Dir(h.opsFile)
	}
	return &placementGate{stateDir: dir, host: linuxGateHost{h}, access: NewAccessObserver(), drain: 2 * time.Minute, poll: time.Second, recallWait: placementGateRecallWait, now: time.Now}
}

// placementWindow is the exclusive access the mover holds for one rule.
func (h *LinuxHost) placementWindow(t PlacementGateTarget, a PlacementGateApproval) exclusiveAccess {
	return placementWindow{gate: h.placementGate(), target: t, approval: a}
}

// shareChangeAllowed is taken around every share-layer change from outside
// a window: it refuses while a window is held and first puts back one left
// by a crash. The returned func releases it.
func (h *LinuxHost) shareChangeAllowed(ctx context.Context) (func(), error) {
	placementGateMu.Lock()
	g := h.placementGate()
	if g.stateDir != "" && placementGateLive[g.stateDir] {
		placementGateMu.Unlock()
		return nil, fmt.Errorf("a maintenance window holds exclusive access to a placement folder; share changes wait until it ends (%s)", g.recordPath())
	}
	if err := g.reconcile(ctx); err != nil {
		placementGateMu.Unlock()
		return nil, err
	}
	return placementGateMu.Unlock, nil
}

// reconcilePlacementGate runs at start, before diskyardd serves anything, and
// before a bulk read when a folder stayed closed.
func (h *LinuxHost) reconcilePlacementGate(ctx context.Context) error {
	placementGateMu.Lock()
	defer placementGateMu.Unlock()
	return h.placementGate().reconcile(ctx)
}

// putBackWindowOf puts back a window that an earlier move of the same rule
// left behind, before a drain or detach changes the view: the window's record
// holds the branches from before that change, and would give them back later.
// A move looks for the record itself.
func (h *LinuxHost) putBackWindowOf(ctx context.Context, req domain.StorageOpRequest) error {
	if req.Kind != "placement" || req.Placement == nil || (req.Action != "drain" && req.Action != "detach") {
		return nil
	}
	placementGateMu.Lock()
	defer placementGateMu.Unlock()
	g := h.placementGate()
	if g.stateDir == "" {
		return nil
	}
	data, err := os.ReadFile(g.recordPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var rec placementGateRecord
	if err == nil && json.Unmarshal(data, &rec) == nil && rec.RuleID != req.Placement.RuleID {
		return nil
	}
	return g.reconcile(ctx)
}

// bulkRead is placementBulk.read, after another try to open a folder that
// stayed closed.
func (h *LinuxHost) bulkRead(ctx context.Context, logOut io.Writer, what string) (done func(), err error) {
	if placementBulk.stillClosed() != nil {
		again, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		_ = h.reconcilePlacementGate(again) // read says why
		cancel()
	}
	return placementBulk.read(ctx, logOut, what)
}
