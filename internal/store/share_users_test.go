package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

// A deleted share user takes its sign-on link along. It keeps the link when
// the host does not delete it or a share still names it. A caller who leaves
// half way changes nothing about that.
func TestDeleteShareUserTakesItsLinkAlong(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := t.Context()
	for user, email := range map[string]string{"alice": "alice@example.com", "bob": "bob@example.com"} {
		if err := st.SetUserLink(ctx, user, email); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.UpsertShareDirect(ctx, domain.Share{Name: "media", Path: "/srv/media", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPrivate, Users: map[string]string{"bob": domain.PermRW}}}); err != nil {
		t.Fatal(err)
	}
	refused, calls := errors.New("smbpasswd failed"), 0
	for _, tc := range []struct {
		user      string
		host      error
		want      error
		wantCalls int
		wantLink  string
	}{
		{"alice", refused, refused, 1, "alice@example.com"},
		{"alice", nil, nil, 2, ""},
		{"bob", nil, store.ErrConflict, 2, "bob@example.com"},
	} {
		asked, cancel := context.WithCancel(ctx)
		err := st.DeleteShareUser(asked, tc.user, func(ctx context.Context, name string) error {
			calls++
			cancel() // the browser is closed now
			if name != tc.user || ctx.Err() != nil {
				t.Errorf("deleting %s, asked for %s: %v", name, tc.user, ctx.Err())
			}
			return tc.host
		})
		links, linkErr := st.ListUserLinks(ctx)
		if !errors.Is(err, tc.want) || linkErr != nil || calls != tc.wantCalls || links[tc.user] != tc.wantLink {
			t.Errorf("%s: %v, %d calls, link %q (%v), want %v, %d calls, link %q", tc.user, err, calls, links[tc.user], linkErr, tc.want, tc.wantCalls, tc.wantLink)
		}
	}
}

// A share saved while the host deletes a user cannot come to name that user:
// the host would then refuse every later change of the shares.
func TestNoShareNamesAUserThatIsBeingDeleted(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := t.Context()
	host := driver.NewMock()
	saved := make(chan error, 1)
	if err := st.DeleteShareUser(ctx, "alice", func(hostCtx context.Context, name string) error {
		go func() {
			_, _, err := st.SaveShare(ctx, host, domain.Share{Name: "media", Path: "/srv/media", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPrivate, Users: map[string]string{"alice": domain.PermRW}}}, true)
			saved <- err
		}()
		select {
		case err := <-saved:
			t.Errorf("a share was saved while its user was being deleted: %v", err)
			saved <- err
		case <-time.After(300 * time.Millisecond):
		}
		return host.DeleteUser(hostCtx, name)
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-saved; err == nil || !strings.Contains(err.Error(), `share user "alice" does not exist`) {
		t.Errorf("saving a share for a user that is gone: %v", err)
	}
	if _, err := st.ApplyShares(ctx, host); err != nil {
		t.Errorf("the shares cannot be applied any more: %v", err)
	}
}
