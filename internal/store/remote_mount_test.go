package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

type mountAttempt struct {
	*driver.MockHost
	mount func() error
}

func (h mountAttempt) MountRemote(context.Context, domain.RemoteMount, string) error {
	return h.mount()
}

func TestCreateRemoteMountReservation(t *testing.T) {
	st, err := store.Open(":memory:", filepath.Join(t.TempDir(), "key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	m := domain.RemoteMount{ID: "nas", Name: "docs", Protocol: "smb", Source: "//nas/docs", Mountpoint: "/mnt/docs", Username: "reader"}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	host := driver.NewMock()
	failure := errors.New("mount failed")
	attempt := mountAttempt{host, func() error {
		// Check these while the host call is in progress. No SQLite writer
		// should be held and neither deletion nor a second mount may win.
		check, stop := context.WithTimeout(t.Context(), 3*time.Second)
		defer stop()
		if data, err := st.GetSecret(check, "remote_mount:nas"); err != nil || string(data) != "fixture" {
			t.Fatalf("credential unavailable during mount: %v", err)
		}
		if err := st.DeleteRemoteMount(check, m.ID, host.UnmountRemote); err == nil {
			t.Fatal("deleted an in-progress mount")
		}
		other := m
		other.ID, other.Name = "other", "other"
		if _, err := st.CreateRemoteMount(check, host, other, ""); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("same path not reserved: %v", err)
		}
		cancel()
		return failure
	}}
	if _, err := st.CreateRemoteMount(ctx, attempt, m, "fixture"); !errors.Is(err, failure) {
		t.Fatalf("expected host failure, got %v", err)
	}
	if saved, err := st.ListRemoteMounts(t.Context()); err != nil || len(saved) != 0 {
		t.Fatalf("mount survived failure: %v %v", saved, err)
	}
	if has, err := st.HasSecret(t.Context(), "remote_mount:nas"); err != nil || has {
		t.Fatalf("credential survived failure: %t %v", has, err)
	}
	if _, err := st.CreateRemoteMount(t.Context(), host, m, "retry"); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
}

func TestCreateRemoteMountRequiresCredentialStorage(t *testing.T) {
	st, err := store.Open(":memory:", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	host := driver.NewMock()
	m := domain.RemoteMount{Name: "docs", Protocol: "smb", Source: "//nas/docs", Mountpoint: "/mnt/docs", Username: "reader"}
	if _, err := st.CreateRemoteMount(t.Context(), host, m, "fixture"); err == nil || host.IsMounted(t.Context(), m.Mountpoint) {
		t.Fatal("mounted without saving credentials")
	}
	if saved, err := st.ListRemoteMounts(t.Context()); err != nil || len(saved) != 0 {
		t.Fatalf("mount survived credential error: %v %v", saved, err)
	}
}
