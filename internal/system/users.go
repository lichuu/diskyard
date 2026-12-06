package system

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"diskyard/internal/model"
)

// A share user is a Samba account. Samba needs a matching system account, so
// diskyard creates one that cannot log in and marks it with this comment.
// Only accounts carrying the mark are ever removed again.
const managedComment = "diskyard share user"

// Debian gives ordinary users ids 1000-59999 (adduser.conf FIRST_UID/LAST_UID).
// Everything outside, such as nobody at 65534, belongs to the system and never
// gets a share password.
const (
	minUserUID = 1000
	maxUserUID = 59999
)

func ordinaryUID(uid int) bool { return uid >= minUserUID && uid <= maxUserUID }

var ErrNoSamba = errors.New("Samba is not installed, so there are no share users")

type User struct {
	Name string `json:"name"`
	UID  int    `json:"uid"`
	// Managed is true when diskyard created the system account.
	Managed bool `json:"managed"`
	// Unsupported is true for an account whose name diskyard does not
	// handle (see UserNameRe). It is listed so the admin sees every share
	// user, but diskyard never changes it or passes its name to a tool.
	Unsupported bool `json:"unsupported"`
}

// checkManageable refuses a name diskyard does not manage, before it can
// reach smbpasswd, useradd or userdel.
func checkManageable(name string) error {
	if !model.UserNameRe.MatchString(name) {
		return &InputError{fmt.Sprintf("diskyard does not manage share users named like %q: names must be 1-32 characters of lowercase letters, digits, dash or underscore, starting with a letter or underscore; manage that account with smbpasswd on the host", name)}
	}
	return nil
}

type passwdEntry struct {
	uid     int
	comment string
}

// getent exits 2 when the key is not in the database; any other non-zero
// code means the lookup itself failed, which must not read as "no such entry".
const getentNotFound = 2

func (s *System) getent(ctx context.Context, db, name string) (line string, ok bool, err error) {
	res, err := s.Runner.Run(ctx, "getent", []string{db, "--", name}, "")
	if err != nil {
		return "", false, fmt.Errorf("could not look up %s %q: %w", db, name, err)
	}
	switch res.Code {
	case 0:
		return strings.TrimSpace(res.Stdout), true, nil
	case getentNotFound:
		return "", false, nil
	}
	return "", false, fmt.Errorf("could not look up %s %q: getent exited %d", db, name, res.Code)
}

// lookup returns the system account for name, or ok=false when there is none.
func (s *System) lookup(ctx context.Context, name string) (e passwdEntry, ok bool, err error) {
	line, ok, err := s.getent(ctx, "passwd", name)
	if err != nil || !ok {
		return e, false, err
	}
	f := strings.Split(line, ":")
	if len(f) < 5 {
		return e, false, fmt.Errorf("unexpected getent output for %s", name)
	}
	uid, err := strconv.Atoi(f[2])
	if err != nil {
		return e, false, fmt.Errorf("unexpected uid for %s", name)
	}
	return passwdEntry{uid: uid, comment: f[4]}, true, nil
}

// UserExists reports whether name is a system account, as used for Samba's
// force user.
func (s *System) UserExists(ctx context.Context, name string) (bool, error) {
	_, ok, err := s.getent(ctx, "passwd", name)
	return ok, err
}

// GroupExists reports whether name is a system group, as used for force group.
func (s *System) GroupExists(ctx context.Context, name string) (bool, error) {
	_, ok, err := s.getent(ctx, "group", name)
	return ok, err
}

// ValidatePassword rejects passwords that cannot be handed to smbpasswd on a
// line of its own.
func ValidatePassword(pw string) error {
	if len(pw) < 8 {
		return errors.New("password must be at least 8 characters")
	}
	if len(pw) > 256 {
		return errors.New("password is longer than 256 bytes")
	}
	for _, r := range pw {
		if r < 0x20 || r == 0x7f {
			return errors.New("password may not contain control characters")
		}
	}
	return nil
}

func (s *System) ListUsers(ctx context.Context) ([]User, error) {
	if !s.Runner.Has("pdbedit") {
		return nil, ErrNoSamba
	}
	res, err := s.Runner.Run(ctx, "pdbedit", []string{"-L"}, "")
	if err != nil {
		return nil, err
	}
	if res.Code != 0 {
		return nil, fmt.Errorf("could not list share users: %s", firstLines(res.Stderr, 2))
	}
	// pdbedit -L prints "name:uid:full name" per account. Blank lines and
	// machine accounts (name ending in $, which are not people) are skipped.
	// An account whose name diskyard does not handle is listed as
	// Unsupported rather than dropped, so nothing is hidden; it is not looked
	// up, so its name never reaches a command. A line that is not an account
	// at all, or has an unreadable uid, fails the whole list.
	users := []User{}
	for _, line := range strings.Split(res.Stdout, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.SplitN(line, ":", 3)
		if strings.HasSuffix(f[0], "$") {
			continue
		}
		if len(f) < 2 {
			return nil, fmt.Errorf("could not read the share user list: unexpected line %q from pdbedit", line)
		}
		uid, err := strconv.Atoi(f[1])
		if err != nil {
			return nil, fmt.Errorf("Samba lists share user %q with an unreadable uid %q", f[0], f[1])
		}
		u := User{Name: f[0], UID: uid}
		if !model.UserNameRe.MatchString(u.Name) {
			u.Unsupported = true
			users = append(users, u)
			continue
		}
		e, ok, err := s.lookup(ctx, u.Name)
		if err != nil {
			return nil, err
		}
		u.Managed = ok && e.comment == managedComment
		users = append(users, u)
	}
	sort.Slice(users, func(i, j int) bool { return users[i].Name < users[j].Name })
	return users, nil
}

