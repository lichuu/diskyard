package web

import (
	"context"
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
		if _, err := requireScope(ctx, "jobs:write"); err != nil {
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
