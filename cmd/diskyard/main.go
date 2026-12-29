package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"diskyard/internal/agent"
	"diskyard/internal/alerts"
	"diskyard/internal/auth"
	"diskyard/internal/declarative"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/lockfile"
	"diskyard/internal/metrics"
	"diskyard/internal/store"
	"diskyard/internal/web"

	"github.com/spf13/cobra"
)

// version is set at build time from packaging/version.sh.
var version = "dev"

func main() {
	var (
		dbPath     string
		keyPath    string
		socketPath string
	)

	root := &cobra.Command{
		Use:     "diskyard",
		Short:   "Diskyard v2 — privilege-separated Linux file server & storage console",
		Version: version,
		// A command that ran and failed prints its error alone. Wrong flags
		// and arguments are refused before this, and still print the usage.
		PersistentPreRun: func(cmd *cobra.Command, _ []string) { cmd.SilenceUsage = true },
	}
	root.PersistentFlags().StringVar(&dbPath, "db", "/var/lib/diskyard/diskyard.db", "SQLite database path")
	root.PersistentFlags().StringVar(&keyPath, "master-key", "/var/lib/diskyard/master.key", "32-byte AES-256-GCM master key path")
	root.PersistentFlags().StringVar(&socketPath, "agent-socket", "/run/diskyard/agent.sock", "Privileged diskyardd Unix socket")

	openAll := func() (*store.Store, driver.Host, error) {
		st, err := store.Open(dbPath, keyPath)
		if err != nil {
			return nil, nil, err
		}
		return st, agent.NewClient(socketPath), nil
	}

	// serve: unprivileged web plane talking to diskyardd over Unix socket
	var listenAddr, tlsCert, tlsKey, trustedProxiesRaw, declarativeConfigPath string
	var secureCookies bool
	var declarativeMode bool
	serveCmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the unprivileged web console & API (connects to diskyardd)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			settings, err := resolveServeSettings(cmd.Flags(), serveFlagValues{
				ListenAddr:        listenAddr,
				TLSCert:           tlsCert,
				TLSKey:            tlsKey,
				SecureCookies:     secureCookies,
				TrustedProxiesRaw: trustedProxiesRaw,
			}, os.LookupEnv)
			if err != nil {
				return err
			}
			unlock, err := lockServer(dbPath)
			if err != nil {
				return err
			}
			defer unlock()
			st, host, err := openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			return runServer(cmd.Context(), st, host, settings, "linux", func(ctx context.Context) error {
				if err := applyDeclarativeStartup(ctx, st, host, declarativeConfigPath, declarativeMode); err != nil {
					return err
				}
				// The declarative file may have changed the single sign-on rules.
				if err := auth.NewManager(st).ApplySSORules(ctx); err != nil {
					return fmt.Errorf("single sign-on rules: %w", err)
				}
				return nil
			})
		},
	}
	serveCmd.AddCommand(&cobra.Command{
		Use:   "copy-tls",
		Short: "Copy the DISKYARD_TLS_CERT and DISKYARD_TLS_KEY files into $RUNTIME_DIRECTORY for serve (run as root by diskyard-web.service)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir := os.Getenv("RUNTIME_DIRECTORY")
			if dir == "" {
				return errors.New("copy-tls runs from diskyard-web.service, which sets RUNTIME_DIRECTORY")
			}
			settings, err := resolveServeSettings(nil, serveFlagValues{}, os.LookupEnv)
			if err != nil {
				return err
			}
			return copyTLS(settings, dir)
		},
	})
	serveCmd.Flags().StringVar(&listenAddr, "listen", defaultServeListen, "HTTP/HTTPS listen address (env: DISKYARD_LISTEN)")
	serveCmd.Flags().StringVar(&tlsCert, "tls-cert", "", "Optional TLS certificate PEM file for direct HTTPS (env: DISKYARD_TLS_CERT)")
	serveCmd.Flags().StringVar(&tlsKey, "tls-key", "", "Optional TLS private key PEM file for direct HTTPS (env: DISKYARD_TLS_KEY)")
	serveCmd.Flags().BoolVar(&secureCookies, "secure-cookies", true, "Set Secure flag on session cookies (env: DISKYARD_SECURE_COOKIES)")
	serveCmd.Flags().BoolVar(&declarativeMode, "declarative", false, "Lock UI config edits (GitOps declarative mode)")
	serveCmd.Flags().StringVar(&declarativeConfigPath, "config", "", "Optional declarative JSON config file to reconcile on startup (enables declarative mode)")
	serveCmd.Flags().StringVar(&trustedProxiesRaw, "trusted-proxies", "", "Comma-separated trusted reverse proxy IPs or CIDRs (env: DISKYARD_TRUSTED_PROXIES)")

	// dev: single-process in-memory mock host + local SQLite DB in .dev/v2
	var devDir, devListen, devPassword string
	devCmd := &cobra.Command{
		Use:   "dev",
		Short: "Run a zero-root local dev server with a realistic in-memory host",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := os.MkdirAll(devDir, 0o700); err != nil {
				return err
			}
			unlock, err := lockServer(filepath.Join(devDir, "diskyard.db"))
			if err != nil {
				return err
			}
			defer unlock()
			st, err := store.Open(filepath.Join(devDir, "diskyard.db"), filepath.Join(devDir, "master.key"))
			if err != nil {
				return err
			}
			defer st.Close()
			host := driver.NewMock()
			return runServer(cmd.Context(), st, host, serveSettings{ListenAddr: devListen}, "mock", func(ctx context.Context) error {
				return seedDevState(ctx, st, host, devPassword)
			})
		},
	}
	devCmd.Flags().StringVar(&devDir, "dir", ".dev/v2", "Directory for local dev SQLite DB and master key")
	devCmd.Flags().StringVar(&devListen, "listen", "127.0.0.1:8480", "HTTP listen address")
	devCmd.Flags().StringVar(&devPassword, "password", "dev-password", "Initial admin password")

	// openapi: print exact OpenAPI 3.1 JSON spec for TS codegen
	openapiCmd := &cobra.Command{
		Use:   "openapi",
		Short: "Export the exact OpenAPI 3.1 JSON schema for client codegen",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := store.Open(":memory:", "")
			if err != nil {
				return err
			}
			defer st.Close()
			host := driver.NewMock()
			ev := web.NewEventBroker()
			srv := web.NewServer(st, host, auth.NewManager(st), jobs.NewEngine(st, host, ev.Publish), alerts.NewEngine(st, host, ev.Publish), metrics.NewCollector(st, host, true), ev, version, "mock", false)
			data, err := srv.OpenAPIJSON()
			if err != nil {
				return err
			}
			_, err = os.Stdout.Write(append(data, '\n'))
			return err
		},
	}

	// mcp: stdio MCP JSON-RPC 2.0 server
	var allowChanges bool
	mcpCmd := &cobra.Command{
		Use:   "mcp",
		Short: "Serve MCP (Model Context Protocol) on stdin/stdout",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, agentHost, err := openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			host := web.JudgeStorage(agentHost, st)
			// Built through the web server so tools that wrap an HTTP route
			// reach it in-process (same scopes, validation and audit).
			ev := web.NewEventBroker()
			srv := web.NewServer(st, host, auth.NewManager(st), jobs.NewEngine(st, host, ev.Publish), alerts.NewEngine(st, host, ev.Publish), metrics.NewCollector(st, host, false), ev, version, "linux", false)
			return srv.MCP.ServeStdio(cmd.Context(), os.Stdin, os.Stdout, allowChanges)
		},
	}
	mcpCmd.Flags().BoolVar(&allowChanges, "allow-changes", false, "Allow mutating MCP tools (default read-only)")

	// passwd / setup / status
	setupCodeCmd := &cobra.Command{
		Use:   "setup-code",
		Short: "Print a one-time code to create the first admin in the web console",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := store.Open(dbPath, keyPath)
			if err != nil {
				return err
			}
			defer st.Close()
			code, err := auth.NewManager(st).NewSetupCode(cmd.Context())
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), code)
			return nil
		},
	}
	passwdCmd := &cobra.Command{
		Use:   "passwd",
		Short: "Set the admin password (Argon2id)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := store.Open(dbPath, keyPath)
			if err != nil {
				return err
			}
			defer st.Close()
			fmt.Fprint(os.Stderr, "New admin password (min 8 chars): ")
			sc := bufio.NewScanner(os.Stdin)
			if !sc.Scan() {
				return fmt.Errorf("no password provided")
			}
			if err := auth.NewManager(st).SetAdminPassword(cmd.Context(), strings.TrimSpace(sc.Text())); err != nil {
				return err
			}
			fmt.Println("Admin password updated (Argon2id).")
			return nil
		},
	}

	setupCmd := &cobra.Command{
		Use:   "setup",
		Short: "Add the diskyard include line to smb.conf via diskyardd",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, host, err := openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			cfg, err := st.GetConfig(cmd.Context())
			if err != nil {
				return err
			}
			if err := host.SetupSambaInclude(cmd.Context(), cfg); err != nil {
				return err
			}
			fmt.Printf("Samba include configured: %s -> %s\n", cfg.SambaMain, cfg.SambaInclude)
			return nil
		},
	}

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show host service and share sync status as JSON",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, host, err := openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			cfg, err := st.GetConfig(cmd.Context())
			if err != nil {
				return err
			}
			shares, err := st.ListShares(cmd.Context())
			if err != nil {
				return err
			}
			hs, err := host.Status(cmd.Context(), cfg, shares)
			if err != nil {
				return err
			}
			return printJSON(hs)
		},
	}

	root.AddCommand(serveCmd, devCmd, openapiCmd, mcpCmd, passwdCmd, setupCodeCmd, setupCmd, statusCmd)
	localOps := cliOpener{
		openStore: func() (*store.Store, error) { return store.Open(dbPath, keyPath) },
		openAll:   openAll,
	}
	registerOperationalCommands(root, localOps)
	RegisterCompatCommands(root, localOps)
	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

