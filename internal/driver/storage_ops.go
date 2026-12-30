package driver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"diskyard/internal/domain"
)

// A confirmed storage plan runs here, in diskyardd, not in the request that
// confirmed it. The record of each operation (what runs, how far it got, its
// result and output) is kept in memory and, on a real machine, in a file, so
// it outlives the web service and is still there after diskyardd restarts.
// Only one operation at a time may work on a pool or a disk.

// storageOpLogMax bounds the output kept per operation: its last part.
const storageOpLogMax = 64 << 10

// storageOpResultMax bounds an operation's result: a tool can print a line for
// every file it did not like, and each listing carries the result.
const storageOpResultMax = 4 << 10

// storageOpsKept is how many finished operations are remembered.
const storageOpsKept = 30

// ErrStorageOpNotFound: no operation has that id.
var ErrStorageOpNotFound = errors.New("no such storage operation")

// opHooks is how a host carries out and watches the steps of an operation.
type opHooks struct {
	// run carries out one step; it returns when the step is done or ctx is
	// cancelled.
	run func(ctx context.Context, op opRef, step domain.StorageStep, log io.Writer) error
	// stop undoes what a cancelled step set going (step.Cancel).
	stop func(op opRef, step domain.StorageStep, log io.Writer)
	// nfs remembers when a mount stop can take the NFS server down.
	nfs *stoppedNFS
	// progress reads how far a running step has got; log is its output so far.
	progress func(ctx context.Context, op opRef, step domain.StorageStep, log string) *domain.Progress
	// resumable reports whether a step that was running when diskyardd
	// stopped can be watched again: one that waits for work the kernel goes
	// on doing by itself.
	resumable func(step domain.StorageStep) bool
	// finished is called once an operation ends.
	finished func(op domain.StorageOperation, ref opRef, err error)
	// devName maps a device path to the disk's kernel name.
	devName func(string) string
}

type storageOperations struct {
	hooks opHooks
	file  string // "" keeps the records in memory only
	poll  time.Duration
	now   func() time.Time

	startMu sync.Mutex // one start at a time, so two can't both pass the conflict check
	saveMu  sync.Mutex // one save at a time, so an older record can't overwrite a newer one
	mu      sync.Mutex
	ops     []*opState
}

// opRef is what hooks get to know about the operation a step belongs to.
type opRef struct {
	ID   string
	Req  domain.StorageOpRequest
	Plan domain.StoragePlan
}

type opState struct {
	op     domain.StorageOperation
	req    domain.StorageOpRequest
	plan   domain.StoragePlan
	log    tailLog
	cancel context.CancelFunc
	done   chan struct{}
	// busy: the first step was refused because other work held the storage,
	// so the operation did nothing and may be tried again later.
	busy bool
}

func (o *opState) ref() opRef { return opRef{ID: o.op.ID, Req: o.req, Plan: o.plan} }

// tailLog keeps the last storageOpLogMax bytes written to it.
type tailLog struct {
	mu  sync.Mutex
	buf []byte
}

func (l *tailLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf = append(l.buf, p...)
	if over := len(l.buf) - storageOpLogMax; over > 0 {
		l.buf = append([]byte(nil), l.buf[over:]...)
	}
	return len(p), nil
}

func (l *tailLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return string(l.buf)
}

// boundResult keeps the start and the end of a result longer than
// storageOpResultMax: what failed comes first, the final error last. What it
// returns fits, so bounding it again changes nothing.
func boundResult(s string) string {
	if len(s) <= storageOpResultMax {
		return s
	}
	const part = storageOpResultMax/2 - 32 // leaves room for the marker
	head, tail := part, len(s)-part
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	for tail < len(s) && !utf8.RuneStart(s[tail]) {
		tail++
	}
	return fmt.Sprintf("%s\n[%d bytes left out]\n%s", s[:head], tail-head, s[tail:])
}

func newStorageOperations(hooks opHooks, file string, poll time.Duration) *storageOperations {
	if poll <= 0 {
		poll = 2 * time.Second
	}
	s := &storageOperations{hooks: hooks, file: file, poll: poll, now: time.Now}
	s.load()
	return s
}

func (s *storageOperations) stamp() string { return s.now().UTC().Format(time.RFC3339) }

