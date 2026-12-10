package repl

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/model"
	"diskyard/internal/snap"
	"diskyard/internal/system"
)

// ZSnap is a ZFS snapshot or bookmark, as zfs list -Hp prints it.
type ZSnap struct {
	// Full is DATASET@NAME or DATASET#NAME; Name the part after @ or #.
	Full     string
	Name     string
	Bookmark bool
	GUID     string
	TXG      uint64
	Created  time.Time
}

// ParseZFSList reads zfs list -Hp -o name,guid,createtxg,creation output
// for ds. Lines of other datasets are an error, never skipped silently.
func ParseZFSList(ds, out string) ([]ZSnap, error) {
	var list []ZSnap
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 4 {
			return nil, fmt.Errorf("zfs list printed a line diskyard cannot read: %q", line)
		}
		s := ZSnap{Full: f[0], GUID: f[1]}
		var name string
		var ok bool
		if d, n, found := strings.Cut(f[0], "@"); found {
			name, ok = n, d == ds
		} else if d, n, found := strings.Cut(f[0], "#"); found {
			name, ok, s.Bookmark = n, d == ds, true
		}
		if !ok {
			return nil, fmt.Errorf("zfs list printed %q, which is not a snapshot or bookmark of %s", f[0], ds)
		}
		s.Name = name
		txg, err := strconv.ParseUint(f[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("zfs list printed a createtxg diskyard cannot read: %q", line)
		}
		s.TXG = txg
		sec, err := strconv.ParseInt(f[3], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("zfs list printed a creation time diskyard cannot read: %q", line)
		}
		s.Created = time.Unix(sec, 0).UTC()
		if _, err := strconv.ParseUint(s.GUID, 10, 64); err != nil {
			return nil, fmt.Errorf("zfs list printed a guid diskyard cannot read: %q", line)
		}
		list = append(list, s)
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].TXG < list[j].TXG })
	return list, nil
}

// ZStep is one send: Base is "" for a full stream.
type ZStep struct {
	Base string
	Snap ZSnap
}

// ZPlan is what a run sends.
type ZPlan struct {
	// Common is the newest snapshot (or, if it is gone here, bookmark)
	// both sides have; nil on a first run.
	Common *ZSnap
	Steps  []ZStep
	// Diverged says why nothing can be sent without changing the copy;
	// "" when the plan can go on.
	Diverged string
}

// Mine reports whether a snapshot name is one diskyard makes.
func Mine(name string) bool { return mine(name) }

// PlanZFS works out what to send. source is the share's dataset's
// snapshots and bookmarks; far the copy's snapshots, nil when the copy's
// dataset does not exist yet (exists false). Only diskyard's snapshots are
// sent, one incremental stream each (-i, never -I), so snapshots of other
// tools never reach the copy. The common snapshot is found by guid, not by
// name: the newest one on this side whose guid the copy has, a snapshot if
// it is still here, else the bookmark diskyard kept of it.
func PlanZFS(target string, source []ZSnap, far []ZSnap, exists bool) ZPlan {
	var p ZPlan
	var send []ZSnap
	for _, s := range source {
		if !s.Bookmark && mine(s.Name) {
			send = append(send, s)
		}
	}
	if !exists {
		if len(send) == 0 {
			return p
		}
		p.Steps = append(p.Steps, ZStep{Snap: send[0]})
		for i := 1; i < len(send); i++ {
			p.Steps = append(p.Steps, ZStep{Base: send[i-1].Full, Snap: send[i]})
		}
		return p
	}
	if len(far) == 0 {
		p.Diverged = fmt.Sprintf("%s exists already and holds no snapshot, so it is not a copy diskyard made; a first copy needs a dataset that does not exist yet. Give a new dataset name (diskyard makes it), or remove that dataset if it is not needed.", target)
		return p
	}
	farByGUID := map[string]ZSnap{}
	for _, f := range far {
		farByGUID[f.GUID] = f
	}
	for i := len(source) - 1; i >= 0; i-- {
		if _, ok := farByGUID[source[i].GUID]; ok {
			c := source[i]
			p.Common = &c
			break
		}
	}
	if p.Common != nil && p.Common.Bookmark {
		// The snapshot itself is better when it is still here.
		for _, s := range source {
			if !s.Bookmark && s.GUID == p.Common.GUID {
				c := s
				p.Common = &c
			}
		}
	}
	if p.Common == nil {
		p.Diverged = fmt.Sprintf("The copy %s shares no snapshot with the share, so nothing can be sent onto it without throwing it away. It was made from something else, or every snapshot it had in common with the share is gone here.", target)
		return p
	}
	farCommon := farByGUID[p.Common.GUID]
	var newer []string
	for _, f := range far {
		if f.TXG > farCommon.TXG {
			newer = append(newer, f.Name)
		}
	}
	if len(newer) > 0 {
		p.Diverged = fmt.Sprintf("The copy %s has snapshots the share does not have (%s), taken there after %s, the last one both have. diskyard never throws a copy's snapshots away to make it fit, so nothing was sent.", target, listShort(newer), p.Common.Name)
		return p
	}
	base := p.Common.Full
	for _, s := range send {
		if s.TXG <= p.Common.TXG {
			continue
		}
		p.Steps = append(p.Steps, ZStep{Base: base, Snap: s})
		base = s.Full
	}
	return p
}

