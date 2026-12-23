package domain

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A job's exclude patterns are restic's, whichever program makes the
// backup. Rustic's own patterns are those of .gitignore, which read many of
// the same characters differently: to Rustic `build/*.o` means only the
// folder at the top, `{a,b}` is a choice, and `?` is one byte, not one
// character. RusticExcludeGlobs writes a restic pattern as the Rustic
// patterns that together leave out the same files, and refuses one it
// cannot.

const (
	// maxExcludeClass is the most characters a [class] may stand for.
	maxExcludeClass = 256
	// maxExcludeStars is the most **s in a pattern: each one more makes it
	// more Rustic patterns.
	maxExcludeStars = 4
)

// RusticExcludeGlobs translates restic exclude patterns to the values of
// Rustic's --glob.
func RusticExcludeGlobs(patterns []string) ([]string, error) {
	if err := ValidateBackupExcludes(patterns); err != nil {
		return nil, err
	}
	globs := make([]string, 0, len(patterns))
	for _, p := range patterns {
		g, err := rusticExcludeGlobs(p)
		if err != nil {
			return nil, fmt.Errorf("exclude pattern %q cannot be used with Rustic: %w", p, err)
		}
		globs = append(globs, g...)
	}
	return globs, nil
}

func rusticExcludeGlobs(pattern string) ([]string, error) {
	if !utf8.ValidString(pattern) {
		return nil, errors.New("it is not valid UTF-8")
	}
	parts := resticPatternParts(pattern)
	stars := doubleStars(parts)
	anchored := parts[0] == "/"
	if anchored {
		parts = parts[1:]
	}
	// What a pattern matches is left out with everything below it, so
	// folder/** is folder, in restic as here.
	for len(parts) > 0 && parts[len(parts)-1] == "**" {
		parts = parts[:len(parts)-1]
	}
	if len(parts) == doubleStars(parts) {
		return nil, errors.New("it would leave out everything")
	}
	out := make([]string, 0, len(parts))
	nothing := false
	for _, part := range parts {
		// restic cleans a pattern as a path; a . or .. that is left is the
		// name of no file, and the pattern matches nothing.
		nothing = nothing || part == "." || part == ".."
		g, err := rusticExcludePart(part)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	if nothing {
		return nil, nil
	}
	if stars > maxExcludeStars {
		return nil, fmt.Errorf("it holds more than %d **", maxExcludeStars)
	}
	return spreadFolders(out, stars, anchored), nil
}

// spreadFolders is the patterns that together match what restic matches
// with a pattern of parts, without the **s it ends in; stars counts those
// too.
//
// restic tries for a ** only as many folders as leave one for each ** after
// it: /a/**/b/**/c leaves out /a/b/x/c and what is in /a/b/c, but neither
// /a/b/c itself nor /a/x/b/c. So behind each ** there must be as many more
// folders than the pattern names, in place of a later ** or below the
// match, as there are later **s; in a pattern that is not anchored, those
// above the match and the / count too. Each way to have just enough of them
// is one pattern here.
func spreadFolders(parts []string, stars int, anchored bool) []string {
	var at []int // where the **s are
	for i, p := range parts {
		if p == "**" {
			at = append(at, i)
		}
	}
	// need holds how many folders are wanted for each ** and, last two, below
	// and above the match.
	below, above := len(at), len(at)+1
	enough := func(need []int) bool {
		behind := need[below]
		if !anchored {
			behind += need[above] + 1
		}
		if behind < stars-len(at)-1 {
			return false
		}
		for j := len(at) - 1; j >= 0; j-- {
			if behind < stars-1-j {
				return false
			}
			behind += need[j]
		}
		return true
	}
	var globs []string
	var try func(need []int, i int)
	try = func(need []int, i int) {
		if i < len(need) {
			for need[i] = 0; need[i] < max(stars, 1) && (need[i] == 0 || i != above || !anchored); need[i]++ {
				try(need, i+1)
			}
			need[i] = 0
			return
		}
		if !enough(need) {
			return
		}
		for k := range need { // one that asks for less covers this one
			if need[k] > 0 {
				need[k]--
				less := enough(need)
				need[k]++
				if less {
					return
				}
			}
		}
		var all []string
		if !anchored {
			// Matching at any depth: said outright, since .gitignore decides
			// by whether there is a slash in the middle.
			all = append(slices.Repeat([]string{"*"}, need[above]), "**")
		}
		for i, p := range parts {
			if k := slices.Index(at, i); k >= 0 {
				all = append(all, slices.Repeat([]string{"*"}, need[k])...)
			}
			all = append(all, p)
		}
		glob := strings.Join(append(all, slices.Repeat([]string{"*"}, need[below])...), "/")
		// .gitignore drops white space at the end of a pattern.
		if r, n := utf8.DecodeLastRuneInString(glob); unicode.IsSpace(r) {
			glob = strings.TrimSuffix(glob[:len(glob)-n], `\`) + "{" + escapeRusticGlob(r) + "}"
		}
		if !strings.HasPrefix(glob, "**/") {
			glob = "/" + glob
		}
		if glob = "!" + glob; !slices.Contains(globs, glob) {
			globs = append(globs, glob)
		}
	}
	try(make([]int, len(at)+2), 0)
	return globs
}

// errOneCharacter: a ? or [^...] that is not next to a *.
var errOneCharacter = errors.New("Rustic reads ? and [^...] as one byte, not one character, unless there is a * next to it; use * or an exact name")

// rusticExcludePart translates one path component, read as Go's
// path/filepath.Match reads it: restic matches components with that.
//
// A ? or a [^...] is one character to restic and one byte to Rustic. With a
// * next to it that is the same: the * takes the rest of the character. It
// is not the same with a second one that only a * is between: é is two
// bytes, and ?*? wants two characters.
func rusticExcludePart(part string) (string, error) {
	if part == "**" {
		return part, nil
	}
	if _, err := filepath.Match(part, part); err != nil {
		return "", errors.New("it is malformed")
	}
	var b strings.Builder
	rs := []rune(part)
	// Of the wildcards since the last literal or [class]: how many stand
	// for one character, and whether there is a *.
	single, star := 0, false
	literal := func() error {
		if single > 1 || single == 1 && !star {
			return errOneCharacter
		}
		single, star = 0, false
		return nil
	}
	wasStar := false
	for i := 0; i < len(rs); i++ {
		again := wasStar
		wasStar = rs[i] == '*'
		negated := rs[i] == '[' && i+1 < len(rs) && rs[i+1] == '^'
		if !wasStar && rs[i] != '?' && !negated {
			if err := literal(); err != nil {
				return "", err
			}
		}
		switch r := rs[i]; r {
		case '*':
			star = true
			// ** next to other characters is a plain * to restic.
			if !again {
				b.WriteByte('*')
			}
		case '?':
			single++
			b.WriteByte('?')
		case '\\':
			i++
			if i == len(rs) {
				return "", errors.New("it is malformed")
			}
			b.WriteString(escapeRusticGlob(rs[i]))
		case '[':
			if negated {
				set, next, err := excludeClass(rs, i+2)
				if err != nil {
					return "", err
				}
				class, err := notInClass(set)
				if err != nil {
					return "", err
				}
				i = next
				single++
				b.WriteString(class)
				continue
			}
			set, next, err := excludeClass(rs, i+1)
			if err != nil {
				return "", err
			}
			if len(set) == 0 {
				return "", errors.New("a [...] in it matches nothing")
			}
			if slices.Contains(set, utf8.RuneError) {
				return "", errors.New("a [...] in it holds the character that stands for a broken one")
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
	if err := literal(); err != nil {
		return "", err
	}
	return b.String(), nil
}

// notInClass is Rustic's [!...] for one byte that is none of set. Rustic
// would let it stand for a slash too, and compares single bytes, so set may
// hold ASCII only. Nothing is escaped in a class: ] comes first, - last.
func notInClass(set []rune) (string, error) {
	first, last := "", ""
	var b strings.Builder
	for _, c := range set {
		switch {
		case c >= utf8.RuneSelf:
			return "", errors.New("Rustic compares the characters in [^...] byte by byte, so they must be ASCII")
		case c == ']':
			first = "]"
		case c == '-':
			last = "-"
		default:
			b.WriteRune(c)
		}
	}
	return "[!" + first + "/" + b.String() + last + "]", nil
}

// excludeClass lists the characters of the [class] whose inside starts at
// rs[i], without the slash, which is in no name, and where its ] is.
func excludeClass(rs []rune, i int) (set []rune, end int, err error) {
	malformed := errors.New("it is malformed")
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
func ResticExcludeMatches(pattern, p string) bool {
	return resticMatch(resticPatternParts(pattern), resticPatternParts(p))
}

// resticMatch is the match of restic's internal/filter (0.18).
func resticMatch(parts, names []string) bool {
	if pos := slices.Index(parts, "**"); pos >= 0 {
		for i := 0; i <= len(names)-len(parts)+1; i++ {
			if resticMatch(slices.Concat(parts[:pos], slices.Repeat([]string{"*"}, i), parts[pos+1:]), names) {
				return true
			}
		}
		return false
	}
	if len(parts) == 0 || len(parts) > len(names) {
		return false
	}
	first, last := 1, len(names)-len(parts)
	if parts[0] == "/" {
		first, last = 0, 0
	}
	for off := first; off <= last; off++ {
		differs := func(i int) bool {
			ok, err := filepath.Match(parts[i], names[off+i])
			return err != nil || !ok
		}
		i := 0
		for i < len(parts) && !differs(i) {
			i++
		}
		if i == len(parts) {
			return true
		}
	}
	return false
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