func parseTrustedProxies(raw string) ([]netip.Prefix, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	out := make([]netip.Prefix, 0, len(parts))
	for _, part := range parts {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			pfx, err := netip.ParsePrefix(entry)
			if err != nil {
				return nil, fmt.Errorf("invalid trusted proxy %q: %w", entry, err)
			}
			out = append(out, pfx.Masked())
			continue
		}
		addr, err := netip.ParseAddr(entry)
		if err != nil {
			return nil, fmt.Errorf("invalid trusted proxy %q: %w", entry, err)
		}
		if addr.Zone() != "" {
			return nil, fmt.Errorf("invalid trusted proxy %q: IPv6 zone is not supported", entry)
		}
		addr = addr.Unmap()
		out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return out, nil
}

// keepTrying calls try until it reports success or ctx is done, with waits of
// 1s, 2s, 4s and so on, up to a minute, between the tries. try is told which
// attempt this is and how long the wait after it will be if it fails.
func keepTrying(ctx context.Context, try func(attempt int, retryIn time.Duration) bool) {
	wait := time.Second
	for attempt := 1; ; attempt++ {
		if try(attempt, wait) || ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, time.Minute)
	}
}

// reconcileRemoteMounts mounts the remote folders the database holds that are
// not mounted. The other server, or the agent, may not answer yet when
// diskyard-web starts, so each folder is tried again (see keepTrying) until
// it is mounted, it is removed from the database, or the server stops. Every
// folder is tried on its own: one whose server hangs does not hold up the
// others. A failure is logged when it first happens and again only when the
// reason changes, not at every try.
func reconcileRemoteMounts(ctx context.Context, st *store.Store, host driver.Host) {
	mounts, err := st.ListRemoteMounts(ctx)
	if err != nil {
		log.Printf("warn: reconcile remote mounts: list failed: %v", err)
		return
	}
	var wg sync.WaitGroup
	for _, m := range mounts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lastErr := ""
			keepTrying(ctx, func(_ int, _ time.Duration) bool {
				err := reconcileRemoteMount(ctx, st, host, m.ID)
				if err != nil && ctx.Err() == nil && err.Error() != lastErr {
					lastErr = err.Error()
					log.Printf("warn: remote mount %q (%s) is not mounted, will keep trying: %v", m.Name, m.Mountpoint, err)
				}
				return err == nil
			})
		}()
	}
	wg.Wait()
}

