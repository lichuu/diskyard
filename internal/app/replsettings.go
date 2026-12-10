package app

// Replications set on the page, kept in settings.json's "replications"
// section in the config's own shape (system.ReplicationConfig) and checked
// by the config's own validation. A share whose replication is in
// config.json keeps it as it stands. Also diskyard's SSH key, the far
// servers it trusts, the set-up steps for a copy's server and the
// connection test.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"diskyard/internal/model"
	"diskyard/internal/repl"
	"diskyard/internal/system"
)

const sectionReplications = "replications"

var replicationSettings = settingsKind{
	demo:  "This demo keeps its sample replication, so replications and trusted servers cannot be changed here.",
	event: EventReplication,
}

func errReplicationInConfig(share string) error {
	return invalid("The replication of %s is set in the config file, so it cannot be changed here. To set it here instead, remove the share's entry from the \"replications\" list in the config, restart diskyard, then set it on this page.", share)
}

// pageReplicationsIn reads the page's "replications" section, checked as
// the config's list would be.
func (a *App) pageReplicationsIn(d settingsDoc) ([]system.ReplicationConfig, error) {
	var list []system.ReplicationConfig
	ok, err := a.section(d, sectionReplications, &list)
	if err != nil || !ok {
		return nil, err
	}
	if err := system.ValidateReplications(list); err != nil {
		return nil, a.settingsError("is damaged", fmt.Errorf("%s: %w", a.SettingsPath(), err))
	}
	return list, nil
}

// ReplicationInput is a replication as the page sends it. A nil Schedule
// runs it after each scheduled snapshot of the share (or daily at 03:00
// for a share without a snapshot schedule); a nil Keep keeps everything
// sent on the copy.
type ReplicationInput struct {
	Share    string                   `json:"share"`
	Target   system.ReplicationTarget `json:"target"`
	Schedule *ScheduleInput           `json:"schedule"`
	LimitKiB int                      `json:"limitKiB"`
	Keep     *system.SnapshotKeep     `json:"keep"`
}

// replWords turns a config validation message into one for the page.
func replWords(msg string) string {
	if i := strings.Index(msg, "): "); i >= 0 && strings.HasPrefix(msg, "config: replications entry") {
		msg = msg[i+3:]
	}
	msg = strings.TrimPrefix(msg, "config: ")
	for _, r := range [][2]string{{"keep.", "keep "}, {"limit_kib", "the speed limit (KiB a second)"}, {"day_of_month", "the day of the month"}, {"target: ", "the copy: "}} {
		msg = strings.ReplaceAll(msg, r[0], r[1])
	}
	if msg != "" {
		msg = strings.ToUpper(msg[:1]) + msg[1:]
	}
	if !strings.HasSuffix(msg, ".") {
		msg += "."
	}
	return msg
}

// entryOf builds the config entry from what the page sent.
func entryOf(in ReplicationInput, share string) system.ReplicationConfig {
	t := in.Target
	t.Host = strings.TrimSpace(t.Host)
	t.User = strings.TrimSpace(t.User)
	t.Dataset = strings.TrimSpace(t.Dataset)
	t.Path = strings.TrimSpace(t.Path)
	if t.Host == "" {
		t.User, t.Port = "", 0
	}
	if t.Port == 22 {
		t.Port = 0
	}
	e := system.ReplicationConfig{Share: share, Target: t, LimitKiB: in.LimitKiB, Keep: in.Keep}
	if in.Schedule != nil {
		s := scheduleOf(*in.Schedule)
		e.Schedule = &s
	}
	return e
}

