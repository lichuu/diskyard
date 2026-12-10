package repl

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"diskyard/internal/fileutil"
	"diskyard/internal/model"
	"diskyard/internal/system"
)

// The fake host's replication (dev mode and the demo): the far servers,
// their host keys and copies, and this server's bookmarks are kept in a
// JSON file (FakeData); the share side comes from the fake volumes. Every
// command a run makes, ssh and the quoted far command included, is played
// here as the real tool would answer it, streams through the real Pipe,
// so the run's own code is what is driven: a first run, incrementals, a
// stop and a resume, a copy that has changed, a changed host key, a far
// server that cannot be reached.

// FakeData is the fake host's replication.json.
type FakeData struct {
	Servers []FakeServer `json:"servers"`
	// Bookmarks are this server's ZFS bookmarks.
	Bookmarks []FakeBookmark `json:"bookmarks,omitempty"`
}

// FakeServer is a far server, or this server ("" host) for local copies.
type FakeServer struct {
	Host string `json:"host"`
	Port int    `json:"port,omitempty"`
	// HostKey is its host key, "TYPE BASE64".
	HostKey string `json:"hostKey,omitempty"`
	// Unreachable makes every connection fail as an unreachable host.
	Unreachable bool `json:"unreachable,omitempty"`
	// RefuseKey refuses diskyard's key (not installed there).
	RefuseKey bool `json:"refuseKey,omitempty"`
	// Rate is how many bytes a second a stream to it moves; 0 is 8 MiB.
	Rate     int64            `json:"rate,omitempty"`
	Datasets []FakeFarDataset `json:"datasets,omitempty"`
	Folders  []FakeFarFolder  `json:"folders,omitempty"`
}

// FakeFarDataset is a ZFS dataset on a far server.
type FakeFarDataset struct {
	Name        string        `json:"name"`
	Snapshots   []FakeFarSnap `json:"snapshots"`
	ResumeToken string        `json:"resumeToken,omitempty"`
	// Modified is set when it was written to since its newest snapshot.
	Modified bool `json:"modified,omitempty"`
}

// FakeFarSnap is a snapshot of a far dataset.
type FakeFarSnap struct {
	Name    string    `json:"name"`
	GUID    string    `json:"guid"`
	TXG     uint64    `json:"txg"`
	Created time.Time `json:"created"`
}

// FakeFarFolder is a Btrfs subvolume on a far server that copies are
// received into.
type FakeFarFolder struct {
	Path       string          `json:"path"`
	Subvolumes []FakeFarSubvol `json:"subvolumes"`
}

// FakeFarSubvol is a subvolume in a far folder.
type FakeFarSubvol struct {
	Name         string `json:"name"`
	UUID         string `json:"uuid"`
	ReceivedUUID string `json:"receivedUuid"`
	ReadOnly     bool   `json:"readOnly"`
}

// FakeBookmark is a ZFS bookmark on this server.
type FakeBookmark struct {
	Dataset string    `json:"dataset"`
	Name    string    `json:"name"`
	GUID    string    `json:"guid"`
	TXG     uint64    `json:"txg"`
	Created time.Time `json:"created"`
}

// FakeExec plays the replication's commands on the fake host.
type FakeExec struct {
	// File is replication.json.
	File    string
	Volumes *system.FakeVolumes
	Keys    Keys
}

var fakeLocks sync.Map

// lock serialises every FakeExec of one file, since the web service and
// the runs make their own.
func (f *FakeExec) lock() func() {
	m, _ := fakeLocks.LoadOrStore(f.File, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// ReadFakeData reads replication.json; empty when there is none.
func ReadFakeData(file string) (FakeData, error) {
	var d FakeData
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return d, nil
	}
	if err != nil {
		return d, err
	}
	if err := json.Unmarshal(data, &d); err != nil {
		return d, fmt.Errorf("the fake host's replication.json is damaged: %w", err)
	}
	return d, nil
}

// WriteFakeData replaces replication.json.
func WriteFakeData(file string, d FakeData) error {
	data, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	return fileutil.WriteAtomic(file, append(data, '\n'), 0o600)
}

func (f *FakeExec) change(do func(d *FakeData) error) error {
	unlock := f.lock()
	defer unlock()
	d, err := ReadFakeData(f.File)
	if err != nil {
		return err
	}
	if err := do(&d); err != nil {
		return err
	}
	return WriteFakeData(f.File, d)
}

func (f *FakeExec) read() (FakeData, error) {
	unlock := f.lock()
	defer unlock()
	return ReadFakeData(f.File)
}

// FakeGUID is the guid the fake host gives a snapshot.
func FakeGUID(full string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(full))
	return strconv.FormatUint(h.Sum64()>>1, 10)
}

