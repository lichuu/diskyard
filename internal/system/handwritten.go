package system

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"diskyard/internal/adopt"
	"diskyard/internal/model"
)

// Files a person wrote: smb.conf with what it includes, /etc/exports and
// /etc/exports.d. diskyard reads them (to import shares, and to say when a
// share is defined both there and by diskyard) and never writes them.

// maxIncludeDepth is how deep includes are followed from smb.conf.
const maxIncludeDepth = 3

// ExportsMain is /etc/exports: the directory above the generated exports
// file's directory, so a config whose files live elsewhere (dev, tests)
// reads its own.
func (s *System) ExportsMain() string {
	return filepath.Join(filepath.Dir(filepath.Dir(s.Cfg.NFSExports)), "exports")
}

// ExportsDir is /etc/exports.d, where the generated file is.
func (s *System) ExportsDir() string { return filepath.Dir(s.Cfg.NFSExports) }

// HandSections are the sections of smb.conf and the files it includes,
// leaving out the generated file. diskyardLine is the line of smb.conf
// that includes the generated file, 0 when none does. A missing smb.conf
// has no sections; one that cannot be read is an error. An included file
// that cannot be read is skipped, and named in skipped.
func (s *System) HandSections() (secs []adopt.Located, diskyardLine int, skipped []string, err error) {
	data, err := s.ReadLimited(s.Cfg.SambaMain, adopt.MaxConfBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, nil, nil
	}
	if err != nil {
		return nil, 0, nil, fmt.Errorf("cannot read %s: %w", s.Cfg.SambaMain, err)
	}
	seen := map[string]bool{s.Cfg.SambaMain: true}
	var walk func(file string, data []byte, depth, top int)
	walk = func(file string, data []byte, depth, top int) {
		found, incs := adopt.ScanConf(data, file)
		for _, l := range found {
			l.TopLine = top
			if depth == 0 {
				l.TopLine = l.First
			}
			secs = append(secs, l)
		}
		for _, inc := range incs {
			p := inc.Path
			at := top
			if depth == 0 {
				at = inc.Line
			}
			if p == s.Cfg.SambaInclude {
				if depth == 0 {
					diskyardLine = inc.Line
				}
				continue
			}
			// A path with a substitution depends on the client; one
			// that is not absolute depends on Samba's working directory.
			if strings.Contains(p, "%") || !filepath.IsAbs(p) || seen[p] || depth+1 > maxIncludeDepth {
				continue
			}
			seen[p] = true
			d, err := s.ReadLimited(p, adopt.MaxConfBytes)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					skipped = append(skipped, p)
				}
				continue
			}
			walk(p, d, depth+1, at)
		}
	}
	walk(s.Cfg.SambaMain, data, 0, 0)
	return secs, diskyardLine, skipped, nil
}

// HandExport is one export a person wrote, and the file it is in.
type HandExport struct {
	File string
	adopt.Export
}

// handExportsFiles are the exports files a person wrote, in the order
// exportfs reads them: /etc/exports, then /etc/exports.d/*.exports by name,
// leaving out the generated file. They may not exist.
func (s *System) handExportsFiles() (files, errs []string) {
	files = []string{s.ExportsMain()}
	names, err := s.ReadDirNames(s.ExportsDir())
	switch {
	case err == nil:
		sort.Strings(names)
		for _, n := range names {
			// exportfs reads only *.exports in exports.d.
			p := filepath.Join(s.ExportsDir(), n)
			if strings.HasSuffix(n, ".exports") && p != s.Cfg.NFSExports {
				files = append(files, p)
			}
		}
	case !errors.Is(err, os.ErrNotExist):
		errs = append(errs, fmt.Sprintf("%s: %s", s.ExportsDir(), s.Scrub(err.Error())))
	}
	return files, errs
}

// HandExports reads /etc/exports and /etc/exports.d/*.exports, leaving out
// the generated file. Files that do not exist hold nothing; a file that
// cannot be read is in errs, as "<file>: <why>".
func (s *System) HandExports() (out []HandExport, errs []string) {
	files, errs := s.handExportsFiles()
	for _, f := range files {
		data, err := s.ReadLimited(f, 1<<20)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %s", f, s.Scrub(err.Error())))
			continue
		}
		list, err := adopt.ParseExports(data)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %s", f, err.Error()))
		}
		for _, e := range list {
			out = append(out, HandExport{File: f, Export: e})
		}
	}
	return out, errs
}