// checkReplicable refuses a share that cannot have a copy, a target that
// does not suit its folder, and a Btrfs copy on another server received by
// anyone but root.
func (a *App) checkReplicable(ctx context.Context, sh model.Share, t system.ReplicationTarget) (system.Volume, error) {
	vol, err := a.Sys.InspectFolder(ctx, sh.Path)
	if err != nil {
		return vol, hostError(err)
	}
	if why := repl.NotReplicable(vol); why != "" {
		return vol, invalid("%s", a.Sys.Scrub(why))
	}
	if why := repl.TargetMismatch(vol, t); why != "" {
		return vol, invalid("%s", a.Sys.Scrub(why))
	}
	if vol.Kind == system.KindSubvolume && !t.Local() && t.User != "root" {
		return vol, invalid("btrfs receive needs root on the copy's server, so the user must be root for a Btrfs copy on another server.")
	}
	return vol, nil
}

// SaveReplication adds a replication (share "") or changes the share's.
// The new one waits for its first time from now: the next scheduled
// snapshot, or its next scheduled run; "Run now" starts one at once.
func (a *App) SaveReplication(ctx context.Context, share string, in ReplicationInput) (ReplicationView, error) {
	action := "replication.settings.change"
	asked := share
	if share == "" {
		action, asked = "replication.settings.add", in.Share
	}
	var name string
	err := a.settingsChangeOf(ctx, replicationSettings, action, asked, func() (string, error) {
		if _, ok := a.Sys.Cfg.ReplicationEntry(asked); ok {
			return "", errReplicationInConfig(asked)
		}
		sh, err := a.findShare(asked)
		if err != nil {
			return "", err
		}
		name = sh.Name
		e := entryOf(in, sh.Name)
		if err := system.ValidateTarget(e.Target); err != nil {
			return "", invalid("The copy: %s", replWords(err.Error()))
		}
		if _, err := a.checkReplicable(ctx, sh, e.Target); err != nil {
			return "", err
		}
		d, err := a.loadSettings()
		if err != nil {
			return "", err
		}
		page, err := a.pageReplicationsIn(d)
		if err != nil {
			return "", err
		}
		at := -1
		for i, p := range page {
			if strings.EqualFold(p.Share, sh.Name) {
				at = i
			}
		}
		if share == "" && at >= 0 {
			return "", invalid("Share %s is replicated already; change its replication instead.", sh.Name)
		}
		if share != "" && at < 0 {
			return "", &Error{Code: CodeNotFound, Msg: fmt.Sprintf("Share %s has no replication set on this page.", share)}
		}
		next := append([]system.ReplicationConfig(nil), page...)
		if at >= 0 {
			next[at] = e
		} else {
			next = append(next, e)
		}
		all := append([]system.ReplicationConfig(nil), a.Sys.Cfg.Replications...)
		for _, p := range next {
			if _, inConfig := a.Sys.Cfg.ReplicationEntry(p.Share); !inConfig {
				all = append(all, p)
			}
		}
		if err := system.ValidateReplications(all); err != nil {
			return "", invalid("%s", replWords(err.Error()))
		}
		if at < 0 || page[at].Target != e.Target {
			// Wait for the first time from now, and forget a start
			// failure of an earlier replication of the share.
			dir := a.replDir(sh.Name)
			st, rerr := repl.ReadScheduler(dir)
			if rerr != nil {
				st = repl.SchedulerState{}
			}
			st.Since, st.StartError = a.now().UTC(), ""
			if err := repl.WriteScheduler(dir, st); err != nil {
				return "", &Error{Code: CodeInternal, Msg: "The replication's state could not be saved: " + a.Sys.Scrub(err.Error())}
			}
		}
		if err := d.put(sectionReplications, next); err != nil {
			return "", err
		}
		if err := a.saveSettings(d); err != nil {
			return "", err
		}
		verb := "changed"
		if at < 0 {
			verb = "added"
		}
		return fmt.Sprintf("%s: %s, to %s", sh.Name, verb, e.Target.String()), nil
	})
	if err != nil {
		return ReplicationView{}, err
	}
	return a.Replication(ctx, name)
}

