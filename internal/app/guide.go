package app

import (
	"context"

	"diskyard/internal/storage"
)

// GuideView answers a request for disk guidance: the disks that can be the
// new disk, and, once disks are chosen, the steps.
type GuideView struct {
	// Candidates are every disk, offered or not and why.
	Candidates []storage.Candidate `json:"candidates"`
	// Guide is null until disks are given.
	Guide *storage.Guide `json:"guide"`
}

// StorageGuide writes out how to replace a pool's member (action replace)
// or add a disk to a pool (action add), from the latest storage report.
// It only reads: the steps are for a person to run, and nothing in
// diskyard runs them.
func (a *App) StorageGuide(ctx context.Context, req storage.GuideRequest) (GuideView, error) {
	switch req.Action {
	case "replace":
		if req.Member == "" {
			return GuideView{}, invalid("Name the member to replace.")
		}
	case "add":
		if req.Member != "" {
			return GuideView{}, invalid("Don't name a member when adding a disk.")
		}
	default:
		return GuideView{}, invalid("The action must be replace or add.")
	}
	v, err := a.Storage(ctx, false)
	if err != nil {
		return GuideView{}, err
	}
	rep := v.Report
	cands, err := storage.Candidates(rep, req.Kind, req.Pool, req.Member)
	if err != nil {
		return GuideView{}, guideErr(err)
	}
	out := GuideView{Candidates: cands}
	if len(req.Disks) == 0 {
		// Where no disk would make a difference (LVM, a mergerfs branch),
		// the guide that says so comes at once.
		if g, err := storage.BuildGuide(rep, req); err == nil && !g.Supported {
			out.Guide = &g
		}
		return out, nil
	}
	g, err := storage.BuildGuide(rep, req)
	if err != nil {
		return GuideView{}, guideErr(err)
	}
	out.Guide = &g
	return out, nil
}

func guideErr(err error) error {
	if storage.IsGuideError(err) {
		msg := err.Error()
		return &Error{Code: CodeInvalid, Msg: upperFirst(msg) + "."}
	}
	return err
}

func upperFirst(s string) string {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return s
	}
	return string(s[0]-'a'+'A') + s[1:]
}
