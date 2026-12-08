package adopt

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Limits on what is read of testparm's output and of smb.conf.
const (
	maxTestparmBytes = 4 << 20
	maxSections      = 4096
	maxParams        = 1024
	MaxConfBytes     = 1 << 20
)

// Section is one section of testparm -s output: its name and its
// parameters as testparm prints them, with canonical names (synonyms such
// as "writeable" already turned into "read only") and only the values that
// differ from the defaults.
type Section struct {
	Name   string  `json:"name"`
	Params []Param `json:"params"`
}

// Param is one parameter line.
type Param struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Get returns the value of the parameter called name (ignoring case) and
// whether it is set.
func (s Section) Get(name string) (string, bool) {
	for _, p := range s.Params {
		if strings.EqualFold(p.Name, name) {
			return p.Value, true
		}
	}
	return "", false
}

// ParseTestparm reads the output of "testparm -s": "[name]" headers and
// "\tname = value" lines; comments and blank lines are skipped. A line of
// any other shape is an error, since it means the output is not what
// diskyard knows how to read.
func ParseTestparm(out string) ([]Section, error) {
	if len(out) > maxTestparmBytes {
		return nil, errors.New("testparm printed more than 4 MiB, more than diskyard reads")
	}
	if !utf8.ValidString(out) {
		return nil, errors.New("testparm printed text that is not valid UTF-8")
	}
	var secs []Section
	for i, line := range strings.Split(out, "\n") {
		line = strings.TrimSuffix(line, "\r")
		t := strings.TrimSpace(line)
		switch {
		case t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, ";"):
			continue
		case strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]"):
			if len(secs) >= maxSections {
				return nil, fmt.Errorf("testparm printed more than %d sections", maxSections)
			}
			secs = append(secs, Section{Name: t[1 : len(t)-1], Params: []Param{}})
			continue
		}
		name, value, ok := strings.Cut(t, "=")
		if !ok || len(secs) == 0 {
			return nil, fmt.Errorf("line %d of testparm's output is not a section or a parameter: %q", i+1, cut(t, 80))
		}
		sec := &secs[len(secs)-1]
		if len(sec.Params) >= maxParams {
			return nil, fmt.Errorf("section [%s] has more than %d parameters", sec.Name, maxParams)
		}
		sec.Params = append(sec.Params, Param{Name: strings.ToLower(strings.TrimSpace(name)), Value: strings.TrimSpace(value)})
	}
	return secs, nil
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// Located is where a section starts and ends in a file a person wrote.
type Located struct {
	Name string `json:"section"`
	File string `json:"file"`
	// First and Last are line numbers from 1: the header and the last
	// line of the section that is not blank or a comment.
	First int `json:"first"`
	Last  int `json:"last"`
	// TopLine is the line of smb.conf this section is reached from: its
	// own header when it is in smb.conf, else the include line that leads
	// to its file.
	TopLine int `json:"-"`
}

// Lines says which lines, as "12-18", or "12" for one.
func (l Located) Lines() string { return lineRange(l.First, l.Last) }

func lineRange(a, b int) string {
	if a == b {
		return fmt.Sprint(a)
	}
	return fmt.Sprintf("%d-%d", a, b)
}

// Include is an "include = PATH" line of an smb.conf-style file.
type Include struct {
	Path string
	Line int
}

// ScanConf finds the sections and include lines of one smb.conf-style
// file, by Samba's rules: lines whose first non-blank character is # or ;
// are comments, a backslash at the end of a line continues it, and a
// section runs from its "[name]" header to the next header.
func ScanConf(data []byte, file string) (secs []Located, incs []Include) {
	text := string(data)
	if len(text) > MaxConfBytes {
		text = text[:MaxConfBytes]
	}
	cur := -1
	for _, l := range joinLines(text) {
		t := strings.TrimSpace(l.text)
		if t == "" || t[0] == '#' || t[0] == ';' {
			continue
		}
		if t[0] == '[' {
			if end := strings.IndexByte(t, ']'); end > 0 {
				secs = append(secs, Located{Name: strings.TrimSpace(t[1:end]), File: file, First: l.first, Last: l.last})
				cur = len(secs) - 1
				continue
			}
		}
		name, value, ok := strings.Cut(t, "=")
		if ok && strings.EqualFold(strings.Join(strings.Fields(name), " "), "include") {
			// An include line is never part of the section above it: the
			// lines to remove must not take diskyard's include with them.
			incs = append(incs, Include{Path: strings.TrimSpace(value), Line: l.first})
			continue
		}
		if cur >= 0 {
			secs[cur].Last = l.last
		}
	}
	return secs, incs
}
