package system

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

// Pool kinds diskyard can maintain, as internal/storage names them.
const (
	PoolZFS      = "zfs"
	PoolMD       = "mdadm"
	PoolSnapRAID = "snapraid"
)

// Maintenance operations.
const (
	OpScrub = "scrub"
	OpCheck = "check"
	OpSync  = "sync"
)

// SnapRAIDPool is the name of SnapRAID's one pool, and SnapRAIDConf the
// configuration diskyard reads and passes to snapraid.
const (
	SnapRAIDPool = "snapraid"
	SnapRAIDConf = "/etc/snapraid.conf"
)

// Defaults of a SnapRAID scrub and of the sync guards.
const (
	DefaultScrubPercent       = 8
	DefaultScrubOlderThanDays = 10
	DefaultMaxDeleted         = 50
	DefaultMaxUpdated         = 500
)

// PoolOperations lists what a pool of that kind offers, in order.
func PoolOperations(kind string) []string {
	switch kind {
	case PoolZFS:
		return []string{OpScrub}
	case PoolMD:
		return []string{OpCheck}
	case PoolSnapRAID:
		return []string{OpSync, OpScrub}
	}
	return nil
}

// OperationFits reports whether a pool of that kind offers op.
func OperationFits(kind, op string) bool {
	for _, o := range PoolOperations(kind) {
		if o == op {
			return true
		}
	}
	return false
}