// FakeUUID is the uuid the fake host gives a Btrfs snapshot.
func FakeUUID(path string) string {
	s := sha256.Sum256([]byte(path))
	return fmt.Sprintf("%x-%x-%x-%x-%x", s[0:4], s[4:6], s[6:8], s[8:10], s[10:16])
}

// FakeHostKey is a well-formed ed25519 host key made from seed.
func FakeHostKey(seed string) string {
	sum := sha256.Sum256([]byte("diskyard fake host key " + seed))
	blob := sshString([]byte("ssh-ed25519"))
	blob = append(blob, sshString(sum[:])...)
	return "ssh-ed25519 " + base64.StdEncoding.EncodeToString(blob)
}

func sshString(b []byte) []byte {
	out := make([]byte, 4, 4+len(b))
	binary.BigEndian.PutUint32(out, uint32(len(b)))
	return append(out, b...)
}

func res(code int, stdout, stderr string) (Out, error) {
	return Out{Code: code, Stdout: stdout, Stderr: stderr}, nil
}

// Output plays one command.
func (f *FakeExec) Output(ctx context.Context, c Cmd, _ time.Duration) (Out, error) {
	if err := CheckCommand(c, f.Keys); err != nil {
		return Out{Code: -1}, err
	}
	if err := ctx.Err(); err != nil {
		return Out{Code: -1}, fmt.Errorf("%s was stopped", c.Tool)
	}
	a := c.Args
	switch c.Tool {
	case "ssh-keygen":
		return f.keygen()
	case "ssh-keyscan":
		host, port := a[7], a[5]
		p, _ := strconv.Atoi(port)
		if err := f.meet(host, p); err != nil {
			return Out{}, err
		}
		d, err := f.read()
		if err != nil {
			return Out{}, err
		}
		s := d.server(host, p)
		if s == nil || s.Unreachable || s.HostKey == "" {
			return res(1, "", "")
		}
		return res(0, Pattern(host, p)+" "+s.HostKey+"\n", "# "+host+":"+port+" SSH-2.0-OpenSSH_9.6 fake\n")
	case "ssh":
		srv, argv, out, ok := f.ssh(a)
		if !ok {
			return out, nil
		}
		return f.far(srv, argv[2:])
	}
	// This server: the share's side, or a copy kept here.
	switch {
	case c.Tool == "zfs" && a[0] == "list" && a[3] == zfsSourceProps:
		return f.sourceDataset(a[4])
	case c.Tool == "zfs" && a[0] == "list" && a[3] == "snapshot,bookmark":
		return f.sourceList(a[8])
	case c.Tool == "zfs" && a[0] == "send":
		h, err := f.header(c)
		if err != nil {
			return res(1, "", err.Error())
		}
		return res(0, fmt.Sprintf("full\t%s\nsize\t%d\n", h.Name, h.Size-h.Offset), "")
	case c.Tool == "zfs" && a[0] == "bookmark":
		return f.bookmark(a[1])
	case c.Tool == "zfs" && a[0] == "destroy" && strings.Contains(a[1], "#"):
		return f.destroyBookmark(a[1])
	case c.Tool == "btrfs" && a[0] == "subvolume" && a[1] == "show" && strings.Contains(a[2], "/"+model.BtrfsSnapDir+"/"):
		if out, ok, err := f.sourceShow(a[2]); ok || err != nil {
			return out, err
		}
	}
	return f.far("", append([]string{c.Tool}, a...))
}

// meet makes a far server the fake world has not seen yet, with a host
// key of its own and nothing on it, so a new target can be tried out in
// dev mode and the demo. Servers already there, unreachable ones too,
// are left as they are.
func (f *FakeExec) meet(host string, port int) error {
	if host == "" {
		return nil
	}
	return f.change(func(d *FakeData) error {
		// A server written without a host key (a seed) gets one too.
		if s := d.server(host, port); s == nil {
			d.Servers = append(d.Servers, FakeServer{Host: host, Port: port, HostKey: FakeHostKey(Pattern(host, port))})
		} else if s.HostKey == "" && !s.Unreachable {
			s.HostKey = FakeHostKey(Pattern(host, port))
		}
		return nil
	})
}

