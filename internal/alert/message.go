package alert

import (
	"fmt"
	"strings"
	"unicode/utf16"
)

// message is the wording shared by every destination.
type message struct {
	Subject string
	// Body lists the sentences grouped as New, Still there, Resolved and
	// Note, one "- " line each, groups separated by a blank line. Lines end
	// in "\n".
	Body string
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// compose words a batch of events. Every sentence and the host go through
// clean, so nothing in them can start a new line or header.
func compose(host string, events []Event) message {
	host = CleanText(host, "this server")
	var groups [5][]string
	for _, e := range events {
		i := 0
		switch e.Kind {
		case Raised:
			i = 0
		case Reminder:
			i = 1
		case Resolved:
			i = 2
		case Note:
			i = 3
		case TestKind:
			i = 4
		default:
			continue
		}
		groups[i] = append(groups[i], CleanText(e.Text, e.Key))
	}
	var parts []string
	if n := len(groups[0]); n > 0 {
		parts = append(parts, plural(n, "new problem", "new problems"))
	}
	if n := len(groups[1]); n > 0 {
		parts = append(parts, plural(n, "problem still there", "problems still there"))
	}
	if n := len(groups[2]); n > 0 {
		parts = append(parts, plural(n, "problem resolved", "problems resolved"))
	}
	if len(parts) == 0 && len(groups[3]) > 0 {
		parts = append(parts, "alerts were dropped")
	}
	if len(groups[4]) > 0 {
		parts = append(parts, "test alert")
	}
	if len(parts) == 0 {
		parts = append(parts, "nothing to report")
	}

	var b strings.Builder
	for i, title := range []string{"New", "Still there", "Resolved", "Note"} {
		if len(groups[i]) == 0 {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(title + ":\n")
		for _, s := range groups[i] {
			b.WriteString("- " + s + "\n")
		}
	}
	for _, s := range groups[4] {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(s + "\n")
	}
	return message{Subject: "diskyard on " + host + ": " + strings.Join(parts, ", "), Body: b.String()}
}

// testText is the sentence of the message Test sends.
func testText(host string) string {
	return "This is a test alert from diskyard on " + CleanText(host, "this server") + ". If you can read it, alerts reach you here; nothing needs attention."
}

// utf16Len counts the way Discord and Slack do (JavaScript string length).
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if l := utf16.RuneLen(r); l > 0 {
			n += l
		} else {
			n++ // not reached for runes from a string range; counted as one
		}
	}
	return n
}

// split cuts text into pieces of at most limit (measured by size), at line
// boundaries where it can. A single line longer than limit is cut short with
// an ellipsis.
func split(text string, limit int, size func(string) int) []string {
	var out []string
	var cur strings.Builder
	for _, line := range strings.SplitAfter(text, "\n") {
		if line == "" {
			continue
		}
		if size(line) > limit {
			line = truncate(line, limit, size)
		}
		if cur.Len() > 0 && size(cur.String())+size(line) > limit {
			out = append(out, strings.TrimRight(cur.String(), "\n"))
			cur.Reset()
		}
		cur.WriteString(line)
	}
	if cur.Len() > 0 {
		out = append(out, strings.TrimRight(cur.String(), "\n"))
	}
	return out
}

// truncate shortens s to at most limit, ending in "…\n" when cut.
func truncate(s string, limit int, size func(string) int) string {
	if size(s) <= limit {
		return s
	}
	r := []rune(strings.TrimRight(s, "\n"))
	for len(r) > 0 && size(string(r))+size("…\n") > limit {
		r = r[:len(r)-1]
	}
	return string(r) + "…\n"
}

// capText keeps text within limit by dropping whole lines from the end and
// saying so.
func capText(text string, limit int, size func(string) int) string {
	if size(text) <= limit {
		return text
	}
	const more = "…more in diskyard.\n"
	var b strings.Builder
	for _, line := range strings.SplitAfter(text, "\n") {
		if size(b.String())+size(line)+size(more) > limit {
			break
		}
		b.WriteString(line)
	}
	b.WriteString(more)
	return b.String()
}

func byteLen(s string) int { return len(s) }

// pushBodyLimit caps the body of a notification: a phone shows a few lines.
const pushBodyLimit = 1000

// Summary words a batch for a notification on a phone: the subject the
// other destinations use as the title, and as the body the one sentence of
// a single event, or the grouped list of several, at most 1000 bytes (cut
// at a line with "…more in diskyard.").
func Summary(host string, events []Event) (title, body string) {
	msg := compose(host, events)
	if len(events) == 1 {
		return msg.Subject, CleanText(events[0].Text, events[0].Key)
	}
	return msg.Subject, strings.TrimRight(capText(msg.Body, pushBodyLimit, byteLen), "\n")
}

// TestText is the sentence of the test message.
func TestText(host string) string { return testText(host) }
