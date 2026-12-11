// Command diskyard manages SMB and NFS shares from a small web UI.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"diskyard/internal/app"
	"diskyard/internal/devidp"
	"diskyard/internal/history"
	"diskyard/internal/oidc"
	"diskyard/internal/render"
	"diskyard/internal/store"
	"diskyard/internal/system"
	"diskyard/internal/web"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const defaultConfig = "/etc/diskyard/config.json"

const usage = `usage: diskyard <command> [flags]

commands:
  serve                   run the web UI (--dev DIR: against a fake host in DIR)
  status [--json]         show services, the include line, drift and counts
  share list [--json]     list shares
  share show NAME         show one share (--json)
  share add NAME --path P add a share (flags below)
  share set NAME          change the given fields of a share (flags below)
  share rm NAME           remove a share (--disconnect closes its SMB sessions)
  share options [--json]  list the extra Samba options --option takes
  share clients NAME      show who has the share open over SMB (--json)
  share audit NAME        show the share's newest audit log lines (-n 50, --json)
  share time-machine [NAME]
                          check that Time Machine shares are announced to Macs (--json)
  import [NAME...]        import shares from smb.conf and /etc/exports (no NAME: dry run;
                          --accept-dropped imports despite dropped settings)
  service start smb|nfs   start and enable Samba or the NFS server
  schedule preview        list a schedule's next runs (--at HH:MM [--days mon,thu |
                          --day-of-month N] [--count 5])
  folder list [PATH]      list folders in PATH, or the share roots (--json)
  folder add PATH         create a folder (--group users, --mode 2775,
                          --as dataset|subvolume, --limit SIZE)
  folder set PATH         set one folder's group and mode (--group, --mode)
  folder perms PATH       show or change owner, group, modes and ACLs (--json):
                          --owner, --group, --owner-can|--group-can|--others-can rw|r|none,
                          --new-files-take-group yes|no, --grant NAME:rw|r|none,
                          --revoke NAME (@GROUP for a group), --default, --recursive
                          (can't be undone), --dry-run
                          modes: 0755 0775 2775 0750 0770 2770 1777
  volume list [--json]    list share folders: kind, used, limit, snapshots, schedule
  volume limit SHARE SIZE set or remove (none) a dataset or subvolume limit
  volume options PATH     show what a new folder at PATH can be made as
  volume do ID            run diskyard-volume@ID.service's work
  remote list [--json]    list remote folders mounted here and their state
  remote add FOLDER       mount --smb //SERVER/SHARE or --nfs SERVER:/EXPORT at FOLDER;
                          reads an SMB password from stdin ("remote help" for flags)
  remote set FOLDER       change a remote folder; the password is kept
  remote rm FOLDER        disconnect a remote folder and remove its units
  remote check [FOLDER]   check remote folders; exits 1 if any is disconnected
  remote connect FOLDER   reconnect a remote folder now
  remote do ID            run diskyard-remote@ID.service's work
  snapshot list SHARE     list a share's snapshots, newest first (--json)
  snapshot take SHARE     take a snapshot now
  snapshot rm SHARE NAME  delete a snapshot
  snapshot history SHARE  show the last 50 scheduled runs (--json)
  snapshot log SHARE      show the end of the latest run's log
  snapshot run SHARE      run diskyard-snapshot@SHARE.service's work (as root)
  snapshot ls SHARE SNAPSHOT [PATH]
                          list a folder in a snapshot (--json)
  snapshot restore SHARE SNAPSHOT PATH
                          restore a file or folder beside the current one, never over it
                          (-- before a PATH starting with a dash)
  snapshot restore-run SHARE
                          run diskyard-restore@SHARE.service's work (as root)
  replicate list          list replications and how far behind each is (--json)
  replicate show SHARE    show a replication, its problems and last runs (--json)
  replicate run SHARE     start a run through diskyard-replicate@SHARE.service
  replicate stop SHARE    stop the current run; the next run resumes it
  replicate log SHARE     show the end of the latest run's log
  replicate key           print the public SSH key, creating it if needed
  replicate trust HOST    show a server's host keys (--port N); trust one with
                          --fingerprint SHA256:...
  replicate remove SHARE  stop replicating a share; the copy stays
  replicate run-unit SHARE
                          run diskyard-replicate@SHARE.service's work (as root)
  user list [--json]      list share users and their groups
  user add NAME           add a share user (password from stdin)
  user passwd NAME        change a share user's password (from stdin)
  user rm NAME            remove a share user
  user link NAME EMAIL    link a share user to a sign-in email
  user unlink NAME        remove a share user's sign-in link
  mcp                     serve MCP on stdin/stdout, read-only without --allow-changes
  key list [--json]       list API keys
  key add NAME            create an API key and print it once
                          (--role viewer|admin|monitor, default viewer)
  key rm NAME             revoke an API key
  oauth list [--json]     list apps connected with OAuth
  oauth revoke ID         revoke a connected app
  storage [--json]        show disks, pools and problems
  storage health          read SMART health and LVM for the web service (diskyard-smart.service; as root)
  storage replace POOL MEMBER [DISK]
                          print the steps to replace a pool member; runs nothing
                          (POOL may be KIND:NAME, e.g. zfs:tank)
  storage add POOL [DISK...]
                          print the steps to add disks to a pool; runs nothing
  backups [--json]        check every backup now and show its state and problems
  backup list [--json]    list backup jobs: schedule, next run, last run, verify
  backup plan NAME        print a run's and a verify's steps; changes nothing
  backup run NAME         run a backup now (diskyard-backup@NAME's work; as root)
  backup verify NAME      check the repository now
  backup log NAME         show the end of the latest run's log (--verify for verify)
  backup test-ssh NAME    test each pull source's SSH connection, as root (--save keeps
                          the result for the web UI)
  backup ls NAME [SNAPSHOT [PATH]]
                          list a restic backup's snapshots, or a folder in one
  backup restore NAME SNAPSHOT PATH [--to FOLDER]
                          restore a file or folder into a share, never over anything; as root
  mirror list [--json]    list cloud mirrors
  mirror show NAME        show a mirror's settings, last run and dry run (--json)
  mirror run NAME         sync now in this terminal, as root (--allow-deletes N)
  mirror check NAME       dry run: show what a run would change (--as-mirror)
  mirror stop NAME        stop the mirror's running unit
  mirror log NAME         show the end of the latest run's log (--check for the dry run)
  pool list [--json]      list maintained pools: operations, schedules, last runs
  pool scrub NAME         scrub a ZFS pool or SnapRAID now, as root
  pool check NAME         check an md array now; never repairs
  pool sync NAME          sync SnapRAID now (--force ignores the diff limits)
  pool stop NAME          stop the running pool operation
  pool history NAME       show the pool's last 50 runs (--json)
  pool log NAME           show the end of the latest run's log (--operation scrub|check|sync)
  pool run INSTANCE       run diskyard-maintenance@INSTANCE.service's work
  clients [--json]        show who is connected over SMB and NFS
  history [--range hour|day|month|year] [--json]
                          show disk, network, CPU, memory and space history
  alerts [--json]         show alert destinations and the problems they track
  alerts test             send a test alert to every destination
  log [-n 50] [--json]    show the newest audit log entries
  demo                    serve a demo with sample data (--listen ADDR, --reset 30m,
                          --secure-cookies)
  passwd                  set the admin password (from stdin)
  setup                   add the include line to smb.conf
  render                  print the generated Samba and NFS files
  apply                   write the generated files and reload the services
  version                 print the version
  help                    print this text

share add and share set:
  --path P                the directory to share
  --comment C             a description clients see
  --rw USER, --ro USER    a user with read-write or read-only access; repeatable;
                          on set, replaces the whole list
  --public                anyone can read and write without signing in
  --private               (set only) only listed users can connect
  --hidden                hide from network browsing (--hidden=false shows it)
  --force-user U          run every file operation as this account
  --force-group G         run every file operation as this group
  --create-mask M         mode for new files, e.g. 0664
  --directory-mask M      mode for new directories, e.g. 0775
  --recycle-bin           move SMB deletes to .recycle/<user>; never emptied
  --time-machine          allow Time Machine backups (beta); needs private access and
                          a read-write user; not with --recycle-bin
  --time-machine-max-gb N Time Machine size limit in GB; 0 is no limit
  --windows-acls          let Windows clients edit permissions; needs xattrs and POSIX ACLs
  --audit                 log SMB creates, renames and deletes (journalctl -t smbd_audit)
  --previous-versions     show snapshots as Windows Previous Versions; needs its own
                          ZFS dataset or Btrfs subvolume
  --option NAME=VALUE     an extra Samba option (see "share options"); repeatable;
                          on set, adds or replaces that option
  --no-option NAME        (set only) remove an extra Samba option
  --disconnect            (set only) close the share's SMB sessions after saving
  --no-smb                don't share over SMB
  --nfs CLIENT[,ro][,squash=all|root|none][,async]
                          export over NFS to a client; repeatable; on set, replaces
                          the whole list
  --no-nfs                (set only) stop exporting over NFS
  --nfs-snapshots         let NFS clients browse snapshots, read-only; needs its own
                          ZFS dataset or Btrfs subvolume
  --from-json FILE        the whole share as API JSON (- for stdin); not with other flags;
                          the only way to set "secure", anonuid, anongid or fsid
  --dry-run               print the generated files; change nothing

every command except version, help and demo takes --config (default ` + defaultConfig + `).
--dev DIR (the fake host of serve --dev) works with status, share, folder, user, key,
oauth, storage, backups, backup, clients, history, alerts, log, import, service, schedule,
volume, remote, snapshot, replicate and mcp, but not storage health, backup run, verify or
restore-run, volume do, remote do, snapshot run or restore-run, or replicate run-unit.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// cli carries the streams so the commands can be driven from tests.
type cli struct {
	stdin          io.Reader
	stdout, stderr io.Writer
}

// errUsage marks an error that has already been explained by the flag
// package, so it is not printed a second time.
var errUsage = errors.New("usage error")

// run executes one command and returns the process exit code.
func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	c := &cli{stdin: stdin, stdout: stdout, stderr: stderr}
	if len(args) < 1 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	cmd, rest := args[0], args[1:]
	var err error
	switch cmd {
	case "serve":
		err = c.serve(rest)
	case "passwd":
		err = c.passwd(rest)
	case "setup":
		err = c.setup(rest)
	case "render":
		err = c.render(rest)
	case "apply":
		err = c.apply(rest)
	case "status":
		err = c.status(rest)
	case "share":
		err = c.share(rest)
	case "user":
		err = c.user(rest)
	case "mcp":
		err = c.mcp(rest)
	case "key":
		err = c.key(rest)
	case "oauth":
		err = c.oauth(rest)
	case "demo":
		err = c.demo(rest)
	case "log":
		err = c.log(rest)
	case "storage":
		err = c.storage(rest)
	case "backups":
		err = c.backups(rest)
	case "backup":
		err = c.backup(rest)
	case "mirror":
		err = c.mirror(rest)
	case "pool":
		err = c.pool(rest)
	case "folder":
		err = c.folder(rest)
	case "snapshot":
		err = c.snapshot(rest)
	case "volume":
		err = c.volume(rest)
	case "remote":
		err = c.remote(rest)
	case "replicate":
		err = c.replicate(rest)
	case "clients":
		err = c.clients(rest)
	case "history":
		err = c.history(rest)
	case "alerts":
		err = c.alerts(rest)
	case "import":
		err = c.importShares(rest)
	case "service":
		err = c.serviceCmd(rest)
	case "schedule":
		err = c.schedule(rest)
	case "version":
		fmt.Fprintln(stdout, version)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
	default:
		fmt.Fprintf(stderr, "diskyard: unknown command %q\n\n%s", cmd, usage)
		return 2
	}
	var ue usageError
	switch {
	case errors.Is(err, errUsage):
		return 2
	case errors.As(err, &ue):
		fmt.Fprintf(stderr, "diskyard: %s\nrun \"diskyard help\" for usage\n", ue)
		return 2
	case err != nil:
		fmt.Fprintln(stderr, "diskyard:", err)
		return 1
	}
	return 0
}

// flags parses a command's flags. Every command has --config.
func (c *cli) flags(name string, args []string, define func(*flag.FlagSet)) (string, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	configPath := fs.String("config", defaultConfig, "path to the config file")
	if define != nil {
		define(fs)
	}
	if err := fs.Parse(args); err != nil {
		return "", errUsage
	}
	if fs.NArg() > 0 {
		return "", fmt.Errorf("%s: unexpected argument %q", name, fs.Arg(0))
	}
	return *configPath, nil
}

func load(path string) (*system.System, *store.Store, error) {
	cfg, err := system.LoadConfig(path)
	if err != nil {
		return nil, nil, err
	}
	return &system.System{Cfg: cfg, Runner: system.ExecRunner{}}, &store.Store{Path: cfg.StateFile}, nil
}

func (c *cli) serve(args []string) error {
	var devDir, listen string
	configPath, err := c.flags("serve", args, func(fs *flag.FlagSet) {
		fs.StringVar(&devDir, "dev", "", "run against a fake host kept in this directory; runs no system command")
		fs.StringVar(&listen, "listen", "", "address to listen on, overriding the config")
	})
	if err != nil {
		return err
	}
	logger := log.New(c.stderr, "", log.LstdFlags)

	var sys *system.System
	var hash string
	var devIDP *devidp.Provider
	if devDir != "" {
		sys, hash, err = c.devSystem(devDir)
		if err != nil {
			return err
		}
	} else {
		if os.Getenv("DISKYARD_DEV_OIDC") != "" {
			logger.Printf("DISKYARD_DEV_OIDC is ignored: the fake sign-in provider exists only with --dev")
		}
		cfg, err := system.LoadConfig(configPath)
		if err != nil {
			return err
		}
		sys = &system.System{Cfg: cfg, Runner: system.ExecRunner{}}
		hash = cfg.AdminPasswordHash
		if o := cfg.OIDC; o != nil && !o.HasAdminList() && hash == "" {
			return fmt.Errorf("nobody could be admin: single sign-on has no admin list and there's no admin password; run \"diskyard passwd --config %s\" or add allowed_subjects, allowed_emails or allowed_groups", configPath)
		}
		if note := passwordNote(&cfg, hash, configPath); note != "" {
			logger.Print(note)
		}
	}
	addr := sys.Cfg.Listen
	if listen != "" {
		addr = listen
	}
	// Only reachable inside the --dev branch above having run: devDir is
	// required, so a production serve can never get the fake provider.
	if devDir != "" && os.Getenv("DISKYARD_DEV_OIDC") == "1" {
		if devIDP, err = c.devOIDC(addr, sys); err != nil {
			return err
		}
	}
	// Dev mode offers OAuth without any config: its public address is the
	// one it listens on, as the browser reaches it.
	if devDir != "" && sys.Cfg.PublicURL == "" {
		if sys.Cfg.PublicURL, err = loopbackBase(addr); err != nil {
			return fmt.Errorf("dev mode: %w", err)
		}
	}

	a := app.New(sys, &store.Store{Path: sys.HostPath(sys.Cfg.StateFile)})
	a.Log = logger
	// The web service is sandboxed and cannot mount, snapshot or set
	// limits: diskyard-volume@.service makes those changes for it.
	a.VolumeHelper = sys.Root == ""
	a.Serving = true
	ws := web.New(a, hash, sys.Cfg.SecureCookies, version, logger)
	// HTTPS without a reverse proxy: the pair is loaded now, so a bad one
	// stops serve here, and again on each change while serving.
	var certs *system.CertFiles
	if sys.Cfg.TLS() {
		if certs, err = system.LoadCertFiles(sys.Cfg.TLSCert, sys.Cfg.TLSKey, logger); err != nil {
			return err
		}
		ws.TLS = true
	}
	if ws.TrustedProxies, err = system.ParseTrustedProxies(sys.Cfg.TrustedProxies); err != nil {
		return err
	}
	if o := sys.Cfg.OIDC; o != nil {
		secret := ""
		if o.ClientSecretFile != "" {
			if secret, err = system.ReadOIDCSecret(o.ClientSecretFile); err != nil {
				return err
			}
		}
		ws.OIDC = web.NewOIDC(o, secret)
		logger.Printf("single sign-on through %s (%s) enabled", o.DisplayName(), o.Issuer)
	}
	if devIDP != nil {
		ws.DevIDP = devIDP
	}
	ws.PublicURL = sys.Cfg.PublicBase()
	if ws.PublicURL != "" {
		logger.Printf("OAuth for MCP clients enabled: the MCP endpoint is %s/mcp", ws.PublicURL)
	} else {
		logger.Printf("OAuth for MCP clients is off: set public_url in the config to the address diskyard is reached at")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The backups are checked in the background while serving, so a page
	// never waits on a repository.
	if err := a.RunBackups(ctx); err != nil {
		return err
	}
	// Backup jobs are started by the long-running server alone, through
	// their units; the runs happen outside this process. The scheduler runs
	// with no job too, so one set on the page starts without a restart.
	go a.RunJobs(ctx)
	if a.HasJobs() && sys.Root == "" {
		logger.Printf("backup jobs enabled: diskyard starts diskyard-backup@NAME.service when a run is due")
	}
	// Pool maintenance: the scheduler starts each due operation through
	// diskyard-maintenance@KIND-OPERATION-POOL.service and notices runs
	// started by hand (an event when they move, a storage probe when they
	// end), so it runs with no "maintenance" entries too.
	go a.RunMaintenance(ctx)
	// Cloud mirrors: each due run goes through diskyard-mirror@NAME.service.
	go a.RunMirrors(ctx)
	if a.HasMaintenance() && sys.Root == "" {
		logger.Printf("pool maintenance enabled: diskyard starts diskyard-maintenance@KIND-OPERATION-POOL.service when an operation is due")
	}
	// Snapshot schedules: each due run goes through
	// diskyard-snapshot@SHARE.service (on the fake host, in this process).
	go a.RunSnapshots(ctx)
	if a.HasSnapshotSchedules() && sys.Root == "" {
		logger.Printf("snapshot schedules enabled: diskyard starts diskyard-snapshot@SHARE.service when a snapshot is due")
	}
	// Replications: each run goes through diskyard-replicate@SHARE.service
	// (on the fake host, in this process), after each scheduled snapshot
	// or at the replication's own times.
	go a.RunReplications(ctx)
	if a.HasReplications() && sys.Root == "" {
		logger.Printf("replication enabled: diskyard starts diskyard-replicate@SHARE.service when a run is due")
	}
	// Alerts are sent by the long-running server alone: to the alerts
	// block's destinations, and to every browser with notifications on,
	// so the loop runs without an alerts block too.
	go a.RunAlerts(ctx)
	// GET /api/health and /metrics answer from reports kept fresh in the
	// background, so a scrape never runs smartctl, zpool or restic.
	go a.RunMonitor(ctx)
	// The performance history: sampled every 10 seconds, saved beside the
	// state file. The fake host gets a pretend server's /proc and /sys.
	var fake *app.HistoryFake
	if sys.Root != "" {
		days, err := devHistorySeed(sys)
		if err != nil {
			return err
		}
		fake = &app.HistoryFake{Model: history.DemoModel(), SeedDays: days}
	}
	histDone := runHistory(ctx, a, fake, logger)
	// The heartbeat loop runs without a heartbeat block too, so one set on
	// the page starts without a restart.
	go a.RunHeartbeat(ctx)
	for _, line := range a.StartupNotes() {
		logger.Print(line)
	}
	srv := ws.HTTPServer(addr)
	if certs != nil {
		srv.TLSConfig = certs.TLSConfig()
	}
	err = listenAndServe(ctx, srv, logger)
	stop()
	<-histDone
	return err
}

// runHistory runs the performance history until ctx is done; the channel
// closes once its last save is written, so a stopping server keeps it.
func runHistory(ctx context.Context, a *app.App, fake *app.HistoryFake, logger *log.Logger) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := a.RunHistory(ctx, fake); err != nil {
			logger.Printf("history: %v; the Performance page has no history until this is fixed", err)
		}
	}()
	return done
}

// devHistorySeed reads DIR/fake/history-seed.json on the fake host,
// {"days": N} with N from 1 to 730: that many days of made-up past fill the
// history at start when none was saved. Absent means none.
func devHistorySeed(sys *system.System) (int, error) {
	data, err := os.ReadFile(sys.HostPath("/fake/history-seed.json"))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("dev mode: fake/history-seed.json: %s", sys.Scrub(err.Error()))
	}
	var seed struct {
		Days int `json:"days"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&seed); err != nil || seed.Days < 1 || seed.Days > 730 {
		return 0, errors.New(`dev mode: fake/history-seed.json must be {"days": N} with N from 1 to 730`)
	}
	return seed.Days, nil
}

