package portproxy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/mrpants16/autohoster/backend/internal/db/store"
)

// Timings of Routes.
const (
	// AliveWithin is how recent the proxy's last report must be.
	AliveWithin time.Duration = 15 * time.Second
	// applyTimeout is how long a change may take to be applied.
	applyTimeout time.Duration = 15 * time.Second
	// DrainTimeout is how long requests may finish on the old container.
	DrainTimeout time.Duration = 30 * time.Second
	routePoll    time.Duration = 100 * time.Millisecond
	// mysqlDuplicateKey is MySQL's ER_DUP_ENTRY.
	mysqlDuplicateKey uint16 = 1062
)

// Errors of Routes. The next attempt may go better.
var (
	ErrNotRunning error = errors.New("the port proxy isn't running (autohoster proxy); ask your admin to start it")
	ErrPortInUse  error = errors.New("another site still uses this port; try again when it has restarted")
	ErrNotApplied error = errors.New("the port proxy didn't take over the new route in time")
)

// Routes changes the proxy's routes and waits until it has applied them.
type Routes struct {
	DB *sql.DB
}

// Alive reports whether the proxy is running, by its last report.
func Alive(ctx context.Context, queries *store.Queries) (bool, error) {
	var seconds int64
	var err error
	seconds, err = queries.ProxySeenSecondsAgo(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return time.Duration(seconds)*time.Second < AliveWithin, nil
}

// Ready returns ErrNotRunning unless the proxy is running.
func (r Routes) Ready(ctx context.Context) error {
	var alive bool
	var err error
	alive, err = Alive(ctx, store.New(r.DB))
	if err != nil {
		return err
	}
	if !alive {
		return ErrNotRunning
	}
	return nil
}

// Current returns a site's port and target; "" if it has no route.
func (r Routes) Current(ctx context.Context, siteID uint64) (uint16, string, error) {
	var route store.ProxyRoute
	var err error
	route, err = store.New(r.DB).GetProxyRoute(ctx, siteID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	return route.ListenPort, route.Target, err
}

// Switch sends a site's port to target and waits until the proxy does.
func (r Routes) Switch(ctx context.Context, siteID uint64, port uint16, target string) error {
	var err error = checkTarget(target)
	if err != nil {
		return err
	}
	var queries *store.Queries = store.New(r.DB)
	var now time.Time = time.Now().UTC()
	var changed int64
	changed, err = queries.UpdateProxyRoute(ctx, store.UpdateProxyRouteParams{ListenPort: port, Target: target, Now: now, SiteID: siteID})
	if err == nil && changed == 0 {
		err = queries.CreateProxyRoute(ctx, store.CreateProxyRouteParams{SiteID: siteID, ListenPort: port, Target: target, Now: now})
	}
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) && mysqlErr.Number == mysqlDuplicateKey {
		return ErrPortInUse
	}
	if err != nil {
		return fmt.Errorf("change the route: %w", err)
	}
	var deadline time.Time = time.Now().Add(applyTimeout)
	for {
		var route store.ProxyRoute
		route, err = queries.GetProxyRoute(ctx, siteID)
		if err != nil {
			return fmt.Errorf("read the route: %w", err)
		}
		if route.AppliedGeneration == route.Generation {
			if route.Error.Valid {
				return fmt.Errorf("the port proxy can't open the site's port: %s", route.Error.String)
			}
			return nil
		}
		if time.Now().After(deadline) {
			return ErrNotApplied
		}
		err = pause(ctx)
		if err != nil {
			return err
		}
	}
}

// Drain waits until no request runs on a site's earlier targets, at most
// DrainTimeout.
func (r Routes) Drain(ctx context.Context, siteID uint64) {
	var queries *store.Queries = store.New(r.DB)
	var deadline time.Time = time.Now().Add(DrainTimeout)
	for time.Now().Before(deadline) {
		var route store.ProxyRoute
		var err error
		route, err = queries.GetProxyRoute(ctx, siteID)
		if err != nil || route.Draining == 0 {
			return
		}
		if pause(ctx) != nil {
			return
		}
	}
}

// Remove closes a site's port.
func (r Routes) Remove(ctx context.Context, siteID uint64) error {
	return store.New(r.DB).DeleteProxyRoute(ctx, siteID)
}

// pause waits between two looks.
func pause(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(routePoll):
		return nil
	}
}
