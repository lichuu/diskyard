package system

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const goodPassword = "correct horse battery"

func TestAddUserCreatesManagedAccount(t *testing.T) {
	s, r, _ := newSys(t)
	if err := s.AddUser(ctx, "alice", goodPassword); err != nil {
		t.Fatal(err)
	}
	a, ok := r.Accounts["alice"]
	if !ok || !a.Samba || a.Comment != managedComment || a.UID < 1000 {
		t.Fatalf("account %+v ok=%v", a, ok)
	}
	users, err := s.ListUsers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 1 || users[0].Name != "alice" || !users[0].Managed {
		t.Fatalf("users %+v", users)
	}
	for _, c := range r.Calls {
		if strings.Contains(c, goodPassword) {
			t.Fatalf("password appears in arguments: %q", c)
		}
	}
	var sawUseradd bool
	for _, c := range r.Calls {
		if strings.HasPrefix(c, "useradd ") {
			sawUseradd = true
			if !strings.HasSuffix(c, " -- alice") || !strings.Contains(c, "--shell /usr/sbin/nologin") {
				t.Fatalf("useradd call %q", c)
			}
		}
	}
	if !sawUseradd {
		t.Fatal("useradd not called")
	}
}

func TestAddUserRefusals(t *testing.T) {
	s, r, _ := newSys(t)
	r.Accounts["daemon"] = DevAccount{UID: 1, Comment: "daemon"}
	r.Accounts["dynamic"] = DevAccount{UID: 61000, Comment: "systemd dynamic"}
	if err := s.AddUser(ctx, "alice", goodPassword); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, user, password, want string
	}{
		{"duplicate", "alice", goodPassword, "already exists"},
		{"root", "root", goodPassword, "system account"},
		{"daemon", "daemon", goodPassword, "system account"},
		{"nobody", "nobody", goodPassword, "system account"},
		{"high uid", "dynamic", goodPassword, "system account"},
		{"bad name", "Alice", goodPassword, "user name must be"},
		{"name with newline", "a\nb", goodPassword, "user name must be"},
		{"option-like name", "-o", goodPassword, "user name must be"},
		{"name with space", "Bad Name", goodPassword, "user name must be"},
		{"short password", "bob", "short", "at least 8"},
		{"password with newline", "bob", "abcdefgh\nroot", "control"},
		{"password with CR", "bob", "abcdefgh\r", "control"},
		{"password with NUL", "bob", "abcdefgh\x00", "control"},
		{"password too long", "bob", strings.Repeat("a", 257), "longer"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := len(r.Accounts)
			err := s.AddUser(ctx, tt.user, tt.password)
			var in *InputError
			if !errors.As(err, &in) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("want InputError containing %q, got %v", tt.want, err)
			}
			if len(r.Accounts) != before {
				t.Fatal("an account was created")
			}
		})
	}
	if r.Accounts["root"].Samba || r.Accounts["nobody"].Samba {
		t.Fatal("system account got a Samba password")
	}
}

func TestAddUserExistingAccountIsNotManaged(t *testing.T) {
	s, r, _ := newSys(t)
	r.Accounts["dan"] = DevAccount{UID: 1001, Comment: "Dan"}
	if err := s.AddUser(ctx, "dan", goodPassword); err != nil {
		t.Fatal(err)
	}
	for _, c := range r.Calls {
		if strings.HasPrefix(c, "useradd") {
			t.Fatal("useradd run for an existing account")
		}
	}
	users, _ := s.ListUsers(ctx)
	if len(users) != 1 || users[0].Managed {
		t.Fatalf("users %+v", users)
	}
	if err := s.DeleteUser(ctx, "dan"); err != nil {
		t.Fatal(err)
	}
	a, ok := r.Accounts["dan"]
	if !ok {
		t.Fatal("deleting the share user removed an account diskyard did not create")
	}
	if a.Samba {
		t.Fatal("Samba password not removed")
	}
}

