//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"diskyard/internal/adopt"
	"diskyard/internal/model"
	"diskyard/internal/render"
)

// sampleValue is a value of each option that is not Samba's default, so
// testparm -s prints it back.
func sampleValue(t *testing.T, o model.SMBOption) string {
	t.Helper()
	switch o.Kind {
	case model.OptBoolean, model.OptEnum:
		for _, v := range o.Values {
			if v != o.Default {
				return v
			}
		}
	case model.OptInteger:
		return "7"
	case model.OptMode:
		return "0660"
	case model.OptHosts:
		return "192.0.2.0/24 EXCEPT 192.0.2.9"
	case model.OptPatterns:
		return "/*.tmp/Thumbs.db/"
	case model.OptUsers:
		return "baduser @wheel"
	}
	t.Fatalf("no sample value for %s (%s)", o.Name, o.Kind)
	return ""
}

// TestTestparmAcceptsEveryOption renders one share with every allowed extra
// option and one with every switch on, has the real testparm read them
// without a warning, and reads its output back through the import: every
// option must come back with the value stored.
func TestTestparmAcceptsEveryOption(t *testing.T) {
	requireTool(t, "testparm")
	extra := map[string]string{}
	for _, o := range model.SMBOptions() {
		extra[o.Name] = sampleValue(t, o)
	}
	smb := func() model.SMB {
		return model.SMB{Enabled: true, Browseable: true, Access: model.AccessPrivate, Users: map[string]string{"alice": "rw"}}
	}
	options := smb()
	options.Extra = extra
	presets := smb()
	presets.RecycleBin, presets.WindowsACLs, presets.Audit = true, true, true
	presets.Extra = map[string]string{"veto files": "/.DS_Store/"}
	st := &model.State{Shares: []model.Share{
		{Name: "options", Path: "/srv/options", SMB: options},
		{Name: "presets", Path: "/srv/presets", SMB: presets},
	}}
	if err := st.Validate(); err != nil {
		t.Fatalf("test shares are not valid: %v", err)
	}
	file := filepath.Join(t.TempDir(), "diskyard.conf")
	if err := os.WriteFile(file, []byte(render.Samba(st)), 0o644); err != nil {
		t.Fatal(err)
	}
	res := testparm(t, "-s", file)
	if res.Code != 0 {
		t.Fatalf("testparm exited %d:\n%s", res.Code, res.Stderr)
	}
	for _, line := range strings.Split(res.Stderr, "\n") {
		l := strings.ToLower(line)
		if strings.Contains(l, "unknown parameter") || strings.Contains(l, "deprecated") || strings.Contains(l, "ignoring") || strings.Contains(l, "invalid") {
			t.Errorf("testparm warned: %s", line)
		}
	}
	secs, err := adopt.ParseTestparm(res.Stdout)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]adopt.Section{}
	for _, s := range secs {
		byName[s.Name] = s
	}

	c := adopt.FromSamba(byName["options"])
	if len(c.Problems) > 0 || len(c.Dropped) > 0 {
		t.Errorf("options read back with problems %q, dropped %q", c.Problems, c.Dropped)
	}
	for name, want := range extra {
		if got := c.Share.SMB.Extra[name]; got != want {
			sec := byName["options"]
			printed, _ := sec.Get(name)
			t.Errorf("%s: stored %q, testparm printed %q, read back as %q", name, want, printed, got)
		}
	}

	p := adopt.FromSamba(byName["presets"])
	if len(p.Problems) > 0 || len(p.Dropped) > 0 {
		t.Errorf("presets read back with problems %q, dropped %q", p.Problems, p.Dropped)
	}
	if !p.Share.SMB.RecycleBin || !p.Share.SMB.WindowsACLs || !p.Share.SMB.Audit {
		t.Errorf("switches read back as %+v", p.Share.SMB)
	}
	if !reflect.DeepEqual(p.Share.SMB.Extra, presets.Extra) {
		t.Errorf("presets extra read back as %v", p.Share.SMB.Extra)
	}
	vfs, _ := byName["presets"].Get("vfs objects")
	if got := strings.Join(strings.FieldsFunc(vfs, func(r rune) bool { return r == ',' || r == ' ' }), " "); got != "full_audit acl_xattr recycle" {
		t.Errorf("vfs objects = %q", vfs)
	}
	for _, param := range []string{"full_audit:prefix", "full_audit:success", "full_audit:failure", "full_audit:facility", "full_audit:priority", "map acl inherit"} {
		res := testparm(t, "-s", file, "--section-name", "presets", "--parameter-name", param)
		if res.Code != 0 || strings.TrimSpace(res.Stdout) == "" {
			t.Errorf("[presets] %s: exit %d %q %s", param, res.Code, res.Stdout, res.Stderr)
		}
	}
}