// zfsNameRe is OpenZFS's pool name grammar (zfs_namecheck.c), less the
// space it also allows: a letter, then letters, digits, _ - . and :.
// diskyard refuses a name with a space rather than pass it anywhere.
var zfsNameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.:-]{0,199}$`)

// ValidZFSPoolName reports whether name is a ZFS pool name diskyard will
// put on a command line: the grammar above, and not one of the names
// OpenZFS reserves (mirror, raidz, draid, spare and log as prefixes, and c
// followed by a digit).
func ValidZFSPoolName(name string) bool {
	if !zfsNameRe.MatchString(name) {
		return false
	}
	for _, p := range []string{"mirror", "raidz", "draid", "spare", "log"} {
		if strings.HasPrefix(name, p) {
			return false
		}
	}
	return !(len(name) >= 2 && name[0] == 'c' && name[1] >= '0' && name[1] <= '9')
}

// mdNameRe is the kernel's name of an md array as /proc/mdstat and
// /sys/block show it: md and a number, or md_ and a name for an array made
// with a name. /dev/md/NAME links are never followed from user input.
var mdNameRe = regexp.MustCompile(`^md(?:[0-9]{1,6}|_[A-Za-z0-9_]{1,32})$`)

// ValidMDName reports whether name is an md array's kernel name.
func ValidMDName(name string) bool { return mdNameRe.MatchString(name) }

// ValidPoolName reports whether name is valid for a pool of that kind.
func ValidPoolName(kind, name string) bool {
	switch kind {
	case PoolZFS:
		return ValidZFSPoolName(name)
	case PoolMD:
		return ValidMDName(name)
	case PoolSnapRAID:
		return name == SnapRAIDPool
	}
	return false
}

// MaintInstance is the instance of diskyard-maintenance@.service that runs
// op on a pool: <kind>-<op>-<name>, for example zfs-scrub-tank. Every
// character of a valid name is one systemd allows in an instance.
func MaintInstance(kind, op, name string) string { return kind + "-" + op + "-" + name }

// ParseMaintInstance reads an instance back, checking every part.
func ParseMaintInstance(s string) (kind, op, name string, err error) {
	kind, rest, ok1 := strings.Cut(s, "-")
	op, name, ok2 := strings.Cut(rest, "-")
	if !ok1 || !ok2 || !ValidPoolName(kind, name) || !OperationFits(kind, op) {
		return "", "", "", fmt.Errorf("%q is not a pool operation; give KIND-OPERATION-POOL, for example zfs-scrub-tank", s)
	}
	return kind, op, name, nil
}

// MaintenanceConfig is one entry of "maintenance": an operation diskyard
// runs on a pool on a schedule. Whether the pool exists and offers the
// operation is known only from the storage report, so it is reported there
// (an alert and the API), not refused here.
type MaintenanceConfig struct {
	Pool      string      `json:"pool"`
	Operation string      `json:"operation"`
	Schedule  JobSchedule `json:"schedule"`
	// ScrubPercent and ScrubOlderThanDays are a SnapRAID scrub's -p and -o.
	ScrubPercent       *int `json:"scrub_percent,omitempty"`
	ScrubOlderThanDays *int `json:"scrub_older_than_days,omitempty"`
	// MaxDeleted and MaxUpdated are the SnapRAID sync guards: a sync that
	// would remove or update more files than these is refused unless it is
	// started by hand with force.
	MaxDeleted *int `json:"max_deleted,omitempty"`
	MaxUpdated *int `json:"max_updated,omitempty"`
}

func orDefault(p *int, d int) int {
	if p == nil {
		return d
	}
	return *p
}

// Percent is the scrub's -p.
func (m MaintenanceConfig) Percent() int { return orDefault(m.ScrubPercent, DefaultScrubPercent) }

// OlderThanDays is the scrub's -o.
func (m MaintenanceConfig) OlderThanDays() int {
	return orDefault(m.ScrubOlderThanDays, DefaultScrubOlderThanDays)
}

// Deleted is the most files a sync may remove without force.
func (m MaintenanceConfig) Deleted() int { return orDefault(m.MaxDeleted, DefaultMaxDeleted) }

// Updated is the most files a sync may update without force.
func (m MaintenanceConfig) Updated() int { return orDefault(m.MaxUpdated, DefaultMaxUpdated) }

const (
	maxMaintenance = 64
	maxGuard       = 1000000000
)

// ValidateMaintenance checks the "maintenance" list.
func ValidateMaintenance(list []MaintenanceConfig) error {
	if len(list) > maxMaintenance {
		return fmt.Errorf("config: at most %d maintenance entries may be listed, got %d", maxMaintenance, len(list))
	}
	seen := map[string]bool{}
	for i, m := range list {
		where := fmt.Sprintf("config: maintenance entry %d", i+1)
		if m.Pool != "" && len(m.Pool) <= 200 && !hasControlChar(m.Pool) {
			where += " (" + m.Pool + " " + m.Operation + ")"
		}
		if !ValidZFSPoolName(m.Pool) && !ValidMDName(m.Pool) {
			return fmt.Errorf("%s: pool %q is not a pool name: give a ZFS pool's name, an md array's kernel name such as md0, or snapraid", where, m.Pool)
		}
		switch m.Operation {
		case OpScrub, OpCheck, OpSync:
		default:
			return fmt.Errorf("%s: operation must be scrub, check or sync, got %q", where, m.Operation)
		}
		if err := validSchedule(m.Schedule); err != nil {
			return fmt.Errorf("%s: schedule: %v", where, err)
		}
		if (m.ScrubPercent != nil || m.ScrubOlderThanDays != nil) && (m.Operation != OpScrub || m.Pool != SnapRAIDPool) {
			return fmt.Errorf("%s: scrub_percent and scrub_older_than_days apply only to a scrub of snapraid", where)
		}
		if m.ScrubPercent != nil && (*m.ScrubPercent < 1 || *m.ScrubPercent > 100) {
			return fmt.Errorf("%s: scrub_percent must be 1 to 100, got %d", where, *m.ScrubPercent)
		}
		if m.ScrubOlderThanDays != nil && (*m.ScrubOlderThanDays < 0 || *m.ScrubOlderThanDays > 3650) {
			return fmt.Errorf("%s: scrub_older_than_days must be 0 to 3650, got %d", where, *m.ScrubOlderThanDays)
		}
		if (m.MaxDeleted != nil || m.MaxUpdated != nil) && m.Operation != OpSync {
			return fmt.Errorf("%s: max_deleted and max_updated apply only to a sync", where)
		}
		for _, g := range []struct {
			name string
			v    *int
		}{{"max_deleted", m.MaxDeleted}, {"max_updated", m.MaxUpdated}} {
			if g.v != nil && (*g.v < 0 || *g.v > maxGuard) {
				return fmt.Errorf("%s: %s must be 0 to %d, got %d", where, g.name, maxGuard, *g.v)
			}
		}
		key := m.Pool + " " + m.Operation
		if seen[key] {
			return fmt.Errorf("%s: %s of %s is listed twice", where, m.Operation, m.Pool)
		}
		seen[key] = true
	}
	return nil
}

// The programs pool maintenance may run, apart from allowedTools and
// jobTools: only "diskyard pool run", in diskyard-maintenance@.service,
// uses MaintExec. CheckMaintCommand allows each only in fixed shapes.
var maintTools = map[string]bool{"zpool": true, "snapraid": true}

// findTool returns the absolute path of tool in the fixed directories when
// allow lists it, else "".
func findTool(allow map[string]bool, tool string) string {
	if !allow[tool] {
		return ""
	}
	for _, d := range toolDirs {
		p := filepath.Join(d, tool)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

// MaintExec runs pool maintenance's programs, the way JobExec runs a
// backup job's, but only in the argument shapes CheckMaintCommand allows.
type MaintExec struct{}

// Path returns the absolute path of zpool or snapraid, or "".
func (MaintExec) Path(tool string) string { return findTool(maintTools, tool) }

// Run checks c against the allowed shapes, then runs it like JobExec.
func (MaintExec) Run(ctx context.Context, c JobCommand) (int, error) {
	if err := CheckMaintCommand(c.Program, c.Args); err != nil {
		return -1, err
	}
	return JobExec{}.Run(ctx, c)
}

// CheckMaintCommand allows exactly these, and nothing destructive:
//
//	zpool scrub POOL
//	zpool scrub -s POOL           (stop a scrub)
//	zpool status -p POOL
//	snapraid -c /etc/snapraid.conf diff
//	snapraid -c /etc/snapraid.conf sync
//	snapraid -c /etc/snapraid.conf scrub -p PERCENT -o DAYS
//
// POOL is a valid ZFS pool name, PERCENT 1 to 100 and DAYS 0 to 3650. The
// program is zpool or snapraid in one of the fixed tool directories. No
// zpool clear, no -F, no snapraid fix, no --force-* options.
func CheckMaintCommand(program string, args []string) error {
	base := filepath.Base(program)
	inDir := false
	for _, d := range toolDirs {
		if filepath.Dir(program) == d {
			inDir = true
		}
	}
	if !inDir || !maintTools[base] || program != filepath.Clean(program) {
		return fmt.Errorf("refusing to run %q for pool maintenance", program)
	}
	refuse := fmt.Errorf("refusing to run %s with arguments %q", base, args)
	switch base {
	case "zpool":
		switch {
		case len(args) == 2 && args[0] == "scrub" && ValidZFSPoolName(args[1]):
		case len(args) == 3 && args[0] == "scrub" && args[1] == "-s" && ValidZFSPoolName(args[2]):
		case len(args) == 3 && args[0] == "status" && args[1] == "-p" && ValidZFSPoolName(args[2]):
		default:
			return refuse
		}
	case "snapraid":
		if len(args) < 3 || args[0] != "-c" || args[1] != SnapRAIDConf {
			return refuse
		}
		rest := args[2:]
		switch {
		case len(rest) == 1 && (rest[0] == "diff" || rest[0] == "sync"):
		case len(rest) == 5 && rest[0] == "scrub" && rest[1] == "-p" && plainInt(rest[2], 1, 100) && rest[3] == "-o" && plainInt(rest[4], 0, 3650):
		default:
			return refuse
		}
	}
	return nil
}

// plainInt reports whether s is a decimal integer from lo to hi written
// without sign or leading zeros.
func plainInt(s string, lo, hi int) bool {
	n, err := strconv.Atoi(s)
	return err == nil && strconv.Itoa(n) == s && n >= lo && n <= hi
}

// The md attributes diskyard reads, under /sys/block/<name>/md/.
var mdAttrs = map[string]bool{
	"sync_action": true, "sync_completed": true, "mismatch_cnt": true,
	"degraded": true, "level": true, "array_state": true,
}

// ErrNoMDAttr means the array has no such attribute (a raid0 or linear
// array has no sync_action), or no such array.
var ErrNoMDAttr = errors.New("no such md attribute")

// mdAttrPath resolves /sys/block/<name>/md/<attr> under root (empty on a
// real host) and checks the result is still that attribute of that array
// inside root's /sys: /sys/block/md0 is a link into /sys/devices.
func mdAttrPath(root, name, attr string) (string, error) {
	if !ValidMDName(name) {
		return "", fmt.Errorf("%q is not an md array's name", name)
	}
	if !mdAttrs[attr] {
		return "", fmt.Errorf("diskyard does not use the md attribute %q", attr)
	}
	sys, err := filepath.EvalSymlinks(filepath.Join(root, "/sys"))
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(filepath.Join(root, "/sys/block", name, "md", attr))
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrNoMDAttr
	}
	if err != nil {
		return "", err
	}
	md := filepath.Dir(real)
	if !strings.HasPrefix(real, sys+"/") || filepath.Base(real) != attr || filepath.Base(md) != "md" || filepath.Base(filepath.Dir(md)) != name {
		return "", fmt.Errorf("/sys/block/%s/md/%s does not lead to that array's attribute; not touching it", name, attr)
	}
	return real, nil
}

func scrubRoot(root string, err error) error {
	if err == nil || root == "" {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), root, ""))
}

// ReadMDAttr reads one md attribute of an array, trimmed.
func ReadMDAttr(root, name, attr string) (string, error) {
	p, err := mdAttrPath(root, name, attr)
	if err != nil {
		return "", scrubRoot(root, err)
	}
	f, err := os.Open(p)
	if err != nil {
		return "", scrubRoot(root, err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return "", scrubRoot(root, err)
	}
	return strings.TrimSpace(string(data)), nil
}

// WriteMDSyncAction writes "check" or "idle", and nothing else, to
// /sys/block/<name>/md/sync_action under root. Never "repair": diskyard
// only reports mismatches. The file is opened for writing only, without
// following a final link and without creating it.
func WriteMDSyncAction(root, name, action string) error {
	if action != "check" && action != "idle" {
		return fmt.Errorf("refusing to write %q to sync_action: diskyard writes only check or idle", action)
	}
	p, err := mdAttrPath(root, name, "sync_action")
	if err != nil {
		return scrubRoot(root, err)
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return scrubRoot(root, err)
	}
	_, err = f.WriteString(action)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return scrubRoot(root, fmt.Errorf("could not write %s to /sys/block/%s/md/sync_action: %w", action, name, err))
	}
	return nil
}
