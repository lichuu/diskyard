package clients

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"sort"
	"strings"
	"time"

	"diskyard/internal/system"
)

// smbstatusArgs is the one command run. With no section flags smbstatus
// prints sessions, share connections and open files; --json (Samba 4.17 and
// later) prints them as one JSON object. It only reads Samba's databases.
var smbstatusArgs = []string{"--json"}

const (
	msgSambaMissing = "Samba is not installed (smbstatus was not found), so there are no SMB connections to list."
	msgSambaOld     = "Samba on this server is too old to list connections (needs 4.17)."
	msgSambaStopped = "Samba is not running, so no SMB clients are connected."
	msgSambaBadJSON = "smbstatus printed output diskyard could not read, so SMB connections cannot be listed"
)

func probeSMB(ctx context.Context, r system.Runner) ([]SMBSession, Source, []string) {
	src := Source{Name: "smb"}
	list := []SMBSession{}
	if !r.Has("smbstatus") {
		src.Error = msgSambaMissing
		return list, src, nil
	}
	res, err := r.Run(ctx, "smbstatus", smbstatusArgs, "")
	if err != nil {
		src.Error = clean("Could not run smbstatus: " + err.Error())
		return list, src, nil
	}
	out := strings.TrimSpace(res.Stdout)
	if looksTooOld(res) {
		src.Error = msgSambaOld
		return list, src, nil
	}
	if res.Code != 0 || out == "" {
		// smbstatus fails or prints nothing when smbd has never run or is
		// stopped: its databases are missing. What it said is kept, because
		// the same exit also covers a database it was not allowed to open.
		src.Error = msgSambaStopped
		if detail := firstLine(res.Stderr); detail != "" {
			src.Error += " (smbstatus said: " + clean(detail) + ")"
		}
		return list, src, nil
	}
	if len(res.Stdout) > maxSMBOutput {
		src.Error = fmt.Sprintf("smbstatus printed more than %d MiB, which is more than diskyard reads, so SMB connections cannot be listed.", maxSMBOutput>>20)
		return list, src, nil
	}
	list, notes, err := parseSMBStatus(res.Stdout)
	if err != nil {
		src.Error = clean(msgSambaBadJSON + ": " + err.Error())
		return []SMBSession{}, src, nil
	}
	src.Available = true
	return list, src, notes
}

// looksTooOld recognises smbstatus refusing --json. Samba before 4.17 prints
// popt's "Invalid option --json: unknown option" (or, in older releases, its
// usage text) and exits non-zero.
func looksTooOld(res system.Result) bool {
	if strings.HasPrefix(strings.TrimSpace(res.Stdout), "{") {
		return false
	}
	all := strings.ToLower(res.Stdout + "\n" + res.Stderr)
	if strings.Contains(all, "unknown option") || strings.Contains(all, "invalid option") {
		return true
	}
	return res.Code != 0 && strings.Contains(all, "usage:")
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(line)
}

// flexString accepts a JSON string, number or boolean as text and ignores
// null, objects and arrays, so one odd field never loses a whole entry.
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return nil
	}
	switch b[0] {
	case '"':
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = flexString(s)
	case '{', '[', 'n':
	default:
		*f = flexString(b)
	}
	return nil
}

type rawServerID struct {
	PID flexString `json:"pid"`
}

type rawCrypto struct {
	Degree flexString `json:"degree"`
}

type rawSession struct {
	SessionID     flexString  `json:"session_id"`
	ServerID      rawServerID `json:"server_id"`
	UID           flexString  `json:"uid"`
	Username      flexString  `json:"username"`
	RemoteMachine flexString  `json:"remote_machine"`
	Hostname      flexString  `json:"hostname"`
	Dialect       flexString  `json:"session_dialect"`
	Encryption    rawCrypto   `json:"encryption"`
	Signing       rawCrypto   `json:"signing"`
}

type rawTcon struct {
	Service     flexString `json:"service"`
	SessionID   flexString `json:"session_id"`
	ConnectedAt flexString `json:"connected_at"`
	Encryption  rawCrypto  `json:"encryption"`
	Signing     rawCrypto  `json:"signing"`
}

type rawOpen struct {
	ServerID rawServerID `json:"server_id"`
	UID      flexString  `json:"uid"`
}

type rawFile struct {
	Opens map[string]rawOpen `json:"opens"`
}

// Bounds on the entries kept besides sessions. The 8 MiB output cap bounds
// them already; these keep a hostile output from costing more than that.
const (
	maxTcons = 16384
	maxFiles = 65536
)

// session is a session being built, with what is needed to join it to its
// share connections and open files.
type session struct {
	key     string
	idField string // the entry's own session_id
	proc    string // server pid and uid, to match open files
	out     SMBSession
	encDeg  string
	signDeg string
	shares  map[string]*share
}

