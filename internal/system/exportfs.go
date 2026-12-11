package system

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"diskyard/internal/adopt"
	"diskyard/internal/model"
	"diskyard/internal/render"
)

// exportDuplicate is one client and folder that two exports lines name.
type exportDuplicate struct {
	Client, Path string
}

// exportfsPrefix is how exportfs starts every line it writes to stderr.
const exportfsPrefix = "exportfs: "

// exportfsEntryRe is an entry line under a duplicate message:
// "\tCLIENT:PATH", or "\tCLIENT:PATH (0xFLAGS)" with " [IGNORED]" on the
// line exportfs drops when the two lines' options differ. The client is
// matched greedily so that an IPv6 network ("2001:db8::/32") stays whole.
var exportfsEntryRe = regexp.MustCompile(`^\t(.+):(/.*?)(?: \(0x[0-9a-fA-F]+\))?(?: \[IGNORED\])?$`)

// isExportfsWarning says whether a line is one of the warnings exportfs
// prints about a line it still exports. They never change its exit status,
// but they can sit next to a duplicate message that does, so they are known
// by name: "No host name given with", "No options for", "Failed to
// resolve", and Ubuntu's three-line note about a line without
// subtree_check or no_subtree_check (nfs-utils 2.6.4).
func isExportfsWarning(l string) bool {
	for _, p := range []string{"No host name given with ", "No options for ", "Failed to resolve ",
		"  Assuming default behaviour ('no_subtree_check')", "  NOTE: this default has changed since nfs-utils version 1.0.x"} {
		if strings.HasPrefix(l, p) {
			return true
		}
	}
	return strings.Contains(l, ": Neither 'subtree_check' or 'no_subtree_check' specified for export ")
}

// Messages that name what they are about, so that a message can be told
// to be diskyard's or a person's (nfs-utils 2.6.4, 2.8.3 and 3.2.1 alike):
//
//	/etc/exports:3: unknown keyword "bogus"
//	/etc/exports:3: syntax error: bad option list
//	/etc/exports: 3: bad anonuid "anonuid=abc"
//	Failed to stat /srv/gone: No such file or directory
//	/srv/afile is not a directory. Remote access will fail
//
// Others name neither, such as "Invalid prefix `33' for 192.0.2.0/33" and
// "unknown flavor bogus".
var (
	exportfsFileRe    = regexp.MustCompile(`^(/[^:\[]*?)(?::| \[|: )(\d+)\]?: `)
	exportfsMissingRe = regexp.MustCompile(`^Failed to stat (.+): [^:]+$`)
	exportfsNotDirRe  = regexp.MustCompile(`^(.+) is (?:not a directory|neither a directory nor a file)\. Remote access will fail$`)
)

// exportsVerdict is what one "exportfs -ra" said, sorted by whose it is.
type exportsVerdict struct {
	dups []exportDuplicate
	// ours are about diskyard's own file, or a folder it exports.
	ours []string
	// foreign name a file diskyard did not write, or a folder that only
	// such a file exports.
	foreign []exportsNote
	// other name no file or folder.
	other []string
}

// exportsNote is a message about an exports file a person wrote: the file
// and line it names, or the folder ("Failed to stat").
type exportsNote struct {
	msg, file, path string
	line            int
}

// readExportfs sorts what "exportfs -ra" wrote by whose it is, from its
// exit status and messages. own is diskyard's exports file and ownPaths the
// folders it exports.
//
// exportfs exits 1 once it has logged anything as an error, yet still loads
// every entry it could read. One such error is not a refusal: the same
// client and folder in two lines ("duplicated export entries", or
// "incompatible duplicated export entries" when their options differ),
// where the line read first applies and the later one is ignored. That is
// what a hand-written line beside diskyard's own looks like, after an
// import and until the person removes it (Status.Duplicates reports it).
// Its warnings never change the exit status. Every other message is ours,
// foreign or other (see exportsVerdict); a non-zero exit with nothing
// recognised is other. The messages are those of nfs-utils 2.6.4 (Ubuntu
// 24.04), 2.8.3 (Debian 13) and 3.2 (Arch).
func readExportfs(res Result, own string, ownPaths map[string]bool) (v exportsVerdict) {
	if res.Code == 0 {
		return v
	}
	lines := strings.Split(strings.ReplaceAll(res.Stderr, "\r", ""), "\n")
	for i := 0; i < len(lines); i++ {
		raw := lines[i]
		l := strings.TrimPrefix(raw, exportfsPrefix)
		switch {
		case strings.TrimSpace(l) == "":
		case l == "duplicated export entries:" || l == "incompatible duplicated export entries:":
			// Two entry lines follow: the one ignored, then the one kept.
			var entries []exportDuplicate
			for len(entries) < 2 && i+1 < len(lines) {
				m := exportfsEntryRe.FindStringSubmatch(strings.TrimPrefix(lines[i+1], exportfsPrefix))
				if m == nil {
					break
				}
				entries = append(entries, exportDuplicate{Client: m[1], Path: m[2]})
				i++
			}
			if len(entries) != 2 {
				v.other = appendNew(v.other, raw)
				continue
			}
			v.dups = append(v.dups, entries[0])
		case isExportfsWarning(l):
		default:
			n := exportsNote{msg: raw}
			if m := exportfsFileRe.FindStringSubmatch(l); m != nil {
				n.file = m[1]
				n.line, _ = strconv.Atoi(m[2])
			} else if m := exportfsMissingRe.FindStringSubmatch(l); m != nil {
				n.path = m[1]
			} else if m := exportfsNotDirRe.FindStringSubmatch(l); m != nil {
				n.path = m[1]
			}
			switch {
			case n.file == own && own != "", n.path != "" && ownPaths[filepath.Clean(n.path)]:
				v.ours = appendNew(v.ours, raw)
			case n.file != "" || n.path != "":
				if !slices.Contains(v.foreign, n) {
					v.foreign = append(v.foreign, n)
				}
			default:
				v.other = appendNew(v.other, raw)
			}
		}
	}
	if len(v.dups)+len(v.ours)+len(v.foreign)+len(v.other) == 0 {
		msg := firstLines(res.Stderr, 4)
		if msg == "" {
			msg = fmt.Sprintf("exportfs exited with status %d", res.Code)
		}
		v.other = []string{msg}
	}
	return v
}

