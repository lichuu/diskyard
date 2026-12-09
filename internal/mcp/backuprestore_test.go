package mcp

import (
	"strings"
	"testing"
)

// restore_from_backup is a change tool: offered only with --allow-changes,
// checking its arguments, and refusing what the app refuses.
func TestRestoreFromBackupTool(t *testing.T) {
	if _, ok := toolNames(t, newSession(t, false))["restore_from_backup"]; ok {
		t.Fatal("offered without --allow-changes")
	}
	s := newSession(t, true)
	for i, tt := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"snapshot": "latest", "path": "/mnt/x"}, "invalid: "},
		{map[string]any{"name": "offsite", "path": "/mnt/x"}, "invalid: restore_from_backup needs snapshot and path."},
		{map[string]any{"name": "offsite", "snapshot": "latest", "path": "/mnt/x", "extra": 1}, "invalid: "},
		{map[string]any{"name": "nosuch", "snapshot": "latest", "path": "/mnt/x"}, `There is no backup called "nosuch".`},
	} {
		res, isErr := s.toolCall(i+1, "restore_from_backup", tt.args)
		if !isErr || !strings.Contains(res["text"].(string), tt.want) {
			t.Errorf("%v: %v", tt.args, res)
		}
	}
}
