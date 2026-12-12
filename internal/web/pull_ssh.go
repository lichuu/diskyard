package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"diskyard/internal/jobs"

	"github.com/danielgtaylor/huma/v2"
)

// RegisterPullSSHOps registers SSH pull backup testing operations on api.
func RegisterPullSSHOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "testPullSSHConnection",
		Method:      http.MethodPost,
		Path:        "/api/v1/backups/ssh/test",
		Summary:     "Test SSH connectivity and remote path readability for a pull backup source",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			SSHHost       string `json:"sshHost"`
			Port          int    `json:"port,omitempty"`
			RemotePath    string `json:"remotePath"`
			PrivateKeyPEM string `json:"privateKeyPem,omitempty"`
			Secret        string `json:"secret,omitempty"`
		}
	}) (*struct{ Body jobs.SSHTestResult }, error) {
		if _, err := requireScope(ctx, "jobs:run"); err != nil {
			return nil, err
		}
		keyPEM := in.Body.PrivateKeyPEM
		if keyPEM == "" {
			keyPEM = in.Body.Secret
		}
		res, err := jobs.TestSSHConnection(ctx, in.Body.SSHHost, in.Body.Port, in.Body.RemotePath, keyPEM)
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		return &struct{ Body jobs.SSHTestResult }{Body: res}, nil
	})
}

type sshHostKeyScanOutput struct {
	Body struct {
		Host           string                 `json:"host"`
		Port           int                    `json:"port"`
		KnownHostsPath string                 `json:"knownHostsPath,omitempty"`
		Keys           []jobs.SSHHostKeyEntry `json:"keys"`
	}
}

type sshHostKeyTrustOutput struct {
	Body struct {
		OK             bool                 `json:"ok"`
		KnownHostsPath string               `json:"knownHostsPath"`
		Key            jobs.SSHHostKeyEntry `json:"key"`
	}
}

// registerSSHHostKeyOps registers host key scanning and pinning for SSH pull
// backups. Pinning writes an audit entry, so it needs the Server's store.
func (s *Server) registerSSHHostKeyOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "scanSSHHostKey",
		Method:      http.MethodPost,
		Path:        "/api/v1/backups/ssh/hostkey/scan",
		Summary:     "Fetch an SSH server's host keys and SHA-256 fingerprints for pinning",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			SSHHost string `json:"sshHost"`
			Port    int    `json:"port,omitempty"`
		}
	}) (*sshHostKeyScanOutput, error) {
		if _, err := requireScope(ctx, "jobs:run"); err != nil {
			return nil, err
		}
		keys, err := jobs.ScanSSHHostKey(ctx, in.Body.SSHHost, in.Body.Port)
		if err != nil {
			return nil, sshHostKeyError(err)
		}
		out := &sshHostKeyScanOutput{}
		out.Body.Host = keys[0].Host
		out.Body.Port = keys[0].Port
		out.Body.Keys = keys
		if p, perr := jobs.ResolveKnownHostsPath(); perr == nil {
			out.Body.KnownHostsPath = p
		}
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "trustSSHHostKey",
		Method:      http.MethodPost,
		Path:        "/api/v1/backups/ssh/hostkey/trust",
		Summary:     "Pin a scanned SSH host key in diskyard's known_hosts after fingerprint confirmation",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			SSHHost     string `json:"sshHost"`
			Port        int    `json:"port,omitempty"`
			KeyLine     string `json:"keyLine"`
			Fingerprint string `json:"fingerprint"`
		}
	}) (*sshHostKeyTrustOutput, error) {
		p, err := requireScope(ctx, "jobs:run")
		if err != nil {
			return nil, err
		}
		path, err := jobs.ResolveKnownHostsPath()
		if err != nil {
			return nil, huma.Error503ServiceUnavailable(err.Error())
		}
		entry, err := jobs.TrustSSHHostKey(path, in.Body.SSHHost, in.Body.Port, in.Body.KeyLine, in.Body.Fingerprint)
		if err != nil {
			if errors.Is(err, jobs.ErrHostKeyFingerprintMismatch) {
				s.audit(ctx, p, "ssh.hostkey.trust", in.Body.SSHHost, "denied", "fingerprint mismatch")
			}
			return nil, sshHostKeyError(err)
		}
		s.audit(ctx, p, "ssh.hostkey.trust", fmt.Sprintf("%s:%d", entry.Host, entry.Port), "ok", entry.KeyType+" "+entry.Fingerprint)
		out := &sshHostKeyTrustOutput{}
		out.Body.OK = true
		out.Body.KnownHostsPath = path
		out.Body.Key = entry
		return out, nil
	})
}

func sshHostKeyError(err error) error {
	switch {
	case errors.Is(err, jobs.ErrInvalidSSHHostKeyRequest):
		return huma.Error400BadRequest(err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return huma.Error504GatewayTimeout(err.Error())
	case errors.Is(err, jobs.ErrPullToolNotFound):
		return huma.Error503ServiceUnavailable(err.Error())
	default:
		return huma.Error502BadGateway(err.Error())
	}
}