// reconcileRemoteMount mounts one remote folder as the database holds it
// now. A folder that is mounted already, or no longer in the database, is
// left alone.
func reconcileRemoteMount(ctx context.Context, st *store.Store, host driver.Host, id string) error {
	release, ok := st.TryMountOperation(id)
	if !ok {
		return errors.New("mount operation in progress")
	}
	defer release()
	mounts, err := st.ListRemoteMounts(ctx)
	if err != nil {
		return fmt.Errorf("list remote mounts: %w", err)
	}
	i := slices.IndexFunc(mounts, func(m domain.RemoteMount) bool { return m.ID == id })
	if i < 0 || host.IsMounted(ctx, mounts[i].Mountpoint) {
		return nil
	}
	m := mounts[i]
	var pw string
	secret, err := st.GetSecret(ctx, "remote_mount:"+m.ID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read secret: %w", err)
		}
	} else {
		pw = string(secret)
	}
	if err := host.MountRemote(ctx, m, pw); err != nil {
		return err
	}
	log.Printf("reconciled remote mount %q -> %s: mounted", m.Name, m.Mountpoint)
	return nil
}

// reconcileShares makes the host serve the shares the database holds. A share
// change is applied to the host first and committed second, so a process that
// died in between left the host with a share list the database never
// recorded: a share the database calls private could be open to guests. The
// database is the source of truth, and every start ends that window here.
//
// It goes through Store.ApplyShares, so it takes the same writer lock as a
// share edit and applies whatever is committed at that moment. The host only
// rewrites Diskyard's own Samba include and exports file, and with no shares
// and neither file present it writes nothing.
//
// The agent may not be up yet, or may be restarting. A failed attempt is
// logged and tried again (see keepTrying) until one works or the server
// stops.
func reconcileShares(ctx context.Context, st *store.Store, host store.ShareHost) {
	keepTrying(ctx, func(attempt int, retryIn time.Duration) bool {
		res, err := st.ApplyShares(ctx, host)
		if err == nil {
			log.Printf("shares on the host are in line with the database (attempt %d)", attempt)
			for _, w := range res.Warnings {
				log.Printf("warn: applying shares at startup: %s", w)
			}
			return true
		}
		if errors.Is(err, store.ErrHostHasShares) {
			log.Printf("warn: not touching the host's shares: %v; then restart diskyard-web", err)
			return true
		}
		if ctx.Err() == nil {
			log.Printf("warn: the host's shares are not yet in line with the database (attempt %d): %v; trying again in %s", attempt, err, retryIn)
		}
		return false
	})
}

