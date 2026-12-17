package domain

import (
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
	} {
		got, err := RusticExcludeGlobs([]string{in})
		if err != nil || got[0] != want {
			t.Errorf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"a?", "[^a]x", "[a", "x[]a]", "x[b-a]", "../x", "./", "/**/**", "/a/**/x/**", "/a/**/b/**/c", "**/a/**/b/**", "!x", "x[\u0100-\uffff]", "a\xff"} {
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
