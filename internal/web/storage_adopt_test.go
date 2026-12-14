package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

// The console's guard holds for a disk taken over: its files show only in
// a folder under a share root, and it is not let go while a share is on it.
func TestAdoptDiskGuards(t *testing.T) {
	mock := driver.NewMock()
	mock.SetStorageOpTime(time.Millisecond)
	_, st, authMgr, h, _, _ := setupSnapshotFilesTestServer(t, mock)
	_, tok, err := authMgr.CreateAPIKey(context.Background(), "stor", []string{"read", "storage:write"})
	if err != nil {
		t.Fatal(err)
	}
	plan := func(req domain.StorageOpRequest) (domain.StoragePlan, int, string) {
		rec := doJSON(h, "POST", "/api/v1/storage/plan", req, nil, tok)
		var p domain.StoragePlan
		_ = json.Unmarshal(rec.Body.Bytes(), &p)
		return p, rec.Code, rec.Body.String()
	}
	if _, code, body := plan(domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Devices: []string{"/dev/sdh"}, Mountpoint: "/home/disk3"}); code != http.StatusBadRequest || !strings.Contains(body, "outside the share roots") {
		t.Fatalf("outside the share roots: %d %s", code, body)
	}
	p, code, body := plan(domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Devices: []string{"/dev/sdh"}, Mountpoint: "/mnt/disk3"})
	if code != http.StatusOK {
		t.Fatalf("look: %d %s", code, body)
	}
	if err := mock.ExecuteStoragePlan(context.Background(), domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase}, nil); err != nil {
		t.Fatal(err)
	}
	if err := mock.CreateFolder(context.Background(), []string{"/srv", "/mnt"}, "/mnt/disk3/photos", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SaveShare(context.Background(), mock, domain.Share{Name: "old", Path: "/mnt/disk3/photos", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}}, true); err != nil {
		t.Fatal(err)
	}
	if _, code, body := plan(domain.StorageOpRequest{Action: "release_disk", Kind: "disk", Devices: []string{"/dev/sdh"}}); code != http.StatusBadRequest || !strings.Contains(body, `share \"old\" is on /mnt/disk3`) {
		t.Fatalf("release under a share: %d %s", code, body)
	}
}
