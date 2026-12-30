package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"

	"diskyard/internal/domain"
)

type verifyBackupReq struct {
	Repo             string                 `json:"repo"`
	Creds            domain.RepoCredentials `json:"creds"`
	Engine           string                 `json:"engine,omitempty"`
	ReadDataSubset   string                 `json:"readDataSubset,omitempty"`
	VerifyRandomFile bool                   `json:"verifyRandomFile"`
	MaxSampleMB      int                    `json:"maxSampleMB"`
}

type watchBackupReq struct {
	Tool      string                 `json:"tool"`
	Repo      string                 `json:"repo"`
	Creds     domain.RepoCredentials `json:"creds"`
	Namespace string                 `json:"namespace,omitempty"`
	Engine    string                 `json:"engine,omitempty"`
}

// Output is []byte so the listing crosses the socket byte-for-byte.
type watchBackupResp struct {
	Output []byte `json:"output"`
}

func (s *Server) handleVerifyBackup(w http.ResponseWriter, r *http.Request) {
	var req verifyBackupReq
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkBackupRepoPolicy("restic", req.Repo); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	// A check waits for a backup of the same repository, and a backup for it.
	s.streamRun(w, r, repositoryDest(req.Repo), func(logOut io.Writer) (any, error) {
		var buf bytes.Buffer
		sum, err := s.Host.VerifyBackup(r.Context(), req.Repo, req.Creds, req.Engine, req.ReadDataSubset, req.VerifyRandomFile, req.MaxSampleMB, io.MultiWriter(logOut, &buf))
		if err != nil && buf.Len() > 0 {
			// Keep the tool's own output with the failure: it is the diagnosis.
			err = fmt.Errorf("%w\n%s", err, strings.TrimSpace(buf.String()))
		}
		return runSummaryResp{Summary: sum}, err
	})
}

func (s *Server) handleWatchExternalBackup(w http.ResponseWriter, r *http.Request) {
	var req watchBackupReq
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkBackupRepoPolicy(req.Tool, req.Repo); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	out, err := s.Host.WatchExternalBackup(r.Context(), req.Tool, req.Repo, req.Creds, req.Namespace, req.Engine)
	writeRPCResp(w, watchBackupResp{Output: []byte(out)}, err)
}

var (
	// restic backends that never touch the agent's own filesystem.
	resticRemotePrefixes = []string{"s3:", "b2:", "azure:", "gs:", "swift:", "rest:", "sftp:", "rclone:"}
	// rclone:<configured remote>:<path>. An empty remote (":local:...") or a
	// bare path would make rclone read the local filesystem.
	rcloneRemoteRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*:`)
	// borg scp-style remote: [user@]host:path, no '/' before the first ':'.
	borgSCPRe = regexp.MustCompile(`^([^@/:\s]+@)?(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9][A-Za-z0-9.-]*):`)
)

// checkBackupRepoPolicy lets a backup tool run as root against a repository
// only when that repository is remote, or a local path inside the agent's
// own ShareRoots. Otherwise a compromised web process could point restic,
// borg or kopia at /etc or /root and read what only root may read.
func (s *Server) checkBackupRepoPolicy(tool, repo string) error {
	if strings.TrimSpace(repo) == "" || strings.HasPrefix(repo, "-") {
		return errors.New("repository must be non-empty and cannot start with '-'")
	}
	for _, r := range repo {
		if r < 0x20 || r == 0x7f {
			return errors.New("repository contains control characters")
		}
	}
	local, isLocal, err := backupRepoLocalPath(tool, repo)
	if err != nil {
		return err
	}
	if !isLocal {
		return nil
	}
	if !filepath.IsAbs(local) {
		return fmt.Errorf("local %s repository %q must be an absolute path inside agent policy shareRoots", tool, domain.HideRepoLogin(repo))
	}
	if err := s.checkPathInsidePolicy(local); err != nil {
		if domain.HideRepoLogin(local) != local {
			return fmt.Errorf("local %s repository %q must be a clean absolute path inside agent policy shareRoots", tool, domain.HideRepoLogin(repo))
		}
		return fmt.Errorf("%s repository: %w", tool, err)
	}
	return nil
}

// backupRepoLocalPath reports whether repo names a path on this host and,
// if so, which one.
func backupRepoLocalPath(tool, repo string) (string, bool, error) {
	switch tool {
	case "restic":
		if rest, ok := strings.CutPrefix(repo, "local:"); ok {
			return rest, true, nil
		}
		for _, p := range resticRemotePrefixes {
			if !strings.HasPrefix(repo, p) {
				continue
			}
			if p == "rclone:" {
				target := strings.TrimPrefix(repo, p)
				if !rcloneRemoteRe.MatchString(target) || strings.HasPrefix(strings.ToLower(target), "local:") {
					return "", false, fmt.Errorf("restic rclone repository %q must name a configured rclone remote", domain.HideRepoLogin(repo))
				}
			}
			return "", false, nil
		}
		return repo, true, nil
	case "borg":
		if rest, ok := strings.CutPrefix(repo, "file://"); ok {
			return rest, true, nil
		}
		if strings.HasPrefix(repo, "ssh://") || borgSCPRe.MatchString(repo) {
			return "", false, nil
		}
		return repo, true, nil
	case "kopia":
		// "default" is root's own kopia config; anything else is a config file.
		if repo == "default" {
			return "", false, nil
		}
		return repo, true, nil
	case "pbs":
		// [[user@]host[:port]:]datastore — an API endpoint, never a path.
		if strings.Contains(repo, "/") {
			return "", false, errors.New("the PBS repository is not a valid [[user@]host[:port]:]datastore")
		}
		return "", false, nil
	default:
		return "", false, fmt.Errorf("unsupported backup tool %q", tool)
	}
}

// --- Client methods implementing driver.Host ---

func (c *Client) VerifyBackup(ctx context.Context, repo string, creds domain.RepoCredentials, engine, readDataSubset string, verifyRandomFile bool, maxSampleMB int, logOut io.Writer) (string, error) {
	var out runSummaryResp
	if err := c.callStream(ctx, "/rpc/backup/verify", verifyBackupReq{
		Repo: repo, Creds: creds, Engine: engine, ReadDataSubset: readDataSubset,
		VerifyRandomFile: verifyRandomFile, MaxSampleMB: maxSampleMB,
	}, &out, logOut); err != nil {
		return "", err
	}
	return out.Summary, nil
}

func (c *Client) WatchExternalBackup(ctx context.Context, tool, repo string, creds domain.RepoCredentials, namespace, engine string) (string, error) {
	var out watchBackupResp
	if err := c.call(ctx, "/rpc/backup/watch", watchBackupReq{Tool: tool, Repo: repo, Creds: creds, Namespace: namespace, Engine: engine}, &out); err != nil {
		return "", err
	}
	return string(out.Output), nil
}
