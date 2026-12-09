package system

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

// How a Mac finds a Time Machine share on its own: smbd, when it starts and
// when it (re)connects to avahi-daemon, registers _smb._tcp and, for every
// share with fruit:time machine = yes, one dkN=adVN=<share> entry in the TXT
// record of _adisk._tcp (source3/smbd/avahi_register.c). That needs Samba
// built with Avahi (smbd -b says WITH_AVAHI_SUPPORT; Debian, Ubuntu and
// Arch all are), "multicast dns register" left at yes, and avahi-daemon
// running. A reload (what diskyard does after a change) does not register
// again, so a share that became a Time Machine destination after smbd
// started is announced only after smbd restarts.
//
// Everything here only reads: systemctl show and is-active, smbd -b, the
// hand-written smb.conf through testparm, and, where avahi-utils is
// installed, avahi-browse. diskyard never installs or starts Avahi and
// never writes an Avahi service file.

// Time Machine announcement states.
const (
	TMAdvertised = "advertised" // every Time Machine share is announced
	TMRestart    = "restart"    // all is in place, but Samba has not announced some shares yet
	TMProbably   = "probably"   // all is in place; whether it is announced could not be read
	TMBlocked    = "blocked"    // something stops Samba announcing; Problems say what
)

// TimeMachineStatus is whether this server tells Macs about its Time
// Machine shares.
type TimeMachineStatus struct {
	// Shares are the Time Machine shares it was asked about.
	Shares []string `json:"shares"`
	State  string   `json:"state"`
	// SambaAvahi is yes when smbd is built with Avahi support, no when it
	// is not, unknown when smbd -b could not be read.
	SambaAvahi string `json:"sambaAvahi"`
	// Avahi is what systemd says of avahi-daemon: active, inactive,
	// failed, missing (no such unit) or unknown.
	Avahi string `json:"avahi"`
	// Announced are the shares this server announces now, read with
	// avahi-browse; null when that could not be read.
	Announced []string `json:"announced"`
	// Problems are what stops the announcement, each saying what to do.
	Problems []string `json:"problems"`
	// Message is the whole of it in a sentence or three.
	Message string `json:"message"`
	// ByHand is how to reach a share from a Mac without the announcement.
	ByHand    string    `json:"byHand"`
	CheckedAt time.Time `json:"checkedAt"`
}

// avahiBrowseArgs are the only arguments avahi-browse is run with: resolve
// (for the TXT record), one line per entry, stop once the cache is read,
// and no service type names looked up in a database.
var avahiBrowseArgs = []string{"--resolve", "--parsable", "--terminate", "--no-db-lookup", "_adisk._tcp"}

// hostname is the host's name; a test may replace it.
var hostname = os.Hostname

// osIDs are the ID and ID_LIKE words of /etc/os-release, lowercased.
func (s *System) osIDs() map[string]bool {
	data, _ := s.ReadLimited("/etc/os-release", 16<<10) // a missing file just means no hint
	ids := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && (k == "ID" || k == "ID_LIKE") {
			for _, id := range strings.Fields(strings.Trim(v, `"'`)) {
				ids[strings.ToLower(id)] = true
			}
		}
	}
	return ids
}

// avahiInstallHint says how to get avahi-daemon running on this host.
func (s *System) avahiInstallHint(state string) string {
	ids := s.osIDs()
	switch {
	case state != "missing":
		return "start it with \"systemctl enable --now avahi-daemon\""
	case ids["debian"] || ids["ubuntu"]:
		return "install it with \"apt install avahi-daemon\""
	case ids["arch"]:
		return "install it with \"pacman -S avahi\" and start it with \"systemctl enable --now avahi-daemon\""
	}
	return "install Avahi from your distribution's packages and start avahi-daemon"
}

// TimeMachineByHand is how to reach a Time Machine share from a Mac
// without the announcement; share may be "".
func TimeMachineByHand(share string) string {
	example := "smb://192.0.2.10/backups"
	if share != "" {
		example = "smb://192.0.2.10/" + share
	}
	return "A Mac can still use it without the announcement: in Finder choose Go, then Connect to Server, type the server's address and the share's name (such as " +
		example + "), sign in, then choose the share in Time Machine settings."
}