func listShort(names []string) string {
	if len(names) > 3 {
		return strings.Join(names[:3], ", ") + fmt.Sprintf(" and %d more", len(names)-3)
	}
	return strings.Join(names, ", ")
}

// ParseProbe reads zfs list -Hp -o name,receive_resume_token: the resume
// token, "" when there is none ("-").
func ParseProbe(out string) (string, error) {
	line := strings.TrimSpace(out)
	f := strings.Split(line, "\t")
	if len(f) != 2 {
		return "", fmt.Errorf("zfs list printed a line diskyard cannot read: %q", line)
	}
	if f[1] == "-" || f[1] == "" {
		return "", nil
	}
	if !validToken(f[1]) {
		return "", fmt.Errorf("the copy's receive_resume_token %q is not one diskyard can use", sCut(f[1], 40))
	}
	return f[1], nil
}

func sCut(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

// ParseEstimate reads the size from zfs send -n -P output; 0 when it is
// not there.
func ParseEstimate(out string) int64 {
	var n int64
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == "size" {
			if v, err := strconv.ParseInt(f[1], 10, 64); err == nil {
				n = v
			}
		}
	}
	return n
}

// BtrfsInfo is what btrfs subvolume show says of a subvolume.
type BtrfsInfo struct {
	UUID         string
	ReceivedUUID string
	ReadOnly     bool
}

// ParseBtrfsShow reads btrfs subvolume show.
func ParseBtrfsShow(out string) BtrfsInfo {
	var b BtrfsInfo
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if v == "-" {
			v = ""
		}
		switch strings.TrimSpace(k) {
		case "UUID":
			b.UUID = v
		case "Received UUID":
			b.ReceivedUUID = v
		case "Flags":
			b.ReadOnly = strings.Contains(v, "readonly")
		}
	}
	return b
}

// NotFound reports whether a tool said a dataset or path does not exist.
func NotFound(stderr string) bool {
	low := strings.ToLower(stderr)
	return strings.Contains(low, "does not exist") || strings.Contains(low, "no such file or directory") || strings.Contains(low, "cannot find real path")
}

// PruneCopy works out which of the copy's snapshots the keep rule removes:
// only scheduled snapshots diskyard sent (by id, then by name), never the
// newest one both sides have (keepName). The snapshot retention rule
// (snap.Plan) decides, as it does here.
func PruneCopy(keep system.SnapshotKeep, sent []Sent, onCopy map[string]bool, keepName string, now time.Time) (remove []Sent, refused string) {
	var names []string
	byName := map[string]Sent{}
	for _, s := range sent {
		if !onCopy[s.ID] {
			continue
		}
		names = append(names, s.Name)
		byName[s.Name] = s
	}
	plan := snap.Plan(system.SnapshotConfig{Keep: keep}, snap.Scheduled(names), now)
	if plan.Refused != "" {
		return nil, plan.Refused
	}
	for _, n := range plan.Remove {
		if n == keepName {
			continue
		}
		if _, _, ok := model.ParseSnapshotName(n); !ok {
			continue
		}
		remove = append(remove, byName[n])
	}
	return remove, ""
}
