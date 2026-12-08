package web

import (
	"net/http"
	"strconv"
	"strings"

	"diskyard/internal/app"
	"diskyard/internal/system"
)

// flagParam reads an optional on/off query parameter: absent, "0" or
// "false" is off, "1" or "true" is on; anything else is refused.
func flagParam(r *http.Request, name string) (bool, error) {
	switch r.URL.Query().Get(name) {
	case "", "0", "false":
		return false, nil
	case "1", "true":
		return true, nil
	}
	return false, &app.Error{Code: app.CodeInvalid, Msg: name + " must be 1 or 0."}
}

func (s *Server) handleSMBOptions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.App.SMBOptions())
}

func (s *Server) handleImportPreview(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.ImportPreview(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleImport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Revision      *int     `json:"revision"`
		Names         []string `json:"names"`
		AcceptDropped bool     `json:"acceptDropped"`
	}
	err := decode(w, r, &body)
	if err == nil {
		err = needRevision(body.Revision)
	}
	var res app.ImportResult
	if err == nil {
		res, err = s.App.Import(r.Context(), *body.Revision, body.Names, body.AcceptDropped)
	}
	target := strings.Join(body.Names, ", ")
	if len(target) > 200 {
		target = target[:200] + "..."
	}
	s.logResult("share import", target, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleShareClients(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.ShareClients(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleShareAudit(w http.ResponseWriter, r *http.Request) {
	n := 100
	if v := r.URL.Query().Get("lines"); v != "" {
		var err error
		if n, err = strconv.Atoi(v); err != nil {
			s.fail(w, &app.Error{Code: app.CodeInvalid, Msg: "lines must be a number from 1 to 500."})
			return
		}
	}
	v, err := s.App.ShareAudit(r.Context(), r.PathValue("name"), n)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleServiceStart(w http.ResponseWriter, r *http.Request) {
	svc := r.PathValue("service")
	if svc != system.ServiceSMB && svc != system.ServiceNFS {
		s.fail(w, &app.Error{Code: app.CodeNotFound, Msg: "There is no such service; use smb or nfs."})
		return
	}
	v, err := s.App.StartService(r.Context(), svc)
	s.logResult("service start", svc, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleSchedulePreview(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	sch := system.JobSchedule{At: q.Get("at")}
	if d := q.Get("days"); d != "" {
		sch.Days = strings.Split(d, ",")
	}
	if v := q.Get("day_of_month"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			s.fail(w, &app.Error{Code: app.CodeInvalid, Msg: "day_of_month must be a number from 1 to 28."})
			return
		}
		sch.DayOfMonth = n
	}
	count := 5
	if v := q.Get("count"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			s.fail(w, &app.Error{Code: app.CodeInvalid, Msg: "count must be a number from 1 to 10."})
			return
		}
		count = n
	}
	v, err := s.App.SchedulePreview(sch, count)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleTestSSH(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	v, err := s.App.TestSSH(r.Context(), name)
	s.logResult("backup test-ssh", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}