// listenAndServe runs srv until it fails or ctx is done, then lets a change
// in progress finish. With srv.TLSConfig set it serves HTTPS, the
// certificate coming from TLSConfig.GetCertificate.
func listenAndServe(ctx context.Context, srv *http.Server, logger *log.Logger) error {
	errc := make(chan error, 1)
	scheme := "http"
	if srv.TLSConfig != nil {
		scheme = "https"
		go func() { errc <- srv.ListenAndServeTLS("", "") }()
	} else {
		go func() { errc <- srv.ListenAndServe() }()
	}
	logger.Printf("diskyard %s listening on %s://%s", version, scheme, srv.Addr)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	// Let a change in progress finish rather than cut it off mid-apply.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// passwordNote is the line serve logs at start about the admin password, or
// "" for none. With single sign-on able to make someone admin, a missing
// password is not a problem to fix: with disable_password there is nothing
// to say, and otherwise only that password sign-in is off.
func passwordNote(cfg *system.Config, hash, configPath string) string {
	if hash != "" {
		return ""
	}
	if o := cfg.OIDC; o != nil && o.HasAdminList() {
		if o.DisablePassword {
			return ""
		}
		return "password sign-in is off because no admin password is set; sign in with single sign-on"
	}
	return fmt.Sprintf("no admin password is set; run \"diskyard passwd --config %s\"", configPath)
}

// devSystem prepares the fake host for serve --dev and the admin password
// that goes with it.
func (c *cli) devSystem(dir string) (*system.System, string, error) {
	sys, err := system.DevHost(dir)
	if err != nil {
		return nil, "", err
	}
	// The pretend restic takes its time restoring, so progress shows.
	if r, ok := sys.Runner.(*system.DevRunner); ok {
		r.ResticPace = 500 * time.Millisecond
		r.RclonePace = 400 * time.Millisecond
	}
	password := os.Getenv("DISKYARD_DEV_PASSWORD")
	if password == "" {
		password = "dev-password"
	}
	hash, err := web.HashPassword(password)
	if err != nil {
		return nil, "", err
	}
	fmt.Fprintf(c.stderr, "dev mode in %s: admin password %q; no system command will run\n", sys.Root, password)
	return sys, hash, nil
}

// devOIDC points cfg at a fake provider served by this same process under
// /dev-idp/, signing in "dev-admin" at once. The URLs must be the ones the
// browser uses, so a wildcard listen address becomes 127.0.0.1.
func (c *cli) devOIDC(addr string, sys *system.System) (*devidp.Provider, error) {
	cfg := &sys.Cfg
	base, err := loopbackBase(addr)
	if err != nil {
		return nil, fmt.Errorf("dev oidc: %w", err)
	}
	// Next to the dev state file, so everything stays inside the dev dir.
	secretFile := filepath.Join(filepath.Dir(sys.HostPath(cfg.StateFile)), "oidc-secret")
	if _, err := os.Stat(secretFile); errors.Is(err, os.ErrNotExist) {
		secret, err := oidc.Random()
		if err != nil {
			return nil, err
		}
		if err := system.WriteAtomic(secretFile, []byte(secret+"\n"), 0o600); err != nil {
			return nil, err
		}
	}
	cfg.OIDC = &system.OIDCConfig{
		Name:             "Dev sign-in",
		Issuer:           base + "/dev-idp",
		ClientID:         "diskyard-dev",
		ClientSecretFile: secretFile,
		RedirectURL:      base + "/api/oidc/callback",
		AllowedSubjects:  []string{"dev-admin"},
		// Two more personas, so what a viewer sees and the share account of
		// a person who signs in can be driven in a browser: see below and
		// devPersona.
		ViewerSubjects: []string{"dev-viewer"},
		MemberSubjects: []string{"dev-member"},
	}
	// DISKYARD_DEV_OIDC_VIEWER=1 signs in a viewer instead.
	subject := "dev-admin"
	if os.Getenv("DISKYARD_DEV_OIDC_VIEWER") == "1" {
		subject = "dev-viewer"
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("dev oidc needs a loopback or wildcard listen address: %w", err)
	}
	secret, err := system.ReadOIDCSecret(secretFile)
	if err != nil {
		return nil, err
	}
	idp, err := devidp.New(cfg.OIDC.Issuer, cfg.OIDC.ClientID, cfg.OIDC.RedirectURL)
	if err != nil {
		return nil, err
	}
	idp.ClientSecret = secret
	idp.Subject, idp.Email, idp.EmailVerified = subject, subject+"@example.invalid", true
	idp.Username = subject
	persona := filepath.Join(filepath.Dir(sys.HostPath(cfg.StateFile)), devPersonaFile)
	idp.Claims = devPersona(persona)
	fmt.Fprintf(c.stderr, "dev oidc: fake provider at %s/dev-idp signs in %q; open %s/ (not another host name, or the sign-in cookie is lost); write \"member\" in %s to sign in someone with a share account of their own\n", base, subject, base, persona)
	return idp, nil
}

// devPersonaFile is the file beside the dev state file that picks who the
// fake provider signs in.
const devPersonaFile = "oidc-persona"

// devPersona is the hook that signs in a different person: when the file
// holds "member", the dev-member persona, someone with a share account of
// their own and no rights over the server. The file is read at every
// sign-in, so it can be changed while dev mode runs.
func devPersona(path string) func(map[string]any) {
	return func(c map[string]any) {
		if b, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(b)) == "member" {
			c["sub"], c["email"], c["email_verified"], c["preferred_username"] = "dev-member", "dana@example.com", true, "dana"
		}
	}
}