// applyDeclarativeStartup runs the declarative part of `serve`. With a
// config file it reconciles the database and the host to the file; like the
// startup share reconciler it refuses to write over shares the host already
// serves from a database that has never held any,
// unless the file sets "prune": true and so claims to be the whole truth.
// Without a file the UI lock follows --declarative, so dropping the flag
// unlocks config edits again instead of leaving them locked for good.
func applyDeclarativeStartup(ctx context.Context, st *store.Store, host store.ShareHost, path string, lock bool) error {
	if path == "" {
		if err := st.SetDeclarativeLock(ctx, nil); err != nil {
			return fmt.Errorf("clear declarative lock: %w", err)
		}
		cfg, err := st.GetConfig(ctx)
		if err != nil {
			return fmt.Errorf("read config: %w", err)
		}
		if cfg.Declarative == lock {
			return nil
		}
		cfg.Declarative = lock
		if err := st.SaveConfig(ctx, cfg); err != nil {
			return fmt.Errorf("save declarative lock: %w", err)
		}
		return nil
	}
	decl, err := declarative.DecodeFile(path)
	if err != nil {
		return err
	}
	sum, err := declarative.Apply(ctx, st, host, decl)
	if err != nil {
		return fmt.Errorf("apply declarative config %s: %w", path, err)
	}
	log.Printf("applied declarative config %s (created=%d updated=%d unchanged=%d pruned=%d)",
		path, sum.SharesCreated, sum.SharesUpdated, sum.SharesUnchanged, sum.SharesPruned)
	for _, w := range sum.Warnings {
		log.Printf("warn: declarative config: %s", w)
	}
	return nil
}

// lockServer keeps a second web server off the same database, where it would
// run every scheduled job and send every alert twice. Commands do not take
// the lock: they work beside the server.
func lockServer(dbPath string) (release func(), err error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, fmt.Errorf("create db dir: %w", err)
	}
	return lockfile.Acquire(dbPath+".lock", "the Diskyard web server")
}