// TimeMachine reports whether the shares named (the Time Machine shares,
// or one share being edited) are announced to Macs. It only reads, and it
// is never an error: what could not be read is said in the status.
func (s *System) TimeMachine(ctx context.Context, shares []string) TimeMachineStatus {
	host, _ := hostname()
	short, _, _ := strings.Cut(host, ".")
	st := TimeMachineStatus{Shares: append([]string{}, shares...), SambaAvahi: "unknown", Avahi: "unknown",
		Problems: []string{}, CheckedAt: time.Now().UTC()}
	sort.Strings(st.Shares)
	one := ""
	if len(st.Shares) == 1 {
		one = st.Shares[0]
	}
	st.ByHand = TimeMachineByHand(one)

	sambaUnit, sambaActive := s.service(ctx, sambaUnits)
	restart := "systemctl restart smbd"
	if sambaUnit != "" {
		restart = "systemctl restart " + sambaUnit
	}
	if sambaUnit != "" && sambaActive != "active" {
		st.Problems = append(st.Problems, fmt.Sprintf("Samba is not running; start it (systemctl enable --now %s).", sambaUnit))
	}

	if s.Runner.Has("smbd") {
		if res, err := s.Runner.Run(ctx, "smbd", []string{"-b"}, ""); err == nil && res.Code == 0 {
			st.SambaAvahi = "no"
			if strings.Contains(res.Stdout, "WITH_AVAHI_SUPPORT") {
				st.SambaAvahi = "yes"
			}
		}
	}
	if st.SambaAvahi == "no" {
		st.Problems = append(st.Problems, "This Samba was built without Avahi support, so it cannot announce Time Machine shares; use a Samba package built with Avahi, as Debian, Ubuntu and Arch ship it.")
	}

	// [global] as the person wrote it: testparm prints only what differs
	// from Samba's defaults, so a missing line is the default.
	netbios := ""
	if secs, _, err := s.HandWrittenSamba(ctx); err == nil {
		for _, sec := range secs {
			if !strings.EqualFold(sec.Name, "global") {
				continue
			}
			if v, ok := sec.Get("multicast dns register"); ok && !yes(v) {
				st.Problems = append(st.Problems, fmt.Sprintf("%s turns off Samba's announcements: remove \"multicast dns register = %s\" from its [global] section, then restart Samba (%s).", s.Cfg.SambaMain, v, restart))
			}
			if v, ok := sec.Get("fruit:aapl"); ok && !yes(v) {
				st.Problems = append(st.Problems, fmt.Sprintf("%s turns off Apple's SMB extensions, which Time Machine needs: remove \"fruit:aapl = %s\" from its [global] section, then restart Samba (%s).", s.Cfg.SambaMain, v, restart))
			}
			netbios, _ = sec.Get("netbios name")
		}
	}

	unit, active := s.service(ctx, []string{"avahi-daemon"})
	switch {
	case unit == "" && s.Runner.Has("systemctl"):
		st.Avahi = "missing"
	default:
		st.Avahi = active
	}
	if st.Avahi != "active" && st.Avahi != "unknown" {
		st.Problems = append(st.Problems, fmt.Sprintf("Avahi, which Samba announces shares through, is not running: %s, then restart Samba (%s).", s.avahiInstallHint(st.Avahi), restart))
	}

	if st.Avahi == "active" && s.Runner.Has("avahi-browse") {
		if res, err := s.Runner.Run(ctx, "avahi-browse", avahiBrowseArgs, ""); err == nil && res.Code == 0 {
			names := []string{short}
			if netbios != "" {
				names = append(names, netbios)
			} else if len(short) > 15 {
				names = append(names, short[:15])
			}
			st.Announced = AnnouncedShares(res.Stdout, names)
		}
	}

	var missing []string
	for _, sh := range st.Shares {
		if st.Announced != nil && !containsFold(st.Announced, sh) {
			missing = append(missing, sh)
		}
	}
	what := "Time Machine shares"
	if len(st.Shares) == 1 {
		what = st.Shares[0]
	}
	switch {
	case len(st.Problems) > 0:
		st.State = TMBlocked
		st.Message = fmt.Sprintf("Macs will not find %s on their own. %s", what, strings.Join(st.Problems, " "))
	case st.Announced == nil:
		st.State = TMProbably
		st.Message = fmt.Sprintf("Samba and Avahi are in place, so Macs should find %s once Samba has restarted after it was turned on; Samba announces Time Machine shares only when it starts (%s). diskyard cannot check what is announced unless avahi-browse is installed (the avahi-utils package on Debian and Ubuntu).", what, restart)
	case len(missing) > 0:
		st.State = TMRestart
		st.Message = fmt.Sprintf("Samba is not announcing %s yet: it announces Time Machine shares only when it starts. Restart Samba (%s) so Macs find it; anyone connected is cut off for a moment.", strings.Join(missing, ", "), restart)
	default:
		st.State = TMAdvertised
		st.Message = "This server is announcing its Time Machine shares, so Macs on this network find them in Time Machine settings."
		if len(st.Shares) == 1 {
			st.Message = fmt.Sprintf("This server is announcing %s, so Macs on this network find it in Time Machine settings.", what)
		}
	}
	return st
}

func yes(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "yes", "true", "1", "on":
		return true
	}
	return false
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

// AnnouncedShares reads avahi-browse --parsable --resolve output for
// _adisk._tcp and returns the Time Machine shares (adVN) of the services
// named one of hosts (case does not matter: Samba names the service after
// its NetBIOS name, in capitals, by default), sorted, each once.
//
// A resolved line is "=;if;proto;name;type;domain;host;address;port;txt",
// the TXT record as quoted strings: "sys=adVF=0x100" "dk0=adVN=tm,adVF=0x82".
// avahi-browse escapes characters in the service name as \DDD; the
// NetBIOS and host names Samba uses have none.
func AnnouncedShares(out string, hosts []string) []string {
	seen := map[string]bool{}
	found := []string{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.SplitN(line, ";", 10)
		if len(f) != 10 || f[0] != "=" || f[4] != "_adisk._tcp" || !containsFold(hosts, f[3]) {
			continue
		}
		for _, q := range strings.Split(f[9], "\" \"") {
			q = strings.Trim(q, "\"")
			_, rest, ok := strings.Cut(q, "=")
			if !ok || !strings.HasPrefix(q, "dk") {
				continue
			}
			for _, kv := range strings.Split(rest, ",") {
				if name, ok := strings.CutPrefix(kv, "adVN="); ok && name != "" && !seen[strings.ToLower(name)] {
					seen[strings.ToLower(name)] = true
					found = append(found, name)
				}
			}
		}
	}
	sort.Strings(found)
	return found
}
