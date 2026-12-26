package ports

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/audit"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
)

// Options configures the Service.
type Options struct {
	DB     *sql.DB
	Policy Policy
	// Now is the clock (tests replace it); defaults to time.Now.
	Now func() time.Time
}

// Service reads and changes the port range and assigns ports.
type Service struct {
	db      *sql.DB
	queries *store.Queries
	policy  Policy
	now     func() time.Time
}

// New creates the Service.
func New(options Options) *Service {
	var now func() time.Time = options.Now
	if now == nil {
		now = time.Now
	}
	return &Service{db: options.DB, queries: store.New(options.DB), policy: options.Policy, now: now}
}

// Policy returns the deny-list rules.
func (s *Service) Policy() Policy {
	return s.policy
}

// Actor is the admin who changes the settings.
type Actor struct {
	UserID uint64
	IP     string
}

// SiteOnPort is a site as the Settings page may show it: name, port and
// owner, nothing else (PLANNING.md §4.5).
type SiteOnPort struct {
	ID    uint64
	Name  string
	Port  uint16
	Owner string
}

// OutsideError means a narrower range would leave sites outside it. The
// admin can reassign them (Reassign) instead.
type OutsideError struct {
	Range Range
	Sites []SiteOnPort
}

// Error says how many sites are affected.
func (e *OutsideError) Error() string {
	return fmt.Sprintf("%d sites use ports outside %s", len(e.Sites), e.Range.String())
}

// Move is one site that got a new port.
type Move struct {
	Site    SiteOnPort
	NewPort uint16
	// RestartQueued is false for stopped sites (they get the port at their
	// next start).
	RestartQueued bool
}

// Overview is what the Settings page shows.
type Overview struct {
	// Range is nil until an admin sets one.
	Range *Range
	// InRange counts sites with a port inside the range, Outside those with
	// a port outside it (after a range change was forced in MySQL).
	InRange   int
	Outside   int
	Free      int
	UpdatedAt time.Time
	UpdatedBy string
	Denied    []uint16
}

// Overview reads the range and how many of its ports are used and free.
func (s *Service) Overview(ctx context.Context) (Overview, error) {
	var overview Overview = Overview{Denied: s.policy.DeniedPorts()}
	var row store.GetSettingsRow
	var err error
	row, err = s.queries.GetSettings(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return overview, nil
	}
	if err != nil {
		return Overview{}, fmt.Errorf("read settings: %w", err)
	}
	var portRange Range = Range{Start: row.PortRangeStart, End: row.PortRangeEnd}
	overview.Range = &portRange
	overview.UpdatedAt = row.UpdatedAt
	overview.UpdatedBy = row.UpdatedByName.String
	var used []uint16
	used, err = usedPorts(ctx, s.queries)
	if err != nil {
		return Overview{}, err
	}
	for _, port := range used {
		if portRange.Contains(port) {
			overview.InRange++
		} else {
			overview.Outside++
		}
	}
	overview.Free = s.policy.FreeCount(portRange, used)
	return overview, nil
}

// usedPorts lists every port held by a site.
func usedPorts(ctx context.Context, queries *store.Queries) ([]uint16, error) {
	var rows []*uint16
	var err error
	rows, err = queries.ListUsedPorts(ctx)
	if err != nil {
		return nil, fmt.Errorf("list used ports: %w", err)
	}
	var used []uint16 = make([]uint16, 0, len(rows))
	for _, port := range rows {
		if port != nil {
			used = append(used, *port)
		}
	}
	return used, nil
}

// Assign picks the port for a new site, or checks the one asked for
// (requested > 0). It must run inside the transaction that inserts the
// site, with that transaction's queries: it locks the settings row until
// the transaction ends, so the port can't be handed out twice. The UNIQUE
// key on sites.host_port is the last guard.
func (s *Service) Assign(ctx context.Context, queries *store.Queries, requested uint16) (uint16, error) {
	var locked store.LockPortRangeRow
	var err error
	locked, err = queries.LockPortRange(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNoRange
	}
	if err != nil {
		return 0, fmt.Errorf("lock port range: %w", err)
	}
	var portRange Range = Range{Start: locked.PortRangeStart, End: locked.PortRangeEnd}
	var used []uint16
	used, err = usedPorts(ctx, queries)
	if err != nil {
		return 0, err
	}
	if requested != 0 {
		err = s.policy.CheckRequested(portRange, used, requested)
		if err != nil {
			return 0, err
		}
		return requested, nil
	}
	return s.policy.PickFree(portRange, used)
}

