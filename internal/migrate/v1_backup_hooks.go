package migrate

import (
	"fmt"
	"strings"

	"diskyard/internal/agent"
	"diskyard/internal/domain"
)

// V1 restic jobs could run commands before and after the backup and back up
// thin LVM volumes through a snapshot, both as root. V2 does the same in
// diskyardd once its root-owned policy (/etc/diskyard/agent.json) allows it,
// so the migration carries both over and turns them on there.

// defaultAgentPolicyPath is where apply turns them on when Options gives no
// path. Tests point it at a temporary file.
var defaultAgentPolicyPath = agent.DefaultPolicyPath

// plannedAgentPolicy is what apply turns on in diskyardd's policy.
type plannedAgentPolicy struct {
	target     string
	hooks, lvm bool
	hookJobs   []string
	lvmJobs    []string
}

func (p *plannedAgentPolicy) writes() bool { return p != nil && (p.hooks || p.lvm) }

// v1LVMSource is a V1 lvm_snapshot source as V2 takes it. V1 mounted a
// snapshot with no mount set below its state folder, which the web service
// owns in V2; there root could be made to mount it elsewhere, so the V2
// default, a folder only root can change, is used instead.
func v1LVMSource(src v1JobSource) domain.LVMSnapshotSource {
	return domain.LVMSnapshotSource{
		Volume:       strings.TrimSpace(src.LVMSnapshot),
		Mount:        strings.TrimSpace(src.Mount),
		MountOptions: strings.TrimSpace(src.MountOptions),
	}
}

// v1Hooks returns V1's commands as V2 runs them. V1 passed the backup's
// own name as DISKYARD_BACKUP; V2 passes the job's, "Backup <name>
// (restic)", so each command is started through env with V1's value and
// sees exactly what it saw in V1.
func v1Hooks(name string, list [][]string) [][]string {
	out := make([][]string, 0, len(list))
	for _, h := range list {
		if len(h) == 0 || len(h)+2 > domain.MaxBackupHookArgs || strings.Contains(h[0], "=") {
			out = append(out, h)
			continue
		}
		out = append(out, append([]string{"/usr/bin/env", "DISKYARD_BACKUP=" + name}, h...))
	}
	return out
}

// noteAgentPolicy adds what apply will turn on in diskyardd's policy to the
// report, once all jobs are known.
func noteAgentPolicy(rep *MigrationReport, p *plannedAgentPolicy) {
	if !p.writes() {
		return
	}
	var what []string
	if p.hooks {
		what = append(what, fmt.Sprintf("commands before and after backups (allowBackupHooks, used by %s)", strings.Join(p.hookJobs, ", ")))
	}
	if p.lvm {
		what = append(what, fmt.Sprintf("LVM snapshots for backups (allowLVMSnapshots, used by %s)", strings.Join(p.lvmJobs, ", ")))
	}
	rep.CompatNotes = append(rep.CompatNotes, fmt.Sprintf("V1 ran them as root, so apply turns on %s in diskyardd's policy %s.", strings.Join(what, " and "), p.target))
}

// applyAgentPolicy turns on in diskyardd's policy what migrated jobs use.
// diskyardd reads it again at each such backup.
func applyAgentPolicy(p *plannedAgentPolicy, res *ApplyResult) error {
	if !p.writes() {
		return nil
	}
	changed, err := agent.AllowBackupFeatures(p.target, p.hooks, p.lvm)
	if err != nil {
		return fmt.Errorf("turn on backup commands/LVM snapshots in %s: %w", p.target, err)
	}
	res.AgentPolicyChanged = changed
	return nil
}
