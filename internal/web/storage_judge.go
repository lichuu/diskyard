package web

import (
	"context"
	"log"
	"net/http"
	"strconv"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"

	"github.com/danielgtaylor/huma/v2"
)

// judgingHost adds to every storage report what only the console knows:
// each disk's uncorrectable errors judged against the count users
// acknowledged, and each pool's time to full from its kept usage. The
// console, the alerts, the metrics and MCP all read the report through it,
// so they say the same.
type judgingHost struct {
	driver.Host
	st *store.Store
}

// JudgeStorage wraps host so its storage report carries the console's own
// judgements (store.JudgeAcknowledgedErrors and store.EstimatePoolFill).
func JudgeStorage(host driver.Host, st *store.Store) driver.Host {
	return &judgingHost{Host: host, st: st}
}

func (h *judgingHost) InspectStorage(ctx context.Context) (domain.StorageReport, error) {
	rep, err := h.Host.InspectStorage(ctx)
	if err != nil {
		return rep, err
	}
	if err := h.st.JudgeAcknowledgedErrors(ctx, &rep); err != nil {
		log.Printf("warning: reading acknowledged disk errors: %v", err)
	}
	if err := h.st.EstimatePoolFill(ctx, &rep, time.Now()); err != nil {
		log.Printf("warning: estimating when pools are full: %v", err)
	}
	return rep, nil
}

// acknowledgeDiskErrorsBody is POST /api/v1/storage/disk-errors/acknowledge.
type acknowledgeDiskErrorsBody struct {
	Serial string `json:"serial" minLength:"1" doc:"The drive's serial number"`
	// UncorrectableErrors is the count the user saw. One that is no longer
	// the drive's count is refused, so an increase is never acknowledged
	// unseen.
	UncorrectableErrors int64 `json:"uncorrectableErrors" minimum:"0" doc:"The uncorrectable error count (SMART 187) being acknowledged; must be the drive's current count"`
}

func (s *Server) registerDiskErrorOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "acknowledgeDiskErrors",
		Method:      http.MethodPost,
		Path:        "/api/v1/storage/disk-errors/acknowledge",
		Summary:     "Acknowledge a drive's uncorrectable error count",
		Description: "A drive with uncorrectable errors (SMART 187) beyond the acknowledged count shows as a warning. Acknowledging its current count clears that warning until the count grows. Kept per serial number.",
		Tags:        []string{"Storage"},
	}, func(ctx context.Context, in *struct{ Body acknowledgeDiskErrorsBody }) (*struct{ Body domain.Disk }, error) {
		p, err := requireScope(ctx, "admin")
		if err != nil {
			return nil, err
		}
		find := func() (domain.Disk, error) {
			rep, err := s.Host.InspectStorage(ctx)
			if err != nil {
				return domain.Disk{}, huma.Error502BadGateway(err.Error())
			}
			for _, d := range rep.Disks {
				if d.Serial == in.Body.Serial {
					return d, nil
				}
			}
			return domain.Disk{}, huma.Error404NotFound("no disk with serial " + in.Body.Serial)
		}
		d, err := find()
		if err != nil {
			return nil, err
		}
		switch {
		case d.UncorrectableErrors == nil:
			return nil, huma.Error400BadRequest("disk " + d.Name + " reports no uncorrectable error count")
		case *d.UncorrectableErrors != in.Body.UncorrectableErrors:
			return nil, huma.Error409Conflict("disk " + d.Name + " now reports " + strconv.FormatInt(*d.UncorrectableErrors, 10) + " uncorrectable errors")
		}
		if err := s.Store.AcknowledgeDiskCounter(ctx, d.Serial, store.CounterUncorrectableErrors, in.Body.UncorrectableErrors, p.Actor); err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		s.audit(ctx, p, "disk.errors.acknowledge", d.Serial, "ok", "uncorrectable errors: "+strconv.FormatInt(in.Body.UncorrectableErrors, 10))
		if d, err = find(); err != nil {
			return nil, err
		}
		return &struct{ Body domain.Disk }{Body: d}, nil
	})
}
