package driver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

func sameBoolPtr(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func TestCheckServiceDistroAlternatives(t *testing.T) {
	type unitResp struct {
		showOut    string
		showCode   int
		showErr    error
		enabledOut string
		enabledErr error
	}
	notFound := unitResp{
		showOut: "LoadState=not-found\nActiveState=inactive\nUnitFileState=\n",
	}

	smbNames := []string{"smbd", "smb", "samba-smbd"}
	nfsNames := []string{"nfs-server", "nfs-kernel-server"}

	tests := []struct {
		name  string
		units []string
		resp  map[string]unitResp
		want  domain.ServiceStatus
	}{
		{
			name:  "debian smbd active",
			units: smbNames,
			resp: map[string]unitResp{
				"smbd":       {showOut: "LoadState=loaded\nActiveState=active\nUnitFileState=enabled\n"},
				"smb":        notFound,
				"samba-smbd": notFound,
			},
			want: domain.ServiceStatus{Name: "smbd", Installed: true, Active: true, BootEnabled: boolPtr(true)},
		},
		{
			name:  "debian smbd installed but stopped",
			units: smbNames,
			resp: map[string]unitResp{
				"smbd":       {showOut: "LoadState=loaded\nActiveState=inactive\nUnitFileState=disabled\n"},
				"smb":        notFound,
				"samba-smbd": notFound,
			},
			want: domain.ServiceStatus{Name: "smbd", Installed: true, Active: false, BootEnabled: boolPtr(false), Message: "inactive"},
		},
		{
			name:  "arch smb active when smbd absent",
			units: smbNames,
			resp: map[string]unitResp{
				"smbd":       notFound,
				"smb":        {showOut: "LoadState=loaded\nActiveState=active\nUnitFileState=enabled\n"},
				"samba-smbd": notFound,
			},
			want: domain.ServiceStatus{Name: "smb", Installed: true, Active: true, BootEnabled: boolPtr(true)},
		},
		{
			name:  "arch smb installed but inactive",
			units: smbNames,
			resp: map[string]unitResp{
				"smbd":       notFound,
				"smb":        {showOut: "LoadState=loaded\nActiveState=inactive\nUnitFileState=disabled\n"},
				"samba-smbd": notFound,
			},
			want: domain.ServiceStatus{Name: "smb", Installed: true, Active: false, BootEnabled: boolPtr(false), Message: "inactive"},
		},
		{
			name:  "nixos samba-smbd active when smbd and smb absent",
			units: smbNames,
			resp: map[string]unitResp{
				"smbd":       notFound,
				"smb":        notFound,
				"samba-smbd": {showOut: "LoadState=loaded\nActiveState=active\nUnitFileState=linked\n"},
			},
			want: domain.ServiceStatus{Name: "samba-smbd", Installed: true, Active: true, BootEnabled: boolPtr(true)},
		},
		{
			name:  "nixos samba-smbd installed but failed",
			units: smbNames,
			resp: map[string]unitResp{
				"smbd":       notFound,
				"smb":        notFound,
				"samba-smbd": {showOut: "LoadState=loaded\nActiveState=failed\nUnitFileState=enabled\n"},
			},
			want: domain.ServiceStatus{Name: "samba-smbd", Installed: true, Active: false, BootEnabled: boolPtr(true), Message: "failed"},
		},
		{
			name:  "samba absent across all distro names",
			units: smbNames,
			resp: map[string]unitResp{
				"smbd":       notFound,
				"smb":        notFound,
				"samba-smbd": notFound,
			},
			want: domain.ServiceStatus{Name: "smbd", Installed: false, Active: false},
		},
		{
			name:  "active later unit wins over masked earlier unit",
			units: smbNames,
			resp: map[string]unitResp{
				"smbd":       {showOut: "LoadState=masked\nActiveState=inactive\nUnitFileState=masked\n"},
				"smb":        notFound,
				"samba-smbd": {showOut: "LoadState=loaded\nActiveState=active\nUnitFileState=enabled\n"},
			},
			want: domain.ServiceStatus{Name: "samba-smbd", Installed: true, Active: true, BootEnabled: boolPtr(true)},
		},
		{
			name:  "reloading unit counts as active",
			units: smbNames,
			resp: map[string]unitResp{
				"smbd":       notFound,
				"smb":        notFound,
				"samba-smbd": {showOut: "LoadState=loaded\nActiveState=reloading\nUnitFileState=static\n"},
			},
			want: domain.ServiceStatus{Name: "samba-smbd", Installed: true, Active: true, BootEnabled: boolPtr(true)},
		},
		{
			name:  "masked only installed unit reports masked",
			units: smbNames,
			resp: map[string]unitResp{
				"smbd":       {showOut: "LoadState=masked\nActiveState=inactive\nUnitFileState=masked\n"},
				"smb":        notFound,
				"samba-smbd": notFound,
			},
			want: domain.ServiceStatus{Name: "smbd", Installed: true, Active: false, BootEnabled: boolPtr(false), Message: "masked"},
		},
		{
			name:  "empty UnitFileState falls back to is-enabled",
			units: smbNames,
			resp: map[string]unitResp{
				"smbd":       notFound,
				"smb":        notFound,
				"samba-smbd": {showOut: "LoadState=loaded\nActiveState=active\nUnitFileState=\n", enabledOut: "generated\n"},
			},
			want: domain.ServiceStatus{Name: "samba-smbd", Installed: true, Active: true, BootEnabled: boolPtr(true)},
		},
		{
			name:  "systemctl unavailable reports not installed",
			units: smbNames,
			resp: map[string]unitResp{
				"smbd":       {showCode: -1, showErr: errors.New("systemctl is not installed")},
				"smb":        {showCode: -1, showErr: errors.New("systemctl is not installed")},
				"samba-smbd": {showCode: -1, showErr: errors.New("systemctl is not installed")},
			},
			want: domain.ServiceStatus{Name: "smbd", Installed: false, Active: false},
		},
		{
			name:  "nfs-server active on nixos arch debian",
			units: nfsNames,
			resp: map[string]unitResp{
				"nfs-server":        {showOut: "LoadState=loaded\nActiveState=active\nUnitFileState=enabled\n"},
				"nfs-kernel-server": notFound,
			},
			want: domain.ServiceStatus{Name: "nfs-server", Installed: true, Active: true, BootEnabled: boolPtr(true)},
		},
		{
			name:  "nfs-kernel-server active when nfs-server absent",
			units: nfsNames,
			resp: map[string]unitResp{
				"nfs-server":        notFound,
				"nfs-kernel-server": {showOut: "LoadState=loaded\nActiveState=active\nUnitFileState=alias\n"},
			},
			want: domain.ServiceStatus{Name: "nfs-kernel-server", Installed: true, Active: true, BootEnabled: boolPtr(true)},
		},
		{
			name:  "nfs-kernel-server installed but inactive when nfs-server absent",
			units: nfsNames,
			resp: map[string]unitResp{
				"nfs-server":        notFound,
				"nfs-kernel-server": {showOut: "LoadState=loaded\nActiveState=inactive\nUnitFileState=disabled\n"},
			},
			want: domain.ServiceStatus{Name: "nfs-kernel-server", Installed: true, Active: false, BootEnabled: boolPtr(false), Message: "inactive"},
		},
		{
			name:  "nfs absent across all distro names",
			units: nfsNames,
			resp: map[string]unitResp{
				"nfs-server":        notFound,
				"nfs-kernel-server": notFound,
			},
			want: domain.ServiceStatus{Name: "nfs-server", Installed: false, Active: false},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			run := func(_ context.Context, tool string, args []string, _ string) (string, string, int, error) {
				if tool != "systemctl" {
					t.Fatalf("unexpected tool %q", tool)
				}
				if len(args) == 0 {
					t.Fatalf("empty systemctl args")
				}
				unit := args[len(args)-1]
				r, ok := tc.resp[unit]
				if !ok {
					t.Fatalf("unexpected unit %q (args=%v)", unit, args)
				}
				switch args[0] {
				case "show":
					return r.showOut, "", r.showCode, r.showErr
				case "is-enabled":
					return r.enabledOut, "", 0, r.enabledErr
				default:
					t.Fatalf("unexpected systemctl subcommand %v", args)
					return "", "", 1, nil
				}
			}

			got := checkServiceWith(context.Background(), run, tc.units...)
			if got.Name != tc.want.Name ||
				got.Installed != tc.want.Installed ||
				got.Active != tc.want.Active ||
				got.Message != tc.want.Message ||
				!sameBoolPtr(got.BootEnabled, tc.want.BootEnabled) {
				t.Fatalf("checkServiceWith(%v) = %+v (boot=%v), want %+v (boot=%v)",
					tc.units, got, got.BootEnabled, tc.want, tc.want.BootEnabled)
			}
		})
	}
}

