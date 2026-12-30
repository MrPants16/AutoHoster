package server

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/authz"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/web/components"
)

// archivedPageSize is how many archived sites one page lists.
const archivedPageSize int = 50

// archivedNotices are the success messages of the Archived sites page.
var archivedNotices map[string]string = map[string]string{
	"transferred": "The site was transferred. It is stopped; its new owner starts it with Start, which builds it first.",
}

// handleDeleteAccount deletes a user account after its username was typed
// (POST /admin/accounts/{userID}/delete, needs re-authentication). Its
// sites are archived; no files are deleted.
func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	var userID uint64
	var ok bool
	userID, ok = s.profileUserID(w, r)
	if !ok {
		return
	}
	var _, err = s.accounts.DeleteAccount(r.Context(), identityOf(r), userID, r.PostFormValue("confirmUsername"), clientOf(r))
	var problems map[string]string
	problems, ok = fieldErrors(err)
	if ok {
		s.renderAdminProfile(w, r, http.StatusUnprocessableEntity, userID, components.AdminProfileView{DeleteError: problems["confirmUsername"]})
		return
	}
	switch {
	case err == nil:
		redirect(w, r, "/admin/accounts?done=deleted")
	case errors.Is(err, accounts.ErrNotFound):
		s.renderError(w, r, http.StatusNotFound, nil)
	default:
		s.renderError(w, r, http.StatusInternalServerError, err)
	}
}

// handleArchivedSites lists archived sites (GET /admin/archived).
func (s *Server) handleArchivedSites(w http.ResponseWriter, r *http.Request) {
	s.renderArchivedSites(w, r, http.StatusOK, components.ArchivedSitesView{Notice: archivedNotices[r.URL.Query().Get("done")]})
}

// renderArchivedSites shows one page of archived sites; view carries the
// notice or the problem of a transfer.
func (s *Server) renderArchivedSites(w http.ResponseWriter, r *http.Request, status int, view components.ArchivedSitesView) {
	var page int = pageOf(r)
	var sites []accounts.ArchivedSite
	var more bool
	var err error
	sites, more, err = s.accounts.ArchivedSites(r.Context(), page, archivedPageSize)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	view.Page, view.HasMore = page, more
	for _, site := range sites {
		view.Sites = append(view.Sites, components.ArchivedSiteRow{
			ID: site.ID, Name: site.Name, FormerOwner: site.FormerOwner, Type: typeLabel(site.SiteType), ArchivedAt: site.ArchivedAt,
		})
	}
	s.render(w, r, status, components.ArchivedSites(s.page(r, "Archived sites"), view))
}

// handleTransferSite gives an archived site to an account
// (POST /admin/archived/{siteID}/transfer, needs re-authentication).
func (s *Server) handleTransferSite(w http.ResponseWriter, r *http.Request) {
	var siteID uint64
	var err error
	siteID, err = authz.ParseID(chi.URLParam(r, siteIDParam))
	if err != nil {
		s.renderError(w, r, http.StatusNotFound, nil)
		return
	}
	var identity accounts.Identity = identityOf(r)
	if !s.allow(w, r, s.siteLimits.actions, userKey(identity)) {
		return
	}
	var username string = r.PostFormValue("targetUsername")
	var assign accounts.PortAssigner = func(ctx context.Context, queries *store.Queries) (uint16, error) {
		return s.options.Ports.Assign(ctx, queries, 0)
	}
	_, err = s.accounts.TransferSite(r.Context(), identity, siteID, username, assign, clientOf(r))
	var problem components.ArchivedSitesView = components.ArchivedSitesView{TransferSiteID: siteID, TransferUsername: username}
	var transferErr *accounts.TransferError
	var problems map[string]string
	var ok bool
	problems, ok = fieldErrors(err)
	switch {
	case err == nil:
		redirect(w, r, "/admin/archived?done=transferred")
	case ok:
		problem.Problem = problems["targetUsername"]
		s.renderArchivedSites(w, r, http.StatusUnprocessableEntity, problem)
	case errors.As(err, &transferErr):
		problem.Problem = transferErr.Reason
		s.renderArchivedSites(w, r, http.StatusConflict, problem)
	case errors.Is(err, accounts.ErrNotFound):
		s.renderError(w, r, http.StatusNotFound, nil)
	case portProblem(err) != "":
		problem.Problem = "no port for the site: " + portProblem(err)
		s.renderArchivedSites(w, r, http.StatusConflict, problem)
	default:
		s.renderError(w, r, http.StatusInternalServerError, err)
	}
}

// archivedPathOf is the Archived sites page, for re-authentication.
func archivedPathOf(*http.Request) string {
	return "/admin/archived"
}