// RemoveReplication stops replicating a share. Nothing is deleted: the
// copy stays where it is, with every snapshot it has, and so do the
// bookmarks here. It works for a share that no longer exists too.
func (a *App) RemoveReplication(ctx context.Context, share string) error {
	return a.settingsChangeOf(ctx, replicationSettings, "replication.settings.remove", share, func() (string, error) {
		return a.removeReplication(share)
	})
}

func (a *App) removeReplication(share string) (string, error) {
	if _, ok := a.Sys.Cfg.ReplicationEntry(share); ok {
		return "", errReplicationInConfig(share)
	}
	if a.replRunning(share) {
		return "", &Error{Code: CodeRunning, Msg: fmt.Sprintf("The replication of %s is running now; stop it first, or wait for it to finish.", share)}
	}
	d, err := a.loadSettings()
	if err != nil {
		return "", err
	}
	page, err := a.pageReplicationsIn(d)
	if err != nil {
		return "", err
	}
	var next []system.ReplicationConfig
	name := ""
	for _, p := range page {
		if strings.EqualFold(p.Share, share) {
			name = p.Share
			continue
		}
		next = append(next, p)
	}
	if name == "" {
		return "", &Error{Code: CodeNotFound, Msg: fmt.Sprintf("Share %s has no replication set on this page.", share)}
	}
	var section any = next
	if len(next) == 0 {
		section = nil
	}
	if err := d.put(sectionReplications, section); err != nil {
		return "", err
	}
	if err := a.saveSettings(d); err != nil {
		return "", err
	}
	return name + ": removed", nil
}

// moveReplication follows a renamed share with its replication set on the
// page. The state (the copy's record and the history) stays under the old
// name, so the next run under the new name looks at the copy afresh and
// goes on from the newest snapshot both sides have. A failure is logged
// and shows as "replication:OLD:missing".
func (a *App) moveReplication(ctx context.Context, from, to string) {
	if from == to {
		return
	}
	_, page, err := a.replicationsInForce()
	if err != nil || !page[strings.ToLower(from)] {
		return
	}
	err = a.settingsChangeOf(ctx, replicationSettings, "replication.settings.rename", from+" to "+to, func() (string, error) {
		d, err := a.loadSettings()
		if err != nil {
			return "", err
		}
		mine, err := a.pageReplicationsIn(d)
		if err != nil {
			return "", err
		}
		for i := range mine {
			if strings.EqualFold(mine[i].Share, from) {
				mine[i].Share = to
			}
		}
		if err := system.ValidateReplications(mine); err != nil {
			return "", err
		}
		if err := d.put(sectionReplications, mine); err != nil {
			return "", err
		}
		if err := a.saveSettings(d); err != nil {
			return "", err
		}
		return from + ": now " + to, nil
	})
	if err != nil {
		a.logger().Printf("warning: the replication of share %s did not follow its new name %s: %s", from, to, a.Sys.Scrub(err.Error()))
	}
}

// dropReplication removes a deleted share's replication set on the page,
// so a share made later with the same name does not inherit it. The copy
// is left as it is.
func (a *App) dropReplication(ctx context.Context, share string) {
	_, page, err := a.replicationsInForce()
	if err != nil || !page[strings.ToLower(share)] {
		return
	}
	err = a.settingsChangeOf(ctx, replicationSettings, "replication.settings.remove", share, func() (string, error) {
		return a.removeReplication(share)
	})
	var ae *Error
	if err != nil && !(errors.As(err, &ae) && ae.Code == CodeNotFound) {
		a.logger().Printf("warning: the replication of the deleted share %s could not be removed: %s", share, a.Sys.Scrub(err.Error()))
	}
}

// --- the key, trusted servers, set-up and the connection test ---

// ReplicationKeyView is diskyard's own SSH key for replication.
type ReplicationKeyView struct {
	// PublicKey is the line to put in authorized_keys; "" before the key
	// is made.
	PublicKey string `json:"publicKey"`
	// Made is set when this call made the key.
	Made bool `json:"made"`
}