// Preview shows which port a new site would get right now, or checks a
// requested one, without locking (for the live checks on the site form).
// Assign decides for real.
func (s *Service) Preview(ctx context.Context, requested uint16) (uint16, error) {
	var row store.GetSettingsRow
	var err error
	row, err = s.queries.GetSettings(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNoRange
	}
	if err != nil {
		return 0, fmt.Errorf("read settings: %w", err)
	}
	var portRange Range = Range{Start: row.PortRangeStart, End: row.PortRangeEnd}
	var used []uint16
	used, err = usedPorts(ctx, s.queries)
	if err != nil {
		return 0, err
	}
	if requested != 0 {
		err = s.policy.CheckRequested(portRange, used, requested)
		if err != nil {
			return 0, err
		}
		if !FreeOnHost(ctx, requested) {
			return 0, &RequestError{Port: requested, Reason: "is in use by another program on this machine"}
		}
		return requested, nil
	}
	return s.policy.PickFree(portRange, used)
}

// SetRange saves a new port range. It is refused with *OutsideError while
// sites use ports outside the new range.
func (s *Service) SetRange(ctx context.Context, actor Actor, startText string, endText string) (Range, error) {
	var portRange Range
	var err error
	portRange, err = s.policy.ParseRange(startText, endText)
	if err != nil {
		return Range{}, err
	}
	var now time.Time = s.now()
	err = s.inTx(ctx, func(queries *store.Queries) error {
		var old string
		var txErr error
		old, txErr = lockRange(ctx, queries)
		if txErr != nil {
			return txErr
		}
		var outside []SiteOnPort
		outside, txErr = sitesOutside(ctx, queries, portRange)
		if txErr != nil {
			return txErr
		}
		if len(outside) > 0 {
			return &OutsideError{Range: portRange, Sites: outside}
		}
		txErr = save(ctx, queries, portRange, actor, now)
		if txErr != nil {
			return txErr
		}
		return audit.Write(ctx, queries, now, audit.Entry{
			UserID: userIDPointer(actor.UserID),
			Action: audit.ActionPortRangeChange,
			IP:     actor.IP,
			Detail: map[string]string{"from": old, "to": portRange.String()},
		})
	})
	if err != nil {
		return Range{}, err
	}
	return portRange, nil
}

// Reassign saves the new range and gives every site outside it the lowest
// free port inside it, all in one transaction. Sites that aren't stopped
// get a restart queued, so their container is published on the new port.
// If the new range has too few free ports, nothing changes (*FullError).
func (s *Service) Reassign(ctx context.Context, actor Actor, startText string, endText string) ([]Move, error) {
	var portRange Range
	var err error
	portRange, err = s.policy.ParseRange(startText, endText)
	if err != nil {
		return nil, err
	}
	var now time.Time = s.now()
	var moves []Move
	err = s.inTx(ctx, func(queries *store.Queries) error {
		moves = nil
		var old string
		var txErr error
		old, txErr = lockRange(ctx, queries)
		if txErr != nil {
			return txErr
		}
		txErr = save(ctx, queries, portRange, actor, now)
		if txErr != nil {
			return txErr
		}
		var rows []store.ListSitesOutsideRangeRow
		rows, txErr = queries.ListSitesOutsideRange(ctx, store.ListSitesOutsideRangeParams{RangeStart: &portRange.Start, RangeEnd: &portRange.End})
		if txErr != nil {
			return fmt.Errorf("list sites outside the range: %w", txErr)
		}
		var used []uint16
		used, txErr = usedPorts(ctx, queries)
		if txErr != nil {
			return txErr
		}
		for _, row := range rows {
			var move Move
			move, txErr = s.moveSite(ctx, queries, row, portRange, &used, now)
			if txErr != nil {
				return txErr
			}
			moves = append(moves, move)
		}
		return audit.Write(ctx, queries, now, audit.Entry{
			UserID: userIDPointer(actor.UserID),
			Action: audit.ActionPortsReassign,
			IP:     actor.IP,
			Detail: map[string]string{"from": old, "to": portRange.String(), "sites": strconv.Itoa(len(rows))},
		})
	})
	if err != nil {
		return nil, err
	}
	return moves, nil
}