// Duplicate is a diskyard share that a file a person wrote also defines:
// until those lines are removed the service has two definitions.
type Duplicate struct {
	Share string `json:"share"`
	// Protocol is smb or nfs.
	Protocol string `json:"protocol"`
	File     string `json:"file"`
	// Lines is "12-18" or "3".
	Lines string `json:"lines"`
	// What names it: "[media]" for a section, the path for an export.
	What string `json:"what"`
}

// duplicates finds the stored shares that smb.conf (and what it includes)
// or the exports files also define. A file that cannot be read is skipped:
// the include check and the services already say so.
func (s *System) duplicates(st *model.State) []Duplicate {
	out := []Duplicate{}
	secs, _, _, _ := s.HandSections() // a read error is reported as includeError
	exports, _ := s.HandExports()
	for _, sh := range st.Sorted() {
		if sh.SMB.Enabled {
			for _, l := range secs {
				if strings.EqualFold(l.Name, sh.Name) {
					out = append(out, Duplicate{Share: sh.Name, Protocol: "smb", File: l.File, Lines: l.Lines(), What: "[" + l.Name + "]"})
				}
			}
		}
		if sh.NFS.Enabled {
			for _, e := range exports {
				if e.Err == "" && filepath.Clean(e.Path) == sh.Path {
					out = append(out, Duplicate{Share: sh.Name, Protocol: "nfs", File: e.File, Lines: lineRange(e.Line, e.LastLine), What: e.Path})
				}
			}
		}
	}
	return out
}

func lineRange(a, b int) string {
	if a == b {
		return fmt.Sprint(a)
	}
	return fmt.Sprintf("%d-%d", a, b)
}

// HandWrittenSamba is smb.conf as Samba reads it, without diskyard's own
// shares: testparm -s run on a private copy of smb.conf with the include
// line of the generated file left out (smb.conf itself is never changed),
// so its output holds only what a person wrote, with synonyms and defaults
// already worked out by Samba. warning is testparm's own complaint when it
// exited non-zero but still printed the configuration.
func (s *System) HandWrittenSamba(ctx context.Context) (secs []adopt.Section, warning string, err error) {
	data, err := s.ReadLimited(s.Cfg.SambaMain, adopt.MaxConfBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("cannot read %s: %w", s.Cfg.SambaMain, err)
	}
	if len(data) > adopt.MaxConfBytes {
		return nil, "", fmt.Errorf("%s is larger than 1 MiB, more than diskyard reads", s.Cfg.SambaMain)
	}
	if !s.Runner.Has("testparm") {
		return nil, "", errors.New("Samba is not installed (testparm not found), so smb.conf cannot be read the way Samba reads it")
	}
	var kept []string
	for _, line := range strings.Split(string(data), "\n") {
		if !s.hasIncludeLine([]byte(line)) {
			kept = append(kept, line)
		}
	}
	dir, err := os.MkdirTemp("", "diskyard-import-")
	if err != nil {
		return nil, "", fmt.Errorf("cannot make a private copy of %s: %v", s.Cfg.SambaMain, err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	// The copy is named smb.conf; the fake host answers testparm on a
	// file of that name from its own output (see DevRunner).
	copyPath := filepath.Join(dir, "smb.conf")
	if err := os.WriteFile(copyPath, []byte(strings.Join(kept, "\n")), 0o600); err != nil {
		return nil, "", fmt.Errorf("cannot make a private copy of %s: %v", s.Cfg.SambaMain, err)
	}
	res, err := s.Runner.Run(ctx, "testparm", []string{"-s", copyPath}, "")
	if err != nil {
		return nil, "", fmt.Errorf("could not run testparm: %w", err)
	}
	secs, perr := adopt.ParseTestparm(res.Stdout)
	if perr != nil {
		return nil, "", perr
	}
	if res.Code != 0 {
		msg := strings.ReplaceAll(firstLines(res.Stderr, 3), copyPath, s.Cfg.SambaMain)
		if len(secs) == 0 {
			return nil, "", fmt.Errorf("testparm could not read %s: %s", s.Cfg.SambaMain, msg)
		}
		warning = fmt.Sprintf("testparm complained about %s: %s", s.Cfg.SambaMain, msg)
	}
	return secs, warning, nil
}
