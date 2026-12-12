package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"diskyard/internal/domain"

	"github.com/spf13/cobra"
)

// jobFamily covers the V1 commands that are, in diskyard 2, one kind of job:
// `snapshot history SHARE`, `replicate log SHARE`, `mirror run SHARE` and so
// on. specKey names the spec field that holds the V1 argument (usually the
// share); with no specKey the argument is the job's name or ID.
type jobFamily struct {
	noun    string
	kinds   []string
	specKey string
}

func (f jobFamily) matches(j domain.Job, target string) bool {
	if !slices.Contains(f.kinds, j.Kind) {
		return false
	}
	if target == "" || j.ID == target || j.Name == target {
		return true
	}
	if f.specKey == "" {
		return false
	}
	var spec map[string]any
	if json.Unmarshal(j.Spec, &spec) != nil {
		return false
	}
	v, _ := spec[f.specKey].(string)
	return v == target
}

func (f jobFamily) find(cmd *cobra.Command, opts *cliClientOpts, target string) ([]domain.Job, []domain.JobRun, error) {
	jobs, runs, err := listJobs(cmd, opts)
	if err != nil {
		return nil, nil, err
	}
	var out []domain.Job
	for _, j := range jobs {
		if f.matches(j, target) {
			out = append(out, j)
		}
	}
	if len(out) == 0 && target != "" {
		return nil, nil, fmt.Errorf("no %s for %q: see `diskyard job list`", f.noun, target)
	}
	return out, runs, nil
}

func (f jobFamily) one(cmd *cobra.Command, opts *cliClientOpts, target string) (domain.Job, error) {
	jobs, _, err := f.find(cmd, opts, target)
	if err != nil {
		return domain.Job{}, err
	}
	if len(jobs) != 1 {
		return domain.Job{}, fmt.Errorf("%d %s jobs match %q: give the job ID (see `diskyard job list`)", len(jobs), f.noun, target)
	}
	return jobs[0], nil
}

func arg0(args []string) string {
	if len(args) > 0 {
		return args[0]
	}
	return ""
}

func (f jobFamily) listCmd(opts *cliClientOpts, use, short string) *cobra.Command {
	return &cobra.Command{
		Use: use, Short: short, Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			jobs, _, err := f.find(cmd, opts, arg0(args))
			if err != nil {
				return err
			}
			if jobs == nil {
				jobs = []domain.Job{}
			}
			return opts.emit(cmd, jobs)
		},
	}
}

func (f jobFamily) historyCmd(opts *cliClientOpts, use, short string) *cobra.Command {
	return &cobra.Command{
		Use: use, Short: short, Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			jobs, runs, err := f.find(cmd, opts, arg0(args))
			if err != nil {
				return err
			}
			out := []domain.JobRun{}
			for _, r := range runs {
				if slices.ContainsFunc(jobs, func(j domain.Job) bool { return j.ID == r.JobID }) {
					out = append(out, r)
				}
			}
			return opts.emit(cmd, out)
		},
	}
}

func (f jobFamily) logCmd(opts *cliClientOpts, use, short string) *cobra.Command {
	return &cobra.Command{
		Use: use, Short: short, Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			jobs, runs, err := f.find(cmd, opts, arg0(args))
			if err != nil {
				return err
			}
			for _, r := range runs { // newest first
				if slices.ContainsFunc(jobs, func(j domain.Job) bool { return j.ID == r.JobID }) {
					return printRunLog(cmd, opts, r.ID)
				}
			}
			return fmt.Errorf("no %s has run yet", f.noun)
		},
	}
}

func (f jobFamily) runCmd(opts *cliClientOpts, use, short string) *cobra.Command {
	return &cobra.Command{
		Use: use, Short: short, Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			j, err := f.one(cmd, opts, args[0])
			if err != nil {
				return err
			}
			run, err := triggerJob(cmd, opts, j.ID, true)
			if err != nil {
				return err
			}
			if err := opts.emit(cmd, run); err != nil {
				return err
			}
			if run.Status == "failed" {
				return fmt.Errorf("%s %s failed: %s", f.noun, j.Name, run.Summary)
			}
			return nil
		},
	}
}

func (f jobFamily) removeCmd(opts *cliClientOpts, use, short string) *cobra.Command {
	return &cobra.Command{
		Use: use, Short: short, Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			jobs, _, err := f.find(cmd, opts, args[0])
			if err != nil {
				return err
			}
			var removed []string
			for _, j := range jobs {
				if err := opts.call(cmd, http.MethodDelete, "/api/v1/jobs/"+esc(j.ID), nil, nil); err != nil {
					return errors.Join(fmt.Errorf("removed %v before failing", removed), err)
				}
				removed = append(removed, j.ID)
			}
			return opts.emit(cmd, map[string]any{"ok": true, "removed": removed})
		},
	}
}

// createJob posts a job through the API, as the web console does.
func createJob(cmd *cobra.Command, opts *cliClientOpts, name, kind, schedule string, spec any) error {
	raw, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	body := map[string]any{"name": name, "kind": kind, "schedule": schedule, "enabled": true, "spec": json.RawMessage(raw)}
	var job domain.Job
	if err := opts.call(cmd, http.MethodPost, "/api/v1/jobs", body, &job); err != nil {
		return err
	}
	return opts.emit(cmd, job)
}
