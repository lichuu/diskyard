package system

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Cloud mirrors: a copy of one folder at a cloud provider, kept with
// rclone on a schedule (see DESIGN.md, "Cloud mirrors"). The types live
// here, beside the config that holds them; internal/mirror runs them, in
// diskyard-mirror@.service, never in the web service.
//
// Everything that reaches rclone's command line or environment is checked
// here: the mirror's name, its source folder, its destination REMOTE:path,
// the excludes, the limits, and the names and values of the RCLONE_CONFIG_*
// variables that define a remote set on the page. CheckRcloneArgs then
// accepts only the argument lists this file builds, so nothing else can be
// run with rclone however it was asked for.

// MirrorConfig is one entry of "mirrors" in the config file, or of the
// "mirrors" section of the page's settings.json (the same shape).
type MirrorConfig struct {
	Name string `json:"name"`
	// Source is the folder copied: a share's folder or one inside it.
	Source string `json:"source"`
	// Destination is REMOTE:path, the remote being one in root's rclone
	// config or one set on the page.
	Destination string `json:"destination"`
	// Mode is copy (rclone copy: adds and updates, never deletes) or
	// mirror (rclone sync: the destination is made to match). Empty is
	// copy.
	Mode     string      `json:"mode,omitempty"`
	Schedule JobSchedule `json:"schedule"`
	// MaxDelete is rclone sync's --max-delete, mirror mode only; nil is
	// the default, 1000.
	MaxDelete *int `json:"max_delete,omitempty"`
	// LimitUploadKiB is rclone's --bwlimit in KiB/s; 0 is none.
	LimitUploadKiB int      `json:"limit_upload_kib,omitempty"`
	Excludes       []string `json:"excludes,omitempty"`
	// EnvFile and Heartbeat: where each run reports, as a backup job's
	// heartbeat (config file only). Of the env file's variables, rclone is
	// given the RCLONE_CONFIG_<REMOTE>_<KEY> ones that RcloneEnvOK allows
	// (any other RCLONE_ variable is an error); the rest are the
	// heartbeat's.
	EnvFile   string        `json:"env_file,omitempty"`
	Heartbeat *JobHeartbeat `json:"heartbeat,omitempty"`
}

// Mirror modes.
const (
	MirrorCopy   = "copy"
	MirrorMirror = "mirror"
)

// DefaultMaxDelete is how many files a mirror-mode run may delete at the
// destination unless the mirror says otherwise.
const DefaultMaxDelete = 1000

// Limits.
const (
	maxMirrors        = 64
	MaxMaxDelete      = 1000000
	maxMirrorExcludes = 256
	maxExcludeLen     = 1024
	maxDestinationLen = 1024
	maxSourceLen      = 4096
	maxBwlimitKiB     = 1 << 30
)

// EffectiveMode is the mirror's mode with the default filled in.
func (m MirrorConfig) EffectiveMode() string {
	if m.Mode == "" {
		return MirrorCopy
	}
	return m.Mode
}

// MaxDeletes is the mirror's --max-delete: the setting, or the default.
func (m MirrorConfig) MaxDeletes() int {
	if m.MaxDelete != nil {
		return *m.MaxDelete
	}
	return DefaultMaxDelete
}

var (
	// rcloneRemoteRe is a remote name diskyard accepts: letters, digits,
	// underscore and dash, never starting with a dash (rclone would read
	// it as a flag), never with a dot, space, comma or colon (an rclone
	// connection string or option form).
	rcloneRemoteRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]{0,63}$`)
	// pageRemoteRe is the name of a remote set on the page. rclone reads it
	// from RCLONE_CONFIG_<NAME>_*, so it must make a variable name:
	// letters, digits and underscores, starting with a letter.
	pageRemoteRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,31}$`)
	// regionRe is an S3 region.
	regionRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
)

// ValidRemoteName reports whether n may name an rclone remote in a
// destination.
func ValidRemoteName(n string) bool { return rcloneRemoteRe.MatchString(n) }

// ValidPageRemoteName reports whether n may name a remote set on the page.
func ValidPageRemoteName(n string) bool { return pageRemoteRe.MatchString(n) }

// ValidMirrorName is the rule for a mirror's name: the backup name rule,
// less remotes.json, the file beside the mirrors' state folders.
func ValidMirrorName(n string) bool {
	return backupNameRe.MatchString(n) && !strings.EqualFold(n, "remotes.json")
}

