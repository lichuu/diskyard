package system

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"diskyard/internal/model"
)

func TestHandSectionsFollowsIncludes(t *testing.T) {
	s, _, dir := newSys(t)
	extra := filepath.Join(dir, "etc/samba/extra.conf")
	writeFile(t, extra, "[old]\n\tpath = /mnt/old\n")
	writeFile(t, s.Cfg.SambaMain, "[global]\n"+ // 1
		"\tworkgroup = X\n"+ // 2
		"include = "+extra+"\n"+ // 3
		"include = /etc/samba/%m.conf\n"+ // 4: depends on the client, not followed
		"include = relative.conf\n"+ // 5
		"[media]\n"+ // 6
		"\tpath = /mnt/media\n"+ // 7
		"include = "+s.Cfg.SambaInclude+"\n") // 8
	writeFile(t, s.Cfg.SambaInclude, "[media]\n\tpath = /mnt/media\n")
	secs, line, skipped, err := s.HandSections()
	if err != nil || line != 8 || len(skipped) != 0 {
		t.Fatalf("line %d skipped %v err %v", line, skipped, err)
	}
	var got []string
	for _, l := range secs {
		got = append(got, l.Name+"@"+filepath.Base(l.File)+":"+l.Lines())
	}
	if strings.Join(got, " ") != "global@smb.conf:1-2 media@smb.conf:6-7 old@extra.conf:1-2" {
		t.Errorf("sections %v", got)
	}
	if secs[2].TopLine != 3 || secs[1].TopLine != 6 {
		t.Errorf("top lines %+v", secs)
	}

	// An include of itself is read once.
	writeFile(t, extra, "include = "+extra+"\n[old]\n")
	if secs, _, _, err := s.HandSections(); err != nil || len(secs) != 3 {
		t.Errorf("loop: %v %v", secs, err)
	}
	// No smb.conf: nothing.
	if err := os.Remove(s.Cfg.SambaMain); err != nil {
		t.Fatal(err)
	}
	if secs, line, _, err := s.HandSections(); err != nil || secs != nil || line != 0 {
		t.Errorf("no smb.conf: %v %d %v", secs, line, err)
	}
}

func TestHandExportsAndDuplicates(t *testing.T) {
	s, _, dir := newSys(t)
	writeFile(t, s.ExportsMain(), "/mnt/media 192.0.2.0/24(rw)\n/mnt/other 192.0.2.1\n")
	if err := os.MkdirAll(s.ExportsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(s.ExportsDir(), "b.exports"), "\n/mnt/b \\\n 192.0.2.2\n")
	writeFile(t, filepath.Join(s.ExportsDir(), "ignored.conf"), "/mnt/ignored 192.0.2.3\n")
	writeFile(t, s.Cfg.NFSExports, "/mnt/media 192.0.2.0/24(rw)\n") // diskyard's own: never read
	list, errs := s.HandExports()
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	var got []string
	for _, e := range list {
		got = append(got, e.Path+"@"+filepath.Base(e.File)+":"+lineRange(e.Line, e.LastLine))
	}
	if strings.Join(got, " ") != "/mnt/media@exports:1 /mnt/other@exports:2 /mnt/b@b.exports:2-3" {
		t.Errorf("exports %v", got)
	}

	writeFile(t, s.Cfg.SambaMain, "[global]\n[Media]\n\tpath = "+dir+"/mnt/media\n\ninclude = "+s.Cfg.SambaInclude+"\n")
	st := &model.State{Shares: []model.Share{{Name: "media", Path: "/mnt/media",
		SMB: model.SMB{Enabled: true}, NFS: model.NFS{Enabled: true}}}}
	want := []Duplicate{
		{Share: "media", Protocol: "smb", File: s.Cfg.SambaMain, Lines: "2-3", What: "[Media]"},
		{Share: "media", Protocol: "nfs", File: s.ExportsMain(), Lines: "1", What: "/mnt/media"},
	}
	if got := s.duplicates(st); !reflect.DeepEqual(got, want) {
		t.Errorf("duplicates %+v", got)
	}
	st.Shares[0].SMB.Enabled, st.Shares[0].NFS.Enabled = false, false
	if got := s.duplicates(st); len(got) != 0 {
		t.Errorf("duplicates of a share serving nothing: %+v", got)
	}
}