// running lists the operations in progress.
func (s *storageOperations) running() []domain.StorageOperation {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.StorageOperation
	for _, o := range s.ops {
		if o.op.Status == "running" {
			out = append(out, o.op)
		}
	}
	return out
}

// conflict says why a request can't start now, "" when it can.
func (s *storageOperations) conflict(req domain.StorageOpRequest) string {
	return domain.StorageOpConflict(s.running(), req, s.hooks.devName, nil)
}

// start begins a confirmed plan. take hands out the plan (once); it is called
// only after the request was checked against the operations that run, so a
// refused request leaves the plan to be confirmed again later.
func (s *storageOperations) start(peek func() (domain.StorageOpRequest, error), take func() (domain.StoragePlan, domain.StorageOpRequest, error)) (domain.StorageOperation, error) {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	req, err := peek()
	if err != nil {
		return domain.StorageOperation{}, err
	}
	if why := s.conflict(req); why != "" {
		return domain.StorageOperation{}, domain.StorageBusy(why)
	}
	plan, req, err := take()
	if err != nil {
		return domain.StorageOperation{}, err
	}
	pools, devs := domain.StorageOpTarget(req, nil)
	// A plan that reserves storage of its own (a placement move: every pool
	// and device both tiers are on) is checked again with all of it.
	extraPools, extraDevs := planReservation(plan)
	if req.Kind == "placement" {
		// Kept in the record: a placement has no pool to read them from.
		extraPools = append(slices.Clone(pools), extraPools...)
	}
	if len(extraPools)+len(extraDevs) > 0 {
		devs = append(devs, extraDevs...)
		if why := domain.StorageReservationConflict(s.running(), append(pools, extraPools...), devs, s.hooks.devName); why != "" {
			return domain.StorageOperation{}, domain.StorageBusy(why + " This plan was used up: plan it again.")
		}
	}
	idb := make([]byte, 8)
	_, _ = rand.Read(idb)
	o := &opState{
		op: domain.StorageOperation{
			ID: hex.EncodeToString(idb), Action: plan.Action, Kind: plan.Kind, Pool: plan.Pool, Summary: plan.Summary,
			Devices: devs, Pools: extraPools, Status: "running", StartedAt: s.stamp(), StepCount: len(plan.Steps), Steps: plan.Steps,
			Placement: operationPlacement(req, plan),
		},
		req: req, plan: plan,
	}
	s.mu.Lock()
	s.ops = append(s.ops, o)
	s.mu.Unlock()
	s.launch(o, 0)
	return s.view(o, false), nil
}

// hold reserves key for an operation that is already running, until release is
// called; why says what else holds it, and then nothing was reserved.
func (s *storageOperations) hold(id, key string) (release func(), why string) {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	others := slices.DeleteFunc(s.running(), func(o domain.StorageOperation) bool { return o.ID == id })
	if why := domain.StorageReservationConflict(others, []string{key}, nil, s.hooks.devName); why != "" {
		return nil, why
	}
	set := func(change func([]string) []string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if o := s.find(id); o != nil {
			o.op.Pools = change(slices.Clone(o.op.Pools)) // copies of the record share the old one
		}
	}
	set(func(p []string) []string { return append(p, key) })
	return func() {
		set(func(p []string) []string {
			if i := slices.Index(p, key); i >= 0 {
				p = slices.Delete(p, i, i+1)
			}
			return p
		})
	}, ""
}

// holds reports whether a running operation reserved key.
func (s *storageOperations) holds(key string) bool {
	return domain.StorageReservationConflict(s.running(), []string{key}, nil, s.hooks.devName) != ""
}

// operationPlacement records a placement activation on the operation: the
// saved rule it activates, the revision the rule was read at, and the
// approved storage under each branch directory. The web records the rule
// active once the operation ends ok, from the record alone.
func operationPlacement(req domain.StorageOpRequest, plan domain.StoragePlan) *domain.OperationPlacement {
	if req.Placement == nil || req.Placement.RuleID == "" {
		return nil
	}
	switch plan.Action {
	case "activate", "drain", "detach":
	default:
		return nil
	}
	return &domain.OperationPlacement{
		RuleID:      req.Placement.RuleID,
		Revision:    req.Placement.Revision,
		Assignments: plan.ApprovedAssignments,
		Action:      plan.Action,
		KeepTier:    req.Placement.KeepTier,
	}
}

