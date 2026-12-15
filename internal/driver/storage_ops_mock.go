package driver

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"diskyard/internal/domain"
)

// The demo machine runs storage operations the way a real one does: a scrub,
// sync, rebuild or reshape takes time, shows its progress and can be
// stopped, and work the kernel does by itself (a resilver after a replace, a
// resync of a new md array) goes on after the operation that started it.

// mockStorageOpTime is how long one long task takes on the demo machine.
const mockStorageOpTime = 20 * time.Second

// mockWork is a scrub, resilver, resync, check or reshape the demo machine's
// "kernel" is doing on a pool.
type mockWork struct {
	what  string
	start time.Time
	dur   time.Duration
}

func (w mockWork) activity(now time.Time) *domain.PoolActivity {
	f := 1.0
	if w.dur > 0 {
		f = float64(now.Sub(w.start)) / float64(w.dur)
	}
	a := &domain.PoolActivity{What: w.what}
	a.Percent = pct(f * 100)
	if left := w.start.Add(w.dur).Sub(now); left > 0 {
		a.ETA = fmtLeft(left)
	}
	return a
}

// SetStorageOpTime sets how long one long storage task takes on the demo
// machine (tests make it short).
func (m *MockHost) SetStorageOpTime(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureStorage().opTime = d
}

func (st *mockStorage) work() map[string]*mockWork {
	if st.kernel == nil {
		st.kernel = map[string]*mockWork{}
	}
	return st.kernel
}

// activityLocked is the work running on a pool now; m.mu is held.
func (m *MockHost) activityLocked(kind, pool string) *domain.PoolActivity {
	st := m.ensureStorage()
	key := kind + ":" + pool
	w, ok := st.work()[key]
	if !ok {
		return nil
	}
	now := time.Now()
	if !now.Before(w.start.Add(w.dur)) {
		delete(st.kernel, key)
		return nil
	}
	return w.activity(now)
}

// poolsLocked returns the pools with what each is busy with; m.mu is held.
func (m *MockHost) poolsLocked() []domain.Pool {
	pools := append([]domain.Pool(nil), m.pools...)
	for i := range pools {
		pools[i].Activity = m.activityLocked(pools[i].Kind, pools[i].Name)
	}
	return pools
}

func (e mockStorageEnv) Activity(kind, pool string) *domain.PoolActivity {
	return e.activity[kind+":"+pool]
}

func (m *MockHost) operations() *storageOperations {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.ensureStorage()
	if st.ops == nil {
		st.ops = newStorageOperations(opHooks{
			run:      m.runMockStep,
			stop:     m.stopMockStep,
			progress: m.mockProgress,
			finished: func(_ domain.StorageOperation, ref opRef, err error) {
				if err != nil {
					return
				}
				m.mu.Lock()
				m.applyStoragePlan(ref.Req, ref.Plan)
				m.mu.Unlock()
			},
			devName: func(p string) string {
				m.mu.Lock()
				defer m.mu.Unlock()
				if t, ok := m.byID[p]; ok {
					p = t
				}
				return kernelBase(p)
			},
		}, "", 500*time.Millisecond)
	}
	return st.ops
}