// hasControl reports whether s holds a control character, a line or
// paragraph separator, or invalid UTF-8.
func hasControl(s string) bool {
	for _, r := range s {
		if r == unicode.ReplacementChar || unicode.IsControl(r) || r == ' ' || r == ' ' {
			return true
		}
	}
	return false
}

// ParseDestination splits REMOTE:path and checks both parts: the remote by
// ValidRemoteName, the path as a clean relative path (no leading / or -, no
// . or .. element, no empty element, no colon, backslash or control
// character), so rclone reads it as nothing but a path in that remote.
func ParseDestination(d string) (remote, path string, err error) {
	if len(d) > maxDestinationLen {
		return "", "", fmt.Errorf("the destination is longer than %d characters", maxDestinationLen)
	}
	if hasControl(d) {
		return "", "", errors.New("the destination holds a control character")
	}
	remote, path, ok := strings.Cut(d, ":")
	if !ok || remote == "" {
		return "", "", fmt.Errorf("the destination must be REMOTE:path, such as b2:my-bucket/photos, got %q", d)
	}
	if !ValidRemoteName(remote) {
		return "", "", fmt.Errorf("the remote %q must be letters, digits, underscores and dashes, not starting with a dash", remote)
	}
	if err := checkRemotePath(path); err != nil {
		return "", "", err
	}
	return remote, path, nil
}

func checkRemotePath(p string) error {
	switch {
	case p == "":
		return errors.New("the destination needs a path after the colon, such as a bucket and a folder in it")
	case strings.HasPrefix(p, "-"):
		return fmt.Errorf("the path %q must not start with a dash", p)
	case strings.HasPrefix(p, "/"):
		return fmt.Errorf("the path %q must not start with /: it is a path inside the remote", p)
	case strings.ContainsAny(p, ":\\"):
		return fmt.Errorf("the path %q must not hold a colon or a backslash", p)
	}
	for _, el := range strings.Split(p, "/") {
		switch {
		case el == "":
			return fmt.Errorf("the path %q has an empty part (a doubled or trailing /)", p)
		case el == "." || el == "..":
			return fmt.Errorf("the path %q must not hold . or ..", p)
		case strings.TrimSpace(el) != el:
			return fmt.Errorf("the path %q has a part that starts or ends with a space", p)
		}
	}
	return nil
}

// CheckMirrorSource checks the source folder's shape: a clean absolute path
// other than /, without a colon (rclone would read a path with one as a
// remote) or a control character. Whether it is inside a share is checked
// where the shares are known.
func CheckMirrorSource(p string) error {
	switch {
	case p == "" || !cleanAbs(p):
		return fmt.Errorf("the folder must be a clean absolute path, got %q", p)
	case p == "/":
		return errors.New("the folder cannot be /")
	case len(p) > maxSourceLen:
		return errors.New("the folder's path is too long")
	case strings.Contains(p, ":"):
		return fmt.Errorf("the folder %q holds a colon, which rclone would read as a remote; rename it to mirror it", p)
	case hasControl(p):
		return errors.New("the folder's path holds a control character")
	}
	return nil
}

// checkExclude checks one exclude pattern: it goes to rclone as one
// --exclude=PATTERN argument, so only its shape matters.
func checkExclude(e string) error {
	if e == "" || len(e) > maxExcludeLen || hasControl(e) {
		return errors.New("excludes must be non-empty patterns of at most 1024 characters without control characters")
	}
	return nil
}

// ValidateMirrors checks the list and its entries, as the config loads it
// and as the page saves one. Names are unique ignoring case.
func ValidateMirrors(list []MirrorConfig) error {
	if len(list) > maxMirrors {
		return fmt.Errorf("config: at most %d mirrors may be listed, got %d", maxMirrors, len(list))
	}
	seen := map[string]bool{}
	for i := range list {
		if err := list[i].validate(); err != nil {
			return err
		}
		key := strings.ToLower(list[i].Name)
		if seen[key] {
			return fmt.Errorf("config: mirror name %q is used more than once", list[i].Name)
		}
		seen[key] = true
	}
	return nil
}

