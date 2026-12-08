package job

import (
	"encoding/json"
	"fmt"
	"path"
	"strings"
)

// backupOutput reads restic backup --json line by line. restic prints one
// JSON object per line: "status" (progress, about once a minute without a
// terminal), "error" (a file it could not read), "verbose_status", and at
// the end "summary"; anything else, a line that is not JSON included, is
// kept for the log and the error message.
type backupOutput struct {
	summary    *Summary
	snapshotID string // full, as restic printed it
	errors     int
	firstErrs  []string
	stderr     []string // the last few stderr lines, for a failure
}

// stdout takes one line of stdout and says whether it belongs in the log:
// progress lines do not.
func (o *backupOutput) stdout(line string) bool {
	if !strings.HasPrefix(strings.TrimSpace(line), "{") {
		return true
	}
	var m struct {
		MessageType string `json:"message_type"`
		Error       *struct {
			Message string `json:"message"`
		} `json:"error"`
		Item string `json:"item"`
		// The summary.
		FilesNew            int64  `json:"files_new"`
		FilesChanged        int64  `json:"files_changed"`
		FilesUnmodified     int64  `json:"files_unmodified"`
		DirsNew             int64  `json:"dirs_new"`
		DirsChanged         int64  `json:"dirs_changed"`
		DataAdded           int64  `json:"data_added"`
		DataAddedPacked     int64  `json:"data_added_packed"`
		TotalFilesProcessed int64  `json:"total_files_processed"`
		TotalBytesProcessed int64  `json:"total_bytes_processed"`
		SnapshotID          string `json:"snapshot_id"`
	}
	if json.Unmarshal([]byte(line), &m) != nil {
		return true
	}
	switch m.MessageType {
	case "status", "verbose_status":
		return false
	case "error":
		o.errors++
		if len(o.firstErrs) < 3 {
			msg := ""
			if m.Error != nil {
				msg = m.Error.Message
			}
			o.firstErrs = append(o.firstErrs, strings.TrimSpace(m.Item+": "+msg))
		}
	case "summary":
		o.summary = &Summary{
			FilesNew: m.FilesNew, FilesChanged: m.FilesChanged, FilesUnmodified: m.FilesUnmodified,
			DirsNew: m.DirsNew, DirsChanged: m.DirsChanged, DataAdded: m.DataAdded, DataAddedPacked: m.DataAddedPacked,
			TotalFilesProcessed: m.TotalFilesProcessed, TotalBytesProcessed: m.TotalBytesProcessed,
		}
		o.snapshotID = m.SnapshotID
	}
	return true
}

// stderrLine keeps the last few lines of stderr; restic 0.17 prints its
// fatal error as a JSON "exit_error" line, which is unwrapped.
func (o *backupOutput) stderrLine(line string) {
	o.stderr = keepLast(o.stderr, unwrapResticLine(line), 3)
}

// unwrapResticLine returns the message of one of restic's JSON lines (an
// error or exit_error), or the line itself.
func unwrapResticLine(line string) string {
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "{") {
		var m struct {
			Message string `json:"message"`
			Error   *struct {
				Message string `json:"message"`
			} `json:"error"`
			Item string `json:"item"`
		}
		if json.Unmarshal([]byte(line), &m) == nil {
			switch {
			case m.Message != "":
				return m.Message
			case m.Error != nil && m.Error.Message != "":
				return strings.TrimSpace(m.Item + ": " + m.Error.Message)
			}
		}
	}
	return line
}

func keepLast(list []string, line string, n int) []string {
	if strings.TrimSpace(line) == "" {
		return list
	}
	list = append(list, line)
	if len(list) > n {
		list = list[len(list)-n:]
	}
	return list
}

// shortID is the first 8 characters of a snapshot id.
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// Sample bounds: the file a verify restores is 1 kB to 50 MB.
const (
	sampleMin = 1000
	sampleMax = 50 * 1000 * 1000
)

// sampler reads restic ls --json line by line and picks one file uniformly
// at random among those that qualify (reservoir sampling), so a snapshot
// with millions of files is never held in memory.
type sampler struct {
	under      []string
	rand       func(n int64) int64
	snapshotID string
	seen       int64
	pick       string
	size       int64
}

func (s *sampler) line(line string) {
	var m struct {
		StructType string `json:"struct_type"`
		ID         string `json:"id"`
		Type       string `json:"type"`
		Path       string `json:"path"`
		Size       int64  `json:"size"`
	}
	if json.Unmarshal([]byte(line), &m) != nil {
		return
	}
	switch m.StructType {
	case "snapshot":
		if s.snapshotID == "" {
			s.snapshotID = m.ID
		}
		return
	case "node":
	default:
		return
	}
	if m.Type != "file" || m.Size < sampleMin || m.Size > sampleMax || !path.IsAbs(m.Path) || path.Clean(m.Path) != m.Path {
		return
	}
	if strings.ContainsFunc(m.Path, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return
	}
	if len(s.under) > 0 {
		ok := false
		for _, u := range s.under {
			if u == "/" || m.Path == u || strings.HasPrefix(m.Path, u+"/") {
				ok = true
				break
			}
		}
		if !ok {
			return
		}
	}
	s.seen++
	if s.rand(s.seen) == 0 {
		s.pick, s.size = m.Path, m.Size
	}
}

// includePattern turns a path into a restic --include pattern matching it
// alone: restic reads glob characters there, so they are escaped.
func includePattern(p string) string {
	var b strings.Builder
	for _, r := range p {
		if strings.ContainsRune(`*?[]\`, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// resticFailure says what a failed restic command printed.
func resticFailure(cmd string, code int, stderr []string) string {
	msg := strings.Join(stderr, "; ")
	if msg == "" {
		msg = "no message"
	}
	return fmt.Sprintf("restic %s exited with status %d: %s", cmd, code, strings.TrimSuffix(msg, "."))
}
