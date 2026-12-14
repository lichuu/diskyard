package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

// --- placement.move: a folder rule's finished files moved on a schedule ---
//
// The job names a saved folder rule by id and nothing else: each run reads
// the rule as it is saved now, exactly as a person's "Move files" does, and
// plans a fresh, unattended move of it in diskyardd. An unattended move
// never closes the folder, withdraws a share or disconnects a client, since
// that consent belongs to a person: it runs only while nothing at all can
// reach the rule's branches, and otherwise ends as skipped, not failed, and
// tries again at the next scheduled time. A rule that is not active, or
// moves no files, is skipped the same way without asking the machine.

// PlacementMoveKind is the job kind that moves a folder rule's files.
const PlacementMoveKind = "placement.move"

// ScopeError is a job change or run that needs a scope the caller lacks.
type ScopeError struct{ Kind, Scope string }

func (e *ScopeError) Error() string {
	return fmt.Sprintf("a %s job changes storage, so creating, editing, running or deleting it needs the %s permission as well as jobs:run", e.Kind, e.Scope)
}

// IsScope reports a ScopeError.
func IsScope(err error) bool {
	var s *ScopeError
	return errors.As(err, &s)
}

// KindScope is the scope, besides jobs:run, a job of this kind needs to be
// created, edited, paused, resumed, run or deleted: a scheduled move is a
// storage change made later in the caller's name, so it asks for what a
// person's own move asks for.
func KindScope(kind string) string {
	if kind == PlacementMoveKind {
		return "storage:write"
	}
	return ""
}

// CheckKindScope refuses a caller who may not work with jobs of this kind.
func CheckKindScope(kind string, can func(string) bool) error {
	if sc := KindScope(kind); sc != "" && !can(sc) {
		return &ScopeError{Kind: kind, Scope: sc}
	}
	return nil
}