func TestHandWrittenSamba(t *testing.T) {
	s, r, dir := newSys(t)
	r.FakeDir = filepath.Join(dir, "fake")
	writeFile(t, filepath.Join(r.FakeDir, "testparm-smb.conf.txt"), "[global]\n\tworkgroup = X\n[old]\n\tpath = /mnt/old\n")
	writeFile(t, s.Cfg.SambaMain, "[global]\ninclude = "+s.Cfg.SambaInclude+"\n[old]\n\tpath = /mnt/old\n")
	secs, warning, err := s.HandWrittenSamba(ctx)
	if err != nil || warning != "" || len(secs) != 2 || secs[1].Name != "old" {
		t.Fatalf("%+v %q %v", secs, warning, err)
	}
	// testparm ran on a private copy without diskyard's include line.
	var call []string
	for _, c := range r.Calls {
		if strings.HasPrefix(c, "testparm") {
			call = append(call, c)
		}
	}
	if len(call) != 1 || strings.Contains(call[0], s.Cfg.SambaMain) || !strings.HasSuffix(call[0], "/smb.conf") {
		t.Errorf("testparm calls %q", call)
	}
	if !strings.Contains(readFile(t, s.Cfg.SambaMain), "include = "+s.Cfg.SambaInclude) {
		t.Error("smb.conf was changed")
	}
	r.Missing = map[string]bool{"testparm": true}
	if _, _, err := s.HandWrittenSamba(ctx); err == nil || !strings.Contains(err.Error(), "Samba isn't installed") {
		t.Errorf("no testparm: %v", err)
	}
}

func TestParseAudit(t *testing.T) {
	out := `{"__REALTIME_TIMESTAMP":"1765000000000000","MESSAGE":"alice|192.0.2.21|documents|unlinkat|ok|/srv/documents/Taxes/a.pdf"}
{"__REALTIME_TIMESTAMP":"1765000001000000","MESSAGE":"bob|192.0.2.34|media|mkdirat|ok|/srv/media/x"}
{"__REALTIME_TIMESTAMP":"1765000002000000","MESSAGE":"alice|192.0.2.21|Documents|renameat|ok|/srv/documents/a|/srv/documents/b\n"}
{"__REALTIME_TIMESTAMP":"1765000003000000","MESSAGE":[104,105]}
{"__REALTIME_TIMESTAMP":"1765000004000000","MESSAGE":"too|few|fields"}
not json
{"__REALTIME_TIMESTAMP":"1765000005000000","MESSAGE":"eve\u001b[31m|192.0.2.9|documents|unlinkat|fail|` + strings.Repeat("x", 300) + `"}
`
	got := ParseAudit(out, "documents", "/srv/documents", 0)
	if len(got) != 3 {
		t.Fatalf("lines %+v", got)
	}
	if got[0].User != "alice" || got[0].Address != "192.0.2.21" || got[0].Operation != "unlinkat" || got[0].Result != "ok" || got[0].Path != "Taxes/a.pdf" ||
		got[0].Time.Unix() != 1765000000 {
		t.Errorf("first %+v", got[0])
	}
	if got[1].Path != "a|b" {
		t.Errorf("rename, with the newline syslog ends it in: %+v", got[1])
	}
	if strings.ContainsRune(got[2].User, 0x1b) || len(got[2].Path) > 256 {
		t.Errorf("not cleaned: %+v", got[2])
	}
	if last := ParseAudit(out, "documents", "/srv/documents", 1); len(last) != 1 || last[0].Result != "fail" {
		t.Errorf("newest one: %+v", last)
	}
}

// Newer Samba makes a folder under a temporary name and renames it:
// as Arch's Samba 4.23 logged it for "mkdir audit-dir" in smbclient.
func TestParseAuditFoldsTheTemporaryFolderName(t *testing.T) {
	const tmp = "/srv/scans/.::TMPNAME:D:1691%8357002973996993327:11b555c5-0f63-4b07-89b3-cbcee01ad3e2"
	line := func(us int, msg string) string {
		return fmt.Sprintf(`{"__REALTIME_TIMESTAMP":"%d","MESSAGE":%q}`, us, msg) + "\n"
	}
	out := line(1, "scanner|127.0.0.1|scans|mkdirat|ok|"+tmp) +
		line(2, "scanner|127.0.0.1|scans|renameat|ok|"+tmp+"|/srv/scans/audit-dir") +
		line(3, "scanner|127.0.0.1|scans|renameat|ok|/srv/scans/audited.txt|/srv/scans/audit-renamed.txt") +
		line(4, "scanner|127.0.0.1|scans|unlinkat|ok|/srv/scans/audit-renamed.txt") +
		line(5, "scanner|127.0.0.1|scans|unlinkat|ok|/srv/scans/audit-dir") +
		line(6, "scanner|127.0.0.1|scans|mkdirat|ok|/srv/scans/plain") + // Samba 4.19
		line(7, "scanner|127.0.0.1|scans|unlinkat|ok|/elsewhere/x")
	got := ParseAudit(out, "scans", "/srv/scans/", 0)
	var short []string
	for _, l := range got {
		short = append(short, l.Operation+" "+l.Path)
	}
	want := []string{"mkdirat audit-dir", "renameat audited.txt|audit-renamed.txt", "unlinkat audit-renamed.txt", "unlinkat audit-dir", "mkdirat plain", "unlinkat /elsewhere/x"}
	if !slices.Equal(short, want) {
		t.Fatalf("got %q\nwant %q", short, want)
	}
	if got[0].Time.UnixMicro() != 1 {
		t.Errorf("the folded line keeps the mkdirat's time: %v", got[0].Time)
	}
	if n := ParseAudit(out, "scans", "/srv/scans", 2); len(n) != 2 || n[1].Path != "/elsewhere/x" {
		t.Errorf("newest two %+v", n)
	}
}

