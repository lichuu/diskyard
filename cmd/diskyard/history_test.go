package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/history"
	"diskyard/internal/system"
)

// diskyard history reads what the server saved: nothing yet, then a table
// of now, average and peak, and the same as JSON.
func TestHistoryCommand(t *testing.T) {
	dir := t.TempDir()
	code, out, errOut := runCLI("", "history", "--dev", dir)
	if code != 0 || !strings.Contains(out, "Nothing was recorded") || !strings.Contains(out, "No history has been saved yet") {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}

	// What a server would have saved: a seeded pretend server.
	sys, err := system.DevHost(dir)
	if err != nil {
		t.Fatal(err)
	}
	rec := history.New(sys)
	rec.Seed(history.DemoModel(), time.Now(), 3)
	data, err := rec.Encode(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "history.json.gz"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = runCLI("", "history", "--range", "day", "--dev", dir)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{"WHAT", "AVERAGE", "PEAK", "all disks read", "sda busy", "vmbr0 in", "processor busy", "memory used", "MB/s", " %", "Read from the file"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "tap100i0") || strings.Contains(out, "loop0") {
		t.Errorf("left-out devices shown:\n%s", out)
	}
	code, out, _ = runCLI("", "history", "--json", "--range", "hour", "--dev", dir)
	var v struct {
		Range  string            `json:"range"`
		Step   int               `json:"step"`
		Series []json.RawMessage `json:"series"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &v) != nil || v.Range != "hour" || v.Step != 10 || len(v.Series) == 0 {
		t.Fatalf("json: %d %.300s", code, out)
	}
	if code, _, errOut := runCLI("", "history", "--range", "week", "--dev", dir); code != 2 || !strings.Contains(errOut, "--range must be") {
		t.Fatalf("bad range: %d %s", code, errOut)
	}
}
