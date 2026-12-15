package domain

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// MaxDismissedNotices bounds what one user can put away in the bell.
const MaxDismissedNotices = 200

// maxNoticeKeyLen bounds one key. The console sends a short digest of what
// the notice says, never the text itself.
const maxNoticeKeyLen = 200

// DismissedNotice is one notice a user put away in the bell. The key names
// what the notice said, so a notice that changes gets a new key and shows
// again.
type DismissedNotice struct {
	Key string `json:"key" minLength:"1" maxLength:"200"`
	// Until is when the notice shows again (RFC 3339). Empty keeps it away
	// for as long as it says the same thing.
	Until string `json:"until,omitempty"`
}

// CleanDismissedNotices checks a user's list, drops entries whose time has
// passed and repeated keys (the later one wins), and keeps the order.
func CleanDismissedNotices(list []DismissedNotice, now time.Time) ([]DismissedNotice, error) {
	if len(list) > MaxDismissedNotices {
		return nil, fmt.Errorf("at most %d dismissed notices", MaxDismissedNotices)
	}
	at := map[string]int{}
	out := make([]DismissedNotice, 0, len(list))
	for _, d := range list {
		d.Key = strings.TrimSpace(d.Key)
		d.Until = strings.TrimSpace(d.Until)
		if d.Key == "" || len(d.Key) > maxNoticeKeyLen {
			return nil, fmt.Errorf("a dismissed notice key must be 1 to %d characters", maxNoticeKeyLen)
		}
		if d.Until != "" {
			t, err := time.Parse(time.RFC3339Nano, d.Until)
			if err != nil {
				return nil, errors.New("until must be an RFC 3339 time")
			}
			if !t.After(now) {
				continue
			}
			d.Until = t.UTC().Format(time.RFC3339)
		}
		if i, ok := at[d.Key]; ok {
			out[i] = d
			continue
		}
		at[d.Key] = len(out)
		out = append(out, d)
	}
	return out, nil
}