func (d *FakeData) server(host string, port int) *FakeServer {
	if port == 0 {
		port = 22
	}
	for i := range d.Servers {
		s := &d.Servers[i]
		sp := s.Port
		if sp == 0 {
			sp = 22
		}
		if strings.EqualFold(s.Host, host) && (host == "" || sp == port) {
			return s
		}
	}
	return nil
}

// ssh plays ssh's own part: reaching the server, its host key, diskyard's
// key. ok is false when ssh failed (out is its exit 255).
func (f *FakeExec) ssh(a []string) (srv string, argv []string, out Out, ok bool) {
	r := a[len(SSHOptions(f.Keys)):]
	port, _ := strconv.Atoi(r[1])
	user, host, command := r[3], r[5], r[6]
	d, err := f.read()
	if err != nil {
		return "", nil, Out{Code: 255, Stderr: err.Error()}, false
	}
	s := d.server(host, port)
	if s == nil || s.Unreachable {
		return "", nil, Out{Code: 255, Stderr: fmt.Sprintf("ssh: connect to host %s port %d: No route to host", host, port)}, false
	}
	trusted, err := Trusted(f.Keys, host, port)
	if err != nil {
		return "", nil, Out{Code: 255, Stderr: err.Error()}, false
	}
	if len(trusted) == 0 {
		return "", nil, Out{Code: 255, Stderr: fmt.Sprintf("No ED25519 host key is known for %s and you have requested strict checking.\nHost key verification failed.", Pattern(host, port))}, false
	}
	match := false
	for _, k := range trusted {
		if k.Type+" "+k.Key == s.HostKey {
			match = true
		}
	}
	if !match {
		return "", nil, Out{Code: 255, Stderr: "@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@\n@    WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!     @\n@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@\nIT IS POSSIBLE THAT SOMEONE IS DOING SOMETHING NASTY!\nHost key for " + Pattern(host, port) + " has changed and you have requested strict checking.\nHost key verification failed."}, false
	}
	if _, err := os.Stat(f.Keys.Private()); err != nil || s.RefuseKey {
		return "", nil, Out{Code: 255, Stderr: user + "@" + host + ": Permission denied (publickey)."}, false
	}
	argv, err = ShellSplit(command)
	if err != nil || len(argv) < 3 || argv[0] != "env" || argv[1] != FarPath {
		return "", nil, Out{Code: 127, Stderr: "sh: 1: syntax error"}, false
	}
	return host, argv, Out{}, true
}

// far plays a copy-side command on a server ("" is this one).
func (f *FakeExec) far(host string, argv []string) (Out, error) {
	if len(argv) == 2 && argv[1] == "version" {
		if argv[0] == "zfs" {
			return res(0, "zfs-2.2.2-1\nzfs-kmod-2.2.2-1\n", "")
		}
		return res(0, "btrfs-progs v6.6.3\n", "")
	}
	if err := CheckFar(argv); err != nil {
		return res(1, "", err.Error())
	}
	var out Out
	err := f.change(func(d *FakeData) error {
		s := d.server(host, 0)
		if s == nil {
			if host != "" {
				return errors.New("no such fake server")
			}
			d.Servers = append(d.Servers, FakeServer{})
			s = &d.Servers[len(d.Servers)-1]
		}
		out = s.run(argv)
		return nil
	})
	return out, err
}

func (s *FakeServer) dataset(name string) *FakeFarDataset {
	for i := range s.Datasets {
		if s.Datasets[i].Name == name {
			return &s.Datasets[i]
		}
	}
	return nil
}

func (s *FakeServer) folder(path string) *FakeFarFolder {
	for i := range s.Folders {
		if s.Folders[i].Path == path {
			return &s.Folders[i]
		}
	}
	return nil
}

func (s *FakeServer) subvol(path string) (*FakeFarFolder, int) {
	fo := s.folder(filepath.Dir(path))
	if fo == nil {
		return nil, -1
	}
	for i, sv := range fo.Subvolumes {
		if sv.Name == filepath.Base(path) {
			return fo, i
		}
	}
	return fo, -1
}