func TestStartServiceOnTheFakeHost(t *testing.T) {
	s, r, _ := newSys(t)
	r.Units = map[string]string{"smbd": "inactive,disabled", "nfs-server": "active,masked"}
	st := s.Status(ctx, &model.State{})
	if st.Samba.Active != "inactive" || st.Samba.Enabled != "disabled" || !st.Samba.CanStart || st.NFS.CanStart {
		t.Fatalf("before: %+v %+v", st.Samba, st.NFS)
	}
	got, err := s.StartService(ctx, ServiceSMB)
	if err != nil || got.Active != "active" || got.Enabled != "enabled" || got.CanStart {
		t.Fatalf("start: %+v %v", got, err)
	}
	if !strings.Contains(strings.Join(r.Calls, "\n"), "systemctl enable --now -- smbd") {
		t.Errorf("calls %q", r.Calls)
	}
	var in *InputError
	if _, err := s.StartService(ctx, ServiceNFS); err == nil || !asInput(err, &in) || !strings.Contains(err.Error(), "masked") {
		t.Errorf("masked: %v", err)
	}
	if _, err := s.StartService(ctx, "ftp"); err == nil || !asInput(err, &in) {
		t.Errorf("unknown: %v", err)
	}
	r.Units = map[string]string{"smbd": "failed,disabled", "nfs-server": "active"}
	s.Runner = refuseEnable{r}
	_, err = s.StartService(ctx, ServiceSMB)
	var se *ServiceError
	if err == nil || !asService(err, &se) || !strings.Contains(se.Msg, "journalctl -u smbd") || !strings.Contains(se.Msg, "control process exited") {
		t.Errorf("refused: %v", err)
	}
	s.Runner = r
	r.Missing = map[string]bool{"exportfs": true}
	if _, err := s.StartService(ctx, ServiceNFS); err == nil || !strings.Contains(err.Error(), "isn't installed") {
		t.Errorf("not installed: %v", err)
	}
}

// refuseEnable is systemd refusing to start a unit.
type refuseEnable struct{ *DevRunner }

func (r refuseEnable) Run(c context.Context, tool string, args []string, stdin string) (Result, error) {
	if tool == "systemctl" && len(args) > 0 && args[0] == "enable" {
		return Result{Stderr: "Job for smbd.service failed because the control process exited with error code.\nSee \"systemctl status smbd.service\".", Code: 1}, nil
	}
	return r.DevRunner.Run(c, tool, args, stdin)
}

func asInput(err error, in **InputError) bool {
	e, ok := err.(*InputError)
	*in = e
	return ok
}

func asService(err error, se **ServiceError) bool {
	e, ok := err.(*ServiceError)
	*se = e
	return ok
}

func TestCloseShare(t *testing.T) {
	s, r, _ := newSys(t)
	if err := s.CloseShare(ctx, "media"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(r.Calls, "\n"), "smbcontrol smbd close-share media") {
		t.Errorf("calls %q", r.Calls)
	}
	if err := s.CloseShare(ctx, "-bad name"); err == nil {
		t.Error("a bad name reached smbcontrol")
	}
	r.Fail = map[string]string{"smbcontrol": "Can't find pid for destination 'smbd'"}
	if err := s.CloseShare(ctx, "media"); err == nil || !strings.Contains(err.Error(), "is smbd running?") {
		t.Errorf("no smbd: %v", err)
	}
}