func TestHasSambaInclude(t *testing.T) {
	const incPath = "/etc/samba/diskyard.conf"

	tests := []struct {
		name string
		conf string
		inc  string
		want bool
	}{
		{
			name: "nixos no spaces around equals",
			conf: "[global]\ninclude=/etc/samba/diskyard.conf\n",
			inc:  incPath,
			want: true,
		},
		{
			name: "standard spaces around equals",
			conf: "[global]\n    include = /etc/samba/diskyard.conf\n",
			inc:  incPath,
			want: true,
		},
		{
			name: "tabs uppercase and trailing spaces with CRLF",
			conf: "[global]\r\n\tINCLUDE\t=\t/etc/samba/diskyard.conf   \r\n",
			inc:  incPath,
			want: true,
		},
		{
			name: "cleaned duplicate slash",
			conf: "[global]\ninclude = /etc/samba//diskyard.conf\n",
			inc:  incPath,
			want: true,
		},
		{
			name: "relative include does not match",
			conf: "[global]\ninclude = diskyard.conf\n",
			inc:  incPath,
			want: false,
		},
		{
			name: "dot-relative include does not match",
			conf: "[global]\ninclude = ./diskyard.conf\n",
			inc:  incPath,
			want: false,
		},
		{
			name: "subdir relative include does not match",
			conf: "[global]\ninclude = samba/diskyard.conf\n",
			inc:  incPath,
			want: false,
		},
		{
			name: "relative target includePath never matches",
			conf: "[global]\ninclude = diskyard.conf\n",
			inc:  "diskyard.conf",
			want: false,
		},
		{
			name: "backslash line continuation",
			conf: "[global]\ninclude = \\\n  /etc/samba/diskyard.conf\n",
			inc:  incPath,
			want: true,
		},
		{
			name: "hash commented include",
			conf: "[global]\n# include = /etc/samba/diskyard.conf\n  #include=/etc/samba/diskyard.conf\n",
			inc:  incPath,
			want: false,
		},
		{
			name: "semicolon commented include",
			conf: "[global]\n; include = /etc/samba/diskyard.conf\n  ;include=/etc/samba/diskyard.conf\n",
			inc:  incPath,
			want: false,
		},
		{
			name: "prefix false match bak suffix",
			conf: "[global]\ninclude = /etc/samba/diskyard.conf.bak\n",
			inc:  incPath,
			want: false,
		},
		{
			name: "prefix false match extra chars",
			conf: "[global]\ninclude=/etc/samba/diskyard.conf2\n",
			inc:  incPath,
			want: false,
		},
		{
			name: "trailing text after path is not stripped by samba",
			conf: "[global]\ninclude = /etc/samba/diskyard.conf # trailing\n",
			inc:  incPath,
			want: false,
		},
		{
			name: "different key containing include substring",
			conf: "[global]\ncomment = include = /etc/samba/diskyard.conf\nxinclude = /etc/samba/diskyard.conf\nin clude = /etc/samba/diskyard.conf\n",
			inc:  incPath,
			want: false,
		},
		{
			name: "commented line plus active line matches",
			conf: "[global]\n# include = /etc/samba/diskyard.conf\ninclude=/etc/samba/diskyard.conf\n",
			inc:  incPath,
			want: true,
		},
		{
			name: "empty target include path",
			conf: "[global]\ninclude = /etc/samba/diskyard.conf\n",
			inc:  "",
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasSambaInclude(tc.conf, tc.inc); got != tc.want {
				t.Fatalf("hasSambaInclude() = %v, want %v\nconf:\n%s", got, tc.want, tc.conf)
			}
		})
	}
}

