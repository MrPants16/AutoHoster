package server

import (
	"context"
	"net/http"
	"net/netip"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/sitefs"
)

// SitesRootMarker is the file that must exist in AUTOHOSTER_SITES_ROOT. If it
// is missing, the NAS share is probably not mounted and the folder is the
// empty mount point (PLANNING.md §3).
const SitesRootMarker string = sitefs.Marker

// healthCheckTimeout bounds the database ping.
const healthCheckTimeout time.Duration = 2 * time.Second

// handleHealthz answers GET /healthz for monitoring on this machine:
// "ok", or 503 with one word saying what is wrong (db, nas). Requests from
// anywhere else, or through a reverse proxy, get 404 as if it didn't exist.
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if !isDirectLocalRequest(r) {
		s.renderError(w, r, http.StatusNotFound, nil)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")

	var ctx context.Context
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(r.Context(), healthCheckTimeout)
	defer cancel()
	var problem string = ""
	if s.options.DB == nil || s.options.DB.PingContext(ctx) != nil {
		problem = "db"
	} else if !sitesRootMounted(s.options.SitesRoot) {
		problem = "nas"
	}
	if problem != "" {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(problem + "\n"))
		return
	}
	_, _ = w.Write([]byte("ok\n"))
}

// isDirectLocalRequest reports whether the request comes straight from this
// machine. A request that passed through a proxy (X-Forwarded-For set) does
// not count, even if the proxy runs here.
func isDirectLocalRequest(r *http.Request) bool {
	if len(r.Header.Values("X-Forwarded-For")) > 0 || len(r.Header.Values("Forwarded")) > 0 {
		return false
	}
	var addrPort netip.AddrPort
	var err error
	addrPort, err = netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	return addrPort.Addr().Unmap().IsLoopback()
}

// sitesRootMounted reports whether the marker file exists in the sites
// root: the same check every job runs first.
func sitesRootMounted(sitesRoot string) bool {
	var root *sitefs.Root
	var err error
	root, err = sitefs.New(sitesRoot)
	if err != nil {
		return false
	}
	return root.CheckMounted() == nil
}
