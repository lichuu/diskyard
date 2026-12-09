package model

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"
)

// The catalogue itself: sorted, unique, every entry complete, and none of
// them a parameter diskyard writes or one that can run a program.
func TestSMBOptionsCatalogue(t *testing.T) {
	opts := SMBOptions()
	if !sort.SliceIsSorted(opts, func(i, j int) bool { return opts[i].Name < opts[j].Name }) {
		t.Error("SMBOptions is not sorted")
	}
	seen := map[string]bool{}
	for _, o := range opts {
		switch {
		case seen[o.Name]:
			t.Errorf("%s is listed twice", o.Name)
		case o.Name != CanonicalOptionName(o.Name):
			t.Errorf("%s is not canonical", o.Name)
		case GeneratedBy(o.Name) != "":
			t.Errorf("%s is written by diskyard", o.Name)
		case Dangerous(o.Name):
			t.Errorf("%s is dangerous", o.Name)
		case len(o.Description) < 20 || !strings.HasSuffix(o.Description, "."):
			t.Errorf("%s: description %q", o.Name, o.Description)
		case o.Group != "files" && o.Group != "access" && o.Group != "permissions" && o.Group != "performance":
			t.Errorf("%s: group %q", o.Name, o.Group)
		case strings.Contains(o.Default, "%"):
			t.Errorf("%s: default %q", o.Name, o.Default)
		}
		seen[o.Name] = true
		switch o.Kind {
		case OptBoolean, OptEnum:
			if len(o.Values) < 2 || o.Min != nil {
				t.Errorf("%s: values %v", o.Name, o.Values)
			}
			found := false
			for _, v := range o.Values {
				found = found || v == o.Default
				if err := ValidateOption(o.Name, v); err != nil {
					t.Errorf("%s = %s: %v", o.Name, v, err)
				}
			}
			if !found {
				t.Errorf("%s: default %q is not one of its values", o.Name, o.Default)
			}
		case OptInteger:
			if o.Min == nil || o.Max == nil || *o.Min > *o.Max {
				t.Errorf("%s: range", o.Name)
			}
		case OptMode, OptHosts, OptPatterns, OptUsers:
			if o.Values != nil || o.Min != nil {
				t.Errorf("%s: values or range on a free kind", o.Name)
			}
		default:
			t.Errorf("%s: kind %q", o.Name, o.Kind)
		}
	}
	// The JSON shape GET /api/smb/options lists.
	b, _ := json.Marshal(opts[0])
	for _, k := range []string{`"name"`, `"kind"`, `"values"`, `"min"`, `"max"`, `"default"`, `"description"`, `"group"`} {
		if !strings.Contains(string(b), k) {
			t.Errorf("option JSON %s lacks %s", b, k)
		}
	}
}

func TestValidateOption(t *testing.T) {
	tests := []struct {
		name, value string
		wantErr     string // substring; "" means valid
	}{
		{"veto files", "/*.tmp/Thumbs.db/", ""},
		{"veto files", "/.DS_Store/", ""},
		{"veto files", "/a b/", ""},
		{"veto files", "*.tmp", "between slashes"},
		{"veto files", "/a//b/", "empty name"},
		{"veto files", "/../", "not a file name"},
		{"veto files", "/ a/", "space"},
		{"veto files", "/" + strings.Repeat("a", 256) + "/", "longer than 255"},
		{"veto files", "/" + strings.Repeat("a/", 65), "more than 64"},
		{"hosts allow", "192.0.2.0/24", ""},
		{"hosts allow", "192.0.2.0/24 EXCEPT 192.0.2.9", ""},
		{"hosts allow", "2001:db8::/32 nas.example.com", ""},
		{"hosts allow", "EXCEPT 192.0.2.9", "EXCEPT"},
		{"hosts allow", "192.0.2.1 EXCEPT", "EXCEPT"},
		{"hosts allow", "192.0.2.1 EXCEPT EXCEPT 192.0.2.2", "EXCEPT"},
		{"hosts allow", "192.0.2.1,192.0.2.2", "not an IP address"},
		{"hosts allow", "ALL", ""}, // a host name to the validator; Samba reads it as everyone
		{"hosts deny", "@netgroup", "not an IP address"},
		{"invalid users", "root @wheel", ""},
		{"invalid users", "root root", "twice"},
		{"invalid users", "Root", "not an account"},
		{"invalid users", "+group", "not an account"},
		{"max connections", "0", ""},
		{"max connections", "65535", ""},
		{"max connections", "65536", "from 0 to 65535"},
		{"max connections", "-1", "from 0 to 65535"},
		{"max connections", "010", "from 0 to 65535"},
		{"max connections", "1e3", "from 0 to 65535"},
		{"force create mode", "0660", ""},
		{"force create mode", "660", "four octal digits"},
		{"force create mode", "0968", "four octal digits"},
		{"hide dot files", "no", ""},
		{"hide dot files", "No", "one of yes, no"},
		{"hide dot files", "false", "one of yes, no"},
		{"inherit owner", "windows and unix", ""},
		{"server smb encrypt", "required", ""},
		{"server smb encrypt", "mandatory", "must be one of"},
		// what every value must be
		{"hide files", "", "is empty"},
		{"hide files", "/a/\n[evil]/", "control character"},
		{"hide files", "/a/\r/", "control character"},
		{"hide files", "/a/\t/", "control character"},
		{"hide files", "/a\\/", `may not contain %`},
		{"hide files", "/%U/", `may not contain %`},
		{"hide files", `/"a"/`, `may not contain %`},
		{"hide files", " /a/", "start or end with a space"},
		{"hide files", "/a  b/", "two spaces"},
		{"hide files", "/\xff/", "UTF-8"},
		{"hide files", "/" + strings.Repeat("a", 1100) + "/", "longer than 1024"},
		{"hide files", "/a/\u0085/", "control character"},
		// names
		{"Veto Files", "/a/", `write the Samba option "Veto Files" as "veto files"`},
		{"veto  files", "/a/", `as "veto files"`},
		{"path", "/etc", "set it with the share's folder"},
		{"valid users", "root", "set it with the share's users"},
		{"vfs objects", "fruit", "switches"},
		{"recycle:repository", ".bin", "recycle bin switch"},
		{"full_audit:success", "all", "audit log switch"},
		{"acl_xattr:ignore system acls", "yes", "Windows permissions switch"},
		{"root preexec", "/bin/sh", "can run programs"},
		{"magic script", "x.sh", "can run programs"},
		{"wide links", "yes", "reach outside the share"},
		{"include", "/etc/shadow", "read other files"},
		{"copy", "media", "read other files"},
		{"dfree command", "/bin/true", "run programs"},
		{"something script", "/bin/true", "run programs"},
		{"usershare path", "/x", "run programs"},
		{"fruit:metadata", "stream", "the Time Machine switch"},
		{"catia:mappings", "0x22:0xf022", "not one diskyard allows"},
		{"workgroup", "X", "not one diskyard allows"},
		{"veto files\n[x]", "/a/", "control characters"},
		{"", "x", "not one diskyard allows"},
	}
	for _, tt := range tests {
		err := ValidateOption(tt.name, tt.value)
		switch {
		case tt.wantErr == "" && err != nil:
			t.Errorf("%q = %q: unexpected error %v", tt.name, tt.value, err)
		case tt.wantErr != "" && err == nil:
			t.Errorf("%q = %q: accepted, want error containing %q", tt.name, tt.value, tt.wantErr)
		case tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr):
			t.Errorf("%q = %q: error %q, want it to contain %q", tt.name, tt.value, err, tt.wantErr)
		}
	}
}