// moveSite gives one site the lowest free port of the range, queues its
// restart and tells its owner in their audit log (without the admin's IP).
func (s *Service) moveSite(ctx context.Context, queries *store.Queries, row store.ListSitesOutsideRangeRow, portRange Range, used *[]uint16, now time.Time) (Move, error) {
	var newPort uint16
	var err error
	newPort, err = s.policy.PickFree(portRange, *used)
	if err != nil {
		return Move{}, err
	}
	*used = append(*used, newPort)
	var changed int64
	changed, err = queries.SetSitePort(ctx, store.SetSitePortParams{HostPort: &newPort, UpdatedAt: now, ID: row.ID})
	if err != nil {
		return Move{}, fmt.Errorf("move site %d: %w", row.ID, err)
	}
	if changed != 1 {
		return Move{}, fmt.Errorf("move site %d: site vanished", row.ID)
	}
	var move Move = Move{Site: siteOnPort(row), NewPort: newPort}
	if row.Status != store.SitesStatusStopped {
		_, err = queries.QueueJob(ctx, store.QueueJobParams{SiteID: row.ID, Action: store.JobsActionRestart, CreatedAt: now})
		if err != nil {
			return Move{}, fmt.Errorf("queue restart of site %d: %w", row.ID, err)
		}
		move.RestartQueued = true
	}
	var siteID uint64 = row.ID
	err = audit.Write(ctx, queries, now, audit.Entry{
		UserID: row.OwnerID,
		Action: audit.ActionSitePortChange,
		SiteID: &siteID,
		IP:     audit.SourceAdmin,
		Detail: map[string]string{"from": strconv.FormatUint(uint64(move.Site.Port), 10), "to": strconv.FormatUint(uint64(newPort), 10), "reason": "port range changed"},
	})
	if err != nil {
		return Move{}, err
	}
	return move, nil
}

// lockRange locks the settings row and returns the old range as text ("" if
// none was set).
func lockRange(ctx context.Context, queries *store.Queries) (string, error) {
	var locked store.LockPortRangeRow
	var err error
	locked, err = queries.LockPortRange(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("lock port range: %w", err)
	}
	return Range{Start: locked.PortRangeStart, End: locked.PortRangeEnd}.String(), nil
}

// save stores the range.
func save(ctx context.Context, queries *store.Queries, portRange Range, actor Actor, now time.Time) error {
	var err error = queries.SavePortRange(ctx, store.SavePortRangeParams{
		PortRangeStart: portRange.Start,
		PortRangeEnd:   portRange.End,
		UpdatedAt:      now,
		UpdatedBy:      userIDPointer(actor.UserID),
	})
	if err != nil {
		return fmt.Errorf("save port range: %w", err)
	}
	return nil
}

// sitesOutside lists the sites a range would leave out.
func sitesOutside(ctx context.Context, queries *store.Queries, portRange Range) ([]SiteOnPort, error) {
	var rows []store.ListSitesOutsideRangeRow
	var err error
	rows, err = queries.ListSitesOutsideRange(ctx, store.ListSitesOutsideRangeParams{RangeStart: &portRange.Start, RangeEnd: &portRange.End})
	if err != nil {
		return nil, fmt.Errorf("list sites outside the range: %w", err)
	}
	var sites []SiteOnPort = make([]SiteOnPort, 0, len(rows))
	for _, row := range rows {
		sites = append(sites, siteOnPort(row))
	}
	return sites, nil
}

// siteOnPort keeps only what an admin may see.
func siteOnPort(row store.ListSitesOutsideRangeRow) SiteOnPort {
	var site SiteOnPort = SiteOnPort{ID: row.ID, Name: row.Name, Owner: row.OwnerName.String}
	if row.HostPort != nil {
		site.Port = *row.HostPort
	}
	return site
}

// inTx runs work in a transaction and commits it if work succeeds.
func (s *Service) inTx(ctx context.Context, work func(queries *store.Queries) error) error {
	var tx *sql.Tx
	var err error
	tx, err = s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	err = work(s.queries.WithTx(tx))
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// userIDPointer returns nil for 0 (no account).
func userIDPointer(id uint64) *uint64 {
	if id == 0 {
		return nil
	}
	return &id
}