// loopbackBase is the address a browser on this machine uses for a listen
// address: a wildcard becomes 127.0.0.1.
func loopbackBase(addr string) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("listen address %q: %w", addr, err)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port), nil
}

func (c *cli) passwd(args []string) error {
	configPath, err := c.flags("passwd", args, nil)
	if err != nil {
		return err
	}
	cfg, err := system.LoadConfig(configPath)
	if errors.Is(err, os.ErrNotExist) {
		// First run: start from the defaults so passwd is all setup needs.
		cfg, err = system.DefaultConfig(), nil
	}
	if err != nil {
		return err
	}
	pw, err := c.readPassword("New admin password (shown as you type): ")
	if err != nil {
		return err
	}
	if err := system.ValidatePassword(pw); err != nil {
		return err
	}
	cfg.AdminPasswordHash, err = web.HashPassword(pw)
	if err != nil {
		return err
	}
	if err := system.SaveConfig(configPath, cfg); err != nil {
		return err
	}
	fmt.Fprintf(c.stderr, "admin password saved to %s; restart diskyard to use it\n", configPath)
	// Apps connected by signing in with the old password must not outlive
	// it (DESIGN.md, "OAuth for MCP clients", "Grants").
	sys := &system.System{Cfg: cfg, Runner: system.ExecRunner{}}
	a := app.New(sys, &store.Store{Path: sys.HostPath(cfg.StateFile)})
	ctx, stop := changeContext()
	defer stop()
	n, err := a.RevokeOAuthGrantsApprovedBy(ctx, web.PasswordActor, time.Now())
	if n > 0 {
		fmt.Fprintf(c.stderr, "disconnected %d app(s) approved with the admin password; they need approving again\n", n)
	}
	if err != nil {
		return fmt.Errorf("couldn't disconnect every app approved with the old password: %w; see \"diskyard oauth list\" and \"diskyard oauth revoke ID\"", err)
	}
	return nil
}