func runServer(ctx context.Context, st *store.Store, host driver.Host, settings serveSettings, mode string, prepare func(context.Context) error) error {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// An instance that cannot serve must not change the host or run missed jobs.
	tlsConfig, err := serverTLS(settings, os.Getenv("RUNTIME_DIRECTORY"))
	if err != nil {
		return err
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", settings.ListenAddr)
	if err != nil {
		return err
	}
	defer ln.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	if prepare != nil {
		if err := prepare(ctx); err != nil {
			return err
		}
	}

	// In the background: the console must come up even while the agent is
	// down or a remote server does not answer.
	reconcileCtx, stopReconcile := context.WithCancel(ctx)
	var reconciling sync.WaitGroup
	reconciling.Go(func() { reconcileShares(reconcileCtx, st, host) })
	reconciling.Go(func() { reconcileRemoteMounts(reconcileCtx, st, host) })
	defer func() {
		stopReconcile()
		// Let an apply or a mount that is under way finish before the store closes.
		reconciled := make(chan struct{})
		go func() {
			defer close(reconciled)
			reconciling.Wait()
		}()
		select {
		case <-reconciled:
		case <-time.After(5 * time.Second):
		}
	}()

	events := web.NewEventBroker()
	// The engines and the console share one remembered storage report.
	cached := web.JudgeStorage(web.CacheStorageReports(reconcileCtx, host, events), st)
	authMgr := auth.NewManager(st)
	jobEng := jobs.NewEngine(st, cached, events.Publish)
	alertEng := alerts.NewEngine(st, cached, events.Publish)
	metricsCol := metrics.NewCollector(st, cached, mode == "mock")

	if err := jobEng.Start(ctx); err != nil {
		return fmt.Errorf("start job engine: %w", err)
	}
	defer jobEng.Stop()
	// A share's recycle bin with a retention is emptied by a job kept for it.
	reconciling.Go(func() { jobEng.KeepRecycleJobs(reconcileCtx, time.Minute) })

	metricsCol.Start(ctx)
	defer metricsCol.Stop()

	// Alert evaluation (every minute), delivery and heartbeats run in the
	// background, independently of each other and of requests.
	alertCtx, stopAlerts := context.WithCancel(ctx)
	defer stopAlerts()
	alertEng.Start(alertCtx)

	srv := web.NewServer(st, cached, authMgr, jobEng, alertEng, metricsCol, events, version, mode, settings.SecureCookies)
	srv.TrustedProxies = settings.TrustedProxies
	// Activations that ended ok while the web was down, or between the
	// operation ending and its rule being recorded, are finished here, and
	// rules the machine left half-activated are reported.
	reconciling.Go(func() { srv.StartPlacementActivationReconcile(reconcileCtx) })
	httpSrv := &http.Server{
		TLSConfig:         tlsConfig,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}

	return serveHTTP(ctx, httpSrv, ln, mode)
}

// Shutdown closes the listener before it drains requests. Wait for both so
// a request finishing a write still has its store and job engine available.
func serveHTTP(ctx context.Context, srv *http.Server, ln net.Listener, mode string) error {
	srv.BaseContext = func(net.Listener) context.Context { return ctx }
	done := make(chan error, 1)
	go func() {
		if srv.TLSConfig != nil {
			log.Printf("diskyard-web %s (%s) listening on https://%s", version, mode, ln.Addr())
			done <- srv.ServeTLS(ln, "", "")
		} else {
			log.Printf("diskyard-web %s (%s) listening on http://%s", version, mode, ln.Addr())
			done <- srv.Serve(ln)
		}
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutCtx); err != nil {
			_ = srv.Close()
			return err
		}
		if err := <-done; err != http.ErrServerClosed {
			return err
		}
		return nil
	}
}

