package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"diskyard/internal/domain"
	"diskyard/internal/jobs"
	"diskyard/internal/store"

	"github.com/danielgtaylor/huma/v2"
)

// resticPasswordForRepo looks up the repository password stored either directly
// under "restic:<repo>" or on any configured backup.restic job matching repo.
func (s *Server) resticPasswordForRepo(ctx context.Context, repo string) string {
	if repo == "" {
		return ""
	}
	if b, err := s.Store.GetSecret(ctx, "restic:"+repo); err == nil {
		return string(b)
	}
	if list, err := s.Store.ListJobs(ctx); err == nil {
		for _, j := range list {
			if j.Kind != "backup.restic" {
				continue
			}
			var spec struct {
				Repo       string `json:"repo"`
				SecretName string `json:"secretName"`
			}
			if json.Unmarshal(j.Spec, &spec) == nil && spec.Repo == repo && spec.SecretName != "" {
				if b, err := s.Store.GetSecret(ctx, spec.SecretName); err == nil {
					return string(b)
				}
			}
		}
	}
	return ""
}

// registerFeatureOps wires Phase 2, 3, and 4 OpenAPI 3.1 endpoints:
// snapshots, cloud remotes (rclone), backup restore, remote mounts, alerts, and SQLite metrics.
func (s *Server) registerFeatureOps(api huma.API) {
	// --- Share Snapshots (ZFS / Btrfs) ---
	huma.Register(api, huma.Operation{
		OperationID: "listSnapshots",
		Method:      http.MethodGet,
		Path:        "/api/v1/shares/{name}/snapshots",
		Summary:     "List ZFS/Btrfs snapshots for a share",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, in *struct {
		Name string `path:"name"`
	}) (*struct {
		Body struct {
			Snapshots []domain.Snapshot `json:"snapshots"`
		}
	}, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		sh, err := s.Store.GetShare(ctx, in.Name)
		if err != nil {
			return nil, huma.Error404NotFound("share not found")
		}
		snaps, err := s.Host.ListSnapshots(ctx, sh.Name, sh.Path)
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		out := &struct {
			Body struct {
				Snapshots []domain.Snapshot `json:"snapshots"`
			}
		}{}
		out.Body.Snapshots = snaps
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "createSnapshot",
		Method:      http.MethodPost,
		Path:        "/api/v1/shares/{name}/snapshots",
		Summary:     "Take a ZFS/Btrfs snapshot of a share now",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, in *struct {
		Name string `path:"name"`
		Body struct {
			SnapName string `json:"snapName"`
		}
	}) (*struct{ Body domain.Snapshot }, error) {
		p, err := requireScope(ctx, "jobs:run")
		if err != nil {
			return nil, err
		}
		sh, err := s.Store.GetShare(ctx, in.Name)
		if err != nil {
			return nil, huma.Error404NotFound("share not found")
		}
		snap, err := s.Host.CreateSnapshot(ctx, sh.Name, sh.Path, in.Body.SnapName)
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		s.audit(ctx, p, "snapshot.create", sh.Name+"@"+snap.Name, "ok", snap.Backend)
		s.Events.Publish("jobs")
		return &struct{ Body domain.Snapshot }{Body: snap}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "deleteSnapshot",
		Method:      http.MethodDelete,
		Path:        "/api/v1/shares/{name}/snapshots/{snap}",
		Summary:     "Delete a ZFS/Btrfs snapshot",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, in *struct {
		Name string `path:"name"`
		Snap string `path:"snap"`
	}) (*struct{ Body map[string]bool }, error) {
		p, err := requireScope(ctx, "jobs:run")
		if err != nil {
			return nil, err
		}
		sh, err := s.Store.GetShare(ctx, in.Name)
		if err != nil {
			return nil, huma.Error404NotFound("share not found")
		}
		if err := s.Host.DeleteSnapshot(ctx, sh.Name, sh.Path, in.Snap); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		s.audit(ctx, p, "snapshot.delete", sh.Name+"@"+in.Snap, "ok", "")
		return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
	})

	// --- Cloud Remotes (rclone — full UI setup) ---
	huma.Register(api, huma.Operation{
		OperationID: "listCloudRemotes",
		Method:      http.MethodGet,
		Path:        "/api/v1/cloud/remotes",
		Summary:     "List configured rclone cloud remotes",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, _ *struct{}) (*struct {
		Body struct {
			Remotes []domain.CloudRemote `json:"remotes"`
		}
	}, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		list, err := s.Host.ListCloudRemotes(ctx)
		if err != nil {
			return nil, huma.Error502BadGateway(err.Error())
		}
		out := &struct {
			Body struct {
				Remotes []domain.CloudRemote `json:"remotes"`
			}
		}{}
		out.Body.Remotes = list
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "saveCloudRemote",
		Method:      http.MethodPost,
		Path:        "/api/v1/cloud/remotes",
		Summary:     "Create or update an rclone cloud remote directly from UI/API",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			Remote  domain.CloudRemote `json:"remote"`
			Secrets map[string]string  `json:"secrets,omitempty" doc:"Secret fields by rclone key; a field left out keeps its stored value"`
			Secret  string             `json:"secret,omitempty" doc:"Deprecated: the provider's main secret (S3 secret key, B2 application key, password)"`
		}
	}) (*struct{ Body map[string]bool }, error) {
		p, err := requireScope(ctx, "jobs:run")
		if err != nil {
			return nil, err
		}
		secrets := in.Body.Secrets
		if secrets == nil {
			secrets = domain.LegacyRemoteSecret(in.Body.Remote.Provider, in.Body.Secret)
		}
		if err := s.Host.SaveCloudRemote(ctx, in.Body.Remote, secrets); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		s.audit(ctx, p, "cloud.remote.save", in.Body.Remote.Name, "ok", in.Body.Remote.Provider)
		return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "deleteCloudRemote",
		Method:      http.MethodDelete,
		Path:        "/api/v1/cloud/remotes/{name}",
		Summary:     "Delete an rclone cloud remote",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, in *struct {
		Name string `path:"name"`
	}) (*struct{ Body map[string]bool }, error) {
		p, err := requireScope(ctx, "jobs:run")
		if err != nil {
			return nil, err
		}
		users, err := jobs.RemoteUsers(ctx, s.Store, in.Name)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		if len(users) > 0 {
			return nil, remoteInUseError(in.Name, users)
		}
		if err := s.Host.DeleteCloudRemote(ctx, in.Name); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		s.audit(ctx, p, "cloud.remote.delete", in.Name, "ok", "")
		return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
	})

	// --- Backup Snapshots & Side-by-Side Restore ---
	huma.Register(api, huma.Operation{
		OperationID: "listBackupSnapshots",
		Method:      http.MethodGet,
		Path:        "/api/v1/backups/snapshots",
		Summary:     "List restic backup snapshots",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, in *struct {
		Repo string `query:"repo"`
	}) (*struct {
		Body struct {
			Snapshots []domain.BackupSnapshot `json:"snapshots"`
		}
	}, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		creds := jobs.RepoCredentials(ctx, s.Store, "restic", in.Repo, s.resticPasswordForRepo(ctx, in.Repo))
		list, err := s.Host.ListBackupSnapshots(ctx, in.Repo, creds)
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		out := &struct {
			Body struct {
				Snapshots []domain.BackupSnapshot `json:"snapshots"`
			}
		}{}
		out.Body.Snapshots = list
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "restoreBackup",
		Method:      http.MethodPost,
		Path:        "/api/v1/backups/restore",
		Summary:     "Restore files from a restic snapshot side-by-side (never overwrites)",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, in *struct{ Body domain.BackupRestoreRequest }) (*struct {
		Body struct {
			Summary string `json:"summary"`
			Log     string `json:"log"`
		}
	}, error) {
		p, err := requireScope(ctx, "jobs:run")
		if err != nil {
			return nil, err
		}
		creds := jobs.RepoCredentials(ctx, s.Store, "restic", in.Body.Repo, s.resticPasswordForRepo(ctx, in.Body.Repo))
		var buf bytes.Buffer
		sum, err := s.Host.RestoreBackup(ctx, in.Body, creds, &buf)
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		s.audit(ctx, p, "backup.restore", in.Body.SnapshotID, "ok", sum)
		out := &struct {
			Body struct {
				Summary string `json:"summary"`
				Log     string `json:"log"`
			}
		}{}
		out.Body.Summary = sum
		out.Body.Log = buf.String()
		return out, nil
	})

	// --- Remote Mounts (SMB/NFS from other servers) ---
	huma.Register(api, huma.Operation{
		OperationID: "listRemoteMounts",
		Method:      http.MethodGet,
		Path:        "/api/v1/remotes",
		Summary:     "List SMB/NFS mounts from other servers",
		Tags:        []string{"Storage"},
	}, func(ctx context.Context, _ *struct{}) (*struct {
		Body struct {
			Mounts []domain.RemoteMount `json:"mounts"`
		}
	}, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		list, err := s.Store.ListRemoteMounts(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		for i := range list {
			list[i].Mounted = s.Host.IsMounted(ctx, list[i].Mountpoint)
			if list[i].Mounted {
				list[i].Status = "mounted"
			} else {
				list[i].Status = "disconnected"
			}
		}
		out := &struct {
			Body struct {
				Mounts []domain.RemoteMount `json:"mounts"`
			}
		}{}
		out.Body.Mounts = list
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "createRemoteMount",
		Method:      http.MethodPost,
		Path:        "/api/v1/remotes",
		Summary:     "Add and mount an SMB share or NFS export from another server",
		Tags:        []string{"Storage"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			Mount    domain.RemoteMount `json:"mount"`
			Password string             `json:"password,omitempty"`
		}
	}) (*struct{ Body domain.RemoteMount }, error) {
		p, err := requireScope(ctx, "storage:write")
		if err != nil {
			return nil, err
		}
		m := in.Body.Mount
		if m.ID == "" {
			b := make([]byte, 8)
			_, _ = rand.Read(b)
			m.ID = hex.EncodeToString(b)
		} else {
			// This route only adds mounts. Reusing an ID would overwrite the
			// saved row while the old mount stays up at a path nothing tracks.
			existing, err := s.Store.ListRemoteMounts(ctx)
			if err != nil {
				return nil, huma.Error500InternalServerError(err.Error())
			}
			for _, e := range existing {
				if e.ID == m.ID {
					return nil, huma.Error409Conflict("remote mount " + m.ID + " already exists; remove it before adding it again")
				}
			}
		}
		if err := m.Validate(); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		if err := s.Host.MountRemote(ctx, m, in.Body.Password); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		if err := s.Store.UpsertRemoteMount(ctx, m); err != nil {
			return nil, huma.Error409Conflict(err.Error())
		}
		if in.Body.Password != "" {
			_ = s.Store.PutSecret(ctx, "remote_mount:"+m.ID, []byte(in.Body.Password))
		}
		m.Mounted = true
		m.Status = "mounted"
		s.audit(ctx, p, "remote.mount", m.Name, "ok", m.Mountpoint)
		return &struct{ Body domain.RemoteMount }{Body: m}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "deleteRemoteMount",
		Method:      http.MethodDelete,
		Path:        "/api/v1/remotes/{id}",
		Summary:     "Unmount and remove a remote SMB/NFS mount",
		Tags:        []string{"Storage"},
	}, func(ctx context.Context, in *struct {
		ID string `path:"id"`
	}) (*struct{ Body map[string]bool }, error) {
		p, err := requireScope(ctx, "storage:write")
		if err != nil {
			return nil, err
		}
		if err := s.Store.DeleteRemoteMount(ctx, in.ID, s.Host.UnmountRemote); err != nil {
			s.audit(ctx, p, "remote.delete", in.ID, "error", err.Error())
			if errors.Is(err, store.ErrNotFound) {
				return nil, huma.Error404NotFound("remote mount not found")
			}
			return nil, huma.Error409Conflict(err.Error())
		}
		s.audit(ctx, p, "remote.delete", in.ID, "ok", "")
		return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
	})

	// --- Alerts & Routes ---
	huma.Register(api, huma.Operation{
		OperationID: "listAlerts",
		Method:      http.MethodGet,
		Path:        "/api/v1/alerts",
		Summary:     "Get active alerts and configured alert notification routes",
		Tags:        []string{"System"},
	}, func(ctx context.Context, _ *struct{}) (*struct {
		Body struct {
			Active []domain.ActiveAlert `json:"active"`
			Routes []domain.AlertRoute  `json:"routes"`
		}
	}, error) {
		p, err := requireScope(ctx, "read")
		if err != nil {
			return nil, err
		}
		var active []domain.ActiveAlert
		if s.Alerts != nil {
			active, _ = s.Alerts.Evaluate(ctx)
		} else {
			active, _ = s.Store.ListAlerts(ctx, false)
		}
		routes, _ := s.Store.ListAlertRoutes(ctx)
		out := &struct {
			Body struct {
				Active []domain.ActiveAlert `json:"active"`
				Routes []domain.AlertRoute  `json:"routes"`
			}
		}{}
		out.Body.Active = active
		if !p.Can("admin") {
			for i := range routes {
				routes[i] = redactAlertRoute(routes[i])
			}
		}
		out.Body.Routes = routes
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "saveAlertRoute",
		Method:      http.MethodPost,
		Path:        "/api/v1/alerts/routes",
		Summary:     "Add or update an alert destination (ntfy, discord, slack, gotify, telegram, webhook, smtp)",
		Tags:        []string{"System"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			Route  domain.AlertRoute `json:"route"`
			Secret string            `json:"secret,omitempty"`
		}
	}) (*struct{ Body domain.AlertRoute }, error) {
		p, err := requireScope(ctx, "admin")
		if err != nil {
			return nil, err
		}
		r := in.Body.Route
		if r.ID == "" {
			b := make([]byte, 8)
			_, _ = rand.Read(b)
			r.ID = hex.EncodeToString(b)
		}
		if err := r.Validate(); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		if err := s.Store.UpsertAlertRoute(ctx, r, in.Body.Secret); err != nil {
			return nil, huma.Error409Conflict(err.Error())
		}
		s.audit(ctx, p, "alert.route.save", r.Name, "ok", r.Kind)
		return &struct{ Body domain.AlertRoute }{Body: r}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "deleteAlertRoute",
		Method:      http.MethodDelete,
		Path:        "/api/v1/alerts/routes/{id}",
		Summary:     "Delete an alert route",
		Tags:        []string{"System"},
	}, func(ctx context.Context, in *struct {
		ID string `path:"id"`
	}) (*struct{ Body map[string]bool }, error) {
		p, err := requireScope(ctx, "admin")
		if err != nil {
			return nil, err
		}
		if err := s.Store.DeleteAlertRoute(ctx, in.ID); err != nil {
			return nil, huma.Error404NotFound("alert route not found")
		}
		s.audit(ctx, p, "alert.route.delete", in.ID, "ok", "")
		return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "testAlertRoute",
		Method:      http.MethodPost,
		Path:        "/api/v1/alerts/routes/{id}/test",
		Summary:     "Send a test notification to an alert route",
		Tags:        []string{"System"},
	}, func(ctx context.Context, in *struct {
		ID string `path:"id"`
	}) (*struct{ Body map[string]bool }, error) {
		if _, err := requireScope(ctx, "admin"); err != nil {
			return nil, err
		}
		routes, _ := s.Store.ListAlertRoutes(ctx)
		for _, r := range routes {
			if r.ID == in.ID {
				if err := s.Alerts.SendTest(ctx, r); err != nil {
					return nil, huma.Error502BadGateway(err.Error())
				}
				return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
			}
		}
		return nil, huma.Error404NotFound("alert route not found")
	})

	// --- Connected Clients & Existing Share Import ---
	huma.Register(api, huma.Operation{
		OperationID: "listClients",
		Method:      http.MethodGet,
		Path:        "/api/v1/clients",
		Summary:     "List active SMB and NFS connected clients",
		Tags:        []string{"Overview"},
	}, func(ctx context.Context, _ *struct{}) (*struct {
		Body struct {
			Clients []domain.ConnectedClient `json:"clients"`
		}
	}, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		list, err := s.Host.ListClients(ctx)
		if err != nil {
			return nil, huma.Error502BadGateway(err.Error())
		}
		out := &struct {
			Body struct {
				Clients []domain.ConnectedClient `json:"clients"`
			}
		}{}
		out.Body.Clients = list
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "disconnectShareClients",
		Method:      http.MethodPost,
		Path:        "/api/v1/shares/{name}/disconnect",
		Summary:     "Disconnect active SMB clients on a share",
		Tags:        []string{"Shares"},
	}, func(ctx context.Context, in *struct {
		Name string `path:"name"`
	}) (*struct{ Body map[string]bool }, error) {
		p, err := requireScope(ctx, "shares:write")
		if err != nil {
			return nil, err
		}
		if err := s.Host.DisconnectShareClients(ctx, in.Name); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		s.audit(ctx, p, "share.disconnect", in.Name, "ok", "")
		return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "previewImportShares",
		Method:      http.MethodGet,
		Path:        "/api/v1/shares/import/preview",
		Summary:     "Inspect hand-written shares in smb.conf and /etc/exports available to import",
		Tags:        []string{"Shares"},
	}, func(ctx context.Context, _ *struct{}) (*struct {
		Body struct {
			Importable []domain.ImportableShare `json:"importable"`
		}
	}, error) {
		if _, err := requireScope(ctx, "shares:write"); err != nil {
			return nil, err
		}
		cfg, _ := s.Store.GetConfig(ctx)
		existing, _ := s.Store.ListShares(ctx)
		list, err := s.Host.InspectImportableShares(ctx, cfg, existing)
		if err != nil {
			return nil, huma.Error502BadGateway(err.Error())
		}
		out := &struct {
			Body struct {
				Importable []domain.ImportableShare `json:"importable"`
			}
		}{}
		out.Body.Importable = list
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "importShares",
		Method:      http.MethodPost,
		Path:        "/api/v1/shares/import",
		Summary:     "Import the named hand-written shares (or all with all: true); a share whose access limits diskyard cannot keep must be acknowledged by name",
		Tags:        []string{"Shares"},
	}, func(ctx context.Context, in *struct {
		Body domain.ImportSharesRequest
	}) (*struct {
		Body domain.ImportSharesResult
	}, error) {
		p, err := requireScope(ctx, "shares:write")
		if err != nil {
			return nil, err
		}
		res, err := s.Store.ImportShares(ctx, s.Host, in.Body)
		if err != nil {
			s.audit(ctx, p, "share.import", strings.Join(in.Body.Names, ","), "error", err.Error())
			if errors.Is(err, store.ErrMigrationRequired) || errors.Is(err, store.ErrDeclarative) {
				return nil, huma.Error409Conflict(err.Error())
			}
			return nil, huma.Error400BadRequest(err.Error())
		}
		s.audit(ctx, p, "share.import", strings.Join(res.Imported, ","), "ok", strings.Join(res.Warnings, "; "))
		s.Events.Publish("shares")
		return &struct {
			Body domain.ImportSharesResult
		}{Body: res}, nil
	})

	// --- SQLite Time-Series Metrics History ---
	huma.Register(api, huma.Operation{
		OperationID: "getMetricsHistory",
		Method:      http.MethodGet,
		Path:        "/api/v1/metrics/history",
		Summary:     "Query SQLite downsampled CPU, memory, disk, and network metrics",
		Tags:        []string{"Overview"},
	}, func(ctx context.Context, in *struct {
		Range string `query:"range" default:"1h" enum:"1h,24h,7d,30d,90d,1y,2y"`
	}) (*struct{ Body domain.MetricsHistory }, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		if s.Metrics == nil {
			return &struct{ Body domain.MetricsHistory }{Body: domain.MetricsHistory{Range: in.Range, Series: map[string][]domain.MetricPoint{}}}, nil
		}
		hist, err := s.Metrics.Query(ctx, in.Range)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		return &struct{ Body domain.MetricsHistory }{Body: hist}, nil
	})
}

// redactAlertRoute hides what read-only callers must not see. For Discord,
// Slack, Telegram, Healthchecks and Apprise the URL path or query is the
// credential, and route config can carry user keys or mail addresses, so only
// the scheme and host of the endpoint are kept.
func redactAlertRoute(r domain.AlertRoute) domain.AlertRoute {
	switch u, err := url.Parse(r.Endpoint); {
	case err == nil && u.Scheme != "" && u.Host != "":
		r.Endpoint = u.Scheme + "://" + u.Host + "/…"
	case r.Kind == "smtp":
		// host:port carries no credential.
	default:
		r.Endpoint = "(hidden)"
	}
	r.Config = nil
	return r
}