// appendNew appends s unless list has it: exportfs repeats some messages.
func appendNew(list []string, s string) []string {
	if slices.Contains(list, s) {
		return list
	}
	return append(list, s)
}

// refusal is the error for a verdict that refuses the change, nil for one
// that does not: a message about diskyard's own file or folders, or one
// tied to nothing that the change cannot be shown not to have brought.
func (v exportsVerdict) refusal() error {
	msgs := append(append([]string(nil), v.ours...), v.other...)
	if len(msgs) == 0 {
		return nil
	}
	return &exportfsRefusal{firstLines(strings.Join(msgs, "\n"), 4)}
}

// beyond is v without the ours and other messages that also are in seen,
// for the rollback's reload: what the change's reload said is in the
// refusal already.
func (v exportsVerdict) beyond(seen exportsVerdict) exportsVerdict {
	out := v
	out.ours, out.other = nil, nil
	for _, m := range v.ours {
		if !slices.Contains(seen.ours, m) {
			out.ours = append(out.ours, m)
		}
	}
	for _, m := range v.other {
		if !slices.Contains(seen.other, m) {
			out.other = append(out.other, m)
		}
	}
	return out
}

// reloadExports runs "exportfs -ra" and sorts what it said; own is
// diskyard's exports file and ownPaths the folders that file exports.
func (s *System) reloadExports(ctx context.Context, ownPaths map[string]bool) (exportsVerdict, error) {
	res, err := s.Runner.Run(ctx, "exportfs", []string{"-ra"}, "")
	if err != nil {
		return exportsVerdict{}, err
	}
	return readExportfs(res, s.Cfg.NFSExports, ownPaths), nil
}

// exportfsRefusal is exportfs's own account of why it refused the exports.
type exportfsRefusal struct{ msg string }

func (e *exportfsRefusal) Error() string { return e.msg }

// statePaths are the folders st exports over NFS.
func statePaths(st *model.State) map[string]bool {
	out := map[string]bool{}
	for _, sh := range st.Shares {
		if sh.NFS.Enabled {
			out[sh.Path] = true
		}
	}
	return out
}

// filePaths are the folders an exports file exports.
func filePaths(data []byte) map[string]bool {
	out := map[string]bool{}
	list, _ := adopt.ParseExports(data) // a line it cannot read names no folder
	for _, e := range list {
		if e.Err == "" {
			out[filepath.Clean(e.Path)] = true
		}
	}
	return out
}

