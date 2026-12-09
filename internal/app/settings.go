package app

// Settings made on the page: settings.json beside the state file, one
// section per kind of setting ("alerts", "heartbeat", "backups",
// "snapshots"), and the secrets typed into the page in files of their own
// under secrets/. diskyard owns both; it never writes the config file. See
// DESIGN.md, "Settings made on the page" and "Backups and snapshot
// schedules set on the page".

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"diskyard/internal/fileutil"
)

const (
	settingsFile = "settings.json"
	// settingsVersion is written into the file. A file of a later version
	// was written by a newer diskyard: it is read as an error, never saved
	// over, so going back a version cannot throw a setting away.
	settingsVersion = 1
	secretsDir      = "secrets"
	// maxSecret is the most a secret file may hold (fileutil.ReadSecret).
	maxSecret = 4096
)

// secretNameRe is the shape of every name diskyard gives a secret file: the
// section, a dash and 16 random hex digits. Nothing a person typed is in it.
var secretNameRe = regexp.MustCompile(`^[a-z]+-[0-9a-f]{16}$`)

// settingsDoc is settings.json read whole: its version and every section as
// it was written, so a section this version does not know (written by a
// newer one, or added by hand) is kept as it is when another is saved.
type settingsDoc struct {
	sections map[string]json.RawMessage
}

// SettingsPath is settings.json beside the state file.
func (a *App) SettingsPath() string {
	return filepath.Join(filepath.Dir(a.Store.Path), settingsFile)
}

// SecretsPath is the directory of the secrets typed into the page, as an
// absolute path, since settings.json refers to its files the way the config
// refers to url_file and token_file.
func (a *App) SecretsPath() string {
	dir := filepath.Join(filepath.Dir(a.Store.Path), secretsDir)
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return dir
}

func (a *App) settingsError(what string, err error) error {
	return &Error{Code: CodeInternal, Msg: "The page's settings file " + what + ": " + a.Sys.Scrub(err.Error())}
}

// loadSettings reads settings.json. A missing file is no settings; a damaged
// one, or one from a later version, is an error, never an empty set, since
// saving over it would throw settings away without anyone asking.
func (a *App) loadSettings() (settingsDoc, error) {
	path := a.SettingsPath()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return settingsDoc{sections: map[string]json.RawMessage{}}, nil
	}
	if err != nil {
		return settingsDoc{}, a.settingsError("could not be read", err)
	}
	var top map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&top); err != nil {
		return settingsDoc{}, a.settingsError("is damaged", fmt.Errorf("%s: %w", path, err))
	}
	if _, err := dec.Token(); err != io.EOF {
		return settingsDoc{}, a.settingsError("is damaged", fmt.Errorf("%s: unexpected data after the JSON value", path))
	}
	if top == nil {
		return settingsDoc{}, a.settingsError("is damaged", fmt.Errorf("%s: it holds no settings", path))
	}
	var version int
	if err := json.Unmarshal(top["version"], &version); err != nil || version < 1 {
		return settingsDoc{}, a.settingsError("is damaged", fmt.Errorf("%s: it has no version", path))
	}
	if version > settingsVersion {
		return settingsDoc{}, a.settingsError("was written by a newer diskyard", fmt.Errorf("%s has version %d; this one reads up to %d", path, version, settingsVersion))
	}
	delete(top, "version")
	for name, raw := range top {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			delete(top, name)
		}
	}
	return settingsDoc{sections: top}, nil
}

// section decodes one section into v, refusing fields v does not have. ok
// is false when the section is absent.
func (a *App) section(d settingsDoc, name string, v any) (bool, error) {
	raw, ok := d.sections[name]
	if !ok {
		return false, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return false, a.settingsError("is damaged", fmt.Errorf("%s: section %q: %w", a.SettingsPath(), name, err))
	}
	return true, nil
}

