package mcp

import (
	"strings"
	"testing"
)

// get_history answers from the saved file in a process that does not
// serve, leaves the long point lists out unless asked, and refuses a range
// it does not know as a tool error the model can read.
func TestHistoryTool(t *testing.T) {
	s := newSession(t, false)
	res, isErr := s.toolCall(2, "get_history", map[string]any{})
	if isErr || res["range"] != "hour" || res["series"] == nil {
		t.Fatalf("%v %v", isErr, res)
	}
	notes, _ := res["notes"].([]any)
	if len(notes) == 0 || !strings.Contains(notes[0].(string), "No history has been saved yet") {
		t.Fatalf("notes %v", notes)
	}
	res, isErr = s.toolCall(3, "get_history", map[string]any{"range": "week"})
	if !isErr || !strings.Contains(res["text"].(string), "invalid: range must be hour, day, month or year.") {
		t.Fatalf("%v %v", isErr, res)
	}
	res, isErr = s.toolCall(4, "get_history", map[string]any{"range": "day", "points": true, "extra": 1})
	if !isErr || !strings.HasPrefix(res["text"].(string), "invalid:") {
		t.Fatalf("unknown argument: %v %v", isErr, res)
	}
}