func TestStatusIncludeActiveAndSetupSambaInclude(t *testing.T) {
	t.Run("nixos include without spaces is active and setup does not duplicate", func(t *testing.T) {
		dir := t.TempDir()
		main := filepath.Join(dir, "smb.conf")
		inc := filepath.Join(dir, "diskyard.conf")
		initial := "[global]\nserver role = standalone server\ninclude=" + inc + "\n"
		if err := os.WriteFile(main, []byte(initial), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := domain.SystemConfig{
			SambaMain:    main,
			SambaInclude: inc,
			NFSExports:   filepath.Join(dir, "diskyard.exports"),
		}
		h := NewLinux()
		st, err := h.Status(context.Background(), cfg, nil)
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if !st.IncludeActive {
			t.Fatalf("IncludeActive = false, want true for NixOS include= syntax")
		}
		if err := h.SetupSambaInclude(context.Background(), cfg); err != nil {
			t.Fatalf("SetupSambaInclude: %v", err)
		}
		got, err := os.ReadFile(main)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != initial {
			t.Fatalf("SetupSambaInclude modified smb.conf when include was already active:\ngot:\n%s\nwant:\n%s", got, initial)
		}
	})

	for _, tc := range []struct {
		name    string
		initial string
	}{
		{
			name:    "commented include is not active and setup appends once",
			initial: "[global]\n# include = %s\n",
		},
		{
			name:    "prefix match include is not active and setup appends once",
			initial: "[global]\ninclude = %s.bak\n",
		},
		{
			name:    "relative include is not active and setup appends absolute path once",
			initial: "[global]\ninclude = diskyard.conf\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			main := filepath.Join(dir, "smb.conf")
			inc := filepath.Join(dir, "diskyard.conf")
			initial := strings.ReplaceAll(tc.initial, "%s", inc)
			if err := os.WriteFile(main, []byte(initial), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg := domain.SystemConfig{
				SambaMain:    main,
				SambaInclude: inc,
				NFSExports:   filepath.Join(dir, "diskyard.exports"),
			}
			h := NewLinux()
			st, err := h.Status(context.Background(), cfg, nil)
			if err != nil {
				t.Fatalf("Status before setup: %v", err)
			}
			if st.IncludeActive {
				t.Fatalf("IncludeActive = true before setup, want false\nsmb.conf:\n%s", initial)
			}
			if err := h.SetupSambaInclude(context.Background(), cfg); err != nil {
				t.Fatalf("SetupSambaInclude: %v", err)
			}
			afterFirst, err := os.ReadFile(main)
			if err != nil {
				t.Fatal(err)
			}
			st, err = h.Status(context.Background(), cfg, nil)
			if err != nil {
				t.Fatalf("Status after setup: %v", err)
			}
			if !st.IncludeActive {
				t.Fatalf("IncludeActive = false after setup, want true\nsmb.conf:\n%s", afterFirst)
			}
			// Second setup must be idempotent (no duplicate).
			if err := h.SetupSambaInclude(context.Background(), cfg); err != nil {
				t.Fatalf("second SetupSambaInclude: %v", err)
			}
			afterSecond, err := os.ReadFile(main)
			if err != nil {
				t.Fatal(err)
			}
			if string(afterSecond) != string(afterFirst) {
				t.Fatalf("second SetupSambaInclude added duplicate:\n%s", afterSecond)
			}
		})
	}
}
