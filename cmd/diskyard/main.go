package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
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
	"diskyard/internal/mcp"
	"diskyard/internal/metrics"
	"diskyard/internal/migrate"
	"diskyard/internal/store"
	"diskyard/internal/web"

	"github.com/spf13/cobra"
)

var version = "2.0.0-dev"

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
			trustedProxies, err := parseTrustedProxies(trustedProxiesRaw)
			if err != nil {
				return err
			}
			st, host, err := openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			if err := applyDeclarativeStartup(cmd.Context(), st, host, declarativeConfigPath, declarativeMode); err != nil {
				return err
			}
			return runServer(cmd.Context(), st, host, listenAddr, tlsCert, tlsKey, "linux", secureCookies || (tlsCert != "" && tlsKey != ""), trustedProxies)
		},
	}
	serveCmd.Flags().StringVar(&listenAddr, "listen", "127.0.0.1:8480", "HTTP/HTTPS listen address")
	serveCmd.Flags().StringVar(&tlsCert, "tls-cert", "", "Optional TLS certificate PEM file for direct HTTPS")
	serveCmd.Flags().StringVar(&tlsKey, "tls-key", "", "Optional TLS private key PEM file for direct HTTPS")
	serveCmd.Flags().BoolVar(&secureCookies, "secure-cookies", true, "Set Secure flag on session cookies")
	serveCmd.Flags().BoolVar(&declarativeMode, "declarative", false, "Lock UI config edits (GitOps declarative mode)")
	serveCmd.Flags().StringVar(&declarativeConfigPath, "config", "", "Optional declarative JSON config file to reconcile on startup (enables declarative mode)")
	serveCmd.Flags().StringVar(&trustedProxiesRaw, "trusted-proxies", "", "Comma-separated trusted reverse proxy IPs or CIDRs (e.g. 127.0.0.1/32,::1/128,10.0.0.0/8)")

	// dev: single-process in-memory mock host + local SQLite DB in .dev/v2
	var devDir, devListen, devPassword string
	devCmd := &cobra.Command{
		Use:   "dev",
		Short: "Run a zero-root local dev server with a realistic in-memory host",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := os.MkdirAll(devDir, 0o700); err != nil {
				return err
			}
			st, err := store.Open(filepath.Join(devDir, "diskyard.db"), filepath.Join(devDir, "master.key"))
			if err != nil {
				return err
			}
			defer st.Close()
			host := driver.NewMock()
			if err := seedDevState(cmd.Context(), st, host, devPassword); err != nil {
				return err
			}
			log.Printf("dev mode ready — password: %q | OpenAPI docs: http://%s/api/docs", devPassword, devListen)
			return runServer(cmd.Context(), st, host, devListen, "", "", "mock", false, nil)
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
			st, host, err := openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			ev := web.NewEventBroker()
			srv := &mcp.Server{
				Store:   st,
				Host:    host,
				Jobs:    jobs.NewEngine(st, host, ev.Publish),
				Alerts:  alerts.NewEngine(st, host, ev.Publish),
				Metrics: metrics.NewCollector(st, host, false),
				Version: version,
			}
			return srv.ServeStdio(cmd.Context(), os.Stdin, os.Stdout, allowChanges)
		},
	}
	mcpCmd.Flags().BoolVar(&allowChanges, "allow-changes", false, "Allow mutating MCP tools (default read-only)")

	// passwd / setup / status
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
			cfg, _ := st.GetConfig(cmd.Context())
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
			cfg, _ := st.GetConfig(cmd.Context())
			shares, _ := st.ListShares(cmd.Context())
			hs, err := host.Status(cmd.Context(), cfg, shares)
			if err != nil {
				return err
			}
			return printJSON(hs)
		},
	}

	root.AddCommand(serveCmd, devCmd, openapiCmd, mcpCmd, passwdCmd, setupCmd, statusCmd, newMigrateCmd(&dbPath, &keyPath, &socketPath))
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
		blocked, reason, err := firstStartupBlocked(ctx, st, host)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("warn: cannot tell yet whether the host's shares are safe to replace (attempt %d): %v; trying again in %s", attempt, err, retryIn)
			}
			return false
		}
		if blocked {
			log.Printf("warn: not touching the host's shares: the database has never held shares, but %s. Run 'diskyard migrate --dry-run' then 'diskyard migrate --apply' to bring them in (or import them), then restart diskyard-web", reason)
			return true
		}
		res, err := st.ApplyShares(ctx, host)
		if err == nil {
			if err := st.MarkSharesInitialized(ctx); err != nil {
				log.Printf("warn: mark shares initialized: %v", err)
			}
			log.Printf("shares on the host are in line with the database (attempt %d)", attempt)
			for _, w := range res.Warnings {
				log.Printf("warn: applying shares at startup: %s", w)
			}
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
// serves from a database that has never held any (an unmigrated V1 install),
// unless the file sets "prune": true and so claims to be the whole truth.
// Without a file the UI lock follows --declarative, so dropping the flag
// unlocks config edits again instead of leaving them locked for good.
func applyDeclarativeStartup(ctx context.Context, st *store.Store, host store.ShareHost, path string, lock bool) error {
	if path == "" {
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
	blocked, reason, err := firstStartupBlocked(ctx, st, host)
	if err != nil {
		return fmt.Errorf("apply declarative config %s: cannot tell whether the host's shares are safe to replace: %w", path, err)
	}
	if blocked && !decl.Prune {
		return fmt.Errorf("apply declarative config %s: refusing to replace the host's shares: the database has never held shares, but %s. Run 'diskyard migrate --apply' first, or set \"prune\": true to make this file replace them", path, reason)
	}
	sum, err := declarative.Apply(ctx, st, host, decl)
	if err != nil {
		return fmt.Errorf("apply declarative config %s: %w", path, err)
	}
	if err := st.MarkSharesInitialized(ctx); err != nil {
		log.Printf("warn: mark shares initialized: %v", err)
	}
	log.Printf("applied declarative config %s (created=%d updated=%d unchanged=%d pruned=%d)",
		path, sum.SharesCreated, sum.SharesUpdated, sum.SharesUnchanged, sum.SharesPruned)
	for _, w := range sum.Warnings {
		log.Printf("warn: declarative config: %s", w)
	}
	return nil
}

// shareStatusHost is the part of the host agent that reports whether the
// host's generated share files match a share list.
type shareStatusHost interface {
	Status(context.Context, domain.SystemConfig, []domain.Share) (domain.HostStatus, error)
}

// firstStartupBlocked reports whether reconcileShares must leave the host
// alone. A database that has never held a share (a fresh install, or V2
// started over a V1 install before 'diskyard migrate') would otherwise write
// empty Samba and NFS files over shares people are using. It is blocked
// while the database is in that state and the host has share files with
// shares in them, or V1 state that has not been migrated. Any error is
// returned rather than read as "safe".
func firstStartupBlocked(ctx context.Context, st *store.Store, host store.ShareHost) (bool, string, error) {
	shares, err := st.ListShares(ctx)
	if err != nil {
		return false, "", fmt.Errorf("list shares: %w", err)
	}
	initialized, err := st.IsSharesInitialized(ctx)
	if err != nil {
		return false, "", fmt.Errorf("read shares_initialized: %w", err)
	}
	if len(shares) > 0 || initialized {
		return false, "", nil
	}
	cfg, err := st.GetConfig(ctx)
	if err != nil {
		return false, "", fmt.Errorf("read config: %w", err)
	}
	if found, what := migrate.HasExistingHostShares(
		cfg.SambaInclude,
		cfg.NFSExports,
		filepath.Join(migrate.DefaultV1Dir, "state.json"),
		filepath.Join(migrate.DefaultV1Dir, "settings.json"),
		filepath.Join(migrate.DefaultV1Dir, "config.json"),
		migrate.DefaultV1ConfigPath,
	); found {
		return true, "the host already has " + strings.Join(what, "; "), nil
	}
	// The web process may not be able to read every file; the root agent can.
	if sh, ok := host.(shareStatusHost); ok {
		hs, err := sh.Status(ctx, cfg, nil)
		if err != nil {
			return false, "", fmt.Errorf("host status: %w", err)
		}
		if !hs.InSync {
			return true, fmt.Sprintf("the host agent reports shares in %s or %s", cfg.SambaInclude, cfg.NFSExports), nil
		}
	}
	return false, "", nil
}

func runServer(ctx context.Context, st *store.Store, host driver.Host, addr, tlsCert, tlsKey, mode string, secureCookies bool, trustedProxies []netip.Prefix) error {
	// In the background: the console must come up even while the agent is
	// down or a remote server does not answer.
	reconcileCtx, stopReconcile := context.WithCancel(ctx)
	var reconciling sync.WaitGroup
	reconciling.Add(2)
	go func() {
		defer reconciling.Done()
		reconcileShares(reconcileCtx, st, host)
	}()
	go func() {
		defer reconciling.Done()
		reconcileRemoteMounts(reconcileCtx, st, host)
	}()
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
	authMgr := auth.NewManager(st)
	jobEng := jobs.NewEngine(st, host, events.Publish)
	alertEng := alerts.NewEngine(st, host, events.Publish)
	metricsCol := metrics.NewCollector(st, host, mode == "mock")

	if err := jobEng.Start(ctx); err != nil {
		return fmt.Errorf("start job engine: %w", err)
	}
	defer jobEng.Stop()

	metricsCol.Start(ctx)
	defer metricsCol.Stop()

	// Background alert evaluation loop (every 60s)
	alertCtx, stopAlerts := context.WithCancel(ctx)
	defer stopAlerts()
	go func() {
		_, _ = alertEng.Evaluate(alertCtx)
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-alertCtx.Done():
				return
			case <-t.C:
				_, _ = alertEng.Evaluate(alertCtx)
			}
		}
	}()

	srv := web.NewServer(st, host, authMgr, jobEng, alertEng, metricsCol, events, version, mode, secureCookies)
	srv.TrustedProxies = trustedProxies
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}

	sigCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		<-sigCtx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	if tlsCert != "" && tlsKey != "" {
		log.Printf("diskyard-web %s (%s) listening on https://%s", version, mode, addr)
		if err := httpSrv.ListenAndServeTLS(tlsCert, tlsKey); err != nil && err != http.ErrServerClosed {
			return err
		}
		return nil
	}
	log.Printf("diskyard-web %s (%s) listening on http://%s", version, mode, addr)
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

func seedDevState(ctx context.Context, st *store.Store, host driver.Host, pw string) error {
	authMgr := auth.NewManager(st)
	if !authMgr.HasAdminPassword(ctx) {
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

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