// readLine reads one line, without its line ending.
func readLine(r io.Reader) (string, error) {
	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && line != "") {
		if errors.Is(err, io.EOF) {
			return "", errors.New("no password given on stdin")
		}
		return "", fmt.Errorf("couldn't read the password from stdin: %w", err)
	}
	return strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r"), nil
}

func (c *cli) setup(args []string) error {
	configPath, err := c.flags("setup", args, nil)
	if err != nil {
		return err
	}
	sys, _, err := load(configPath)
	if err != nil {
		return err
	}
	changed, err := sys.Setup()
	if err != nil {
		return err
	}
	if changed {
		fmt.Fprintf(c.stdout, "added \"include = %s\" to %s\n", sys.Cfg.SambaInclude, sys.Cfg.SambaMain)
	} else {
		fmt.Fprintf(c.stdout, "%s already includes %s\n", sys.Cfg.SambaMain, sys.Cfg.SambaInclude)
	}
	return nil
}

func (c *cli) render(args []string) error {
	configPath, err := c.flags("render", args, nil)
	if err != nil {
		return err
	}
	sys, st, err := load(configPath)
	if err != nil {
		return err
	}
	state, err := st.Load()
	if err != nil {
		return err
	}
	if err := state.Validate(); err != nil {
		return fmt.Errorf("the stored shares are not valid: %w", err)
	}
	fmt.Fprintf(c.stdout, "### %s\n%s\n### %s\n%s", sys.Cfg.SambaInclude, render.Samba(&state), sys.Cfg.NFSExports, render.NFS(&state))
	return nil
}

func (c *cli) apply(args []string) error {
	configPath, err := c.flags("apply", args, nil)
	if err != nil {
		return err
	}
	sys, st, err := load(configPath)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	// The revision is read under the lock, so a change made in between by
	// the web server cannot make this fail as stale.
	res, err := app.New(sys, st).ReapplyLatest(ctx)
	if err != nil {
		return err
	}
	for _, w := range res.Warnings {
		fmt.Fprintln(c.stderr, "warning:", w)
	}
	fmt.Fprintln(c.stdout, "applied")
	return nil
}