func noDataset(name string) Out {
	return Out{Code: 1, Stderr: fmt.Sprintf("cannot open '%s': dataset does not exist", name)}
}

func noPath(p string) Out {
	return Out{Code: 1, Stderr: fmt.Sprintf("ERROR: cannot find real path for '%s': No such file or directory", p)}
}

func (s *FakeServer) run(argv []string) Out {
	a := argv[1:]
	switch argv[0] {
	case "zfs":
		switch {
		case a[0] == "list" && a[3] == zfsProbeProps:
			ds := s.dataset(a[4])
			if ds == nil {
				return noDataset(a[4])
			}
			tok := ds.ResumeToken
			if tok == "" {
				tok = "-"
			}
			return Out{Stdout: ds.Name + "\t" + tok + "\n"}
		case a[0] == "list":
			ds := s.dataset(a[8])
			if ds == nil {
				return noDataset(a[8])
			}
			var b strings.Builder
			for _, sn := range ds.Snapshots {
				fmt.Fprintf(&b, "%s@%s\t%s\t%d\t%d\n", ds.Name, sn.Name, sn.GUID, sn.TXG, sn.Created.Unix())
			}
			return Out{Stdout: b.String()}
		case a[0] == "receive" && a[1] == "-A":
			ds := s.dataset(a[2])
			if ds == nil || ds.ResumeToken == "" {
				return Out{Code: 1, Stderr: fmt.Sprintf("'%s' does not have any resumable receive state to abort", a[2])}
			}
			ds.ResumeToken = ""
			if len(ds.Snapshots) == 0 {
				s.removeDataset(ds.Name)
			}
			return Out{}
		case a[0] == "destroy":
			name, snapName, _ := strings.Cut(a[1], "@")
			ds := s.dataset(name)
			if ds == nil {
				return noDataset(name)
			}
			for i, sn := range ds.Snapshots {
				if sn.Name == snapName {
					ds.Snapshots = append(ds.Snapshots[:i], ds.Snapshots[i+1:]...)
					return Out{}
				}
			}
			return Out{Code: 1, Stderr: fmt.Sprintf("could not find any snapshots to destroy; check snapshot names.")}
		}
	case "btrfs":
		switch {
		case a[0] == "subvolume" && a[1] == "show":
			if fo := s.folder(a[2]); fo != nil {
				return Out{Stdout: fmt.Sprintf("%s\n\tName: \t\t\t%s\n\tUUID: \t\t\t%s\n\tReceived UUID: \t\t-\n\tFlags: \t\t\t-\n", a[2], filepath.Base(a[2]), FakeUUID("folder "+a[2]))}
			}
			fo, i := s.subvol(a[2])
			if fo == nil || i < 0 {
				return noPath(a[2])
			}
			sv := fo.Subvolumes[i]
			flags, ru := "-", sv.ReceivedUUID
			if sv.ReadOnly {
				flags = "readonly"
			}
			if ru == "" {
				ru = "-"
			}
			return Out{Stdout: fmt.Sprintf("%s\n\tName: \t\t\t%s\n\tUUID: \t\t\t%s\n\tReceived UUID: \t\t%s\n\tFlags: \t\t\t%s\n", a[2], sv.Name, sv.UUID, ru, flags)}
		case a[0] == "subvolume" && a[1] == "delete":
			fo, i := s.subvol(a[2])
			if fo == nil || i < 0 {
				return noPath(a[2])
			}
			fo.Subvolumes = append(fo.Subvolumes[:i], fo.Subvolumes[i+1:]...)
			return Out{Stdout: "Delete subvolume '" + a[2] + "'\n"}
		}
	}
	return Out{Code: 2, Stderr: "fake: not played: " + strings.Join(argv, " ")}
}

func (s *FakeServer) removeDataset(name string) {
	for i := range s.Datasets {
		if s.Datasets[i].Name == name {
			s.Datasets = append(s.Datasets[:i], s.Datasets[i+1:]...)
			return
		}
	}
}