func (m *MirrorConfig) validate() error {
	if !ValidMirrorName(m.Name) {
		return fmt.Errorf("config: mirror name %q must be 1-63 letters, digits, dot, dash or underscore, starting with a letter or digit, and not remotes.json", m.Name)
	}
	bad := func(format string, a ...any) error {
		return fmt.Errorf("config: mirror %q: %s", m.Name, fmt.Sprintf(format, a...))
	}
	if err := CheckMirrorSource(m.Source); err != nil {
		return bad("source: %v", err)
	}
	if _, _, err := ParseDestination(m.Destination); err != nil {
		return bad("destination: %v", err)
	}
	switch m.Mode {
	case "", MirrorCopy, MirrorMirror:
	default:
		return bad("mode must be copy or mirror, got %q", m.Mode)
	}
	if err := validSchedule(m.Schedule); err != nil {
		return bad("schedule: %v", err)
	}
	if m.MaxDelete != nil {
		if m.EffectiveMode() != MirrorMirror {
			return bad("max_delete applies to mode mirror only: a copy never deletes")
		}
		if *m.MaxDelete < 0 || *m.MaxDelete > MaxMaxDelete {
			return bad("max_delete must be 0 to %d, got %d", MaxMaxDelete, *m.MaxDelete)
		}
	}
	if m.LimitUploadKiB < 0 || m.LimitUploadKiB > maxBwlimitKiB {
		return bad("limit_upload_kib must be 0 to %d", maxBwlimitKiB)
	}
	if len(m.Excludes) > maxMirrorExcludes {
		return bad("at most %d excludes", maxMirrorExcludes)
	}
	for _, e := range m.Excludes {
		if err := checkExclude(e); err != nil {
			return bad("%v", err)
		}
	}
	if m.EnvFile != "" && !cleanAbs(m.EnvFile) {
		return bad("env_file must be a clean absolute path, got %q", m.EnvFile)
	}
	if h := m.Heartbeat; h != nil {
		if m.EnvFile == "" {
			return bad("heartbeat needs env_file, which holds its URL")
		}
		if h.VerifyEndpoint != "" || h.VerifyURLEnv != "" {
			return bad("heartbeat: a mirror has no verify run, so verify_endpoint and verify_url_env do not apply")
		}
		if err := validHeartbeat(h); err != nil {
			return bad("heartbeat: %v", err)
		}
	}
	return nil
}

// --- remotes set on the page ---