type share struct {
	since    time.Time
	sinceStr string
	encFull  bool
	signFull bool
}

// parseSMBStatus reads smbstatus --json output as a stream: each entry of
// "sessions", "tcons" and "open_files" is decoded on its own and anything
// else is skipped. Output that is not one JSON object, or is cut off, is an
// error, never a shorter list.
func parseSMBStatus(out string) ([]SMBSession, []string, error) {
	dec := json.NewDecoder(strings.NewReader(out))
	if err := expectDelim(dec, '{'); err != nil {
		return nil, nil, err
	}
	sessions := map[string]*session{}
	var order []*session
	var tcons []rawTcon
	var files []rawFile
	var notes []string
	truncSessions, truncTcons, truncFiles := false, false, false

	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, nil, err
		}
		key, _ := tok.(string)
		switch key {
		case "sessions":
			err = walkObject(dec, func(k string, raw json.RawMessage) {
				var rs rawSession
				if !decodeEntry(raw, &rs) {
					return
				}
				if s, ok := sessions[k]; ok {
					s.fill(rs)
					return
				}
				if len(order) == maxSessions {
					truncSessions = true
					return
				}
				s := &session{key: k, shares: map[string]*share{}}
				s.fill(rs)
				sessions[k] = s
				order = append(order, s)
			})
		case "tcons":
			err = walkObject(dec, func(_ string, raw json.RawMessage) {
				var t rawTcon
				if !decodeEntry(raw, &t) {
					return
				}
				if len(tcons) == maxTcons {
					truncTcons = true
					return
				}
				tcons = append(tcons, t)
			})
		case "open_files":
			err = walkObject(dec, func(_ string, raw json.RawMessage) {
				var f rawFile
				if !decodeEntry(raw, &f) {
					return
				}
				if len(files) == maxFiles {
					truncFiles = true
					return
				}
				files = append(files, f)
			})
		default:
			var skip json.RawMessage
			err = dec.Decode(&skip)
		}
		if err != nil {
			return nil, nil, err
		}
	}
	if err := expectDelim(dec, '}'); err != nil {
		return nil, nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, nil, errors.New("unexpected data after the JSON object")
	}

	// A tcon names its session by the session's id; the sessions object is
	// keyed by the same id, which is also in the entry.
	byID := map[string]*session{}
	for _, s := range order {
		byID[s.key] = s
	}
	for _, s := range order {
		if _, taken := byID[s.idField]; s.idField != "" && !taken {
			byID[s.idField] = s
		}
	}
	for _, t := range tcons {
		s := byID[string(t.SessionID)]
		name := clean(string(t.Service))
		if s == nil || name == "" || strings.EqualFold(name, "IPC$") {
			continue
		}
		since, sinceStr := parseTime(string(t.ConnectedAt))
		encFull := string(t.Encryption.Degree) == "full"
		signFull := string(t.Signing.Degree) == "full"
		if sh, ok := s.shares[name]; ok {
			// One share connected twice: keep the earliest time, and call
			// it encrypted or signed only if every connection is.
			if sinceStr != "" && (sh.sinceStr == "" || since.Before(sh.since)) {
				sh.since, sh.sinceStr = since, sinceStr
			}
			sh.encFull = sh.encFull && encFull
			sh.signFull = sh.signFull && signFull
			continue
		}
		s.shares[name] = &share{since: since, sinceStr: sinceStr, encFull: encFull, signFull: signFull}
	}

	byProc := map[string][]*session{}
	for _, s := range order {
		if s.proc != "" {
			byProc[s.proc] = append(byProc[s.proc], s)
		}
	}
	for _, f := range files {
		// Count each file once per process and user, however many times
		// it is open.
		seen := map[string]bool{}
		for _, o := range f.Opens {
			p := procKey(o.ServerID.PID, o.UID)
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			for _, s := range byProc[p] {
				s.out.OpenFiles++
			}
		}
	}

	for _, s := range order {
		s.finish()
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := order[i], order[j]
		if a.out.User != b.out.User {
			return a.out.User < b.out.User
		}
		if a.out.Address != b.out.Address {
			return addrLess(a.out.Address, b.out.Address)
		}
		return a.key < b.key
	})
	list := make([]SMBSession, 0, len(order))
	for _, s := range order {
		list = append(list, s.out)
	}
	if truncSessions {
		notes = append(notes, fmt.Sprintf("Only the first %d SMB sessions are shown.", maxSessions))
	}
	if truncTcons || truncFiles {
		notes = append(notes, "There are more share connections or open files than diskyard reads, so some shares or open-file counts may be missing.")
	}
	return list, notes, nil
}