func TestDeleteManagedUser(t *testing.T) {
	s, r, _ := newSys(t)
	if err := s.AddUser(ctx, "alice", goodPassword); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteUser(ctx, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Accounts["alice"]; ok {
		t.Fatal("managed account not removed")
	}
	if err := s.DeleteUser(ctx, "alice"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
}

func TestDeleteNeverRemovesSystemAccountEvenIfMarked(t *testing.T) {
	s, r, _ := newSys(t)
	// Marked as managed but with a system uid: the mark alone is not enough.
	r.Accounts["svc"] = DevAccount{UID: 500, Comment: managedComment, Samba: true}
	if err := s.DeleteUser(ctx, "svc"); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Accounts["svc"]; !ok {
		t.Fatal("system account removed")
	}
}

func TestFailedSmbpasswdRollsBackCreatedAccount(t *testing.T) {
	s, r, _ := newSys(t)
	r.Fail = map[string]string{"smbpasswd": "Failed to add entry for user alice."}
	err := s.AddUser(ctx, "alice", goodPassword)
	if err == nil || !strings.Contains(err.Error(), "smbpasswd failed") {
		t.Fatalf("got %v", err)
	}
	if _, ok := r.Accounts["alice"]; ok {
		t.Fatal("created account not rolled back")
	}
}

func TestFailedSmbpasswdKeepsExistingAccount(t *testing.T) {
	s, r, _ := newSys(t)
	r.Accounts["dan"] = DevAccount{UID: 1001, Comment: "Dan"}
	r.Fail = map[string]string{"smbpasswd": "nope"}
	if err := s.AddUser(ctx, "dan", goodPassword); err == nil {
		t.Fatal("want error")
	}
	if _, ok := r.Accounts["dan"]; !ok {
		t.Fatal("existing account removed on rollback")
	}
}

func TestSetPassword(t *testing.T) {
	s, _, _ := newSys(t)
	if err := s.SetPassword(ctx, "alice", goodPassword); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown user: %v", err)
	}
	if err := s.AddUser(ctx, "alice", goodPassword); err != nil {
		t.Fatal(err)
	}
	var in *InputError
	if err := s.SetPassword(ctx, "alice", "short"); !errors.As(err, &in) {
		t.Fatalf("short password: %v", err)
	}
	if err := s.SetPassword(ctx, "alice", "another good one"); err != nil {
		t.Fatal(err)
	}
}

func TestNoSamba(t *testing.T) {
	s, r, _ := newSys(t)
	r.Missing = map[string]bool{"pdbedit": true}
	if _, err := s.ListUsers(ctx); !errors.Is(err, ErrNoSamba) {
		t.Fatalf("ListUsers: %v", err)
	}
	if err := s.AddUser(ctx, "alice", goodPassword); !errors.Is(err, ErrNoSamba) {
		t.Fatalf("AddUser: %v", err)
	}
}

func TestListUsersFailureIsAnError(t *testing.T) {
	s, r, _ := newSys(t)
	r.Fail = map[string]string{"pdbedit": "tdb corrupt"}
	users, err := s.ListUsers(ctx)
	if err == nil || users != nil {
		t.Fatalf("a failed read must not look like an empty list: users=%v err=%v", users, err)
	}
}

func TestUserOpsNeedSmbConf(t *testing.T) {
	s, r, _ := newSys(t)
	if err := os.Remove(s.Cfg.SambaMain); err != nil {
		t.Fatal(err)
	}
	err := s.AddUser(ctx, "alice", goodPassword)
	var in *InputError
	if !errors.As(err, &in) || !strings.Contains(err.Error(), "diskyard setup") {
		t.Fatalf("got %v", err)
	}
	if _, ok := r.Accounts["alice"]; ok {
		t.Fatal("account created without smb.conf")
	}
}

func TestDeleteUserLookupFailureIsReported(t *testing.T) {
	s, r, _ := newSys(t)
	if err := s.AddUser(ctx, "alice", goodPassword); err != nil {
		t.Fatal(err)
	}
	// getent call 1 is from listing the users; call 2 is the check after
	// smbpasswd -x removed the password.
	s.Runner = &hookRunner{DevRunner: r, hook: func(n int, tool string) (Result, bool) {
		if tool == "getent" && n == 2 {
			return Result{Code: 1}, true
		}
		return Result{}, false
	}}
	err := s.DeleteUser(ctx, "alice")
	if err == nil || !strings.Contains(err.Error(), "share password was removed") || !strings.Contains(err.Error(), "could not be checked") {
		t.Fatalf("got %v", err)
	}
	if _, ok := r.Accounts["alice"]; !ok {
		t.Fatal("account removed without a successful check")
	}
}

func TestFailedRollbackOfCreatedAccountIsReported(t *testing.T) {
	s, r, _ := newSys(t)
	r.Fail = map[string]string{"smbpasswd": "Failed to add entry", "userdel": "userdel: cannot lock /etc/passwd"}
	err := s.AddUser(ctx, "alice", goodPassword)
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"smbpasswd failed", `"alice"`, "left behind", "cannot lock"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not say %q", err, want)
		}
	}
}