// launch runs the operation's steps from step from on.
func (s *storageOperations) launch(o *opState, from int) {
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	o.cancel = cancel
	o.done = make(chan struct{})
	s.mu.Unlock()
	s.save()
	go func() {
		defer close(o.done)
		defer cancel()
		err := s.runSteps(ctx, o, from)
		var note string
		if err != nil && len(o.plan.Undo) > 0 {
			note = s.undoPlan(o)
		}
		if s.hooks.nfs != nil {
			if more := s.hooks.nfs.settle(o.op.ID, &o.log); more != "" {
				if note != "" {
					note += "; "
				}
				note += more
			}
		}
		s.mu.Lock()
		o.op.FinishedAt = s.stamp()
		o.op.Progress = nil
		switch {
		case err == nil:
			o.op.Status = "ok"
			if o.op.Result == "" {
				o.op.Result = "Done"
			}
		case ctx.Err() != nil:
			o.op.Status = "stopped"
			o.op.Result = "Stopped at step " + fmt.Sprint(o.op.StepIndex) + ": " + o.op.Step
		default:
			o.op.Status = "failed"
			o.op.Result = err.Error()
			o.busy = from == 0 && o.op.StepIndex == 1 && errors.Is(err, domain.ErrStorageBusy)
		}
		if note != "" {
			o.op.Result += "; " + note
		}
		o.op.Result = boundResult(o.op.Result)
		_, _ = fmt.Fprintf(&o.log, "[%s] %s: %s\n", o.op.FinishedAt, o.op.Status, o.op.Result)
		op := o.op
		s.mu.Unlock()
		s.save()
		if s.hooks.finished != nil {
			s.hooks.finished(op, o.ref(), err)
		}
	}()
}

// undoPlan runs a failed run's undo steps, so a plan that got partway
// leaves nothing half-done behind: the steps take back what was already
// done (stop a mount, drop an fstab line, remove a folder made). A step
// that cannot be undone is reported and the rest are still tried; the
// operation keeps its original failure either way.
func (s *storageOperations) undoPlan(o *opState) string {
	s.mu.Lock()
	id := o.ref()
	steps := o.plan.Undo
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, _ = fmt.Fprintf(&o.log, "\n→ Taking back what the plan did\n")
	var undone []string
	for _, step := range steps {
		if err := s.runStep(ctx, id, step, &o.log); err != nil {
			_, _ = fmt.Fprintf(&o.log, "  could not take back %s: %v\n", step.Description, err)
			undone = append(undone, step.Description+": "+err.Error())
			continue
		}
		_, _ = fmt.Fprintf(&o.log, "  took back %s\n", step.Description)
	}
	if len(undone) == 0 {
		return ""
	}
	return "undo incomplete: " + strings.Join(undone, "; ")
}

func (s *storageOperations) runStep(ctx context.Context, op opRef, step domain.StorageStep, log io.Writer) error {
	n := s.hooks.nfs
	if n != nil && n.beforeStep(ctx, op.ID, step) {
		// Record the need to bring NFS back before systemd stops the mount.
		if err := s.save(); err != nil {
			return fmt.Errorf("cannot record that the NFS server was running: %w", err)
		}
	}
	err := s.hooks.run(ctx, op, step, log)
	if err == nil && n != nil {
		n.afterStep(op.ID, step, log)
	}
	return err
}

func (s *storageOperations) runSteps(ctx context.Context, o *opState, from int) error {
	res := &resultWriter{w: &o.log}
	for i := from; i < len(o.op.Steps); i++ {
		step := o.op.Steps[i]
		s.mu.Lock()
		o.op.Step, o.op.StepIndex, o.op.Progress = step.Description, i+1, nil
		id := o.ref()
		s.mu.Unlock()
		s.save()
		stopWatch := s.watch(ctx, o, step)
		err := s.runStep(ctx, id, step, res)
		stopWatch()
		if r := res.last(); r != "" {
			s.mu.Lock()
			o.op.Result = r
			s.mu.Unlock()
		}
		if err != nil && ctx.Err() != nil && len(step.Cancel) > 0 && s.hooks.stop != nil {
			s.hooks.stop(id, step, &o.log)
		}
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("stopped: %w", ctx.Err())
			}
			return err
		}
	}
	return nil
}