// MirrorRemote is a remote set on the page: Backblaze B2 or S3-compatible
// storage, defined to rclone only by RCLONE_CONFIG_<NAME>_* variables kept
// in a diskyard secrets env file. diskyard never writes an rclone config
// file. The fields here are the non-secret ones, shown on the page; the env
// file holds all of them, the keys included.
type MirrorRemote struct {
	Name string `json:"name"`
	// Kind is b2 or s3.
	Kind string `json:"kind"`
	// Provider, Endpoint and Region are for s3.
	Provider string `json:"provider,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
	Region   string `json:"region,omitempty"`
	// EnvFile is the secrets env file diskyard wrote.
	EnvFile string `json:"env_file"`
}

// Remote kinds set on the page.
const (
	RemoteB2 = "b2"
	RemoteS3 = "s3"
)

// S3Providers are the S3-compatible providers the page offers, as rclone
// names them (all present in rclone 1.60).
var S3Providers = []string{"AWS", "Cloudflare", "Wasabi", "Minio", "Ceph", "DigitalOcean", "Scaleway", "Other"}

// remoteKeys are the only rclone options a page remote sets, by kind.
var remoteKeys = map[string][]string{
	RemoteB2: {"TYPE", "ACCOUNT", "KEY"},
	RemoteS3: {"TYPE", "PROVIDER", "ENDPOINT", "REGION", "ACCESS_KEY_ID", "SECRET_ACCESS_KEY"},
}

// RemoteEnvName is the variable rclone reads option key (TYPE, ACCOUNT,
// ...) of the remote called name from.
func RemoteEnvName(name, key string) string {
	return "RCLONE_CONFIG_" + strings.ToUpper(name) + "_" + key
}

// RemoteEnvAllowed reports whether variable is one a page remote called
// name may set: RCLONE_CONFIG_<NAME>_<KEY> with KEY one of its kind's.
func RemoteEnvAllowed(name, kind, variable string) bool {
	for _, k := range remoteKeys[kind] {
		if variable == RemoteEnvName(name, k) {
			return true
		}
	}
	return false
}

// rcloneEnvRe is the shape of every variable diskyard ever gives rclone.
var rcloneEnvRe = regexp.MustCompile(`^RCLONE_CONFIG_[A-Z][A-Z0-9_]{0,31}_(TYPE|ACCOUNT|KEY|PROVIDER|ENDPOINT|REGION|ACCESS_KEY_ID|SECRET_ACCESS_KEY)$`)

// CheckEndpoint checks an S3 endpoint: https://host[:port], or a bare host
// (rclone then uses https), or plain http only to an IP address (a MinIO
// on this network). No user, path, query or fragment.
func CheckEndpoint(e string) error {
	if e == "" {
		return nil
	}
	rest := e
	plain := false
	switch {
	case strings.HasPrefix(rest, "https://"):
		rest = strings.TrimPrefix(rest, "https://")
	case strings.HasPrefix(rest, "http://"):
		rest, plain = strings.TrimPrefix(rest, "http://"), true
	}
	rest = strings.TrimSuffix(rest, "/")
	host, port := rest, ""
	if h, p, err := net.SplitHostPort(rest); err == nil {
		host, port = h, p
	}
	if port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return fmt.Errorf("the endpoint %q has a port that is not 1 to 65535", e)
		}
	}
	ip := net.ParseIP(host)
	switch {
	case ip == nil && !hostRe.MatchString(host):
		return fmt.Errorf("the endpoint must be https://host or host[:port], with no path, got %q", e)
	case plain && ip == nil:
		return fmt.Errorf("the endpoint %q uses plain http to a host name; use https, or an IP address for storage on this network", e)
	}
	return nil
}

// Validate checks a page remote's non-secret fields.
func (r MirrorRemote) Validate() error {
	if !ValidPageRemoteName(r.Name) {
		return fmt.Errorf("a remote's name must be 1-32 letters, digits and underscores, starting with a letter, got %q", r.Name)
	}
	switch r.Kind {
	case RemoteB2:
		if r.Provider != "" || r.Endpoint != "" || r.Region != "" {
			return errors.New("a B2 remote takes no provider, endpoint or region")
		}
	case RemoteS3:
		if !slices.Contains(S3Providers, r.Provider) {
			return fmt.Errorf("the provider must be one of %s, got %q", strings.Join(S3Providers, ", "), r.Provider)
		}
		if err := CheckEndpoint(r.Endpoint); err != nil {
			return err
		}
		if r.Provider != "AWS" && r.Endpoint == "" {
			return fmt.Errorf("%s storage needs its endpoint, the address its documentation gives for S3", r.Provider)
		}
		if r.Region != "" && r.Region != "auto" && !regionRe.MatchString(r.Region) {
			return fmt.Errorf("the region must be lower-case letters, digits and dashes, got %q", r.Region)
		}
	default:
		return fmt.Errorf("a remote set here is b2 or s3, got %q", r.Kind)
	}
	if r.EnvFile != "" && !cleanAbs(r.EnvFile) {
		return fmt.Errorf("env_file must be a clean absolute path, got %q", r.EnvFile)
	}
	return nil
}

// ValidateMirrorRemotes checks the page's remotes: each valid, names unique
// ignoring case (rclone's variable names are upper case).
func ValidateMirrorRemotes(list []MirrorRemote) error {
	if len(list) > maxMirrors {
		return fmt.Errorf("at most %d remotes may be set", maxMirrors)
	}
	seen := map[string]bool{}
	for _, r := range list {
		if err := r.Validate(); err != nil {
			return err
		}
		k := strings.ToUpper(r.Name)
		if seen[k] {
			return fmt.Errorf("remote name %q is used more than once", r.Name)
		}
		seen[k] = true
	}
	return nil
}

// RemoteEnv is the full set of variables that defines r to rclone, given its
// secrets by key (ACCOUNT, KEY, ACCESS_KEY_ID, SECRET_ACCESS_KEY).
func RemoteEnv(r MirrorRemote, secrets map[string]string) map[string]string {
	out := map[string]string{RemoteEnvName(r.Name, "TYPE"): r.Kind}
	put := func(key, v string) {
		if v != "" {
			out[RemoteEnvName(r.Name, key)] = v
		}
	}
	if r.Kind == RemoteS3 {
		put("PROVIDER", r.Provider)
		put("ENDPOINT", r.Endpoint)
		put("REGION", r.Region)
	}
	for k, v := range secrets {
		put(k, v)
	}
	return out
}

// --- rclone's command line ---

// RcloneRun is what one rclone copy or sync is asked to do.
type RcloneRun struct {
	// Mode is copy or mirror (rclone sync).
	Mode string
	// Source is the folder as rclone opens it; Destination is REMOTE:path.
	Source, Destination string
	DryRun              bool
	// Debug logs at DEBUG, so a dry run can tell an update from a new
	// file; a real run logs at INFO.
	Debug bool
	// MaxDelete is --max-delete for a sync; ignored for a copy.
	MaxDelete      int
	LimitUploadKiB int
	Excludes       []string
	// Config is --config, root's rclone config file when the config names
	// one; "" lets rclone find its own.
	Config string
}

// StatsEvery is how often rclone reports its progress.
const StatsEvery = "5s"

// RcloneArgs builds rclone's arguments for r, in a fixed order that
// CheckRcloneArgs reads back. Everything before "--" is a flag diskyard
// chose; the two paths come after it.
func RcloneArgs(r RcloneRun) []string {
	verb := "copy"
	if r.Mode == MirrorMirror {
		verb = "sync"
	}
	level := "INFO"
	if r.Debug {
		level = "DEBUG"
	}
	args := []string{verb, "--use-json-log", "--log-level", level, "--stats", StatsEvery, "--stats-log-level", "NOTICE"}
	if r.DryRun {
		args = append(args, "--dry-run")
	}
	// A dry run deletes nothing, but rclone counts its would-be deletions
	// against --max-delete and stops at the limit; a check must see them all.
	if r.Mode == MirrorMirror && !r.DryRun {
		args = append(args, "--max-delete", strconv.Itoa(r.MaxDelete))
	}
	if r.LimitUploadKiB > 0 {
		args = append(args, "--bwlimit", strconv.Itoa(r.LimitUploadKiB)+"K")
	}
	for _, e := range r.Excludes {
		args = append(args, "--exclude="+e)
	}
	if r.Config != "" {
		args = append(args, "--config", r.Config)
	}
	src := r.Source
	if !strings.HasSuffix(src, "/") {
		src += "/"
	}
	return append(args, "--", src, r.Destination)
}

// ListRemotesArgs lists the remotes of root's rclone config.
func ListRemotesArgs(config string) []string {
	if config != "" {
		return []string{"listremotes", "--config", config}
	}
	return []string{"listremotes"}
}

// VersionArgs asks rclone its version.
func VersionArgs() []string { return []string{"version"} }

// CheckRcloneArgs accepts only what RcloneArgs, ListRemotesArgs and
// VersionArgs build from values that pass this file's checks: it reads the
// arguments back into an RcloneRun, checks every value, builds them again
// and compares.
func CheckRcloneArgs(args []string) error {
	refuse := fmt.Errorf("refusing to run rclone with arguments %q", args)
	if len(args) == 0 {
		return refuse
	}
	switch args[0] {
	case "version":
		if !slices.Equal(args, VersionArgs()) {
			return refuse
		}
		return nil
	case "listremotes":
		cfg := ""
		if len(args) == 3 {
			cfg = args[2]
			if !cleanAbs(cfg) {
				return refuse
			}
		}
		if !slices.Equal(args, ListRemotesArgs(cfg)) {
			return refuse
		}
		return nil
	case "copy", "sync":
	default:
		return refuse
	}
	var r RcloneRun
	r.Mode = MirrorCopy
	if args[0] == "sync" {
		r.Mode = MirrorMirror
	}
	i := 1
	take := func() (string, bool) {
		if i >= len(args) {
			return "", false
		}
		i++
		return args[i-1], true
	}
	expect := func(want ...string) bool {
		for _, w := range want {
			if v, ok := take(); !ok || v != w {
				return false
			}
		}
		return true
	}
	if !expect("--use-json-log", "--log-level") {
		return refuse
	}
	switch lvl, _ := take(); lvl {
	case "INFO":
	case "DEBUG":
		r.Debug = true
	default:
		return refuse
	}
	if !expect("--stats", StatsEvery, "--stats-log-level", "NOTICE") {
		return refuse
	}
	for i < len(args) && args[i] != "--" {
		flag, _ := take()
		switch {
		case flag == "--dry-run":
			r.DryRun = true
		case flag == "--max-delete":
			v, _ := take()
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 || n > MaxMaxDelete || strconv.Itoa(n) != v {
				return refuse
			}
			r.MaxDelete = n
		case flag == "--bwlimit":
			v, _ := take()
			n, err := strconv.Atoi(strings.TrimSuffix(v, "K"))
			if err != nil || n < 1 || n > maxBwlimitKiB || strconv.Itoa(n)+"K" != v {
				return refuse
			}
			r.LimitUploadKiB = n
		case strings.HasPrefix(flag, "--exclude="):
			e := strings.TrimPrefix(flag, "--exclude=")
			if checkExclude(e) != nil {
				return refuse
			}
			r.Excludes = append(r.Excludes, e)
		case flag == "--config":
			v, _ := take()
			if !cleanAbs(v) {
				return refuse
			}
			r.Config = v
		default:
			return refuse
		}
	}
	if !expect("--") || len(args) != i+2 {
		return refuse
	}
	src, dst := args[i], args[i+1]
	if !strings.HasSuffix(src, "/") || CheckMirrorSource(strings.TrimSuffix(src, "/")) != nil {
		return refuse
	}
	if _, _, err := ParseDestination(dst); err != nil {
		return refuse
	}
	r.Source, r.Destination = strings.TrimSuffix(src, "/"), dst
	if !slices.Equal(args, RcloneArgs(r)) {
		return refuse
	}
	return nil
}

// RcloneEnvOK reports whether name is a variable diskyard may give rclone:
// RCLONE_CONFIG_<NAME>_<KEY> for the keys a B2 or S3 remote needs.
func RcloneEnvOK(name string) bool { return rcloneEnvRe.MatchString(name) }

// checkRcloneEnv refuses any variable but the RCLONE_CONFIG_<NAME>_<KEY>
// ones a page remote sets, so the environment cannot point rclone at
// another config, a password command or a library.
func checkRcloneEnv(env []string) error {
	for _, kv := range env {
		name, v, ok := strings.Cut(kv, "=")
		if !ok || !rcloneEnvRe.MatchString(name) || hasControl(v) {
			return fmt.Errorf("refusing to run rclone with environment variable %q", name)
		}
	}
	return nil
}

// rcloneTools is the one program cloud mirrors run, apart from allowedTools
// and jobTools: only "diskyard mirror" uses it, never the web service.
var rcloneTools = map[string]bool{"rclone": true}

// RclonePath is rclone's absolute path in the fixed tool directories, or ""
// when it is not installed.
func RclonePath() string { return findTool(rcloneTools, "rclone") }

// RcloneExec runs rclone the way JobExec runs a backup job's programs (no
// shell, its own session, a stop is SIGTERM then SIGKILL), but only with the
// arguments CheckRcloneArgs accepts and the environment checkRcloneEnv
// accepts.
type RcloneExec struct{}

// Run checks c, then runs it like JobExec.
func (RcloneExec) Run(ctx context.Context, c JobCommand) (int, error) {
	if c.Program != RclonePath() || c.Program == "" || filepath.Clean(c.Program) != c.Program {
		return -1, fmt.Errorf("refusing to run %q as rclone", c.Program)
	}
	if err := CheckRcloneArgs(c.Args); err != nil {
		return -1, err
	}
	if err := checkRcloneEnv(c.Env); err != nil {
		return -1, err
	}
	return JobExec{}.Run(ctx, c)
}

// RcloneInstalled reports whether rclone can be run: the real program, or
// the fake host's (fake/rclone-remotes.txt present).
func (s *System) RcloneInstalled() bool {
	if dev, ok := s.Runner.(*DevRunner); ok {
		return dev.rcloneInstalled()
	}
	return RclonePath() != ""
}

// Rclone runs rclone with args and env, line by line and without a time
// limit (a first mirror may take days), outside the web service: the real
// program, or on the fake host its fake (devrclone.go).
func (s *System) Rclone(ctx context.Context, args, env []string, stdout, stderr func(string)) (int, error) {
	if err := CheckRcloneArgs(args); err != nil {
		return -1, err
	}
	if err := checkRcloneEnv(env); err != nil {
		return -1, err
	}
	if dev, ok := s.Runner.(*DevRunner); ok {
		return dev.rclone(ctx, args, env, stdout, stderr)
	}
	p := RclonePath()
	if p == "" {
		return -1, errors.New("rclone is not installed on this server")
	}
	return RcloneExec{}.Run(ctx, JobCommand{Program: p, Args: args, Env: env, Stdout: stdout, Stderr: stderr})
}