func (s *System) hasUser(ctx context.Context, name string) (bool, error) {
	users, err := s.ListUsers(ctx)
	if err != nil {
		return false, err
	}
	for _, u := range users {
		if u.Name == name {
			return true, nil
		}
	}
	return false, nil
}

// needSmbConf refuses early where smbpasswd would fail anyway: it will not run
// without smb.conf, which Arch does not ship until "diskyard setup" writes one.
func (s *System) needSmbConf() error {
	if !s.exists(s.Cfg.SambaMain) {
		return &InputError{fmt.Sprintf("there is no Samba config at %s yet; run \"diskyard setup\" on the host first", s.Cfg.SambaMain)}
	}
	return nil
}

func (s *System) setSambaPassword(ctx context.Context, name, password string, add bool) error {
	args := []string{"-s"}
	if add {
		args = append(args, "-a")
	}
	args = append(args, name)
	res, err := s.Runner.Run(ctx, "smbpasswd", args, password+"\n"+password+"\n")
	if err != nil {
		return err
	}
	if res.Code != 0 {
		return fmt.Errorf("smbpasswd failed: %s", firstLines(res.Stderr+res.Stdout, 2))
	}
	return nil
}

// AddUser creates a share user. If no system account of that name exists, one
// is created that cannot log in to the host.
func (s *System) AddUser(ctx context.Context, name, password string) error {
	// A new name gets the plain rule; checkManageable's wording is about an
	// account that already exists outside diskyard.
	if !model.UserNameRe.MatchString(name) {
		return &InputError{"user name must be 1-32 characters: lowercase letters, digits, dash or underscore, starting with a letter"}
	}
	if err := ValidatePassword(password); err != nil {
		return &InputError{err.Error()}
	}
	have, err := s.hasUser(ctx, name)
	if err != nil {
		return err
	}
	if have {
		return &InputError{fmt.Sprintf("share user %q already exists", name)}
	}
	if err := s.needSmbConf(); err != nil {
		return err
	}
	entry, ok, err := s.lookup(ctx, name)
	if err != nil {
		return err
	}
	created := false
	if ok {
		if !ordinaryUID(entry.uid) {
			return &InputError{fmt.Sprintf("%q is a system account (uid %d); it cannot be given a share password", name, entry.uid)}
		}
	} else {
		res, err := s.Runner.Run(ctx, "useradd", []string{
			"--no-create-home", "--no-user-group", "--gid", "users",
			"--shell", "/usr/sbin/nologin", "--comment", managedComment, "--", name,
		}, "")
		if err != nil {
			return err
		}
		if res.Code != 0 {
			return fmt.Errorf("could not create the system account: %s", firstLines(res.Stderr, 2))
		}
		created = true
	}
	if err := s.setSambaPassword(ctx, name, password, true); err != nil {
		if created {
			res, delErr := s.Runner.Run(ctx, "userdel", []string{"--", name}, "")
			if delErr == nil && res.Code != 0 {
				delErr = errors.New(firstLines(res.Stderr, 2))
			}
			if delErr != nil {
				return fmt.Errorf("%w; the system account %q created for it could not be removed again (%v) and was left behind", err, name, delErr)
			}
		}
		return err
	}
	return nil
}

func (s *System) SetPassword(ctx context.Context, name, password string) error {
	if err := checkManageable(name); err != nil {
		return err
	}
	if err := ValidatePassword(password); err != nil {
		return &InputError{err.Error()}
	}
	have, err := s.hasUser(ctx, name)
	if err != nil {
		return err
	}
	if !have {
		return ErrNotFound
	}
	if err := s.needSmbConf(); err != nil {
		return err
	}
	return s.setSambaPassword(ctx, name, password, false)
}

// DeleteUser removes the share password, and the system account too when
// diskyard created it.
func (s *System) DeleteUser(ctx context.Context, name string) error {
	if err := checkManageable(name); err != nil {
		return err
	}
	have, err := s.hasUser(ctx, name)
	if err != nil {
		return err
	}
	if !have {
		return ErrNotFound
	}
	if err := s.needSmbConf(); err != nil {
		return err
	}
	res, err := s.Runner.Run(ctx, "smbpasswd", []string{"-x", name}, "")
	if err != nil {
		return err
	}
	if res.Code != 0 {
		return fmt.Errorf("smbpasswd failed: %s", firstLines(res.Stderr+res.Stdout, 2))
	}
	e, ok, err := s.lookup(ctx, name)
	if err != nil {
		return fmt.Errorf("the share password was removed, but the system account %q could not be checked, so it may still exist: %w", name, err)
	}
	if ok && e.comment == managedComment && ordinaryUID(e.uid) {
		if res, err := s.Runner.Run(ctx, "userdel", []string{"--", name}, ""); err != nil || res.Code != 0 {
			return fmt.Errorf("the share password was removed, but the system account %q could not be deleted", name)
		}
	}
	return nil
}

// InputError is a problem with what the caller sent, as opposed to a failure
// on the host. Its text is safe to show as is.
type InputError struct{ Msg string }

func (e *InputError) Error() string { return e.Msg }

var ErrNotFound = errors.New("not found")