// No value with % passes, whatever the option, and no value with a control
// character or a backslash: nothing in a value can start a new line, a
// substitution or a continuation in smb.conf.
func TestNoOptionTakesHostileText(t *testing.T) {
	for _, o := range SMBOptions() {
		for _, v := range []string{"%U", "/%m/", "yes%", "0%", "a\nb", "yes\\", "\x00", "yes\n[global]", "/a/\\", `"yes"`} {
			if err := ValidateOption(o.Name, v); err == nil {
				t.Errorf("%s accepted %q", o.Name, v)
			}
		}
	}
}

func TestShareExtras(t *testing.T) {
	s := validShare()
	s.SMB.Extra = map[string]string{"veto files": "/x/", "hosts allow": "192.0.2.0/24"}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	// Checked even with SMB off, so nothing invalid is ever stored.
	s.SMB.Enabled = false
	s.SMB.Extra["root preexec"] = "/bin/sh"
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "run programs") {
		t.Errorf("disabled share with a dangerous option: %v", err)
	}
	s = validShare()
	s.SMB.WindowsACLs = true
	s.SMB.Extra = map[string]string{"map acl inherit": "no"}
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "written by the Windows permissions switch") {
		t.Errorf("an option the preset writes: %v", err)
	}
	s.SMB.WindowsACLs = false
	if err := s.Validate(); err != nil {
		t.Errorf("map acl inherit without the preset: %v", err)
	}
	s.SMB.Extra = map[string]string{}
	for i := 0; i < 65; i++ {
		s.SMB.Extra[strings.Repeat("x", i+1)] = "yes"
	}
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "at most 64") {
		t.Errorf("65 options: %v", err)
	}
}

func TestVFSModulesOrder(t *testing.T) {
	s := SMB{RecycleBin: true, WindowsACLs: true, Audit: true}
	if got := strings.Join(s.VFSModules(), " "); got != "full_audit acl_xattr recycle" {
		t.Errorf("vfs objects %q", got)
	}
	s.Audit = false
	if got := strings.Join(s.VFSModules(), " "); got != "acl_xattr recycle" {
		t.Errorf("vfs objects %q", got)
	}
	if got := (&SMB{}).VFSModules(); len(got) != 0 {
		t.Errorf("vfs objects %q", got)
	}
}

func TestPresetParams(t *testing.T) {
	s := SMB{WindowsACLs: true, Audit: true}
	var got []string
	for _, p := range s.PresetParams() {
		got = append(got, p[0]+"="+p[1])
	}
	want := "map acl inherit=yes store dos attributes=yes full_audit:prefix=%u|%I|%S full_audit:success=mkdirat renameat unlinkat full_audit:failure=none full_audit:facility=LOCAL5 full_audit:priority=NOTICE"
	if strings.Join(got, " ") != want {
		t.Errorf("preset params\n%s\nwant\n%s", strings.Join(got, " "), want)
	}
}

func TestOptionUsers(t *testing.T) {
	u, g := OptionUsers("alice @staff bob")
	if strings.Join(u, ",") != "alice,bob" || strings.Join(g, ",") != "staff" {
		t.Errorf("users %v groups %v", u, g)
	}
}
