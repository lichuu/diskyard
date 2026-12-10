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
  serve                   run the web UI (--dev DIR runs against a fake host inside DIR)
  status [--json]         show the services, the include line, drift, counts and revision
  share list [--json]     list the shares
  share show NAME         show one share (--json for JSON)
  share add NAME --path P add a share (flags below)
  share set NAME          change only the given fields of a share (flags below)
  share rm NAME           remove a share (--disconnect closes its SMB connections now)
  share options [--json]  list the extra Samba options --option takes
  share clients NAME      show who has the share open over SMB right now (--json)
  share audit NAME        the newest lines of the share's audit log (-n 50, --json)
  share time-machine [NAME]
                          whether this server announces its Time Machine shares (or
                          NAME) to Macs, and what to do if not (--json)
  import [NAME...]        import shares written by hand in smb.conf and /etc/exports;
                          without NAME (or with --dry-run) only shows what it would do;
                          --accept-dropped imports shares whose dropped settings are lost
  service start smb|nfs   start Samba or the NFS server and enable it at boot
  schedule preview        list the next runs of a schedule: --at HH:MM [--days mon,thu |
                          --day-of-month N] [--count 5]
  folder list [PATH]      list the folders in PATH, a share root or a folder inside one
                          (the share roots without PATH; --json for JSON)
  folder add PATH         create one folder whose parent exists, owned by root
                          (--group G, default users; --mode M, default 2775)
  folder set PATH         set the group and mode of one folder, not what is inside it
                          (--group G, default users; --mode M, default 2775)
  folder perms PATH       show a folder's owner, group, what each may do and its access
                          lists (--json); change them with --owner NAME, --group NAME,
                          --owner-can, --group-can, --others-can rw|r|none,
                          --new-files-take-group yes|no, --grant NAME:rw|r|none and
                          --revoke NAME (@GROUP for a group; repeatable), --default (the
                          two edit what new files inherit), --recursive (everything
                          inside too; cannot be undone as a whole), --dry-run
                          modes: 0755 0775 2775 0750 0770 2770 1777
                          folder add --as dataset|subvolume makes the folder a ZFS
                          dataset or Btrfs subvolume of its own (--limit SIZE: a new
                          dataset's limit); volume options PATH says which it can be
  volume list [--json]    every share's folder: plain, dataset or subvolume; used, limit,
                          snapshots and schedule
  volume limit SHARE SIZE set or remove (none) the limit of a share's dataset or subvolume
  volume options PATH     what a new folder at PATH could be made as, and why not
  volume do ID            what diskyard-volume@ID.service runs for the web service
  remote list [--json]    folders from other servers mounted here: where each comes from,
                          where it is here, connected or not, space used and free
  remote add FOLDER       connect an SMB share (--smb //SERVER/SHARE) or an NFS export
                          (--nfs SERVER:/EXPORT) at FOLDER, inside a share root; an SMB
                          password is read as one line from stdin ("remote help" for flags)
  remote set FOLDER       change a folder from another server; the password is kept
  remote rm FOLDER        disconnect one and remove its units
  remote check [FOLDER]   look at each one now; exits 1 if any is not connected
  remote connect FOLDER   try to connect one again now
  remote do ID            what diskyard-remote@ID.service runs for the web service
  snapshot list SHARE     the share's snapshots, newest first (--json)
  snapshot take SHARE     take a snapshot of the share's dataset or subvolume now
  snapshot rm SHARE NAME  delete one of diskyard's snapshots
  snapshot history SHARE  the share's last 50 scheduled runs (--json)
  snapshot log SHARE      the end of the latest scheduled run's log
  snapshot run SHARE      what diskyard-snapshot@SHARE.service runs (as root)
  snapshot ls SHARE SNAPSHOT [PATH]
                          list a folder of a snapshot: names, sizes, times (--json)
  snapshot restore SHARE SNAPSHOT PATH
                          copy a file or folder out of a snapshot back into the share at
                          the same place, keeping owners, times and extended attributes;
                          beside what is there now, under a name saying where it came
                          from, never over it (-- before a PATH starting with a dash)
  snapshot restore-run SHARE
                          what diskyard-restore@SHARE.service runs (as root)
  replicate list          every replication: the copy, when, last run, how far behind (--json)
  replicate show SHARE    one replication, its problems and its last runs (--json)
  replicate run SHARE     start a run now through diskyard-replicate@SHARE.service
  replicate stop SHARE    stop the run going on; the next run goes on from there
  replicate log SHARE     the end of the latest run's log
  replicate key           print diskyard's public SSH key, making it if there is none
  replicate trust HOST    show a server's host keys (--port N); with --fingerprint
                          SHA256:..., trust the one you checked on the server itself
  replicate remove SHARE  stop replicating a share set on the page; the copy stays
  replicate run-unit SHARE
                          what diskyard-replicate@SHARE.service runs (as root)
  user list [--json]      list the share users and who each one belongs to
  user add NAME           add a share user; the password is read as one line from stdin
  user passwd NAME        change a share user's password, read as one line from stdin
  user rm NAME            remove a share user
  user link NAME EMAIL    link a share user to the address someone signs in with
  user unlink NAME        remove that link, leaving the share user as it is
  mcp                     serve the Model Context Protocol on stdin and stdout, read-only
                          unless --allow-changes is given
  key list [--json]       list the API keys for the HTTP API and MCP over HTTP
  key add NAME            create an API key and print it once (--role viewer|admin|monitor,
                          default viewer; monitor reads only /api/health and /metrics)
  key rm NAME             revoke an API key at once
  oauth list [--json]     list the apps connected with OAuth: client, role, who approved
                          it, created, last used
  oauth revoke ID         revoke a connected app's access at once
  storage [--json]        show the disks, their health and the pools, then any problems
  storage health          read every disk's SMART health and write it for the web service
                          (what diskyard-smart.service runs; as root)
  storage replace POOL MEMBER [DISK]
                          print the steps that replace a pool's member with DISK, a disk in
                          no pool; without DISK, list the disks that can be it. Runs nothing.
                          POOL may be KIND:NAME (zfs:tank) when two pools share a name
  storage add POOL [DISK...]
                          print the steps that add DISK to a pool (two for a ZFS mirror);
                          without DISK, list the disks that can be it. Runs nothing
  backups [--json]        check every configured backup now and show its state, which
                          shares it covers, then any problems
  backup list [--json]    the backup jobs diskyard runs: schedule, next run, last run and verify
  backup plan NAME        print every step and command of a run and a verify; changes nothing
  backup run NAME         make a backup now (what the diskyard-backup@NAME unit runs; as root)
  backup verify NAME      check the repository now, restoring a sample file if configured
  backup log NAME         print the end of the latest run's log (--verify for the verify's)
  backup test-ssh NAME    test each pull source's SSH connection as a run makes it, as root
                          (--save keeps the result for the web UI: what
                          diskyard-backup-ssh@NAME.service runs)
  backup ls NAME [SNAPSHOT [PATH]]
                          a restic backup's snapshots, or one folder of one (SNAPSHOT may be latest)
  backup restore NAME SNAPSHOT PATH [--to FOLDER]
                          get a file or folder back from a restic backup into a folder of a
                          share (default: where it came from), never over anything; as root
  mirror list [--json]    the cloud mirrors: mode, folder, destination, schedule, last run
  mirror show NAME        a mirror's settings, last run and last check (--json)
  mirror run NAME         copy the folder to the cloud now, in this terminal (as root);
                          --allow-deletes N lets this run delete past the mirror's limit
  mirror check NAME       show what a run would copy, update and delete; changes nothing
                          (--as-mirror: as a copy would run in mirror mode)
  mirror stop NAME        stop the run the diskyard-mirror@NAME unit makes
  mirror log NAME         print the end of the latest run's log (--check for the check's)
  pool list [--json]      the pools diskyard maintains: operations, schedules, last runs
  pool scrub NAME         scrub a ZFS pool or SnapRAID now, in this terminal (as root)
  pool check NAME         check an md array now; counts mismatches, never repairs
  pool sync NAME          sync SnapRAID now (--force: sync anyway past the diff limits)
  pool stop NAME          stop the operation diskyard's unit runs on the pool
  pool history NAME       the pool's last 50 runs (--json)
  pool log NAME           the end of the latest run's log (--operation scrub|check|sync)
  pool run INSTANCE       what diskyard-maintenance@INSTANCE.service runs (zfs-scrub-tank)
  clients [--json]        show who is connected over SMB and NFS right now
  history [--range hour|day|month|year] [--json]
                          how the server has been doing: disks, network, processor,
                          memory and space used, now, on average and at the peak;
                          read from what diskyard serve saves every 10 minutes
  alerts [--json]         show the alert destinations and the problems they track
  alerts test             send a test alert to every destination now
  log [-n 50] [--json]    show the newest entries of the audit log: who changed what, when
  demo                    serve a pretend server with sample data that anyone may open
                          (--listen ADDR, --reset 30m, --secure-cookies behind HTTPS)
  passwd                  set the admin password, read as one line from stdin
  setup                   add the include line for the generated file to smb.conf
  render                  print the generated Samba and NFS files
  apply                   write the generated files and reload the services
  version                 print the version
  help                    print this text