func seedDevState(ctx context.Context, st *store.Store, host driver.Host, pw string) error {
	authMgr := auth.NewManager(st)
	if found, err := authMgr.HasLocalAdmin(ctx); err != nil {
		return err
	} else if !found {
		if err := authMgr.SetAdminPassword(ctx, pw); err != nil {
			return err
		}
	}
	existing, _ := st.ListShares(ctx)
	if len(existing) == 0 {
		seedShares := []domain.Share{
			{
				Name: "media", Path: "/srv/media", Comment: "Movies, music and photos",
				SMB: domain.SMBConfig{
					Enabled: true, Browseable: true, Access: domain.AccessSecure,
					Users: map[string]string{"alice": domain.PermRW}, RecycleBin: true, RecycleRetentionDays: 30,
				},
				NFS: domain.NFSConfig{
					Enabled: true,
					Clients: []domain.NFSClient{{Host: "192.0.2.0/24", ReadOnly: true, Squash: domain.SquashRoot}},
				},
			},
			{
				Name: "documents", Path: "/srv/documents", Comment: "Private household documents",
				SMB: domain.SMBConfig{
					Enabled: true, Browseable: true, Access: domain.AccessPrivate,
					Users: map[string]string{"alice": domain.PermRW, "bob": domain.PermRO}, WindowsACLs: true, Audit: true,
				},
				NFS: domain.NFSConfig{Enabled: false},
			},
		}
		for _, sh := range seedShares {
			if _, _, err := st.SaveShare(ctx, host, sh, true); err != nil {
				return err
			}
		}
	}
	existingJobs, _ := st.ListJobs(ctx)
	if len(existingJobs) == 0 {
		_ = st.UpsertJob(ctx, domain.Job{
			ID: "job-snap-media", Name: "Daily ZFS Snapshot (media)", Kind: "snap.create",
			Schedule: "0 2 * * *", Enabled: true, Spec: json.RawMessage(`{"shareName":"media","prefix":"daily","keepCount":14}`),
		})
		_ = st.UpsertJob(ctx, domain.Job{
			ID: "job-backup-docs", Name: "Nightly Restic Backup (documents)", Kind: "backup.restic",
			Schedule: "30 2 * * *", Enabled: true, Spec: json.RawMessage(`{"repo":"s3:backups.example.com/nas","paths":["/srv/documents"],"keepDaily":7,"keepWeekly":4}`),
		})
		if err := seedDevUsage(ctx, st, "job-backup-docs", "s3:backups.example.com/nas"); err != nil {
			return err
		}
		_ = st.UpsertJob(ctx, domain.Job{
			ID: "job-mirror-media", Name: "Offsite Cloud Mirror (media)", Kind: "mirror.rclone",
			Schedule: "0 3 * * 6", Enabled: true, Spec: json.RawMessage(`{"shareName":"media","remoteName":"b2-offsite","destPath":"media","maxDelete":50}`),
		})
		_ = st.UpsertJob(ctx, domain.Job{
			ID: "job-scrub-tank", Name: "Weekly ZFS Scrub (tank)", Kind: "maint.scrub",
			Schedule: "0 4 * * 0", Enabled: true, Spec: json.RawMessage(`{"kind":"zfs","pool":"tank"}`),
		})
		_ = st.UpsertJob(ctx, domain.Job{
			ID: "job-recycle-media", Name: "Prune media recycle bin", Kind: "recycle.prune",
			Schedule: "30 4 * * *", Enabled: true, Spec: json.RawMessage(`{"shareName":"media","olderThanDays":30}`),
		})
	}
	return nil
}

// seedDevUsage gives the demo's backup a month of nightly measurements, up
// to what the demo host measures, and a price.
func seedDevUsage(ctx context.Context, st *store.Store, jobID, repo string) error {
	now := time.Now()
	const days = 30
	for d := days; d >= 1; d-- {
		// About 400 MB a night, and old versions that go once a week.
		old := int64(15_000_000_000) - int64(d%7)*450_000_000
		size := domain.RepoSize{CurrentBytes: 136_400_000_000 - int64(d)*412_000_000, OldBytes: &old, Method: domain.RepoMeasuredS3Versions}
		if err := st.SaveRepoSize(ctx, repo, size, now.Add(-time.Duration(d)*24*time.Hour)); err != nil {
			return err
		}
	}
	old := int64(15_000_000_000)
	at := now.Add(-3 * time.Hour)
	if err := st.SaveRepoSize(ctx, repo, domain.RepoSize{CurrentBytes: 136_400_000_000, OldBytes: &old, Method: domain.RepoMeasuredS3Versions}, at); err != nil {
		return err
	}
	if err := st.SaveBackupAdded(ctx, jobID, repo, 412_000_000, at); err != nil {
		return err
	}
	perTB := 6.95
	return st.SetRepoPrice(ctx, repo, domain.RepoPrice{PerTB: &perTB, FreeGB: 10})
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