func kernelBase(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// stepWork says which pool a step sets the demo kernel working on, and what
// it does there; "" when the step starts no such work.
func stepWork(ref opRef, step domain.StorageStep, pools []domain.Pool) (key, what string, blocking bool) {
	a := step.Args
	has := func(s string) bool { return slices.Contains(a, s) }
	md := "mdadm:" + ref.Req.Pool
	switch step.Program {
	case "zpool":
		switch {
		case len(a) == 2 && a[0] == "scrub":
			return "zfs:" + a[1], "scrub", false
		case len(a) > 0 && (a[0] == "replace" || a[0] == "attach"):
			return "zfs:" + ref.Req.Pool, "resilver", false
		}
	case "mdadm":
		switch {
		case has("--create"):
			return md, "resync", false
		case len(a) == 2 && a[0] == "--action=check":
			return md, "check", false
		case has("--grow"):
			return md, "reshape", false
		case has("--add") || has("--re-add"):
			degraded := slices.ContainsFunc(pools, func(p domain.Pool) bool {
				return p.Kind == "mdadm" && p.Name == ref.Req.Pool && p.State == "degraded"
			})
			if ref.Req.Action == "replace_disk" || ref.Req.Action == "readd_disk" || degraded {
				return md, "recovery", false
			}
		}
	case "btrfs":
		if len(a) > 1 && (a[0] == "scrub" || a[0] == "replace" || a[0] == "balance") && a[1] == "start" {
			return "btrfs:" + ref.Req.Pool, a[0], true
		}
	case "snapraid":
		return "snapraid:" + ref.ID, "snapraid", true
	}
	return "", "", false
}

func (m *MockHost) runMockStep(ctx context.Context, ref opRef, step domain.StorageStep, log io.Writer) error {
	if step.Op == "" {
		_, _ = fmt.Fprintf(log, "→ %s\n  $ %s %s\n", step.Description, step.Program, strings.Join(step.Args, " "))
	} else {
		_, _ = fmt.Fprintf(log, "→ %s\n", step.Description)
	}
	m.mu.Lock()
	st := m.ensureStorage()
	switch step.Op {
	case "append", "remove", "replace":
		text, err := editText(st.files[step.File], step)
		if err != nil {
			m.mu.Unlock()
			return err
		}
		st.files[step.File] = text
	case "mkdir":
		m.folders[step.File] = domain.FolderPerms{Path: step.File, Owner: "root", Group: "root", Mode: "0755", ACLSupport: true, ACL: []domain.ACLEntry{}, DefaultACL: []domain.ACLEntry{}}
	case "rmdir":
		delete(m.folders, step.File)
	case "verifyview":
		// Nothing on the demo machine actually mounts, so a placement view is
		// never really there to be checked: say so instead of pretending the
		// activation ended in a working view.
		m.mu.Unlock()
		return fmt.Errorf("the demo machine mounts nothing, so the view at %s cannot be verified", step.File)
	case "checkempty", "verifybind":
		m.mu.Unlock()
		return fmt.Errorf("the demo machine holds no files and mounts nothing, so %s cannot be checked", step.File)
	}
	var key, what string
	var blocking bool
	if step.Op == "" {
		key, what, blocking = stepWork(ref, step, m.pools)
		if key != "" {
			st.work()[key] = &mockWork{what: what, start: time.Now(), dur: st.opTime}
		}
	}
	m.mu.Unlock()

	switch {
	case blocking:
		if err := m.waitWork(ctx, key, func(a *domain.PoolActivity) {
			if what == "snapraid" && a.Percent != nil {
				// SnapRAID's own progress line, as the real tool prints it.
				_, _ = fmt.Fprintf(log, "%d%%, %d MB, 80 MB/s, 300 stripe/s, CPU 4%%, 0:01 ETA\r", int(*a.Percent), int(*a.Percent)*40)
			}
		}); err != nil {
			return err
		}
		if what == "snapraid" {
			_, _ = fmt.Fprintln(log, "100% completed, 4000 MB accessed in 0:00")
		}
	case step.Op == "await":
		k := "zfs:" + step.Text
		if step.Program == "mdadm" {
			k = "mdadm:" + step.Text
		}
		if err := m.waitWork(ctx, k, nil); err != nil {
			return err
		}
		switch {
		case step.Program == "zpool":
			_, _ = fmt.Fprintln(log, "Result: scrub repaired 0B with 0 errors")
		case len(step.Args) > 0 && step.Args[0] == "check":
			_, _ = fmt.Fprintln(log, "Result: check found 0 mismatched sectors")
		default:
			_, _ = fmt.Fprintln(log, "Result: the array is in sync")
		}
	case step.Op == "result" && step.Program == "btrfs":
		_, _ = fmt.Fprintln(log, "Result: scrub found 0 errors, corrected 0, 0 uncorrectable")
	case step.Op == "result":
		_, _ = fmt.Fprintln(log, "Result: 0 errors in the array")
	}
	return nil
}

// waitWork waits until the demo kernel's work under key ends.
func (m *MockHost) waitWork(ctx context.Context, key string, tick func(*domain.PoolActivity)) error {
	for {
		m.mu.Lock()
		w, ok := m.ensureStorage().work()[key]
		var a *domain.PoolActivity
		now := time.Now()
		if ok && now.Before(w.start.Add(w.dur)) {
			a = w.activity(now)
		} else if ok {
			delete(m.storage.kernel, key)
		}
		m.mu.Unlock()
		if a == nil {
			return nil
		}
		if tick != nil {
			tick(a)
		}
		select {
		case <-ctx.Done():
			m.mu.Lock()
			if strings.HasPrefix(key, "snapraid:") {
				delete(m.storage.kernel, key)
			}
			m.mu.Unlock()
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (m *MockHost) stopMockStep(ref opRef, step domain.StorageStep, log io.Writer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.ensureStorage()
	for k := range st.work() {
		if strings.HasSuffix(k, ":"+ref.Req.Pool) {
			delete(st.kernel, k)
		}
	}
	_, _ = fmt.Fprintf(log, "Stopped: $ %s (exit 0)\n", strings.Join(step.Cancel, " "))
}

func (m *MockHost) mockProgress(_ context.Context, ref opRef, step domain.StorageStep, log string) *domain.Progress {
	if step.Program == "snapraid" && step.Op == "" {
		return snapraidProgress(log)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var a *domain.PoolActivity
	switch {
	case step.Op == "await" && step.Program == "zpool":
		a = m.activityLocked("zfs", step.Text)
	case step.Op == "await" && step.Program == "mdadm":
		a = m.activityLocked("mdadm", step.Text)
	case step.Program == "btrfs" && step.Op == "":
		a = m.activityLocked("btrfs", ref.Req.Pool)
	}
	if a == nil {
		return nil
	}
	return &a.Progress
}

// StartStoragePlan starts a confirmed plan on the demo machine.
func (m *MockHost) StartStoragePlan(_ context.Context, req domain.ExecutePlanRequest) (domain.StorageOperation, error) {
	ops := m.operations()
	return ops.start(
		func() (domain.StorageOpRequest, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.ensureStorage().plans.peek(req)
		},
		func() (domain.StoragePlan, domain.StorageOpRequest, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			st := m.ensureStorage()
			sp, err := st.plans.takeStored(m.storageEnv(), req)
			return sp.plan, sp.req, err
		})
}

func (m *MockHost) ListStorageOperations(context.Context) ([]domain.StorageOperation, error) {
	return m.operations().list(), nil
}

func (m *MockHost) GetStorageOperation(_ context.Context, id string) (domain.StorageOperation, error) {
	return m.operations().get(id)
}

func (m *MockHost) StopStorageOperation(_ context.Context, id string) (domain.StorageOperation, error) {
	return m.operations().stop(id)
}

// ExecuteStoragePlan runs a confirmed plan and waits for it to end.
func (m *MockHost) ExecuteStoragePlan(ctx context.Context, req domain.ExecutePlanRequest, logOut io.Writer) error {
	op, err := m.StartStoragePlan(ctx, req)
	if err != nil {
		return err
	}
	return waitStorageOp(ctx, m.operations(), op.ID, logOut)
}