// ReplicationKey returns diskyard's public key, making the pair first when
// there is none and make is set (audited as replication.key).
func (a *App) ReplicationKey(ctx context.Context, make bool) (ReplicationKeyView, error) {
	pub, err := repl.PublicKey(a.ReplKeys())
	if err != nil {
		return ReplicationKeyView{}, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	if pub != "" || !make {
		return ReplicationKeyView{PublicKey: pub}, nil
	}
	if a.Sys.Root == "" {
		if _, err := a.secretsDirReady(); err != nil {
			return ReplicationKeyView{}, err
		}
	}
	pub, made, err := repl.EnsureKey(ctx, a.replExec(), a.ReplKeys())
	if made || err != nil {
		if lerr := a.record(ctx, "replication.key", "made", outcome(err), nil, false); lerr != nil {
			a.auditWarning(lerr)
		}
	}
	if err != nil {
		return ReplicationKeyView{}, &Error{Code: CodeInternal, Msg: "diskyard's SSH key could not be made: " + a.Sys.Scrub(err.Error())}
	}
	return ReplicationKeyView{PublicKey: pub, Made: made}, nil
}

// HostKeyView is one host key of a far server.
type HostKeyView struct {
	Type        string `json:"type"`
	Fingerprint string `json:"fingerprint"`
	// Trusted: diskyard trusts this key for the server.
	Trusted bool `json:"trusted"`
}

// HostScanView is what a far server says its host keys are, against what
// diskyard trusts for it.
type HostScanView struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	// Keys are the keys the server offered, best first.
	Keys []HostKeyView `json:"keys"`
	// Trusted: one of them is trusted. Changed: diskyard trusts other
	// keys for the server, none of which it offered.
	Trusted bool `json:"trusted"`
	Changed bool `json:"changed"`
	// TrustedKeys are the keys trusted now.
	TrustedKeys []HostKeyView `json:"trustedKeys"`
}

func checkServer(host string, port int) error {
	if err := model.ValidateReplHost(host); err != nil {
		return invalid("The server: %s", replWords(err.Error()))
	}
	if err := model.ValidatePort(port); err != nil {
		return invalid("The port: %s", replWords(err.Error()))
	}
	return nil
}