func (f *FakeExec) keygen() (Out, error) {
	if err := os.MkdirAll(f.Keys.Dir, 0o700); err != nil {
		return Out{}, err
	}
	pub := FakeHostKey("diskyard key " + time.Now().String())
	priv := "-----BEGIN OPENSSH PRIVATE KEY-----\n(the fake host's key: nothing secret)\n-----END OPENSSH PRIVATE KEY-----\n"
	if err := fileutil.WriteAtomic(f.Keys.Private(), []byte(priv), 0o600); err != nil {
		return Out{}, err
	}
	if err := fileutil.WriteAtomic(f.Keys.Public(), []byte(pub+" "+KeyComment+"\n"), 0o644); err != nil {
		return Out{}, err
	}
	return res(0, "", "")
}

// sourceDataset answers zfs list -o name,encryption for a share's dataset.
func (f *FakeExec) sourceDataset(ds string) (Out, error) {
	v, err := f.Volumes.Data()
	if err != nil {
		return Out{}, err
	}
	for _, d := range v.Datasets {
		if d.Name == ds {
			return res(0, ds+"\toff\n", "")
		}
	}
	return res(1, "", fmt.Sprintf("cannot open '%s': dataset does not exist", ds))
}

func (f *FakeExec) sourceList(ds string) (Out, error) {
	v, err := f.Volumes.Data()
	if err != nil {
		return Out{}, err
	}
	d, err := f.read()
	if err != nil {
		return Out{}, err
	}
	for _, x := range v.Datasets {
		if x.Name != ds {
			continue
		}
		var b strings.Builder
		for _, s := range x.Snapshots {
			fmt.Fprintf(&b, "%s@%s\t%s\t%d\t%d\n", ds, s.Name, FakeGUID(ds+"@"+s.Name), s.Created.Unix(), s.Created.Unix())
		}
		for _, bm := range d.Bookmarks {
			if bm.Dataset == ds {
				fmt.Fprintf(&b, "%s#%s\t%s\t%d\t%d\n", ds, bm.Name, bm.GUID, bm.TXG, bm.Created.Unix())
			}
		}
		return res(0, b.String(), "")
	}
	return res(1, "", fmt.Sprintf("cannot open '%s': dataset does not exist", ds))
}

// sourceSnap finds a share's snapshot on the fake volumes.
func (f *FakeExec) sourceSnap(ds, name string) (system.FakeSnapshot, bool, error) {
	v, err := f.Volumes.Data()
	if err != nil {
		return system.FakeSnapshot{}, false, err
	}
	for _, x := range v.Datasets {
		if x.Name == ds {
			for _, s := range x.Snapshots {
				if s.Name == name {
					return s, true, nil
				}
			}
		}
	}
	return system.FakeSnapshot{}, false, nil
}

func (f *FakeExec) bookmark(snapFull string) (Out, error) {
	ds, name, _ := strings.Cut(snapFull, "@")
	s, ok, err := f.sourceSnap(ds, name)
	if err != nil {
		return Out{}, err
	}
	if !ok {
		return res(1, "", fmt.Sprintf("cannot create bookmark: snapshot '%s' does not exist", snapFull))
	}
	var out Out
	err = f.change(func(d *FakeData) error {
		for _, b := range d.Bookmarks {
			if b.Dataset == ds && b.Name == name {
				out = Out{Code: 1, Stderr: fmt.Sprintf("cannot create bookmark '%s#%s': bookmark exists", ds, name)}
				return nil
			}
		}
		d.Bookmarks = append(d.Bookmarks, FakeBookmark{Dataset: ds, Name: name, GUID: FakeGUID(snapFull), TXG: uint64(s.Created.Unix()), Created: s.Created})
		return nil
	})
	return out, err
}

func (f *FakeExec) destroyBookmark(full string) (Out, error) {
	ds, name, _ := strings.Cut(full, "#")
	var out Out
	err := f.change(func(d *FakeData) error {
		for i, b := range d.Bookmarks {
			if b.Dataset == ds && b.Name == name {
				d.Bookmarks = append(d.Bookmarks[:i], d.Bookmarks[i+1:]...)
				return nil
			}
		}
		out = Out{Code: 1, Stderr: fmt.Sprintf("could not find bookmark '%s'", full)}
		return nil
	})
	return out, err
}