// put sets one section; v nil removes it.
func (d settingsDoc) put(name string, v any) error {
	if v == nil {
		delete(d.sections, name)
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	d.sections[name] = raw
	return nil
}

// saveSettings replaces settings.json atomically, private to root. Called
// with the change lock held.
func (a *App) saveSettings(d settingsDoc) error {
	names := make([]string, 0, len(d.sections))
	for n := range d.sections {
		names = append(names, n)
	}
	sort.Strings(names)
	var b bytes.Buffer
	b.WriteString("{\n  \"version\": 1")
	for _, n := range names {
		var ind bytes.Buffer
		if err := json.Indent(&ind, d.sections[n], "  ", "  "); err != nil {
			return a.settingsError("could not be written", err)
		}
		key, _ := json.Marshal(n) // a string always marshals
		fmt.Fprintf(&b, ",\n  %s: %s", key, ind.Bytes())
	}
	b.WriteString("\n}\n")
	if err := fileutil.WriteAtomic(a.SettingsPath(), b.Bytes(), 0o600); err != nil {
		return a.settingsError("could not be written", err)
	}
	return nil
}

// secretsDirReady makes the secrets directory, or checks the one there: a
// real directory (not a link), which it makes private (0700) if it was not.
func (a *App) secretsDirReady() (string, error) {
	dir := a.SecretsPath()
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", a.settingsError("secrets directory could not be made", err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return "", a.settingsError("secrets directory could not be read", err)
	}
	if !fi.IsDir() {
		return "", a.settingsError("secrets directory is not a directory", errors.New(dir))
	}
	if fi.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return "", a.settingsError("secrets directory could not be made private", err)
		}
	}
	return dir, nil
}

// checkSecretValue refuses what could not be a secret file's content: empty,
// over 4 KiB, or holding a line break or other control character. What the
// value must look like for its use (a URL, a token) is checked by the code
// that uses it, from the file, as at every send.
func checkSecretValue(label, v string) error {
	v = strings.TrimSpace(v)
	if v == "" {
		return invalid("The %s is empty.", label)
	}
	if len(v) > maxSecret {
		return invalid("The %s is longer than 4 KiB.", label)
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return invalid("The %s must be one line, without control characters.", label)
		}
	}
	return nil
}

// writeSecret stores value in a new file under secrets/, mode 0600, named
// section-<random>, and returns its path. The value is never logged.
func (a *App) writeSecret(section, value string) (string, error) {
	return a.writeSecretFile(section, []byte(strings.TrimSpace(value)+"\n"))
}

// writeSecretFile stores content in a new file under secrets/, mode 0600,
// named section-<random>, and returns its path.
func (a *App) writeSecretFile(section string, content []byte) (string, error) {
	dir, err := a.secretsDirReady()
	if err != nil {
		return "", err
	}
	for range 3 {
		b := make([]byte, 8)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		path := filepath.Join(dir, section+"-"+hex.EncodeToString(b))
		err := fileutil.CreateAtomic(path, content, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", a.settingsError("secret could not be written", err)
		}
		return path, nil
	}
	return "", a.settingsError("secret could not be written", errors.New("no free name"))
}

// ownSecret reports whether path is a file diskyard made under secrets/:
// the only files it will ever remove.
func (a *App) ownSecret(path string) bool {
	return path != "" && filepath.Dir(path) == a.SecretsPath() && secretNameRe.MatchString(filepath.Base(path))
}

// removeSecrets removes the secret files diskyard made among paths. One that
// cannot be removed is logged by path; it holds a secret nothing uses.
func (a *App) removeSecrets(paths ...string) {
	for _, p := range paths {
		if !a.ownSecret(p) {
			continue
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			a.logger().Printf("warning: the unused secret file %s could not be removed: %s", p, a.Sys.Scrub(err.Error()))
		}
	}
}

// settingsChange runs one change to the page's settings under the change
// lock and writes its audit line: do returns the target to log (names and
// what changed, never a value). A success tells open pages to read the
// alerts again.
func (a *App) settingsChange(ctx context.Context, action, asked string, do func() (string, error)) error {
	return a.settingsChangeOf(ctx, settingsKind{demo: "This demo sends nothing anywhere, so where alerts go cannot be set here.", event: EventAlerts}, action, asked, do)
}

// settingsKind is what differs between the kinds of page settings: what the
// demo says when it refuses a change, and the event that tells open pages
// to read them again.
type settingsKind struct {
	demo  string
	event string
}

// settingsChangeOf is settingsChange for any kind of page setting.
func (a *App) settingsChangeOf(ctx context.Context, kind settingsKind, action, asked string, do func() (string, error)) error {
	if a.NoOutbound {
		err := invalid("%s", kind.demo)
		if lerr := a.record(ctx, action, asked, outcome(err), nil, false); lerr != nil {
			a.auditWarning(lerr)
		}
		return err
	}
	unlock, err := a.lock(ctx)
	if err != nil {
		if lerr := a.record(ctx, action, asked, outcome(err), nil, false); lerr != nil {
			a.auditWarning(lerr)
		}
		return err
	}
	defer unlock()
	target, err := do()
	if target == "" {
		target = asked
	}
	if lerr := a.record(ctx, action, target, outcome(err), nil, true); lerr != nil {
		a.auditWarning(lerr)
	}
	if err == nil {
		a.Publish(kind.event, nil)
	}
	return err
}
