package system

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ExportsProblem is something exportfs refuses that diskyard's own exports
// file does not cause: a line in a file a person wrote, or a message that
// names no file and was there before diskyard's change too. It never stops
// a save (see applyExports); it is a save warning, Status.ExportsProblems
// and a health problem until it is gone.
type ExportsProblem struct {
	// File and Line are where it is; "" and 0 when exportfs named neither.
	File string `json:"file"`
	Line int    `json:"line"`
	// Problem is exportfs's message, or diskyard's for a missing folder.
	Problem string `json:"problem"`
	// Message says it in a sentence, with what to do.
	Message string `json:"message"`
	// live is a problem Status finds again by itself (a hand-written line
	// whose folder is missing), so it is not kept in the record.
	live bool
}

// Key is the problem's health and alert key.
func (p ExportsProblem) Key() string {
	if p.File != "" {
		return fmt.Sprintf("files:exports:%s:%d", p.File, p.Line)
	}
	return "files:exports:" + p.Problem
}

const exportsFix = "then run exportfs -ra. diskyard's own exports are saved and loaded regardless."

func (s *System) lineProblem(file string, line int, msg string) ExportsProblem {
	return ExportsProblem{File: file, Line: line, Problem: msg, Message: fmt.Sprintf(
		"exportfs refuses line %d of %s, a file diskyard did not write (%s). Correct or remove the line, %s", line, file, msg, exportsFix)}
}

func (s *System) folderProblem(file string, line int, path, why string) ExportsProblem {
	return ExportsProblem{File: file, Line: line, Problem: path + " " + why, live: true, Message: fmt.Sprintf(
		"Line %d of %s, a file diskyard did not write, exports %s, which %s, so exportfs refuses the line and exits with an error. Create the folder or remove the line, %s", line, file, path, why, exportsFix)}
}

func (s *System) otherProblem(msg string) ExportsProblem {
	return ExportsProblem{Problem: msg, Message: fmt.Sprintf(
		"exportfs reports a problem that names no file and was there before diskyard's last change too (%s). It may be a line in %s or %s, or the NFS server itself; correct it, %s", msg, s.ExportsMain(), s.ExportsDir(), exportsFix)}
}

// foreignProblems words what a reload said about files a person wrote, and
// the messages naming no file that were there before the change.
func (s *System) foreignProblems(notes []exportsNote, before []string) []ExportsProblem {
	var hand []HandExport
	if len(notes) > 0 {
		hand, _ = s.HandExports() // an unreadable file names no line
	}
	var out []ExportsProblem
	for _, n := range notes {
		msg := strings.TrimPrefix(n.msg, exportfsPrefix)
		if n.file != "" {
			out = append(out, s.lineProblem(n.file, n.line, msg))
			continue
		}
		found := false
		for _, h := range hand {
			if h.Err == "" && filepath.Clean(h.Path) == filepath.Clean(n.path) {
				p := s.lineProblem(h.File, h.Line, msg)
				p.live = true
				out = append(out, p)
				found = true
			}
		}
		if !found {
			out = append(out, s.otherProblem(msg))
		}
	}
	for _, m := range before {
		out = append(out, s.otherProblem(strings.TrimPrefix(m, exportfsPrefix)))
	}
	return out
}

func problemWarnings(ps []ExportsProblem) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.Message)
	}
	return out
}

// exportsRecordFile, beside the state file, keeps what the last reload said
// about files a person wrote, for Status: diskyard runs exportfs only to
// change something. Files is a digest of those files then; once they change
// the record no longer says anything about them.
const exportsRecordFile = "exportfs.json"

type exportsRecord struct {
	Files    string           `json:"files"`
	Problems []ExportsProblem `json:"problems"`
}

func (s *System) exportsRecordPath() string {
	return filepath.Join(filepath.Dir(s.Cfg.StateFile), exportsRecordFile)
}

// handExportsDigest is a digest of the hand-written exports files' names
// and contents; "" when one cannot be read.
func (s *System) handExportsDigest() string {
	files, errs := s.handExportsFiles()
	if len(errs) > 0 {
		return ""
	}
	h := sha256.New()
	for _, f := range files {
		data, err := s.ReadLimited(f, 1<<20)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return ""
		}
		fmt.Fprintf(h, "%s\x00%d\x00", f, len(data))
		h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// recordExportsProblems keeps ps, less what Status finds by itself, for
// Status; none removes the record.
func (s *System) recordExportsProblems(ps []ExportsProblem) error {
	var keep []ExportsProblem
	for _, p := range ps {
		if !p.live {
			keep = append(keep, p)
		}
	}
	if len(keep) == 0 {
		if err := s.remove(s.exportsRecordPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	data, err := json.Marshal(exportsRecord{Files: s.handExportsDigest(), Problems: keep})
	if err != nil {
		return err
	}
	return s.writeAtomic(s.exportsRecordPath(), data, 0o600)
}

// exportsProblems is Status.ExportsProblems: every hand-written export of a
// folder that does not exist or is not a folder (found now, as exportfs
// would), and what the last reload recorded, while the hand-written files
// are as they were then. Nothing when there is no NFS server.
func (s *System) exportsProblems() []ExportsProblem {
	out := []ExportsProblem{}
	if !s.Runner.Has("exportfs") {
		return out
	}
	hand, _ := s.HandExports() // an unreadable file is reported elsewhere
	for _, h := range hand {
		if h.Err != "" {
			continue
		}
		if !filepath.IsAbs(h.Path) {
			out = append(out, s.folderProblem(h.File, h.Line, h.Path, "is not an absolute path"))
			continue
		}
		fi, err := s.stat(h.Path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			out = append(out, s.folderProblem(h.File, h.Line, h.Path, "does not exist"))
		case err == nil && !fi.IsDir():
			out = append(out, s.folderProblem(h.File, h.Line, h.Path, "is not a folder"))
		}
	}
	data, err := s.readFile(s.exportsRecordPath())
	if err != nil {
		return mergeProblems(out)
	}
	var rec exportsRecord
	if json.Unmarshal(data, &rec) == nil && rec.Files != "" && rec.Files == s.handExportsDigest() {
		out = append(out, rec.Problems...)
	}
	return mergeProblems(out)
}

// mergeProblems joins problems with one key (two messages about one line),
// so each key is one health problem.
func mergeProblems(ps []ExportsProblem) []ExportsProblem {
	out := []ExportsProblem{}
	at := map[string]int{}
	for _, p := range ps {
		if i, ok := at[p.Key()]; ok {
			out[i].Problem += "; " + p.Problem
			out[i].Message += " " + p.Message
			continue
		}
		at[p.Key()] = len(out)
		out = append(out, p)
	}
	return out
}