// sourceShow answers btrfs subvolume show for a share's snapshot; ok is
// false when path is not one.
func (f *FakeExec) sourceShow(path string) (Out, bool, error) {
	v, err := f.Volumes.Data()
	if err != nil {
		return Out{}, false, err
	}
	dir, name := filepath.Split(path)
	share := strings.TrimSuffix(dir, "/"+model.BtrfsSnapDir+"/")
	for _, sv := range v.Subvolumes {
		if sv.Path != share {
			continue
		}
		for _, s := range sv.Snapshots {
			if s.Name == name {
				return Out{Stdout: fmt.Sprintf("%s\n\tName: \t\t\t%s\n\tUUID: \t\t\t%s\n\tParent UUID: \t\t%s\n\tReceived UUID: \t\t-\n\tFlags: \t\t\treadonly\n", path, name, FakeUUID(path), FakeUUID(share))}, true, nil
			}
		}
		return noPath(path), true, nil
	}
	return Out{}, false, nil
}

// --- streams ---

// streamHeader is the fake stream's first line.
type streamHeader struct {
	Kind    string    `json:"kind"`
	Source  string    `json:"source"`
	Name    string    `json:"name"`
	ID      string    `json:"id"`
	TXG     uint64    `json:"txg"`
	Created time.Time `json:"created"`
	// Base is the id the incremental starts from; "" for a full stream.
	Base   string `json:"base"`
	Size   int64  `json:"size"`
	Offset int64  `json:"offset"`
}

// Fake stream sizes: what a first full stream and an incremental move,
// and how fast; tests make them smaller.
var (
	fakeFullSize int64 = 24 << 20
	fakeIncrSize int64 = 6 << 20
	fakeRate     int64 = 8 << 20
)

func (f *FakeExec) header(c Cmd) (streamHeader, error) {
	a := c.Args
	if c.Tool == "btrfs" {
		snapPath := a[len(a)-1]
		h := streamHeader{Kind: "btrfs", Source: snapPath, Name: filepath.Base(snapPath), ID: FakeUUID(snapPath), Size: fakeFullSize}
		if len(a) == 5 {
			h.Base, h.Size = FakeUUID(a[3]), fakeIncrSize
		}
		if _, ok, err := f.sourceShow(snapPath); err != nil || !ok {
			return h, fmt.Errorf("ERROR: cannot open %s: No such file or directory", snapPath)
		}
		return h, nil
	}
	if a[len(a)-2] == "-t" {
		tok := strings.TrimPrefix(a[len(a)-1], "fake-")
		data, err := base64.RawURLEncoding.DecodeString(tok)
		var h streamHeader
		if err == nil {
			err = json.Unmarshal(data, &h)
		}
		if err != nil {
			return h, errors.New("cannot resume send: 'resume token' is corrupt")
		}
		ds, name, _ := strings.Cut(h.Source, "@")
		if _, ok, _ := f.sourceSnap(ds, name); !ok {
			return h, fmt.Errorf("cannot resume send: '%s' used in the initial send no longer exists", h.Source)
		}
		return h, nil
	}
	snapFull := a[len(a)-1]
	ds, name, _ := strings.Cut(snapFull, "@")
	s, ok, err := f.sourceSnap(ds, name)
	if err != nil {
		return streamHeader{}, err
	}
	if !ok {
		return streamHeader{}, fmt.Errorf("cannot open '%s': dataset does not exist", snapFull)
	}
	h := streamHeader{Kind: "zfs", Source: snapFull, Name: name, ID: FakeGUID(snapFull), TXG: uint64(s.Created.Unix()), Created: s.Created, Size: fakeFullSize}
	for i, x := range a {
		if x == "-i" {
			base := a[i+1]
			h.Size = fakeIncrSize
			if strings.Contains(base, "#") {
				d, err := f.read()
				if err != nil {
					return h, err
				}
				bds, bname, _ := strings.Cut(base, "#")
				found := false
				for _, b := range d.Bookmarks {
					if b.Dataset == bds && b.Name == bname {
						h.Base, found = b.GUID, true
					}
				}
				if !found {
					return h, fmt.Errorf("cannot open '%s': bookmark does not exist", base)
				}
			} else {
				bds, bname, _ := strings.Cut(base, "@")
				if _, ok, _ := f.sourceSnap(bds, bname); !ok {
					return h, fmt.Errorf("cannot open '%s': dataset does not exist", base)
				}
				h.Base = FakeGUID(base)
			}
		}
	}
	return h, nil
}

