package server

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/authz"
)

// siteIDParam is the URL parameter of every site route: /sites/{siteID}/….
const siteIDParam string = "siteID"

// loadOwnSite loads the site in the URL for the logged-in account, admins
// included, through authz.LoadOwnSite. Missing, archived and other people's
// sites all get the same 404. Every site route starts with it (from ROADMAP
// Step 11 on); the cross-account tests in test/integration check that.
func (s *Server) loadOwnSite(w http.ResponseWriter, r *http.Request) (authz.Site, bool) {
	var identity accounts.Identity
	var ok bool
	identity, ok = IdentityFrom(r.Context())
	var siteID uint64
	var err error
	siteID, err = authz.ParseID(chi.URLParam(r, siteIDParam))
	if !ok || err != nil || s.options.Queries == nil {
		s.renderError(w, r, http.StatusNotFound, nil)
		return authz.Site{}, false
	}
	var site authz.Site
	site, err = authz.LoadOwnSite(r.Context(), s.options.Queries, identity.UserID, siteID)
	if errors.Is(err, authz.ErrNotFound) {
		s.renderError(w, r, http.StatusNotFound, nil)
		return authz.Site{}, false
	}
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return authz.Site{}, false
	}
	return site, true
}
