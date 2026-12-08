package system

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"diskyard/internal/model"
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

// readExportfs says whether "exportfs -ra" refused the exports, from its
// exit status and what it wrote.
//
// exportfs exits 1 once it has logged anything as an error, yet still loads
// every entry it could read. One such error is not a refusal: the same
// client and folder in two lines ("duplicated export entries", or
// "incompatible duplicated export entries" when their options differ),
// where the line read first applies and the later one is ignored. That is
// what a hand-written line beside diskyard's own looks like, after an
// import and until the person removes it (Status.Duplicates reports it).
// So a non-zero exit whose every message is a duplicate (or a warning)
// returns the duplicates and no problem; any other message is a problem,
// as is a non-zero exit with nothing recognised. The messages are those of
// nfs-utils 2.6.4 (Ubuntu 24.04), 2.8.3 (Debian 13) and 3.2 (Arch).
func readExportfs(res Result) (dups []exportDuplicate, problem string) {
	if res.Code == 0 {
		return nil, ""
	}
	lines := strings.Split(strings.ReplaceAll(res.Stderr, "\r", ""), "\n")
	var other []string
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
				other = append(other, raw)
				continue
			}
			dups = append(dups, entries[0])
		case isExportfsWarning(l):
		default:
			other = append(other, raw)
		}
	}
	switch {
	case len(other) > 0:
		return dups, firstLines(strings.Join(other, "\n"), 4)
	case len(dups) == 0:
		if msg := firstLines(res.Stderr, 4); msg != "" {
			return nil, msg
		}
		return nil, fmt.Sprintf("exportfs exited with status %d", res.Code)
	}
	return dups, ""
}

// reloadExports runs "exportfs -ra" and returns the duplicates it reported
// and, when it refused the exports, what it said.
func (s *System) reloadExports(ctx context.Context) ([]exportDuplicate, error) {
	res, err := s.Runner.Run(ctx, "exportfs", []string{"-ra"}, "")
	if err != nil {
		return nil, err
	}
	dups, problem := readExportfs(res)
	if problem != "" {
		return dups, &exportfsRefusal{problem}
	}
	return dups, nil
}

// exportfsRefusal is exportfs's own account of why it refused the exports.
type exportfsRefusal struct{ msg string }

func (e *exportfsRefusal) Error() string { return e.msg }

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
		out = append(out, fmt.Sprintf("exportfs reports that %s is exported to %s twice in exports files diskyard did not write; the line read first applies. Remove one of the two lines.", d.Path, d.Client))
	}
	return out
}