type fakeProc struct {
	out  io.ReadCloser
	in   io.WriteCloser
	done chan struct{}
	code int
	errs string
}

func (p *fakeProc) Stdout() io.ReadCloser { return p.out }
func (p *fakeProc) Stdin() io.WriteCloser { return p.in }
func (p *fakeProc) Wait() (int, string, error) {
	<-p.done
	return p.code, p.errs, nil
}

// Start plays one end of a pipe.
func (f *FakeExec) Start(ctx context.Context, c Cmd, side Side) (Proc, error) {
	if err := CheckCommand(c, f.Keys); err != nil {
		return nil, err
	}
	p := &fakeProc{done: make(chan struct{})}
	if side == Sender {
		pr, pw := io.Pipe()
		p.out = pr
		h, herr := f.header(c)
		rate := fakeRate
		go func() {
			defer close(p.done)
			if herr != nil {
				_ = pw.Close()
				p.code, p.errs = 1, herr.Error()
				return
			}
			line, _ := json.Marshal(h)
			if _, err := pw.Write(append(line, '\n')); err != nil {
				p.code, p.errs = 1, "warning: cannot send: Broken pipe"
				return
			}
			buf := make([]byte, 64<<10)
			start := time.Now()
			var n int64
			for left := h.Size - h.Offset; left > 0; {
				if ctx.Err() != nil {
					_ = pw.CloseWithError(ctx.Err())
					p.code = -1
					return
				}
				k := min(int64(len(buf)), left)
				if _, err := pw.Write(buf[:k]); err != nil {
					p.code, p.errs = 1, "warning: cannot send '"+h.Source+"': signal received"
					return
				}
				left -= k
				n += k
				if d := time.Until(start.Add(time.Duration(float64(n) / float64(rate) * float64(time.Second)))); d > 0 {
					time.Sleep(d)
				}
			}
			_ = pw.Close()
		}()
		return p, nil
	}
	host, argv, out, ok := "", append([]string{c.Tool}, c.Args...), Out{}, true
	if c.Tool == "ssh" {
		host, argv, out, ok = f.ssh(c.Args)
		if ok {
			argv = argv[2:]
		}
	}
	pr, pw := io.Pipe()
	p.in = pw
	go func() {
		defer close(p.done)
		defer func() { _ = pr.Close() }()
		if !ok {
			_, _ = io.Copy(io.Discard, pr)
			p.code, p.errs = out.Code, out.Stderr
			return
		}
		p.code, p.errs = f.receive(ctx, host, argv, pr)
	}()
	return p, nil
}

// receive plays zfs receive or btrfs receive on a server.
func (f *FakeExec) receive(ctx context.Context, host string, argv []string, r io.Reader) (int, string) {
	br := bufio.NewReader(r)
	line, err := br.ReadBytes('\n')
	if err != nil {
		return 1, "cannot receive: failed to read from stream"
	}
	var h streamHeader
	if err := json.Unmarshal(line, &h); err != nil {
		return 1, "cannot receive: invalid stream (bad magic number)"
	}
	target := argv[len(argv)-1]
	// Checks the real tools make when the stream begins.
	var refuse string
	rate := fakeRate
	if err := f.change(func(d *FakeData) error {
		s := d.server(host, 0)
		if s == nil {
			if host != "" {
				refuse = "no such server"
				return nil
			}
			d.Servers = append(d.Servers, FakeServer{})
			s = &d.Servers[len(d.Servers)-1]
		}
		if s.Rate > 0 {
			rate = s.Rate
		}
		refuse = s.begin(h, argv[0], target)
		return nil
	}); err != nil {
		return 1, err.Error()
	}
	if refuse != "" {
		_, _ = io.Copy(io.Discard, br)
		return 1, refuse
	}
	var got int64
	buf := make([]byte, 64<<10)
	start := time.Now()
	for {
		n, err := br.Read(buf)
		got += int64(n)
		if d := time.Until(start.Add(time.Duration(float64(got) / float64(rate) * float64(time.Second)))); d > 0 && n > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(d):
			}
		}
		if err != nil || ctx.Err() != nil {
			break
		}
	}
	complete := ctx.Err() == nil && h.Offset+got >= h.Size
	code, msg := 0, ""
	if !complete {
		code, msg = 1, "cannot receive incremental stream: checksum mismatch or incomplete stream.\nPartially received snapshot is saved.\nA resuming stream can be generated on the sending system by running:\n    zfs send -t <token>"
		if ctx.Err() != nil {
			code, msg = -1, ""
		}
		if h.Kind == "btrfs" {
			code, msg = 1, "ERROR: short read from stream"
			if ctx.Err() != nil {
				code, msg = -1, ""
			}
		}
	}
	if err := f.change(func(d *FakeData) error {
		s := d.server(host, 0)
		if s != nil {
			s.end(h, target, h.Offset+got, complete)
		}
		return nil
	}); err != nil {
		return 1, err.Error()
	}
	return code, msg
}

