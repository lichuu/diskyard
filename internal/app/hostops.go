package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"diskyard/internal/job"
	"diskyard/internal/sched"
	"diskyard/internal/system"
)

// ServiceStart is what POST /api/services/{service}/start returns.
type ServiceStart struct {
	// Service is smb or nfs.
	Service string `json:"service"`
	system.ServiceStatus
}

// StartService enables and starts Samba or the NFS server (systemctl enable
// --now), so it also starts at boot. It is audited as service.start. A
// service that is running and enabled already is left as it is.
func (a *App) StartService(ctx context.Context, service string) (ServiceStart, error) {
	var out ServiceStart
	_, err := a.change(ctx, "service.start", service, false, func(ctx context.Context) (Result, error) {
		st, err := a.Sys.StartService(ctx, service)
		out = ServiceStart{Service: service, ServiceStatus: st}
		var se *system.ServiceError
		switch {
		case errors.As(err, &se):
			return Result{}, &Error{Code: CodeStartFailed, Msg: se.Msg}
		case err != nil:
			return Result{}, hostError(err)
		}
		return Result{}, nil
	})
	if err != nil {
		return ServiceStart{}, err
	}
	return out, nil
}

// SchedulePreviewView is GET /api/schedule/preview: when a schedule would
// run, in the host's time zone.
type SchedulePreviewView struct {
	Schedule ScheduleView `json:"schedule"`
	// Runs are the next runs, earliest first, as RFC 3339 times with the
	// host's offset.
	Runs []time.Time `json:"runs"`
	// Zone is the host's time zone name, such as Europe/Berlin or UTC.
	Zone string `json:"zone"`
}

// MaxSchedulePreview caps how many runs a preview lists.
const MaxSchedulePreview = 10

// SchedulePreview checks a schedule as the config does and lists its next
// count runs.
func (a *App) SchedulePreview(s system.JobSchedule, count int) (SchedulePreviewView, error) {
	if count < 1 || count > MaxSchedulePreview {
		return SchedulePreviewView{}, invalid("count must be from 1 to %d.", MaxSchedulePreview)
	}
	if err := system.ValidateSchedule(s); err != nil {
		return SchedulePreviewView{}, invalid("%s.", upper(err.Error()))
	}
	now := a.now().Local()
	zone := now.Location().String()
	if zone == "Local" {
		zone, _ = now.Zone()
	}
	return SchedulePreviewView{Schedule: scheduleView(s), Runs: sched.NextN(s, now, count), Zone: zone}, nil
}

// SSHUnit is the systemd unit that tests a job's pull sources as root:
// the web service cannot read root's SSH keys (ProtectHome).
func SSHUnit(name string) string { return "diskyard-backup-ssh@" + name + ".service" }

// TestSSH tests every pull source of a backup job the way a run would
// reach it. The web service and MCP use this: on a real host it runs the
// test in diskyard-backup-ssh@NAME.service and reads what that unit kept;
// on the fake host it pretends. Audited as backup.test-ssh.
func (a *App) TestSSH(ctx context.Context, name string) (job.SSHTest, error) {
	t, err := a.testSSH(ctx, name)
	if lerr := a.record(ctx, "backup.test-ssh", name, outcome(err), nil, false); lerr != nil {
		a.auditWarning(lerr)
	}
	return t, err
}

