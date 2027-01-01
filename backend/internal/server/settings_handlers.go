package server

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/mrpants16/autohoster/backend/internal/portproxy"
	"github.com/mrpants16/autohoster/backend/internal/ports"
	"github.com/mrpants16/autohoster/backend/internal/web/components"
)

// settingsNotices are the success messages of the Settings page (?done=…).
var settingsNotices map[string]string = map[string]string{
	"range":  "The port range was saved.",
	"limits": "The limits were saved. Sites get them at their next start, restart or deploy.",
}

// handleSettings shows the port range (GET /admin/settings).
func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	s.renderSettings(w, r, http.StatusOK, components.SettingsView{Notice: settingsNotices[r.URL.Query().Get("done")]})
}

// renderSettings fills in the current range and shows the Settings page.
// view carries the request's parts (form values, errors, notices).
func (s *Server) renderSettings(w http.ResponseWriter, r *http.Request, status int, view components.SettingsView) {
	var overview ports.Overview
	var err error
	overview, err = s.options.Ports.Overview(r.Context())
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	if overview.Range != nil {
		view.Range = overview.Range.String()
		view.InRange = overview.InRange
		view.Outside = overview.Outside
		view.Free = overview.Free
		view.UpdatedAt = overview.UpdatedAt
		view.UpdatedBy = overview.UpdatedBy
		if view.Start == "" && view.End == "" {
			view.Start = strconv.FormatUint(uint64(overview.Range.Start), 10)
			view.End = strconv.FormatUint(uint64(overview.Range.End), 10)
		}
	}
	view.ProxyAlive, err = portproxy.Alive(r.Context(), s.options.Queries)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	var denied []string
	for _, port := range overview.Denied {
		denied = append(denied, strconv.FormatUint(uint64(port), 10))
	}
	if view.Limits.Errors == nil {
		view.Limits, err = s.limitsView(r.Context())
		if err != nil {
			s.renderError(w, r, http.StatusInternalServerError, err)
			return
		}
	}
	view.Denied = strings.Join(denied, ", ")
	s.render(w, r, status, components.AdminSettings(s.page(r, "Settings"), view))
}

// portActor is the admin changing the settings.
func portActor(r *http.Request) ports.Actor {
	return ports.Actor{UserID: identityOf(r).UserID, IP: clientOf(r).IP}
}

// handleSetPortRange saves the port range
// (POST /admin/settings/port-range, needs re-authentication). While sites
// use ports outside the new range it answers 409 with those sites and a
// Reassign button.
func (s *Server) handleSetPortRange(w http.ResponseWriter, r *http.Request) {
	var view components.SettingsView = components.SettingsView{
		Start: strings.TrimSpace(r.PostFormValue("start")),
		End:   strings.TrimSpace(r.PostFormValue("end")),
	}
	var err error
	_, err = s.options.Ports.SetRange(r.Context(), portActor(r), view.Start, view.End)
	if err == nil {
		redirect(w, r, "/admin/settings?done=range")
		return
	}
	var problems map[string]string
	var ok bool
	problems, ok = fieldErrors(err)
	if ok {
		view.Errors = problems
		s.renderSettings(w, r, http.StatusUnprocessableEntity, view)
		return
	}
	var outside *ports.OutsideError
	if errors.As(err, &outside) {
		view.BlockedRange = outside.Range.String()
		for _, site := range outside.Sites {
			view.Blocked = append(view.Blocked, components.PortSiteRow{Name: site.Name, Owner: site.Owner, Port: site.Port})
		}
		s.renderSettings(w, r, http.StatusConflict, view)
		return
	}
	s.renderError(w, r, http.StatusInternalServerError, err)
}

// handleReassignPorts saves the range and moves the sites outside it to
// free ports inside it (POST /admin/settings/port-range/reassign, needs
// re-authentication). The moves are listed once on the page.
func (s *Server) handleReassignPorts(w http.ResponseWriter, r *http.Request) {
	var view components.SettingsView = components.SettingsView{
		Start: strings.TrimSpace(r.PostFormValue("start")),
		End:   strings.TrimSpace(r.PostFormValue("end")),
	}
	var moves []ports.Move
	var err error
	moves, err = s.options.Ports.Reassign(r.Context(), portActor(r), view.Start, view.End)
	var problems map[string]string
	var ok bool
	problems, ok = fieldErrors(err)
	var full *ports.FullError
	switch {
	case err == nil:
		view.Notice = "The port range was saved. Update your reverse proxy for the moved sites."
		if len(moves) == 0 {
			view.Notice = "The port range was saved. No site had to move."
		}
		for _, move := range moves {
			view.Moved = append(view.Moved, components.PortSiteRow{
				Name: move.Site.Name, Owner: move.Site.Owner, Port: move.Site.Port,
				NewPort: move.NewPort, MoveQueued: move.MoveQueued,
			})
		}
		// The form shows the saved range again.
		view.Start = ""
		view.End = ""
		s.renderSettings(w, r, http.StatusOK, view)
	case ok:
		view.Errors = problems
		s.renderSettings(w, r, http.StatusUnprocessableEntity, view)
	case errors.As(err, &full):
		view.Errors = map[string]string{"end": err.Error() + " for every site outside it; choose a larger range"}
		s.renderSettings(w, r, http.StatusConflict, view)
	default:
		s.renderError(w, r, http.StatusInternalServerError, err)
	}
}