// begin checks a stream against the copy as the real receive does when
// it starts; "" lets it go on.
func (s *FakeServer) begin(h streamHeader, tool, target string) string {
	if tool == "btrfs" {
		fo := s.folder(target)
		if fo == nil {
			return fmt.Sprintf("ERROR: cannot open %s: No such file or directory", target)
		}
		for _, sv := range fo.Subvolumes {
			if sv.Name == h.Name {
				return fmt.Sprintf("ERROR: creating subvolume %s failed: File exists", h.Name)
			}
		}
		if h.Base != "" {
			found := false
			for _, sv := range fo.Subvolumes {
				if sv.ReceivedUUID == h.Base {
					found = true
				}
			}
			if !found {
				return "ERROR: cannot find parent subvolume"
			}
		}
		fo.Subvolumes = append(fo.Subvolumes, FakeFarSubvol{Name: h.Name, UUID: FakeUUID("received " + target + "/" + h.Name)})
		return ""
	}
	ds := s.dataset(target)
	if h.Offset > 0 {
		if ds == nil || ds.ResumeToken == "" {
			return "cannot receive resume stream: kernel modules must be upgraded to receive this stream."
		}
		return ""
	}
	if h.Base == "" {
		if ds != nil {
			return fmt.Sprintf("cannot receive new filesystem stream: destination '%s' exists\nmust specify -F to overwrite it", target)
		}
		parent := parentOf(target)
		if strings.Contains(parent, "/") && s.dataset(parent) == nil {
			return fmt.Sprintf("cannot open '%s': dataset does not exist\ncannot receive new filesystem stream: unable to restore to destination", parent)
		}
		return ""
	}
	if ds == nil {
		return fmt.Sprintf("cannot receive incremental stream: destination '%s' does not exist", target)
	}
	if ds.ResumeToken != "" {
		return fmt.Sprintf("cannot receive incremental stream: destination %s contains partially-complete state from \"zfs receive -s\".", target)
	}
	if ds.Modified {
		return fmt.Sprintf("cannot receive incremental stream: destination %s has been modified\nsince most recent snapshot", target)
	}
	if n := len(ds.Snapshots); n == 0 || ds.Snapshots[n-1].GUID != h.Base {
		return fmt.Sprintf("cannot receive incremental stream: most recent snapshot of %s does not\nmatch incremental source", target)
	}
	return ""
}

// end records what arrived: the snapshot when the stream is complete,
// else the partial state (a resume token on ZFS, a writable subvolume
// without a received uuid on Btrfs).
func (s *FakeServer) end(h streamHeader, target string, got int64, complete bool) {
	if h.Kind == "btrfs" {
		fo := s.folder(target)
		if fo == nil {
			return
		}
		for i := range fo.Subvolumes {
			if fo.Subvolumes[i].Name == h.Name && complete {
				fo.Subvolumes[i].ReceivedUUID, fo.Subvolumes[i].ReadOnly = h.ID, true
			}
		}
		return
	}
	ds := s.dataset(target)
	if ds == nil {
		s.Datasets = append(s.Datasets, FakeFarDataset{Name: target, Snapshots: []FakeFarSnap{}})
		ds = &s.Datasets[len(s.Datasets)-1]
	}
	if complete {
		ds.ResumeToken = ""
		ds.Snapshots = append(ds.Snapshots, FakeFarSnap{Name: h.Name, GUID: h.ID, TXG: h.TXG, Created: h.Created})
		return
	}
	h.Offset = got
	data, _ := json.Marshal(h)
	ds.ResumeToken = "fake-" + base64.RawURLEncoding.EncodeToString(data)
}