func (a *App) testSSH(ctx context.Context, name string) (job.SSHTest, error) {
	j, err := a.Job(name)
	if err != nil {
		return job.SSHTest{}, err
	}
	pulls := j.PullSources()
	if len(pulls) == 0 {
		return job.SSHTest{}, invalid("Backup %s has no pull sources, so there is no SSH connection to test.", j.Entry.Name)
	}
	if a.Sys.Root != "" {
		return a.fakeSSHTest(j.Entry.Name, pulls), nil
	}
	dir := a.jobDir(j.Entry.Name)
	if err := job.RemoveSSHTest(dir); err != nil {
		return job.SSHTest{}, &Error{Code: CodeInternal, Msg: "The last SSH test could not be cleared: " + a.Sys.Scrub(err.Error())}
	}
	unit := SSHUnit(j.Entry.Name)
	// Blocking: the unit is Type=oneshot, so start returns when the test
	// has finished (each source is bounded to 20 seconds, all at once).
	res, err := a.Sys.Runner.Run(context.WithoutCancel(ctx), "systemctl", []string{"start", "--", unit}, "")
	if err != nil {
		return job.SSHTest{}, &Error{Code: CodeInternal, Msg: fmt.Sprintf("systemctl start %s failed: %s", unit, a.Sys.Scrub(err.Error()))}
	}
	t, rerr := job.ReadSSHTest(dir)
	switch {
	case rerr != nil:
		return job.SSHTest{}, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(rerr.Error())}
	case t == nil && res.Code != 0:
		return job.SSHTest{}, &Error{Code: CodeStartFailed, Msg: startFailure(unit, res)}
	case t == nil:
		return job.SSHTest{}, &Error{Code: CodeInternal, Msg: fmt.Sprintf("%s finished without saving a result; \"journalctl -u %s\" shows why.", unit, unit)}
	}
	for i := range t.Results {
		t.Results[i].Error = a.Sys.Scrub(t.Results[i].Error)
	}
	return *t, nil
}

// TestSSHHere runs the test in this process, with this process's keys: the
// command line (as root, which is who runs the backups) and the unit.
// save keeps the result for the web service. Audited as backup.test-ssh
// like TestSSH, except with save: that is the unit TestSSH starts, whose
// line TestSSH writes.
func (a *App) TestSSHHere(ctx context.Context, name string, save bool) (job.SSHTest, error) {
	t, err := a.testSSHHere(ctx, name, save)
	if !save {
		if lerr := a.record(ctx, "backup.test-ssh", name, outcome(err), nil, false); lerr != nil {
			a.auditWarning(lerr)
		}
	}
	return t, err
}

func (a *App) testSSHHere(ctx context.Context, name string, save bool) (job.SSHTest, error) {
	j, err := a.Job(name)
	if err != nil {
		return job.SSHTest{}, err
	}
	if len(j.PullSources()) == 0 {
		return job.SSHTest{}, invalid("Backup %s has no pull sources, so there is no SSH connection to test.", j.Entry.Name)
	}
	if a.Sys.Root != "" {
		return a.fakeSSHTest(j.Entry.Name, j.PullSources()), nil
	}
	t, err := j.TestSSH(ctx)
	if err != nil {
		return t, &Error{Code: CodeInternal, Msg: err.Error()}
	}
	if save {
		if err := job.WriteSSHTest(a.jobDir(j.Entry.Name), t); err != nil {
			return t, &Error{Code: CodeInternal, Msg: "The SSH test ran but could not be saved: " + a.Sys.Scrub(err.Error())}
		}
	}
	return t, nil
}

// fakeSSHTest is the fake host's answer: the first pull source signs in,
// every other one has a host key root has not accepted yet.
func (a *App) fakeSSHTest(name string, pulls []string) job.SSHTest {
	t := job.SSHTest{Name: name, Results: []job.SSHResult{}, TestedAt: a.now().UTC()}
	for i, p := range pulls {
		dest, _ := system.SplitPull(p)
		r := job.SSHResult{Source: p, Host: dest, OK: i == 0, Seconds: 0.4}
		if i > 0 {
			host := dest[strings.LastIndex(dest, "@")+1:]
			r.Seconds = 0.2
			r.Error = fmt.Sprintf("Root on this host has not accepted the host key of %s yet. Run \"ssh %s true\" once as root, check the fingerprint and answer yes.", host, dest)
		}
		t.Results = append(t.Results, r)
	}
	return t
}
