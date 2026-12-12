package domain

import (
	"regexp"
	"strings"
	"time"
)

// zpool status: "... on Sun Dec  8 00:24:01 2024".
var zfsScrubDateRe = regexp.MustCompile(`on (\w{3} \w{3} +\d{1,2} \d{2}:\d{2}:\d{2} \d{4})`)

// ScrubFinished reads when a scrub finished from a pool's LastScrub text: an
// RFC 3339 time, or zpool's "on Sun Dec  8 00:24:01 2024". Text with no
// finish time (in progress, mdadm's "last check finished") reads as false.
func ScrubFinished(s string) (time.Time, bool) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	if m := zfsScrubDateRe.FindStringSubmatch(s); m != nil {
		f := strings.Join(strings.Fields(m[1]), " ")
		if t, err := time.ParseInLocation("Mon Jan 2 15:04:05 2006", f, time.Local); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