// TestEveryEnumValueReadsBack has testparm print every value of every enum
// option (it prints a value by the first of its names, which is not always
// the one diskyard stores) and reads each back through the import.
func TestEveryEnumValueReadsBack(t *testing.T) {
	requireTool(t, "testparm")
	dir := t.TempDir()
	for _, o := range model.SMBOptions() {
		if o.Kind != model.OptEnum && o.Kind != model.OptBoolean {
			continue
		}
		for _, v := range o.Values {
			sh := model.Share{Name: "x", Path: "/srv/x", SMB: model.SMB{Enabled: true, Browseable: true, Access: model.AccessPublic,
				Users: map[string]string{}, Extra: map[string]string{o.Name: v}}}
			st := &model.State{Shares: []model.Share{sh}}
			if err := st.Validate(); err != nil {
				t.Fatalf("%s = %s: %v", o.Name, v, err)
			}
			file := filepath.Join(dir, "diskyard.conf")
			if err := os.WriteFile(file, []byte(render.Samba(st)), 0o644); err != nil {
				t.Fatal(err)
			}
			res := testparm(t, "-s", file)
			if res.Code != 0 {
				t.Fatalf("%s = %s: testparm exited %d:\n%s", o.Name, v, res.Code, res.Stderr)
			}
			secs, err := adopt.ParseTestparm(res.Stdout)
			if err != nil || len(secs) < 2 {
				t.Fatalf("%s = %s: %v\n%s", o.Name, v, err, res.Stdout)
			}
			c := adopt.FromSamba(secs[len(secs)-1])
			got, set := c.Share.SMB.Extra[o.Name]
			printed, _ := secs[len(secs)-1].Get(o.Name)
			switch {
			case v == o.Default && set:
				t.Errorf("%s = %s is the default but testparm printed %q", o.Name, v, printed)
			case v != o.Default && got != v:
				t.Errorf("%s = %s: testparm printed %q, read back as %q (problems %q)", o.Name, v, printed, got, c.Problems)
			}
		}
	}
}

// TestImportReadsRealTestparm runs the import's reading of smb.conf on a
// hand-written file with synonyms, a special section and a printer.
func TestImportReadsRealTestparm(t *testing.T) {
	requireTool(t, "testparm")
	conf := `[global]
	workgroup = WORKGROUP
[homes]
	browseable = no
[printers]
	path = /var/spool/samba
	printable = yes
[old]
	path = /srv/old/
	writeable = yes
	valid users = alice, bob
	write list = alice
	browsable = no
	hide dot files = no
	vfs object = recycle fruit
	recycle:repository = .bin
`
	file := filepath.Join(t.TempDir(), "smb.conf")
	if err := os.WriteFile(file, []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	res := testparm(t, "-s", file)
	if res.Code != 0 {
		t.Fatalf("testparm exited %d:\n%s", res.Code, res.Stderr)
	}
	secs, err := adopt.ParseTestparm(res.Stdout)
	if err != nil {
		t.Fatal(err)
	}
	var old *adopt.Section
	for i, s := range secs {
		switch {
		case s.Name == "old":
			old = &secs[i]
		case adopt.Special(s) == "":
			t.Errorf("[%s] is not special", s.Name)
		}
	}
	if old == nil {
		t.Fatalf("no [old] in\n%s", res.Stdout)
	}
	c := adopt.FromSamba(*old)
	s := c.Share.SMB
	if c.Share.Path != "/srv/old" || s.Browseable || s.Access != model.AccessPrivate || s.Users["alice"] != "rw" || s.Users["bob"] != "rw" ||
		!s.RecycleBin || s.Extra["hide dot files"] != "no" || len(c.Problems) > 0 || len(c.Dropped) != 1 {
		t.Errorf("read back as %+v, problems %q, dropped %q, replaced %q\n%s", c.Share, c.Problems, c.Dropped, c.Replaced, res.Stdout)
	}
}