func TestListUsersParsing(t *testing.T) {
	type u struct {
		name        string
		unsupported bool
	}
	tests := []struct {
		name, out, wantErr string
		want               []u
	}{
		{"normal", "alice:1001:Alice\nbob:1002:\n", "", []u{{"alice", false}, {"bob", false}}},
		{"blank lines and machine accounts skipped", "\nalice:1001:A\n\nhost1$:1003:\n", "", []u{{"alice", false}}},
		{"unsupported names listed, not dropped", "Dan:1004:Dan\n-x:1005:\nalice:1001:\nwith space:1006:\n",
			"", []u{{"-x", true}, {"Dan", true}, {"alice", false}, {"with space", true}}},
		{"bad uid", "alice:x:A\n", "unreadable uid", nil},
		{"bad uid on an unsupported name", "Dan:x:\n", "unreadable uid", nil},
		{"not an account line", "garbage\n", "unexpected line", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, r, _ := newSys(t)
			for _, n := range []string{"alice", "bob"} {
				r.Accounts[n] = DevAccount{UID: 1001, Comment: managedComment}
			}
			s.Runner = &hookRunner{DevRunner: r, hook: func(n int, tool string) (Result, bool) {
				if tool == "pdbedit" {
					return Result{Stdout: tt.out}, true
				}
				return Result{}, false
			}}
			users, err := s.ListUsers(ctx)
			if tt.wantErr != "" {
				if err == nil || users != nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("got %v, %v", users, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var got []u
			for _, x := range users {
				got = append(got, u{x.Name, x.Unsupported})
				if x.Managed == x.Unsupported {
					t.Errorf("%s: managed=%v unsupported=%v", x.Name, x.Managed, x.Unsupported)
				}
			}
			if fmt.Sprint(got) != fmt.Sprint(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			// Unsupported names are never looked up.
			for _, c := range r.Calls {
				if strings.HasPrefix(c, "getent") && !strings.HasSuffix(c, " alice") && !strings.HasSuffix(c, " bob") {
					t.Fatalf("looked up an unsupported name: %q", c)
				}
			}
		})
	}
}

func TestUnsupportedUsersAreNeverChanged(t *testing.T) {
	s, r, _ := newSys(t)
	r.Accounts["Dan"] = DevAccount{UID: 1004, Comment: "Dan", Samba: true}
	users, err := s.ListUsers(ctx)
	if err != nil || len(users) != 1 || !users[0].Unsupported {
		t.Fatalf("users %+v, %v", users, err)
	}
	calls := len(r.Calls)
	for name, op := range map[string]func() error{
		"password": func() error { return s.SetPassword(ctx, "Dan", goodPassword) },
		"delete":   func() error { return s.DeleteUser(ctx, "Dan") },
	} {
		err := op()
		var in *InputError
		if !errors.As(err, &in) || !strings.Contains(err.Error(), "isn't a share user name diskyard manages") {
			t.Errorf("%s: got %v", name, err)
		}
	}
	if err := s.AddUser(ctx, "Dan", goodPassword); err == nil || !strings.Contains(err.Error(), "user name must be") {
		t.Errorf("add: got %v", err)
	}
	if len(r.Calls) != calls {
		t.Fatalf("a refused operation ran commands: %q", r.Calls[calls:])
	}
	if a := r.Accounts["Dan"]; !a.Samba {
		t.Fatal("unsupported account changed")
	}
}

func TestListUsersLookupFailureIsAnError(t *testing.T) {
	s, r, _ := newSys(t)
	if err := s.AddUser(ctx, "alice", goodPassword); err != nil {
		t.Fatal(err)
	}
	r.Fail = map[string]string{"getent": "nss down"}
	if users, err := s.ListUsers(ctx); err == nil || users != nil {
		t.Fatalf("got %v, %v", users, err)
	}
}

func TestUserAndGroupExist(t *testing.T) {
	s, r, _ := newSys(t)
	for name, want := range map[string]bool{"root": true, "nobody": true, "ghost": false} {
		if got, err := s.UserExists(ctx, name); err != nil || got != want {
			t.Errorf("UserExists(%s) = %v, %v", name, got, err)
		}
	}
	for name, want := range map[string]bool{"users": true, "nogroup": true, "ghosts": false} {
		if got, err := s.GroupExists(ctx, name); err != nil || got != want {
			t.Errorf("GroupExists(%s) = %v, %v", name, got, err)
		}
	}
	r.Fail = map[string]string{"getent": "boom"}
	if _, err := s.GroupExists(ctx, "users"); err == nil {
		t.Fatal("a failed lookup read as an answer")
	}
}

func TestLoadDevRunner(t *testing.T) {
	file := filepath.Join(t.TempDir(), "accounts.json")
	r, err := LoadDevRunner(file)
	if err != nil {
		t.Fatal(err)
	}
	s := &System{Cfg: DevConfig(t.TempDir()), Runner: r}
	writeFile(t, s.Cfg.SambaMain, "[global]\n")
	if err := s.AddUser(ctx, "alice", goodPassword); err != nil {
		t.Fatal(err)
	}
	again, err := LoadDevRunner(file)
	if err != nil || !again.Accounts["alice"].Samba {
		t.Fatalf("accounts not persisted: %v %+v", err, again)
	}
	writeFile(t, file, "{broken")
	if _, err := LoadDevRunner(file); err == nil {
		t.Fatal("damaged accounts file accepted")
	}
}