// CheckJobScope is CheckKindScope for a saved job by id. A job that does not
// exist passes, so the caller answers it as not found.
func CheckJobScope(ctx context.Context, st *store.Store, id string, can func(string) bool) error {
	j, err := st.GetJob(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return CheckKindScope(j.Kind, can)
}

type placementMoveSpec struct {
	RuleID string `json:"ruleId"`
	// MinAgeHours moves only files unchanged for that long, except while
	// the fast tier is under its reserve (pressure relief); 0 moves every
	// finished file.
	MinAgeHours int `json:"minAgeHours,omitempty"`
	// CloseFolder is a person's standing consent to close the folder while
	// a run moves files, as a manual move's "close the folder" does:
	// clients are disconnected for the run. StopNFSv3 also withdraws an
	// NFS export whose v3 clients' unsent writes cannot be checked.
	CloseFolder bool `json:"closeFolder,omitempty"`
	StopNFSv3   bool `json:"stopNfsV3,omitempty"`
	// ConsentBy and ConsentAt say who gave that consent and when. The
	// server writes them (StampPlacementConsent); a caller cannot.
	ConsentBy string `json:"consentBy,omitempty"`
	ConsentAt string `json:"consentAt,omitempty"`
}

// MoveConsent is the standing consent a placement.move job's spec carries:
// "" when it closes nothing, else who gave it, when, and whether NFSv3
// exports are withdrawn too.
func MoveConsent(spec json.RawMessage) string {
	var s placementMoveSpec
	if json.Unmarshal(spec, &s) != nil || !s.CloseFolder {
		return ""
	}
	nfs := "no"
	if s.StopNFSv3 {
		nfs = "yes"
	}
	return fmt.Sprintf("close the folder while files move (stop NFSv3 exports: %s), given by %s at %s", nfs, s.ConsentBy, s.ConsentAt)
}

// StampPlacementConsent records who gave a placement.move job's consent to
// close its folder: whoever turns it on or changes it, now. A consent that
// stays as it was keeps its giver; whatever a caller wrote in consentBy or
// consentAt is replaced. Other kinds pass unchanged.
func StampPlacementConsent(kind string, cur, next json.RawMessage, actor string, now time.Time) (json.RawMessage, error) {
	if kind != PlacementMoveKind || len(bytes.TrimSpace(next)) == 0 {
		return next, nil
	}
	var fields map[string]any
	if err := json.Unmarshal(next, &fields); err != nil {
		return nil, &InvalidJobError{Msg: "placement.move spec: " + err.Error()}
	}
	var want, had placementMoveSpec
	if err := json.Unmarshal(next, &want); err != nil {
		return nil, &InvalidJobError{Msg: "placement.move spec: " + err.Error()}
	}
	_ = json.Unmarshal(cur, &had)
	delete(fields, "consentBy")
	delete(fields, "consentAt")
	if want.CloseFolder {
		by, at := actor, now.UTC().Format(time.RFC3339)
		if had.CloseFolder && had.StopNFSv3 == want.StopNFSv3 && had.RuleID == want.RuleID && had.ConsentBy != "" {
			by, at = had.ConsentBy, had.ConsentAt
		}
		fields["consentBy"], fields["consentAt"] = by, at
	}
	return json.Marshal(fields)
}

type placementMoveDriver struct {
	store *store.Store
	host  driver.Host
}

func (d *placementMoveDriver) Kind() string { return PlacementMoveKind }

func (d *placementMoveDriver) Validate(spec json.RawMessage) error {
	var s placementMoveSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return err
	}
	if strings.TrimSpace(s.RuleID) == "" {
		return errors.New("placement.move requires ruleId, the folder rule whose files it moves")
	}
	if s.MinAgeHours < 0 || s.MinAgeHours > domain.MaxPlacementMinAgeHours {
		return fmt.Errorf("placement.move minAgeHours must be 0 to %d", domain.MaxPlacementMinAgeHours)
	}
	if s.StopNFSv3 && !s.CloseFolder {
		return errors.New("placement.move stopNfsV3 withdraws an export while the folder is closed, so it needs closeFolder")
	}
	if s.CloseFolder {
		if _, err := time.Parse(time.RFC3339, s.ConsentAt); err != nil || strings.TrimSpace(s.ConsentBy) == "" {
			return errors.New("placement.move closeFolder needs the consent of a person, which the server records when they set it")
		}
	} else if s.ConsentBy != "" || s.ConsentAt != "" {
		return errors.New("placement.move consentBy and consentAt only come with closeFolder")
	}
	if d.store == nil {
		return nil
	}
	if _, err := d.store.GetPlacementRule(context.Background(), s.RuleID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("placement.move: there is no folder rule %q", s.RuleID)
		}
		return err
	}
	return nil
}

