package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"diskyard/internal/agent"
	"diskyard/internal/alerts"
	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/mcp"
	"diskyard/internal/metrics"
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
	var listenAddr, tlsCert, tlsKey string
	var secureCookies bool
	var declarative bool
	serveCmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the unprivileged web console & API (connects to diskyardd)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, host, err := openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			if declarative {
				cfg, _ := st.GetConfig(cmd.Context())
				cfg.Declarative = true
				_ = st.SaveConfig(cmd.Context(), cfg)
			}
			return runServer(cmd.Context(), st, host, listenAddr, tlsCert, tlsKey, "linux", secureCookies || (tlsCert != "" && tlsKey != ""))
		},
	}
	serveCmd.Flags().StringVar(&listenAddr, "listen", "127.0.0.1:8480", "HTTP/HTTPS listen address")
	serveCmd.Flags().StringVar(&tlsCert, "tls-cert", "", "Optional TLS certificate PEM file for direct HTTPS")
	serveCmd.Flags().StringVar(&tlsKey, "tls-key", "", "Optional TLS private key PEM file for direct HTTPS")
	serveCmd.Flags().BoolVar(&secureCookies, "secure-cookies", true, "Set Secure flag on session cookies")
	serveCmd.Flags().BoolVar(&declarative, "declarative", false, "Lock UI config edits (GitOps declarative mode)")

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
			return runServer(cmd.Context(), st, host, devListen, "", "", "mock", false)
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

	// share / user / storage / job subcommands
	shareCmd := &cobra.Command{Use: "share", Short: "Manage SMB/NFS shares"}
	shareCmd.AddCommand(&cobra.Command{
		Use: "list", Short: "List shares",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := store.Open(dbPath, keyPath)
			if err != nil {
				return err
			}
			defer st.Close()
			list, err := st.ListShares(cmd.Context())
			if err != nil {
				return err
			}
			return printJSON(list)
		},
	})

	userCmd := &cobra.Command{Use: "user", Short: "Manage Samba share users"}
	userCmd.AddCommand(&cobra.Command{
		Use: "list", Short: "List share users",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, host, err := openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			users, err := host.ListUsers(cmd.Context())
			if err != nil {
				return err
			}
			return printJSON(users)
		},
	})

	storageCmd := &cobra.Command{
		Use: "storage", Short: "Inspect disks, SMART health, and storage pools",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, host, err := openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			rep, err := host.InspectStorage(cmd.Context())
			if err != nil {
				return err
			}
			return printJSON(rep)
		},
	}

	jobCmd := &cobra.Command{Use: "job", Short: "List or trigger unified protection/maintenance jobs"}
	jobCmd.AddCommand(&cobra.Command{
		Use: "list", Short: "List jobs",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := store.Open(dbPath, keyPath)
			if err != nil {
				return err
			}
			defer st.Close()
			list, err := st.ListJobs(cmd.Context())
			if err != nil {
				return err
			}
			return printJSON(list)
		},
	})

	root.AddCommand(serveCmd, devCmd, openapiCmd, mcpCmd, passwdCmd, setupCmd, statusCmd, shareCmd, userCmd, storageCmd, jobCmd)
	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

func runServer(ctx context.Context, st *store.Store, host driver.Host, addr, tlsCert, tlsKey, mode string, secureCookies bool) error {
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
		cfg, _ := st.GetConfig(ctx)
		for _, sh := range seedShares {
			_, _ = st.UpsertShare(ctx, sh, nil)
		}
		_, _ = host.ApplyShares(ctx, cfg, seedShares)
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