// applyExports writes the generated exports file and has exportfs load it.
// It returns the save's warnings and a function that puts the old file
// back and loads that again; on error the old file is back already, unless
// the error says otherwise.
//
// What exportfs says decides (see DESIGN.md, Operations): a message about
// diskyard's own file or a folder it exports refuses the change; one about
// a file a person wrote, or a folder only such a file exports, does not,
// since diskyard changed nothing there. A message that names neither is
// weighed against exportfs's verdict on the old file: the old file is put
// back and loaded, and if exportfs says the same there, the new file is
// written and loaded again and the message is a warning; if not, the
// change brought it and stays rolled back.
func (s *System) applyExports(ctx context.Context, st *model.State) (warnings []string, restore func() error, err error) {
	old, readErr := s.readFile(s.Cfg.NFSExports)
	hadOld := readErr == nil
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		// Without the old content there is nothing to roll back to.
		return nil, nil, fmt.Errorf("couldn't read %s: %w", s.Cfg.NFSExports, readErr)
	}
	newText, newPaths, oldPaths := []byte(render.NFS(st)), statePaths(st), filePaths(old)
	putBack := func() error {
		var err error
		if hadOld {
			err = s.writeAtomic(s.Cfg.NFSExports, old, 0o644)
		} else if err = s.remove(s.Cfg.NFSExports); errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		if err != nil {
			return fmt.Errorf("the exports file %s couldn't be restored and was left in its new state (%v)", s.Cfg.NFSExports, err)
		}
		return nil
	}
	notReloaded := func(err error) error {
		return fmt.Errorf("the previous exports file %s was restored, but the NFS server couldn't reload it (%v). The exports in effect may not match it", s.Cfg.NFSExports, err)
	}
	var seen exportsVerdict // what the change's reload said
	restore = func() error {
		if err := putBack(); err != nil {
			return err
		}
		if !s.Runner.Has("exportfs") {
			return nil
		}
		// What the old file shares with the change (a duplicate of a
		// hand-written line, a broken line a person wrote) is no failure
		// to reload it.
		v, err := s.reloadExports(ctx, oldPaths)
		if err == nil {
			err = v.beyond(seen).refusal()
		}
		if err != nil {
			return notReloaded(err)
		}
		return nil
	}
	refused := func(err error) error {
		var refusal *exportfsRefusal
		if errors.As(err, &refusal) {
			// "exportfs: /mnt/pool/media requires fsid= for NFS export":
			// the folder is on a filesystem with no device of its own
			// (mergerfs and other FUSE filesystems).
			if strings.Contains(refusal.msg, "requires fsid= for NFS export") {
				return &InputError{"NFS needs a filesystem id to export this folder, because it's on mergerfs or a similar filesystem. Set one under Filesystem id."}
			}
			return fmt.Errorf("the NFS server rejected the exports: %s", refusal.msg)
		}
		return fmt.Errorf("couldn't reload NFS exports: %w", err)
	}

	if err := s.writeAtomic(s.Cfg.NFSExports, newText, 0o644); err != nil {
		return nil, nil, err
	}
	if !s.Runner.Has("exportfs") {
		return nil, restore, nil
	}
	v, err := s.reloadExports(ctx, newPaths)
	if err != nil {
		return nil, nil, withRollback(refused(err), restore())
	}
	seen = v
	var before []string
	if len(v.ours) == 0 && len(v.other) > 0 {
		// Messages that name no file or folder: ask exportfs about the
		// old file to learn whether they are new.
		if err := putBack(); err != nil {
			return nil, nil, withRollback(refused(v.refusal()), err)
		}
		v0, err := s.reloadExports(ctx, oldPaths)
		if err != nil {
			return nil, nil, withRollback(refused(v.refusal()), notReloaded(err))
		}
		if !subset(v.other, v0.other) {
			return nil, nil, withRollback(refused(v.refusal()), nilIfNoRefusal(v0.beyond(v).refusal(), notReloaded))
		}
		// They were there before: the change goes ahead.
		if err := s.writeAtomic(s.Cfg.NFSExports, newText, 0o644); err != nil {
			return nil, nil, err
		}
		if v, err = s.reloadExports(ctx, newPaths); err != nil {
			return nil, nil, withRollback(refused(err), restore())
		}
		seen = v
		if len(v.ours) > 0 || !subset(v.other, v0.other) {
			return nil, nil, withRollback(refused(v.refusal()), restore())
		}
		before, v.other = v.other, nil
	}
	if err := v.refusal(); err != nil {
		return nil, nil, withRollback(refused(err), restore())
	}
	problems := s.foreignProblems(v.foreign, before)
	warnings = append(duplicateWarnings(st, v.dups), problemWarnings(problems)...)
	if err := s.recordExportsProblems(problems); err != nil {
		warnings = append(warnings, fmt.Sprintf("The exports were loaded, but exportfs's warnings about other exports files couldn't be saved for the status page (%v).", err))
	}
	return warnings, restore, nil
}

// nilIfNoRefusal wraps err with wrap, and keeps nil nil.
func nilIfNoRefusal(err error, wrap func(error) error) error {
	if err == nil {
		return nil
	}
	return wrap(err)
}

// subset says whether every message in a is in b.
func subset(a, b []string) bool {
	for _, m := range a {
		if !slices.Contains(b, m) {
			return false
		}
	}
	return true
}

// duplicateWarnings words the duplicates exportfs reported on folders that
// diskyard does not export: only files a person wrote are involved, and no
// other status says so. A duplicate of a folder diskyard exports is in
// Status.Duplicates and health instead, so it is not repeated on every save.
func duplicateWarnings(st *model.State, dups []exportDuplicate) []string {
	ours := map[string]bool{}
	for _, sh := range st.Shares {
		if sh.NFS.Enabled {
			ours[sh.Path] = true
		}
	}
	var out []string
	seen := map[exportDuplicate]bool{}
	for _, d := range dups {
		if ours[d.Path] || seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, fmt.Sprintf("%s is exported to %s twice in exports files diskyard didn't write. The first line wins. Remove one of them.", d.Path, d.Client))
	}
	return out
}
