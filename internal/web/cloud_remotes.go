package web

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"diskyard/internal/domain"
)

func (s *Server) registerCloudRemoteOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "listCloudProviders",
		Method:      http.MethodGet,
		Path:        "/api/v1/cloud/providers",
		Summary:     "The cloud remote types the page can create and the fields each needs",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, _ *struct{}) (*struct {
		Body struct {
			Providers map[string][]domain.RemoteField `json:"providers"`
		}
	}, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		out := &struct {
			Body struct {
				Providers map[string][]domain.RemoteField `json:"providers"`
			}
		}{}
		out.Body.Providers = domain.CloudProviderFields
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "testCloudRemote",
		Method:      http.MethodPost,
		Path:        "/api/v1/cloud/remotes/{name}/test",
		Summary:     "Test a saved cloud remote with a real rclone call (lsd)",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, in *struct {
		Name string `path:"name"`
	}) (*struct {
		Body struct {
			OK      bool   `json:"ok"`
			Message string `json:"message"`
		}
	}, error) {
		if _, err := requireScope(ctx, "jobs:run"); err != nil {
			return nil, err
		}
		out := &struct {
			Body struct {
				OK      bool   `json:"ok"`
				Message string `json:"message"`
			}
		}{}
		msg, err := s.Host.TestCloudRemote(ctx, in.Name)
		out.Body.OK, out.Body.Message = err == nil, msg
		if err != nil {
			out.Body.Message = err.Error()
		}
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "listImportableRemotes",
		Method:      http.MethodGet,
		Path:        "/api/v1/cloud/remotes/importable",
		Summary:     "Remotes in root's own rclone config (from `rclone config`) that Diskyard can adopt",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, _ *struct{}) (*struct {
		Body struct {
			Remotes []domain.CloudRemote `json:"remotes"`
		}
	}, error) {
		if _, err := requireScope(ctx, "jobs:run"); err != nil {
			return nil, err
		}
		list, err := s.Host.ListImportableRemotes(ctx)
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
		OperationID: "importCloudRemotes",
		Method:      http.MethodPost,
		Path:        "/api/v1/cloud/remotes/import",
		Summary:     "Copy remotes from root's rclone config into Diskyard's (with the remotes they wrap)",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			Names []string `json:"names" minItems:"1"`
		}
	}) (*struct {
		Body struct {
			Imported []string `json:"imported"`
		}
	}, error) {
		p, err := requireScope(ctx, "jobs:run")
		if err != nil {
			return nil, err
		}
		names, err := s.Host.ImportCloudRemotes(ctx, in.Body.Names)
		if err != nil {
			s.audit(ctx, p, "cloud.remote.import", strings.Join(in.Body.Names, ","), "error", err.Error())
			return nil, huma.Error400BadRequest(err.Error())
		}
		s.audit(ctx, p, "cloud.remote.import", strings.Join(names, ","), "ok", "")
		out := &struct {
			Body struct {
				Imported []string `json:"imported"`
			}
		}{}
		out.Body.Imported = append([]string{}, names...)
		return out, nil
	})
}

func remoteInUseError(name string, users []string) error {
	return huma.Error409Conflict(fmt.Sprintf("remote %q is used by %s; change or delete those jobs first", name, strings.Join(users, ", ")))
}