share add and share set:
  --path P                the directory to share
  --comment C             a description clients see
  --rw USER, --ro USER    a share user with read-write or read-only access; repeat
                          for more; on set, any of them replaces the whole list
  --public                anyone may read and write without signing in
  --private               (set only) only the listed users may connect; undoes --public
  --hidden                keep the share out of network browsing (--hidden=false shows it)
  --force-user U          the account every file operation runs as
  --force-group G         the group every file operation runs as
  --create-mask M         permissions for new files, e.g. 0664
  --directory-mask M      permissions for new directories, e.g. 0775
  --recycle-bin           move files deleted over SMB to .recycle/<user> inside the
                          share; nothing ever empties it (--recycle-bin=false)
  --time-machine          let Macs back up here with Time Machine; needs private access
                          and someone with read-write access; not with --recycle-bin
                          (--time-machine=false turns it off). A beta that has not
                          been tried with a real Mac yet; please report how it goes.
  --time-machine-max-gb N the most Time Machine may use, in GB; 0 is no limit. A size
                          limit on the folder itself also applies; the smaller wins
  --windows-acls          Windows permissions: Windows clients see and edit file
                          permissions; needs extended attributes and POSIX ACLs
  --audit                 log who makes folders, renames and deletes what over SMB
                          (not files written) to the journal (journalctl -t
                          smbd_audit; diskyard share audit NAME)
  --previous-versions     show the share's snapshots in Windows as Previous Versions;
                          the folder must be a ZFS dataset or Btrfs subvolume of its own
  --option NAME=VALUE     an extra Samba option from "diskyard share options"; repeat
                          for more; on set, adds or replaces that option only
  --no-option NAME        (set only) remove an extra Samba option
  --disconnect            (set only) close every SMB connection to the share once the
                          change is saved, so removed access ends now
  --no-smb                do not share over SMB
  --nfs CLIENT[,ro][,squash=all|root|none][,async]
                          export over NFS to this client; repeat for more; on set,
                          replaces the whole list
  --no-nfs                (set only) stop exporting over NFS
  --nfs-snapshots         let NFS clients browse the share's snapshots, read-only, in
                          .zfs/snapshot or .snapshots under the mount; the folder must
                          be a ZFS dataset or Btrfs subvolume of its own
  --from-json FILE        the whole share as the JSON the HTTP API takes (- reads
                          stdin); not combined with the flags above; the only way
                          to give "secure" access, anonuid, anongid or an fsid
  --dry-run               print the files that would be generated; change nothing