// watch updates the operation's progress while a step runs, and saves the
// record now and then so its output survives a restart.
func (s *storageOperations) watch(ctx context.Context, o *opState, step domain.StorageStep) func() {
	if s.hooks.progress == nil {
		return func() {}
	}
	wctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(s.poll)
		defer t.Stop()
		saved := s.now()
		for {
			select {
			case <-wctx.Done():
				return
			case <-t.C:
			}
			p := s.hooks.progress(wctx, o.ref(), step, o.log.String())
			if wctx.Err() != nil {
				return
			}
			s.mu.Lock()
			if p != nil {
				o.op.Progress = p
			}
			s.mu.Unlock()
			if s.now().Sub(saved) > 30*time.Second {
				s.save()
				saved = s.now()
			}
		}
	}()
	return func() { cancel(); <-done }
}

// resultWriter passes output through and keeps its last "Result: " line,
// which says what a scrub or check found.
type resultWriter struct {
	w       io.Writer
	mu      sync.Mutex
	partial []byte
	result  string
}

func (r *resultWriter) Write(p []byte) (int, error) {
	r.mu.Lock()
	r.partial = append(r.partial, p...)
	for {
		i := strings.IndexAny(string(r.partial), "\r\n")
		if i < 0 {
			break
		}
		if v, ok := strings.CutPrefix(string(r.partial[:i]), "Result: "); ok {
			r.result = v
		}
		r.partial = r.partial[i+1:]
	}
	if len(r.partial) > 4096 {
		r.partial = r.partial[len(r.partial)-4096:]
	}
	r.mu.Unlock()
	return r.w.Write(p)
}

func (r *resultWriter) last() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.result
}

func (s *storageOperations) find(id string) *opState {
	for _, o := range s.ops {
		if o.op.ID == id {
			return o
		}
	}
	return nil
}

// view copies an operation for a caller, with its output when full. A record
// saved before results were bounded keeps its whole result for a full view.
func (s *storageOperations) view(o *opState, full bool) domain.StorageOperation {
	s.mu.Lock()
	op := o.op
	s.mu.Unlock()
	if p := op.Progress; p != nil {
		cp := *p
		op.Progress = &cp
	}
	op.Devices = append([]string(nil), op.Devices...)
	if full {
		op.Log = o.log.String()
		op.Steps = append([]domain.StorageStep(nil), op.Steps...)
	} else {
		op.Steps = nil
		op.Result = boundResult(op.Result)
	}
	return op
}

// list returns the operations, newest first, without their output.
func (s *storageOperations) list() []domain.StorageOperation {
	s.mu.Lock()
	ops := append([]*opState(nil), s.ops...)
	s.mu.Unlock()
	out := make([]domain.StorageOperation, 0, len(ops))
	for i := len(ops) - 1; i >= 0; i-- {
		out = append(out, s.view(ops[i], false))
	}
	return out
}

func (s *storageOperations) get(id string) (domain.StorageOperation, error) {
	s.mu.Lock()
	o := s.find(id)
	s.mu.Unlock()
	if o == nil {
		return domain.StorageOperation{}, ErrStorageOpNotFound
	}
	return s.view(o, true), nil
}

// stop stops a running operation and waits (up to a minute) for it to end.
func (s *storageOperations) stop(id string) (domain.StorageOperation, error) {
	s.mu.Lock()
	o := s.find(id)
	if o == nil {
		s.mu.Unlock()
		return domain.StorageOperation{}, ErrStorageOpNotFound
	}
	if o.op.Status != "running" || o.cancel == nil {
		s.mu.Unlock()
		return s.view(o, true), fmt.Errorf("%q is not running", o.op.Summary)
	}
	cancel, done := o.cancel, o.done
	s.mu.Unlock()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Minute):
	}
	return s.view(o, true), nil
}