// ScanHost asks a far server for its host keys (ssh-keyscan) and compares
// them with what diskyard trusts for it. It changes nothing.
func (a *App) ScanHost(ctx context.Context, host string, port int) (HostScanView, error) {
	host = strings.TrimSpace(host)
	if port == 0 {
		port = 22
	}
	if err := checkServer(host, port); err != nil {
		return HostScanView{}, err
	}
	trusted, err := repl.Trusted(a.ReplKeys(), host, port)
	if err != nil {
		return HostScanView{}, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	keys, err := repl.Scan(ctx, a.replExec(), host, port)
	if err != nil {
		return HostScanView{}, invalid("%s", a.Sys.Scrub(err.Error()))
	}
	out := HostScanView{Host: host, Port: port, Keys: []HostKeyView{}, TrustedKeys: []HostKeyView{}}
	known := map[string]bool{}
	for _, k := range trusted {
		known[k.Type+" "+k.Key] = true
		out.TrustedKeys = append(out.TrustedKeys, HostKeyView{Type: k.Type, Fingerprint: k.Fingerprint, Trusted: true})
	}
	for _, k := range keys {
		hv := HostKeyView{Type: k.Type, Fingerprint: k.Fingerprint, Trusted: known[k.Type+" "+k.Key]}
		out.Trusted = out.Trusted || hv.Trusted
		out.Keys = append(out.Keys, hv)
	}
	out.Changed = len(trusted) > 0 && !out.Trusted
	return out, nil
}

// TrustHost trusts the far server's host key whose fingerprint the person
// checked: it scans the server again and keeps the key only when the
// server still offers that very key, so what is trusted is what was
// shown. It replaces whatever was trusted for the server before. Audited
// as replication.trust.
func (a *App) TrustHost(ctx context.Context, host string, port int, fingerprint string) (HostScanView, error) {
	host = strings.TrimSpace(host)
	if port == 0 {
		port = 22
	}
	fingerprint = strings.TrimSpace(fingerprint)
	err := a.settingsChangeOf(ctx, replicationSettings, "replication.trust", repl.Pattern(host, port), func() (string, error) {
		if err := checkServer(host, port); err != nil {
			return "", err
		}
		if fingerprint == "" {
			return "", invalid("Give the fingerprint of the host key to trust, as the server's keys show it.")
		}
		keys, err := repl.Scan(ctx, a.replExec(), host, port)
		if err != nil {
			return "", invalid("%s", a.Sys.Scrub(err.Error()))
		}
		for _, k := range keys {
			if k.Fingerprint == fingerprint {
				if err := repl.Trust(a.ReplKeys(), host, port, k); err != nil {
					return "", &Error{Code: CodeInternal, Msg: "The server could not be trusted: " + a.Sys.Scrub(err.Error())}
				}
				return repl.Pattern(host, port) + " " + k.Fingerprint, nil
			}
		}
		return "", invalid("%s does not offer a host key with the fingerprint %s now, so nothing was trusted. Look at its keys again.", repl.Pattern(host, port), fingerprint)
	})
	if err != nil {
		return HostScanView{}, err
	}
	return a.ScanHost(ctx, host, port)
}

// ReplicationSetupView is what to do before the first run.
type ReplicationSetupView struct {
	// Kind is zfs or btrfs, from the share's folder.
	Kind      string           `json:"kind"`
	PublicKey string           `json:"publicKey"`
	Steps     []repl.SetupStep `json:"steps"`
	// Note says what the person should know about the far account.
	Note string `json:"note"`
	// Allow is the zfs allow permission set; "" off ZFS or as root.
	Allow string `json:"allow"`
	// Encrypted: the share is an encrypted dataset, sent raw.
	Encrypted bool `json:"encrypted"`
}

// ReplicationSetup says what to do on the copy's server (or here) before
// the first run of the replication the page is setting up. It makes
// diskyard's SSH key when the copy is on another server and there is none
// yet; nothing else changes.
func (a *App) ReplicationSetup(ctx context.Context, in ReplicationInput) (ReplicationSetupView, error) {
	sh, err := a.findShare(in.Share)
	if err != nil {
		return ReplicationSetupView{}, err
	}
	e := entryOf(in, sh.Name)
	if err := system.ValidateTarget(e.Target); err != nil {
		return ReplicationSetupView{}, invalid("The copy: %s", replWords(err.Error()))
	}
	vol, err := a.checkReplicable(ctx, sh, e.Target)
	if err != nil {
		return ReplicationSetupView{}, err
	}
	out := ReplicationSetupView{Kind: "zfs"}
	if vol.Kind == system.KindSubvolume {
		out.Kind = "btrfs"
	} else if e.Target.Local() || e.Target.User != "root" {
		out.Allow = repl.ZFSAllow(e.Keep != nil)
	}
	if e.Target.Local() {
		out.Allow = ""
	} else {
		k, err := a.ReplicationKey(ctx, !a.NoOutbound)
		if err != nil {
			return ReplicationSetupView{}, err
		}
		out.PublicKey = k.PublicKey
		if out.PublicKey == "" {
			out.PublicKey = "ssh-ed25519 AAAA... " + repl.KeyComment
		}
	}
	if out.Kind == "zfs" {
		o, err := a.replExec().Output(ctx, repl.ZFSDataset(vol.Dataset), time.Minute)
		if err == nil && o.Code == 0 {
			if f := strings.Split(strings.TrimSpace(o.Stdout), "\t"); len(f) == 2 && f[1] != "off" && f[1] != "-" {
				out.Encrypted = true
			}
		}
	}
	out.Steps = repl.Setup(e.Target, out.Kind, out.PublicKey, e.Keep != nil)
	out.Note = repl.SetupNote(e.Target, out.Kind)
	return out, nil
}

// ReplicationTest is the result of a connection test.
type ReplicationTest struct {
	OK bool `json:"ok"`
	// Message says what worked, or what failed and what to do.
	Message string `json:"message"`
}

// TestReplication connects to the copy's server as a run would, with the
// trusted host key and diskyard's key, and asks zfs or btrfs there for its
// version; then it looks for the place the copy goes. It sends nothing and
// changes nothing.
func (a *App) TestReplication(ctx context.Context, in ReplicationInput) (ReplicationTest, error) {
	sh, err := a.findShare(in.Share)
	if err != nil {
		return ReplicationTest{}, err
	}
	e := entryOf(in, sh.Name)
	if err := system.ValidateTarget(e.Target); err != nil {
		return ReplicationTest{}, invalid("The copy: %s", replWords(err.Error()))
	}
	vol, err := a.checkReplicable(ctx, sh, e.Target)
	if err != nil {
		return ReplicationTest{}, err
	}
	t := e.Target
	kind := "zfs"
	if vol.Kind == system.KindSubvolume {
		kind = "btrfs"
	}
	x := a.replExec()
	keys := a.ReplKeys()
	trusted := true
	if !t.Local() {
		if pub, err := repl.PublicKey(keys); err != nil || pub == "" {
			return ReplicationTest{Message: "diskyard has no SSH key yet: open the set-up steps, which make it, and put it on " + t.Server() + "."}, nil
		}
		tk, err := repl.Trusted(keys, t.Host, t.SSHPort())
		if err != nil {
			return ReplicationTest{}, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
		}
		trusted = len(tk) > 0
		if !trusted {
			return ReplicationTest{Message: t.Server() + " is not trusted yet: look at its host key and trust it first."}, nil
		}
	}
	o, err := x.Output(ctx, repl.SSHTest(t, keys), time.Minute)
	switch {
	case err != nil:
		return ReplicationTest{Message: a.Sys.Scrub(err.Error())}, nil
	case o.Code == 255 && !t.Local():
		return ReplicationTest{Message: a.Sys.Scrub(repl.SSHFailure(t, o.Stderr, trusted))}, nil
	case o.Code != 0:
		return ReplicationTest{Message: fmt.Sprintf("%s did not answer %s version: %s. Is %s installed there?", t.Server(), kind, a.Sys.Scrub(strings.TrimSpace(o.Stderr+" "+o.Stdout)), kind)}, nil
	}
	version := strings.TrimSpace(strings.SplitN(o.Stdout, "\n", 2)[0])
	reached := "Connected to " + t.Server()
	if t.Local() {
		reached = kind + " works here"
	}
	// The place the copy goes: the dataset it is made under, or the
	// subvolume it is received into. A copy made directly under a pool's
	// root dataset has no parent to look at.
	var probe []string
	where := "dataset " + parentOfDataset(t.Dataset)
	switch {
	case kind == "btrfs":
		probe, where = repl.FarBtrfsShow(t.Path), "subvolume "+t.Path
	case strings.Contains(parentOfDataset(t.Dataset), "/"):
		probe = repl.FarZFSProbe(parentOfDataset(t.Dataset))
	default:
		return ReplicationTest{OK: true, Message: fmt.Sprintf("%s (%s).", reached, version)}, nil
	}
	o, err = x.Output(ctx, repl.Far(t, keys, probe), time.Minute)
	if err != nil || o.Code != 0 {
		return ReplicationTest{Message: fmt.Sprintf("%s (%s), but the %s could not be read: %s. Make it as the set-up steps show.", reached, version, where, a.Sys.Scrub(strings.TrimSpace(o.Stderr)))}, nil
	}
	return ReplicationTest{OK: true, Message: fmt.Sprintf("%s (%s); the %s is there.", reached, version, where)}, nil
}

func parentOfDataset(ds string) string {
	if i := strings.LastIndex(ds, "/"); i > 0 {
		return ds[:i]
	}
	return ds
}
