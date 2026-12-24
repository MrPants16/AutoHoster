// Package authz holds the ownership rules of sites (PLANNING.md §4.5, "How
// site privacy is enforced"): every site route loads its site through
// LoadOwnSite, with the logged-in account's id, admins included. There is
// no "load any site" function for normal routes.
package authz

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"github.com/mrpants16/autohoster/backend/internal/db/store"
)

// ErrNotFound means the site doesn't exist, is archived, or belongs to
// someone else. Routes answer all three with 404, so nobody can tell them
// apart.
var ErrNotFound error = errors.New("site not found")

// Site is a site as its owner's routes see it.
type Site = store.GetOwnSiteRow

// maxIDDigits is the length of the largest uint64 in decimal.
const maxIDDigits int = 20

// LoadOwnSite returns the site with this id if it belongs to ownerID.
func LoadOwnSite(ctx context.Context, queries *store.Queries, ownerID uint64, siteID uint64) (Site, error) {
	if ownerID == 0 || siteID == 0 {
		return Site{}, ErrNotFound
	}
	var site Site
	var err error
	site, err = queries.GetOwnSite(ctx, store.GetOwnSiteParams{ID: siteID, OwnerID: &ownerID})
	if errors.Is(err, sql.ErrNoRows) {
		return Site{}, ErrNotFound
	}
	if err != nil {
		return Site{}, fmt.Errorf("load site: %w", err)
	}
	return site, nil
}

// ParseID reads a positive decimal id from a URL parameter. Anything else
// (empty, signs, leading zeros, too big) is ErrNotFound, so odd URLs get the
// same 404 as someone else's site.
func ParseID(text string) (uint64, error) {
	if text == "" || len(text) > maxIDDigits || text[0] == '0' {
		return 0, ErrNotFound
	}
	for _, char := range text {
		if char < '0' || char > '9' {
			return 0, ErrNotFound
		}
	}
	var id uint64
	var err error
	id, err = strconv.ParseUint(text, 10, 64)
	if err != nil {
		return 0, ErrNotFound
	}
	return id, nil
}