every command except version, help and demo takes --config (default ` + defaultConfig + `);
status, share, folder, user, key, oauth, storage (but not storage health), backups, backup (but not backup run, verify or restore-run), clients, history, alerts,
log, import, service, schedule, volume (but not volume do), remote (but not remote do), snapshot (but not snapshot run or restore-run), replicate (but not replicate run-unit) and mcp also take --dev DIR,
the fake host serve --dev uses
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
		fmt.Fprintf(stderr, "diskyard: %s\nrun \"diskyard help\" for the commands and their flags\n", ue)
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
			return fmt.Errorf("nobody could be admin: single sign-on has only viewer or member lists and no admin password is set; run \"diskyard passwd --config %s\" or add allowed_subjects, allowed_emails or allowed_groups", configPath)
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
	pw, err := c.readPassword("New admin password (it will be visible as you type): ")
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
	fmt.Fprintf(c.stderr, "admin password saved to %s; restart diskyard for it to take effect\n", configPath)
	// Apps connected by signing in with the old password must not outlive
	// it (DESIGN.md, "OAuth for MCP clients", "Grants").
	sys := &system.System{Cfg: cfg, Runner: system.ExecRunner{}}
	a := app.New(sys, &store.Store{Path: sys.HostPath(cfg.StateFile)})
	ctx, stop := changeContext()
	defer stop()
	n, err := a.RevokeOAuthGrantsApprovedBy(ctx, web.PasswordActor, time.Now())
	if n > 0 {
		fmt.Fprintf(c.stderr, "disconnected %d app(s) approved by signing in with the admin password; a person must approve them again\n", n)
	}
	if err != nil {
		return fmt.Errorf("the apps approved with the old admin password could not all be disconnected: %w; list them with \"diskyard oauth list\" and disconnect them with \"diskyard oauth revoke ID\"", err)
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
		return "", fmt.Errorf("cannot read the password from stdin: %w", err)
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
