package domain

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A job's exclude patterns are restic's, whichever program makes the
// backup. Rustic's own patterns are those of .gitignore, which read many of
// the same characters differently: to Rustic `build/*.o` means only the
// folder at the top, `{a,b}` is a choice, and `?` is one byte, not one
// character. RusticExcludeGlobs writes a restic pattern as the Rustic
// pattern that leaves out the same files, and refuses one it cannot.

// maxExcludeClass is the most characters a [class] may stand for.
const maxExcludeClass = 256

// RusticExcludeGlobs translates restic exclude patterns to the values of
// Rustic's --glob.
func RusticExcludeGlobs(patterns []string) ([]string, error) {
	if err := ValidateBackupExcludes(patterns); err != nil {
		return nil, err
	}
	globs := make([]string, 0, len(patterns))
	for _, p := range patterns {
		g, err := rusticExcludeGlob(p)
		if err != nil {
			return nil, fmt.Errorf("exclude pattern %q cannot be used with Rustic: %w", p, err)
		}
		globs = append(globs, g)
	}
	return globs, nil
}

func rusticExcludeGlob(pattern string) (string, error) {
	if !utf8.ValidString(pattern) {
		return "", errors.New("it is not valid UTF-8")
	}
	parts := resticPatternParts(pattern)
	// restic needs a path as long as all parts but one, also where a second
	// ** stands for nothing: /a/**/x/** leaves out what is in /a/x, but
	// keeps /a/x itself, even when it is a file. No Rustic pattern does that.
	if n := doubleStars(parts); n > 2 || n == 2 && parts[0] == "/" {
		return "", errors.New("restic treats more than one ** in a pattern in its own way; leave out a /** at the end, or use one ** only")
	}
	// What a pattern matches is left out with everything below it, so
	// folder/** is folder, in restic as here.
	for len(parts) > 0 && parts[len(parts)-1] == "**" {
		parts = parts[:len(parts)-1]
	}
	// Anchored at the root, or matching at any depth: said outright, since
	// .gitignore decides by whether there is a slash in the middle.
	prefix := "!**/"
	if len(parts) > 0 && parts[0] == "/" {
		prefix, parts = "!/", parts[1:]
	}
	if len(parts) == 0 {
		return "", errors.New("it would leave out everything")
	}
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "." || part == ".." {
			return "", errors.New("it holds . or .. and matches nothing")
		}
		g, err := rusticExcludePart(part)
		if err != nil {
			return "", err
		}
		out = append(out, g)
	}
	glob := prefix + strings.Join(out, "/")
	// .gitignore drops white space at the end of a pattern.
	if r, n := utf8.DecodeLastRuneInString(glob); unicode.IsSpace(r) {
		glob = strings.TrimSuffix(glob[:len(glob)-n], `\`) + "{" + escapeRusticGlob(r) + "}"
	}
	return glob, nil
}

// rusticExcludePart translates one path component, read as Go's
// path/filepath.Match reads it: restic matches components with that.
func rusticExcludePart(part string) (string, error) {
	if part == "**" {
		return part, nil
	}
	if _, err := filepath.Match(part, part); err != nil {
		return "", errors.New("it is malformed")
	}
	var b strings.Builder
	rs := []rune(part)
	star := false
	for i := 0; i < len(rs); i++ {
		wasStar := star
		star = rs[i] == '*'
		switch r := rs[i]; r {
		case '*':
			// ** next to other characters is a plain * to restic.
			if !wasStar {
				b.WriteByte('*')
			}
		case '?':
			return "", errors.New("Rustic reads ? as one byte, not one character; use * or an exact name")
		case '\\':
			i++
			if i == len(rs) {
				return "", errors.New("it is malformed")
			}
			b.WriteString(escapeRusticGlob(rs[i]))
		case '[':
			set, next, err := excludeClass(rs, i+1)
			if err != nil {
				return "", err
			}
			i = next
			b.WriteByte('{')
			for k, c := range set {
				if k > 0 {
					b.WriteByte(',')
				}
				b.WriteString(escapeRusticGlob(c))
			}
			b.WriteByte('}')
		default:
			b.WriteString(escapeRusticGlob(r))
		}
	}
	return b.String(), nil
}

// excludeClass lists the characters of the [class] whose inside starts at
// rs[i], and where its ] is.
func excludeClass(rs []rune, i int) (set []rune, end int, err error) {
	malformed := errors.New("it is malformed")
	if i < len(rs) && rs[i] == '^' {
		return nil, 0, errors.New("Rustic reads [^...] as one byte, not one character; use * or an exact name")
	}
	char := func() (rune, bool) {
		if i < len(rs) && rs[i] == '\\' {
			i++
		}
		if i >= len(rs) {
			return 0, false
		}
		i++
		return rs[i-1], true
	}
	seen := map[rune]bool{}
	for first := true; first || i >= len(rs) || rs[i] != ']'; first = false {
		lo, ok := char()
		if !ok {
			return nil, 0, malformed
		}
		hi := lo
		if i < len(rs) && rs[i] == '-' {
			i++
			if hi, ok = char(); !ok {
				return nil, 0, malformed
			}
		}
		for c := lo; c <= hi; c++ {
			if c == '/' || c == 0 || !utf8.ValidRune(c) || seen[c] {
				continue
			}
			if len(set) == maxExcludeClass {
				return nil, 0, fmt.Errorf("a [...] in it stands for more than %d characters", maxExcludeClass)
			}
			seen[c] = true
			set = append(set, c)
		}
	}
	if len(set) == 0 {
		return nil, 0, errors.New("a [...] in it matches nothing")
	}
	return set, i, nil
}

// escapeRusticGlob is r as itself in a Rustic pattern.
func escapeRusticGlob(r rune) string {
	if r < utf8.RuneSelf && !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-') {
		return `\` + string(r)
	}
	return string(r)
}

// resticPatternParts splits a pattern into components as restic does; "/"
// comes first in an absolute one.
func resticPatternParts(pattern string) []string {
	parts := strings.Split(filepath.Clean(pattern), "/")
	if parts[0] == "" {
		parts[0] = "/"
		if len(parts) == 2 && parts[1] == "" {
			parts = parts[:1]
		}
	}
	return parts
}

func doubleStars(parts []string) (n int) {
	for _, p := range parts {
		if p == "**" {
			n++
		}
	}
	return n
}

// ResticExcludeMatches reports whether restic leaves out the absolute path
// p for pattern: because the pattern matches p itself or a folder above it.
// It is exact for the patterns RusticExcludeGlobs accepts.
func ResticExcludeMatches(pattern, p string) bool {
	parts, names := resticPatternParts(pattern), resticPatternParts(p)
	if parts[0] == "/" {
		return matchParts(parts[1:], names[1:])
	}
	for i := 1; i <= len(names); i++ {
		if matchParts(parts, names[i:]) {
			return true
		}
	}
	return false
}

// matchParts matches all parts against the first names.
func matchParts(parts, names []string) bool {
	for i, part := range parts {
		if part == "**" {
			for k := i; k <= len(names); k++ {
				if matchParts(parts[i+1:], names[k:]) {
					return true
				}
			}
			return false
		}
		if i >= len(names) {
			return false
		}
		if ok, err := filepath.Match(part, names[i]); err != nil || !ok {
			return false
		}
	}
	return true
}

// ValidateRusticExcludes checks a Rustic backup's exclude patterns against
// its folders. restic applies a pattern to the folder that is backed up and
// to the ones above it too, and then stores nothing; Rustic never does, so
// such a pattern is refused.
func ValidateRusticExcludes(patterns, paths []string) error {
	if _, err := RusticExcludeGlobs(patterns); err != nil {
		return err
	}
	for _, x := range patterns {
		for _, p := range paths {
			if ResticExcludeMatches(x, p) {
				return fmt.Errorf("exclude pattern %q leaves out %s, a folder this job backs up", x, p)
			}
		}
	}
	return nil
}
