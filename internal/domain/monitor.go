package domain

import (
	"net/url"
	"regexp"
	"strings"
)

// maxMonitorError is how much of a reason goes into a monitor's address.
const maxMonitorError = 300

// A password can hold an @ itself: the last one ends it.
var urlUserinfoRe = regexp.MustCompile(`(://)[^/\s]+@`)

// RedactURLUserinfo hides the credentials in addresses such as
// rest:https://user:pass@host/ wherever they appear in s. HideRepoLogin does
// it for a single address, HideRepoLoginIn where the address is known.
func RedactURLUserinfo(s string) string {
	return urlUserinfoRe.ReplaceAllString(s, "${1}***@")
}

// MonitorError is the reason of a failure as an uptime monitor gets it in a
// query parameter. Credentials go first: a cut could hide where they end.
// Gatus pastes the reason into the JSON of a custom alert and escapes only
// the quotes: a line break or a backslash would lose the whole alert.
func MonitorError(reason string) string {
	reason = strings.Map(func(c rune) rune {
		switch {
		case c == '\\':
			return '/'
		case c < ' ' || c == 0x7f:
			return ' '
		}
		return c
	}, RedactURLUserinfo(reason))
	r := []rune(strings.Join(strings.Fields(reason), " "))
	return string(r[:min(len(r), maxMonitorError)])
}

// AddFailPath turns the address of a Healthchecks ping into the one that
// reports a failure. It works on the escaped path: a %2F is part of a name.
func AddFailPath(u *url.URL) {
	u.RawPath = strings.TrimRight(u.EscapedPath(), "/") + "/fail"
	u.Path, _ = url.PathUnescape(u.RawPath) // an escaped path is always valid
}
