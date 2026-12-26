package domain

import (
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestRusticExcludeGlobs(t *testing.T) {
	for in, want := range map[string]string{
		"*.tmp":             `!**/*.tmp`,
		"/srv/media/cache":  `!/srv/media/cache`,
		"/srv/media/cache/": `!/srv/media/cache`,
		"/srv/x/**":         `!/srv/x`,
		"**/x/**":           `!**/**/x`,
		"build/*.o":         `!**/build/*.o`,
		"**/node_modules":   `!**/**/node_modules`,
		"/srv/**/Trash":     `!/srv/**/Trash`,
		"a**b":              `!**/a*b`,
		"{a,b}":             `!**/\{a\,b\}`,
		"a b ":              `!**/a\ b{\ }`,
		`\*x`:               `!**/\*x`,
		`x[a-c]`:            `!**/x{a,b,c}`,
		`x[\-,]`:            `!**/x{-,\,}`,
		`\**`:               `!**/\**`,
		"#recycle":          `!**/\#recycle`,
		"Überschrift[äö]":   `!**/Überschrift{ä,ö}`,
		"./foo":             `!**/foo`,
		"~$*.docx":          `!**/\~\$*.docx`,
		`a\!`:               `!**/a\!`,
		"nbsp\u00a0":        "!**/nbsp{\u00a0}",
		"~$?*":              `!**/\~\$?*`,
		"*?.bak":            `!**/*?.bak`,
		"[^.]*":             `!**/[!/.]*`,
		`[^\]a-c\-]*`:       `!**/[!]/abc-]*`,
		"a?*b?*":            `!**/a?*b?*`,
		"/a/**/b/**/c":      `!/a/**/b/**/c/* !/a/**/b/*/**/c`,
		"/a/**/x/**":        `!/a/**/x/*`,
		"**/a/**/b/**":      `!/*/**/**/a/**/b !**/**/a/**/b/* !**/**/a/*/**/b`,
		"../x":              "",
		"./":                "",
	} {
		got, err := RusticExcludeGlobs([]string{in})
		if err != nil || strings.Join(got, " ") != want {
			t.Errorf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"a?", "[^a]x", "??*", "?*?", "*?*?", "[^a]*?", "[^ä]*", "[a", "x[]a]", "x[b-a]", "x[a-", "[/]", "/**/**", "/a/**/b/**/c/**/d/**/e/**/f", "[\ufffd]", "!x", "x[\u0100-\uffff]", "a\xff"} {
		if got, err := RusticExcludeGlobs([]string{bad}); err == nil {
			t.Errorf("%q: accepted as %q", bad, got)
		}
	}
}

func TestResticExcludeMatches(t *testing.T) {
	for _, c := range []struct {
		pattern, path string
		want          bool
	}{
		{"media", "/srv/media", true},
		{"srv", "/srv/media/a", true},
		{"/media", "/srv/media", false},
		{"/srv", "/srv/media", true},
		{"/srv/media/a", "/srv/media", false},
		{"srv/*", "/srv/media", true},
		{"/srv/**/b", "/srv/a/x/b/c", true},
		{"/srv/**/b", "/srv/a/x/c", false},
		{"**/media/**", "/srv/media", true},
		{"m[a-e]dia", "/srv/media", true},
		{"*.tmp", "/srv/media", false},
		{"/a/**/b/**/c", "/a/b/x/c", true},
		{"/a/**/b/**/c", "/a/b/c/x", true},
		{"/a/**/b/**/c", "/a/b/c", false},
		{"/a/**/b/**/c", "/a/x/b/c", false},
	} {
		if got := ResticExcludeMatches(c.pattern, c.path); got != c.want {
			t.Errorf("%q on %s: %v", c.pattern, c.path, got)
		}
	}
	err := ValidateRusticExcludes([]string{"*.tmp", "media"}, []string{"/srv/media"})
	if err == nil || !strings.Contains(err.Error(), "/srv/media") {
		t.Fatalf("a pattern that leaves out the source: %v", err)
	}
	if err := ValidateRusticExcludes([]string{"*.tmp", "/srv/media/x"}, []string{"/srv/media"}); err != nil {
		t.Fatal(err)
	}
}

// byteText has a character for each byte of s: a regexp over it sees bytes,
// as the one globset builds for Rustic does.
func byteText(s string) string {
	rs := make([]rune, len(s))
	for i := range len(s) {
		rs[i] = rune(s[i])
	}
	return string(rs)
}

// globRegexp is the regular expression globset 0.4.21 (Rustic 0.12.0) makes
// of a pattern with the syntax RusticExcludeGlobs writes.
func globRegexp(t *testing.T, glob string) *regexp.Regexp {
	t.Helper()
	quote := func(r rune) string { return regexp.QuoteMeta(byteText(string(r))) }
	g := []rune(strings.TrimPrefix(strings.TrimPrefix(glob, "!"), "/"))
	var b strings.Builder
	b.WriteString(`(?s)^`)
	for i := 0; i < len(g); i++ {
		rest := string(g[i:])
		switch {
		case (i == 0 || g[i-1] == '/') && strings.HasPrefix(rest, "**/"):
			b.WriteString(`(?:.*/)?`)
			i += 2
		case g[i] == '*':
			b.WriteString(`[^/]*`)
		case g[i] == '?':
			b.WriteString(`[^/]`)
		case g[i] == '\\':
			i++
			b.WriteString(quote(g[i]))
		case g[i] == '{':
			b.WriteString(`(?:`)
		case g[i] == ',':
			b.WriteString(`|`)
		case g[i] == '}':
			b.WriteString(`)`)
		case g[i] == '[':
			end := i + 3 + strings.IndexByte(string(g[i+3:]), ']')
			b.WriteString(`[^`)
			for _, r := range g[i+2 : end] {
				b.WriteString(`\x{` + strconv.FormatInt(int64(r), 16) + `}`)
			}
			b.WriteString(`]`)
			i = end
		default:
			b.WriteString(quote(g[i]))
		}
	}
	b.WriteString(`$`)
	re, err := regexp.Compile(b.String())
	if err != nil {
		t.Fatalf("%q: %v", glob, err)
	}
	return re
}

// sameExclusion compares, for one path, what restic leaves out for a
// pattern with what Rustic does for its translation.
func sameExclusion(t *testing.T, pattern string, globs []*regexp.Regexp, p string) {
	t.Helper()
	var restic, rustic bool
	names := strings.Split(p[1:], "/")
	for n := 1; n <= len(names); n++ { // a folder left out takes what is in it along
		restic = restic || ResticExcludeMatches(pattern, "/"+strings.Join(names[:n], "/"))
		at := byteText(strings.Join(names[:n], "/"))
		rustic = rustic || slices.ContainsFunc(globs, func(re *regexp.Regexp) bool { return re.MatchString(at) })
	}
	if restic != rustic {
		t.Fatalf("pattern %q, path %q: restic leaves it out: %v, Rustic: %v (%v)", pattern, p, restic, rustic, globs)
	}
}

// Random patterns on random paths, names that are not UTF-8 among them.
func TestRusticExcludesMeanWhatResticsDo(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	pick := func(from []string) string { return from[rnd.IntN(len(from))] }
	atoms := []string{"a", "b", "é", "€", "*", "*", "?", "?", "[^a]", "[^.b]", "[^]", "[ab]", "[aé]", ".", "x", `\?`, `\*`}
	chars := []string{"a", "b", "é", "€", "x", ".", "*", "?", "\xc3", "\xa9", "\xe2\x82", "\xff", "\xf6\xfc", "𝄞"}
	accepted, left := 0, 0
	for range 6000 {
		var parts []string
		for range 1 + rnd.IntN(4) {
			if rnd.IntN(3) == 0 {
				parts = append(parts, "**")
				continue
			}
			part := pick(atoms)
			for rnd.IntN(2) == 0 {
				part += pick(atoms)
			}
			parts = append(parts, part)
		}
		pattern := strings.Join(parts, "/")
		if rnd.IntN(2) == 0 {
			pattern = "/" + pattern
		}
		globs, err := RusticExcludeGlobs([]string{pattern})
		if err != nil {
			continue
		}
		accepted++
		var res []*regexp.Regexp
		for _, g := range globs {
			res = append(res, globRegexp(t, g))
		}
		for range 25 {
			p := ""
			for range 1 + rnd.IntN(6) {
				name := pick(chars)
				for rnd.IntN(2) == 0 {
					name += pick(chars)
				}
				if name == "." || name == ".." {
					name = "a"
				}
				p += "/" + name
			}
			if ResticExcludeMatches(pattern, p) {
				left++
			}
			sameExclusion(t, pattern, res, p)
		}
	}
	if accepted < 500 || left < 500 {
		t.Fatalf("only %d patterns were compared and %d paths left out", accepted, left)
	}
}
