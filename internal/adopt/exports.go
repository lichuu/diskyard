// Package adopt reads shares a person wrote by hand, in smb.conf (through
// testparm's normalised output) and in /etc/exports, and works out what
// diskyard can make of each: what maps onto a share, what is kept as an
// extra Samba option, what is replaced by diskyard's fixed settings, what
// would be lost and what cannot be represented. It only reads; nothing here
// writes a file or runs a program. See DESIGN.md, "Import existing shares".
package adopt

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Limits on what is read from an exports file.
const (
	maxExportsBytes   = 1 << 20
	maxExportLines    = 4096
	maxExportClients  = 256
	maxExportTokenLen = 4096
)

// Export is one line (with its continuations) of an exports file.
type Export struct {
	Path string `json:"path"`
	// Line and LastLine are where it is in the file, from 1; they differ
	// when the line was continued with a backslash.
	Line     int `json:"line"`
	LastLine int `json:"lastLine"`
	// Defaults are the options given as "-opts" before the clients; they
	// apply to every client after them.
	Defaults []string       `json:"defaults"`
	Clients  []ExportClient `json:"clients"`
	// Err says why the line could not be read; Path may then be empty.
	Err string `json:"error"`
}

// ExportClient is one host and its options. Host "" means a client given
// only as "(options)", which exportfs takes as everyone.
type ExportClient struct {
	Host    string   `json:"host"`
	Options []string `json:"options"`
}

// logical is one logical line: the text with continuations joined, and the
// physical lines it spans.
type logical struct {
	text        string
	first, last int
}

// joinLines splits data into logical lines: a backslash at the very end of
// a line continues it on the next.
func joinLines(data string) []logical {
	var out []logical
	var cur strings.Builder
	first := 0
	lines := strings.Split(data, "\n")
	for i, l := range lines {
		l = strings.TrimSuffix(l, "\r")
		if first == 0 {
			first = i + 1
		}
		if strings.HasSuffix(l, "\\") && i < len(lines)-1 {
			cur.WriteString(strings.TrimSuffix(l, "\\"))
			cur.WriteByte(' ')
			continue
		}
		cur.WriteString(l)
		out = append(out, logical{text: cur.String(), first: first, last: i + 1})
		cur.Reset()
		first = 0
	}
	return out
}

// ParseExports reads an exports file as exports(5) describes it. A line
// that cannot be read is returned with Err set, so one bad line hides
// nothing else; err is only for a file too large to read.
func ParseExports(data []byte) ([]Export, error) {
	if len(data) > maxExportsBytes {
		return nil, fmt.Errorf("it is larger than %d KiB, more than diskyard reads", maxExportsBytes>>10)
	}
	text := string(data)
	var out []Export
	for _, l := range joinLines(text) {
		toks, err := tokens(l.text)
		if len(toks) == 0 && err == nil {
			continue
		}
		e := Export{Line: l.first, LastLine: l.last, Defaults: []string{}, Clients: []ExportClient{}}
		if len(out) >= maxExportLines {
			return out, fmt.Errorf("it has more than %d exports, more than diskyard reads", maxExportLines)
		}
		if err == nil {
			err = e.fill(toks)
		}
		if err != nil {
			e.Err = err.Error()
		}
		out = append(out, e)
	}
	return out, nil
}

// tokens splits a logical line into white-space separated tokens. A token
// may be quoted with double quotes, which hold white space; a token that
// starts with # starts a comment that runs to the end of the line. A quote
// may also appear after a host, around its options.
func tokens(line string) ([]string, error) {
	var out []string
	i := 0
	for i < len(line) {
		c := line[i]
		if c == ' ' || c == '\t' {
			i++
			continue
		}
		if c == '#' {
			break
		}
		var b strings.Builder
		for i < len(line) && line[i] != ' ' && line[i] != '\t' {
			if line[i] == '"' {
				end := strings.IndexByte(line[i+1:], '"')
				if end < 0 {
					return nil, errors.New("a quote is not closed")
				}
				b.WriteString(line[i+1 : i+1+end])
				i += end + 2
				continue
			}
			b.WriteByte(line[i])
			i++
		}
		if b.Len() > maxExportTokenLen {
			return nil, errors.New("an entry is longer than 4096 bytes")
		}
		out = append(out, b.String())
	}
	return out, nil
}

// unescape undoes exports(5)'s \ooo octal escapes in a path.
func unescape(s string) (string, error) {
	if !strings.Contains(s, "\\") {
		return s, nil
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		if i+4 > len(s) {
			return "", errors.New("the path has a backslash that is not an octal escape such as \\040")
		}
		oct := s[i+1 : i+4]
		n := 0
		for _, d := range oct {
			if d < '0' || d > '7' {
				return "", errors.New("the path has a backslash that is not an octal escape such as \\040")
			}
			n = n*8 + int(d-'0')
		}
		if n > 255 {
			return "", errors.New("the path has an octal escape over \\377")
		}
		b.WriteByte(byte(n))
		i += 3
	}
	return b.String(), nil
}

// fill reads the tokens of one export: the path, then "-opts" defaults and
// clients, each "host", "host(opts)" or "(opts)".
func (e *Export) fill(toks []string) error {
	p, err := unescape(toks[0])
	if err != nil {
		return err
	}
	if !utf8.ValidString(p) {
		return errors.New("the path is not valid UTF-8")
	}
	e.Path = p
	if !strings.HasPrefix(p, "/") {
		return fmt.Errorf("%q is not an absolute path", p)
	}
	for _, t := range toks[1:] {
		if strings.HasPrefix(t, "-") {
			e.Defaults = append(e.Defaults, splitOptions(t[1:])...)
			continue
		}
		host, opts := t, ""
		if open := strings.IndexByte(t, '('); open >= 0 {
			if !strings.HasSuffix(t, ")") || strings.Count(t, "(") != 1 || strings.Count(t, ")") != 1 {
				return fmt.Errorf("the client %q has unbalanced brackets", t)
			}
			host, opts = t[:open], t[open+1:len(t)-1]
		} else if strings.ContainsAny(t, ")") {
			return fmt.Errorf("the client %q has unbalanced brackets", t)
		}
		if len(e.Clients) >= maxExportClients {
			return fmt.Errorf("it lists more than %d clients", maxExportClients)
		}
		e.Clients = append(e.Clients, ExportClient{Host: host, Options: splitOptions(opts)})
	}
	if len(e.Clients) == 0 {
		return errors.New("it lists no client")
	}
	return nil
}

func splitOptions(s string) []string {
	out := []string{}
	for _, o := range strings.Split(s, ",") {
		if o = strings.TrimSpace(o); o != "" {
			out = append(out, o)
		}
	}
	return out
}