func (d *placementMoveDriver) Run(ctx context.Context, _ string, spec json.RawMessage, logOut io.Writer) (string, error) {
	var s placementMoveSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return "", err
	}
	rec, err := d.store.GetPlacementRule(ctx, s.RuleID)
	if errors.Is(err, store.ErrNotFound) {
		return "", fmt.Errorf("the folder rule %s no longer exists: pick another folder for this job or delete it", s.RuleID)
	}
	if err != nil {
		return "", err
	}
	skip := func(why string) (string, error) {
		_, _ = fmt.Fprintln(logOut, why)
		return why, nil
	}
	switch {
	case rec.State != store.PlacementStateActive:
		return skip(fmt.Sprintf("Skipped: the folder rule for %s is %s, so nothing moves until it is active again.", rec.Rule.ClientPath, rec.State))
	case rec.Rule.Direction == "off":
		return skip(fmt.Sprintf("Skipped: the folder rule for %s moves no files (its direction is off).", rec.Rule.ClientPath))
	}
	req, err := d.store.ResolvePlacementAction(ctx, domain.StorageOpRequest{
		Kind: "placement", Action: "move",
		Placement: &domain.PlacementRequest{RuleID: rec.ID, Revision: rec.Revision, Unattended: true, MinAgeHours: s.MinAgeHours,
			DisconnectClients: s.CloseFolder, StopNFSv3Exports: s.StopNFSv3},
	})
	if err != nil {
		return "", err
	}
	if s.CloseFolder {
		// The window is the job's standing consent over the shares and
		// settings as they are saved now: a share added since is closed too,
		// one removed is not touched.
		cfg, err := d.store.GetConfig(ctx)
		if err != nil {
			return "", err
		}
		shares, err := d.store.ListShares(ctx)
		if err != nil {
			return "", err
		}
		req.Placement.Window = &domain.PlacementWindow{Config: cfg, Shares: shares, ApprovedBy: s.ConsentBy, ApprovedAt: s.ConsentAt}
		_, _ = fmt.Fprintf(logOut, "Moving finished files in %s (rule %s, revision %d); if there is something to move, the folder is closed while it moves, with the consent %s gave at %s.\n", rec.Rule.ClientPath, rec.ID, rec.Revision, s.ConsentBy, s.ConsentAt)
	} else {
		_, _ = fmt.Fprintf(logOut, "Moving finished files in %s (rule %s, revision %d); the folder stays open, so the move runs only if nothing else can reach it.\n", rec.Rule.ClientPath, rec.ID, rec.Revision)
	}
	plan, err := d.host.PlanStorageOp(ctx, req)
	if err != nil {
		return "", err
	}
	res := &resultLines{w: logOut}
	if err := d.host.ExecuteStoragePlan(ctx, domain.ExecutePlanRequest{PlanID: plan.PlanID, ConfirmPhrase: plan.ConfirmPhrase}, res); err != nil {
		return "", err
	}
	return placementMoveSummary(res), nil
}

// placementMoveSummary is the line the run history shows: what moved, or
// why the run was skipped.
func placementMoveSummary(res *resultLines) string {
	if why, ok := strings.CutPrefix(res.last, "skipped, folder in use: "); ok {
		return "Skipped, folder in use: " + why + " It tries again at the next scheduled time."
	}
	if why, ok := strings.CutPrefix(res.last, "skipped, a file was still open: "); ok {
		return "Skipped, a file was still open: " + why + " It tries again at the next scheduled time."
	}
	if strings.HasPrefix(res.last, "nothing to move") {
		return "Nothing to move; the folder was not closed"
	}
	var rep driver.PlacementMoveReport
	if res.report == "" || json.Unmarshal([]byte(res.report), &rep) != nil {
		if res.last != "" {
			return res.last
		}
		return "Move finished"
	}
	out := fmt.Sprintf("Moved %d %s (%s)", rep.MovedFiles, plural(rep.MovedFiles, "file", "files"), sizeText(rep.MovedBytes))
	if rep.PressureRelief {
		out += "; the fast side was under its keep-free amount, so the oldest files moved first"
	}
	if left := rep.PendingFiles; left > 0 {
		out += fmt.Sprintf("; %d %s (%s) still to move", left, plural(left, "file", "files"), sizeText(rep.PendingBytes))
	}
	if rep.AwaitingParityFiles > 0 {
		out += fmt.Sprintf("; %d kept in recovery until a parity sync", rep.AwaitingParityFiles)
	}
	if rep.Stopped != "" {
		out += "; stopped: " + rep.Stopped
	}
	if rep.ClosedMs > 0 {
		out += "; the folder was closed for " + closedText(rep.ClosedMs)
	}
	return out
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// sizeText renders bytes in the units people read.
func sizeText(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// closedText says how long a folder was closed.
func closedText(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	switch {
	case d < time.Second:
		return "under a second"
	case d < time.Minute:
		return fmt.Sprintf("%d s", int(d.Seconds()))
	default:
		m := int(d / time.Minute)
		if sec := int((d % time.Minute).Seconds()); sec > 0 {
			return fmt.Sprintf("%d min %d s", m, sec)
		}
		return fmt.Sprintf("%d min", m)
	}
}
