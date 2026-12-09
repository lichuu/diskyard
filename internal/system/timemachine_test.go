package system

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// What avahi-browse --resolve --parsable --terminate --no-db-lookup
// _adisk._tcp printed on Debian 13 with Samba announcing one share, plus
// another server's share and a line that is not resolved.
const avahiOut = `+;eth0;IPv4;NAS;_adisk._tcp;local
=;eth0;IPv4;NAS;_adisk._tcp;local;nas.local;192.0.2.5;0;"sys=adVF=0x100" "dk0=adVN=tm,adVF=0x82" "dk1=adVN=Laptops,adVF=0x82"
=;lo;IPv4;NAS;_adisk._tcp;local;nas.local;127.0.0.1;0;"sys=adVF=0x100" "dk0=adVN=tm,adVF=0x82"
=;eth0;IPv4;OTHER;_adisk._tcp;local;other.local;192.0.2.6;0;"sys=adVF=0x100" "dk0=adVN=elsewhere,adVF=0x82"
=;eth0;IPv4;NAS;_smb._tcp;local;nas.local;192.0.2.5;445;
`

func TestAnnouncedShares(t *testing.T) {
	if got := AnnouncedShares(avahiOut, []string{"nas"}); !reflect.DeepEqual(got, []string{"Laptops", "tm"}) {
		t.Errorf("got %q", got)
	}
	if got := AnnouncedShares(avahiOut, []string{"elsewhere"}); len(got) != 0 || got == nil {
		t.Errorf("another host's name: %q", got)
	}
}

func TestFixedArgs(t *testing.T) {
	if err := argsAllowed("smbd", []string{"-b"}); err != nil {
		t.Error(err)
	}
	for _, args := range [][]string{{"-D"}, {"-b", "-D"}, nil, {"--foreground"}} {
		if err := argsAllowed("smbd", args); err == nil {
			t.Errorf("smbd %q allowed", args)
		}
		if _, err := (ExecRunner{}).Run(ctx, "smbd", args, ""); err == nil || !strings.Contains(err.Error(), "refusing") {
			t.Errorf("ExecRunner smbd %q: %v", args, err)
		}
	}
	if err := argsAllowed("avahi-browse", []string{"-a"}); err == nil {
		t.Error("avahi-browse -a allowed")
	}
	if err := argsAllowed("testparm", []string{"-s", "x"}); err != nil {
		t.Error(err)
	}
}

func TestTimeMachineStatus(t *testing.T) {
	old := hostname
	hostname = func() (string, error) { return "nas.example.com", nil }
	t.Cleanup(func() { hostname = old })
	s, r, dir := newSys(t)
	r.FakeDir = filepath.Join(dir, "fake")
	writeFile(t, filepath.Join(r.FakeDir, "smbd-b.txt"), "Build environment:\n   WITH_AVAHI_SUPPORT\n")
	writeFile(t, filepath.Join(r.FakeDir, "testparm-smb.conf.txt"), "[global]\n\tworkgroup = X\n")
	writeFile(t, filepath.Join(r.FakeDir, "avahi-browse.txt"), avahiOut)
	r.Units["avahi-daemon"] = "active"

	st := s.TimeMachine(ctx, []string{"tm"})
	if st.State != TMAdvertised || st.SambaAvahi != "yes" || st.Avahi != "active" || len(st.Problems) != 0 || !strings.Contains(st.Message, "announcing tm") {
		t.Errorf("announced: %+v", st)
	}
	if !strings.Contains(st.ByHand, "smb://192.0.2.10/tm") {
		t.Errorf("by hand: %q", st.ByHand)
	}

	// A share Samba has not announced since it started.
	st = s.TimeMachine(ctx, []string{"tm", "new"})
	if st.State != TMRestart || !strings.Contains(st.Message, "not announcing new yet") || !strings.Contains(st.Message, "systemctl restart smbd") {
		t.Errorf("not yet announced: %+v", st)
	}

	// Without avahi-browse nothing can be read for sure.
	r.Missing = map[string]bool{"avahi-browse": true}
	if st = s.TimeMachine(ctx, []string{"tm"}); st.State != TMProbably || st.Announced != nil || !strings.Contains(st.Message, "avahi-utils") {
		t.Errorf("no avahi-browse: %+v", st)
	}
	r.Missing = nil

	// What stops it, each with what to do.
	writeFile(t, filepath.Join(r.FakeDir, "testparm-smb.conf.txt"), "[global]\n\tmulticast dns register = No\n\tfruit:aapl = no\n")
	writeFile(t, filepath.Join(r.FakeDir, "smbd-b.txt"), "Build environment:\n   HAVE_LIBACL\n")
	delete(r.Units, "avahi-daemon")
	st = s.TimeMachine(ctx, []string{"tm"})
	if st.State != TMBlocked || st.SambaAvahi != "no" || st.Avahi != "missing" || len(st.Problems) != 4 {
		t.Fatalf("blocked: %+v", st)
	}
	for i, want := range []string{"without Avahi support", "multicast dns register = No", "fruit:aapl = no", "Avahi, which Samba announces shares through, is not running"} {
		if !strings.Contains(st.Problems[i], want) {
			t.Errorf("problem %d %q lacks %q", i, st.Problems[i], want)
		}
	}
	if !strings.HasPrefix(st.Message, "Macs will not find tm on their own.") {
		t.Errorf("message %q", st.Message)
	}
	r.Units["avahi-daemon"] = "inactive"
	if st = s.TimeMachine(ctx, nil); st.Avahi != "inactive" || !strings.Contains(strings.Join(st.Problems, " "), "systemctl enable --now avahi-daemon") {
		t.Errorf("stopped avahi: %+v", st)
	}
}
