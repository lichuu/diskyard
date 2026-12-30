package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"

	"diskyard/internal/agent"
	"diskyard/internal/driver"
	"diskyard/internal/lockfile"
)

// version is set at build time from packaging/version.sh.
var version = "dev"

func main() {
	socketPath := flag.String("socket", "/run/diskyard/agent.sock", "Unix domain socket path")
	allowUser := flag.String("allow-user", "_diskyard", "Unprivileged user allowed to connect via SO_PEERCRED (root is always allowed)")
	policyPath := flag.String("policy", "/etc/diskyard/agent.json", "Root-owned agent policy JSON (shareRoots, sambaMain, sambaInclude, nfsExports, allowBackupHooks, allowLVMSnapshots, declarativeUsers)")
	mockMode := flag.Bool("mock", false, "Use in-memory mock driver (testing only)")
	stateDir := flag.String("state-dir", "/var/lib/diskyardd", "Root-owned directory for the record of storage operations (systemd StateDirectory)")
	flag.Parse()

	policy, err := agent.LoadPolicy(*policyPath)
	if err != nil {
		log.Fatalf("diskyardd policy: %v", err)
	}

	allowed := map[uint32]bool{0: true}
	groupID := -1
	if *allowUser != "" {
		if u, err := user.Lookup(*allowUser); err == nil {
			if uid, err := strconv.ParseUint(u.Uid, 10, 32); err == nil {
				allowed[uint32(uid)] = true
			}
			if gid, err := strconv.Atoi(u.Gid); err == nil {
				groupID = gid
			}
		} else {
			log.Printf("warning: user %q not found (%v); allowing current UID %d", *allowUser, err, os.Getuid())
			allowed[uint32(os.Getuid())] = true
		}
	}

	var host driver.Host
	if *mockMode {
		host = driver.NewMock()
	} else {
		h := driver.NewLinux()
		h.DeclarativeUsers = policy.DeclarativeUsers
		h.ShareRoots = policy.ShareRoots
		if *stateDir != "" {
			if err := os.MkdirAll(*stateDir, 0o700); err != nil {
				log.Printf("warning: state directory %s: %v; storage operations are not kept across restarts", *stateDir, err)
			} else {
				// Loading the records resumes or closes the operations in
				// them, so no other agent may be running them.
				unlock, err := lockfile.Acquire(filepath.Join(*stateDir, "agent.lock"), "diskyardd")
				if err != nil {
					log.Fatalf("diskyardd: %v", err)
				}
				defer unlock()
				h.UseStateDir(*stateDir)
			}
		}
		host = h
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv := &agent.Server{Host: host, AllowedUIDs: allowed, Policy: policy, PolicyPath: *policyPath}
	log.Printf("diskyardd %s listening on unix://%s (SO_PEERCRED enforced)", version, *socketPath)
	if err := srv.Serve(ctx, *socketPath, groupID); err != nil {
		log.Fatalf("diskyardd: %v", err)
	}
}