// fill takes the fields of one sessions entry.
func (s *session) fill(rs rawSession) {
	s.idField = string(rs.SessionID)
	s.proc = procKey(rs.ServerID.PID, rs.UID)
	user := clean(string(rs.Username))
	// smbstatus writes "-1" for a session that has not finished signing in.
	if user == "-1" {
		user = ""
	}
	addr := smbAddress(string(rs.Hostname), string(rs.RemoteMachine))
	name := clean(string(rs.RemoteMachine))
	// For SMB2 and later Samba fills remote_machine with the address; only
	// a real name is worth showing.
	if normalizeAddr(name) != "" || name == addr {
		name = ""
	}
	s.out = SMBSession{
		User:       user,
		Address:    addr,
		ClientName: name,
		Protocol:   clean(string(rs.Dialect)),
		Shares:     []SMBShare{},
	}
	s.encDeg = string(rs.Encryption.Degree)
	s.signDeg = string(rs.Signing.Degree)
}

// finish fills in the shares and the encrypted and signed flags. A session
// is encrypted when Samba says "full", or says "partial" and every share it
// has connected is fully encrypted (as with "smb encrypt = required" on the
// shares only). Signing is decided the same way.
func (s *session) finish() {
	names := make([]string, 0, len(s.shares))
	for n := range s.shares {
		names = append(names, n)
	}
	sort.Strings(names)
	allEnc, allSign := len(names) > 0, len(names) > 0
	for _, n := range names {
		sh := s.shares[n]
		s.out.Shares = append(s.out.Shares, SMBShare{Name: n, Since: sh.sinceStr})
		allEnc = allEnc && sh.encFull
		allSign = allSign && sh.signFull
	}
	s.out.Encrypted = s.encDeg == "full" || (s.encDeg == "partial" && allEnc)
	s.out.Signed = s.signDeg == "full" || (s.signDeg == "partial" && allSign)
}

// procKey joins a server process id and a uid. Samba runs one smbd process
// per client connection, so an open file belongs to the session with the
// same process and user.
func procKey(pid, uid flexString) string {
	if pid == "" || uid == "" {
		return ""
	}
	return string(pid) + "/" + string(uid)
}

// smbAddress reads the client address from Samba's socket address string,
// "ipv4:192.0.2.10:51234" or "ipv6:2001:db8::10:51234" (no brackets), and
// falls back to remote_machine when that is an address.
func smbAddress(hostname, remote string) string {
	for _, p := range []string{"ipv4:", "ipv6:"} {
		rest, ok := strings.CutPrefix(hostname, p)
		if !ok {
			continue
		}
		if i := strings.LastIndexByte(rest, ':'); i > 0 {
			if a := normalizeAddr(rest[:i]); a != "" {
				return a
			}
		}
		if a := normalizeAddr(rest); a != "" {
			return a
		}
	}
	if ap, err := netip.ParseAddrPort(hostname); err == nil {
		return clean(ap.Addr().Unmap().String())
	}
	if a := normalizeAddr(hostname); a != "" {
		return a
	}
	if a := normalizeAddr(remote); a != "" {
		return a
	}
	return clean(hostname)
}

// Samba has printed times both as RFC 3339 and with a "+0100" offset.
var timeLayouts = []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999-0700"}

// parseTime returns t and t as RFC 3339 (whole seconds, Samba's offset), or
// a zero time and "" when s cannot be read.
func parseTime(s string) (time.Time, string) {
	for _, l := range timeLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t, t.Format(time.RFC3339)
		}
	}
	return time.Time{}, ""
}

func expectDelim(dec *json.Decoder, want json.Delim) error {
	tok, err := dec.Token()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("the output ends early")
		}
		return err
	}
	if d, ok := tok.(json.Delim); !ok || d != want {
		return fmt.Errorf("expected %q, found %v", want, tok)
	}
	return nil
}

// walkObject calls fn for each member of the JSON object that comes next. A
// null counts as an empty object; anything else is an error.
func walkObject(dec *json.Decoder, fn func(key string, raw json.RawMessage)) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok == nil {
		return nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return fmt.Errorf("expected an object, found %v", tok)
	}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return err
		}
		key, _ := kt.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		fn(key, raw)
	}
	return expectDelim(dec, '}')
}

// decodeEntry decodes one object entry into v. An entry that is not an
// object is skipped; a field of an unexpected type is left empty and the
// rest of the entry is kept.
func decodeEntry(raw json.RawMessage, v any) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return false
	}
	err := json.Unmarshal(raw, v)
	var typeErr *json.UnmarshalTypeError
	return err == nil || errors.As(err, &typeErr)
}