// wait blocks until the operation ends or ctx is done; when ctx is done
// first, it stops the operation.
func (s *storageOperations) wait(ctx context.Context, id string) (domain.StorageOperation, error) {
	s.mu.Lock()
	o := s.find(id)
	s.mu.Unlock()
	if o == nil {
		return domain.StorageOperation{}, ErrStorageOpNotFound
	}
	select {
	case <-o.done:
	case <-ctx.Done():
		_, _ = s.stop(id)
	}
	return s.view(o, true), nil
}

// dropBusy reports whether the operation ended refused at its first step
// because the storage was busy, and forgets it then: it did nothing, and a
// job that tries until the storage is free would fill the history with it.
func (s *storageOperations) dropBusy(id string) bool {
	s.mu.Lock()
	o := s.find(id)
	if o == nil || !o.busy {
		s.mu.Unlock()
		return false
	}
	s.ops = slices.DeleteFunc(s.ops, func(x *opState) bool { return x == o })
	s.mu.Unlock()
	s.save()
	return true
}

// --- the record on disk ---

type savedOp struct {
	domain.StorageOperation
	Req        domain.StorageOpRequest `json:"req"`
	RestartNFS bool                    `json:"restartNFS,omitempty"`
}

func (s *storageOperations) save() error {
	if s.file == "" {
		return nil
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	// Forget the oldest finished operations beyond storageOpsKept.
	finished := 0
	for i := len(s.ops) - 1; i >= 0; i-- {
		if s.ops[i].op.Status == "running" {
			continue
		}
		finished++
		if finished > storageOpsKept {
			s.ops = append(s.ops[:i], s.ops[i+1:]...)
		}
	}
	recs := make([]savedOp, 0, len(s.ops))
	for _, o := range s.ops {
		op := o.op
		op.Log = o.log.String()
		pending := s.hooks.nfs != nil && s.hooks.nfs.pending(op.ID)
		recs = append(recs, savedOp{StorageOperation: op, Req: o.req, RestartNFS: pending})
	}
	s.mu.Unlock()
	raw, err := json.Marshal(recs)
	if err != nil {
		return err
	}
	return writeAtomic(s.file, raw, 0o600)
}

// load reads the record left by the last run of diskyardd. An operation that
// was running then is watched again when its step only waits for the kernel
// (a scrub, check, resync or reshape goes on by itself); any other was cut
// short and is marked interrupted.
func (s *storageOperations) load() {
	if s.file == "" {
		return
	}
	raw, err := os.ReadFile(s.file)
	if err != nil {
		return
	}
	var recs []savedOp
	if json.Unmarshal(raw, &recs) != nil {
		return
	}
	var resume []*opState
	for _, r := range recs {
		o := &opState{op: r.StorageOperation, req: r.Req, done: make(chan struct{})}
		_, _ = o.log.Write([]byte(o.op.Log))
		o.op.Log = ""
		if o.op.Status == "running" {
			i := o.op.StepIndex - 1
			nfs := r.RestartNFS && s.hooks.nfs != nil
			if i >= 0 && i < len(o.op.Steps) && s.hooks.resumable != nil && s.hooks.resumable(o.op.Steps[i]) {
				if nfs {
					// Starting it now would mount what the plan still needs unmounted.
					s.hooks.nfs.resume(o.op.ID)
				}
				_, _ = fmt.Fprintf(&o.log, "[%s] diskyardd restarted; watching %q again\n", s.stamp(), o.op.Step)
				resume = append(resume, o)
			} else {
				o.op.Status = "interrupted"
				o.op.FinishedAt = s.stamp()
				o.op.Progress = nil
				o.op.Result = fmt.Sprintf("diskyardd stopped during step %d (%s). Check the pool, then plan the operation again if it is still needed.", o.op.StepIndex, o.op.Step)
				if nfs {
					if note := restoreNFS(&o.log); note != "" {
						o.op.Result += "; " + note
					}
				}
				_, _ = fmt.Fprintf(&o.log, "[%s] interrupted: %s\n", o.op.FinishedAt, o.op.Result)
				close(o.done)
			}
		} else {
			close(o.done)
		}
		s.ops = append(s.ops, o)
	}
	for _, o := range resume {
		s.launch(o, o.op.StepIndex-1)
	}
	if len(resume) == 0 {
		s.save()
	}
}
