package mcp_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"diskyard/internal/auth"
	"diskyard/internal/domain"
)

func TestBackupUsageTools(t *testing.T) {
	srv, st, _ := newAPIBackedMCP(t)
	spec, _ := json.Marshal(map[string]any{"repo": "b2:bucket:nas", "paths": []string{"/srv/documents"}})
	if err := st.UpsertJob(context.Background(), domain.Job{ID: "bk", Name: "Docs", Kind: "backup.restic", Spec: spec}); err != nil {
		t.Fatal(err)
	}
	reader := auth.Principal{Actor: "key:r", Role: "viewer", AuthMethod: "apikey", Scopes: []string{"read"}}
	operator := auth.Principal{Actor: "key:op", Role: "operator", AuthMethod: "apikey", Scopes: []string{"read", "jobs:run"}}
	if r := callToolHTTP(t, srv, operator, "measure_backup", map[string]any{"jobId": "bk"}); r.Error == nil && !r.Result.IsError {
		t.Error("measured for a non-admin")
	}
	if r := callToolHTTP(t, srv, reader, "set_backup_price", map[string]any{"repo": "b2:bucket:nas", "pricePerTB": 1}); r.Error == nil && !r.Result.IsError {
		t.Error("a reader set a price")
	}
	mustTool(t, srv, operator, "set_backup_price", map[string]any{"repo": "b2:bucket:nas", "pricePerTB": 10, "freeGB": 0})
	mustTool(t, srv, adminKey, "measure_backup", map[string]any{"jobId": "bk"})
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		out := mustTool(t, srv, reader, "get_backup_usage", map[string]any{"jobId": "bk"})
		var u domain.RepoUsage
		if err := json.Unmarshal([]byte(out), &u); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if u.MonthlyCost != nil && !u.Measuring {
			if *u.MonthlyCost < 1.513 || *u.MonthlyCost > 1.515 {
				t.Errorf("cost %v", *u.MonthlyCost)
			}
			break
		}
		if time.Now().After(end) {
			t.Fatalf("not measured: %s", out)
		}
	}
	if out := mustTool(t, srv, reader, "get_backup_usage", map[string]any{}); !strings.Contains(out, `"repositories"`) {
		t.Error(out)
	}
}
