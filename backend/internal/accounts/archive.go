package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/audit"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
)

// maxUsernameRunes is the size of users.username; longer input can't match.
const maxUsernameRunes int = 64

// TransferError is why an archived site can't go to an account right now
// (the account's state, a name clash, a job still open). The server
// answers 409 with its text.
type TransferError struct {
	Reason string
}

func (e *TransferError) Error() string {
	return e.Reason
}

// ArchivedSite is one row of the Archived sites page: only name, former
// owner, type and date (PLANNING.md §4.5; a test checks the fields).
type ArchivedSite struct {
	ID          uint64
	Name        string
	FormerOwner string
	SiteType    string
	ArchivedAt  time.Time
}

// PortAssigner picks a free port inside the caller's transaction (it is
// ports.Service.Assign with no port asked for).
type PortAssigner func(ctx context.Context, queries *store.Queries) (uint16, error)

// Transfer is what a transfer did, for the page's message.
type Transfer struct {
	SiteName string
	Username string
	Port     uint16
}

// DeleteAccount deletes a user account after the admin typed its username.
// In one transaction its sites are archived like a site its owner deletes
// (no owner, no port, a 'remove' job for the container, network and
// images; the site folder, the data folder and the folder name are kept),
// then the account is removed, which ends its sessions. It returns how many
// sites were archived. Admin accounts and unknown ids are ErrNotFound; a
// wrong username is FieldErrors.
func (s *Service) DeleteAccount(ctx context.Context, admin Identity, userID uint64, confirmUsername string, client Client) (int, error) {
	var row store.GetAccountProfileRow
	var err error
	row, err = s.manageableAccount(ctx, userID)
	if err != nil {
		return 0, err
	}
	if strings.TrimSpace(confirmUsername) != row.Username {
		return 0, FieldErrors{"confirmUsername": "the username doesn't match"}
	}
	var now time.Time = s.clock()
	var archived int
	err = s.inTx(ctx, func(queries *store.Queries) error {
		var account store.LockAccountForDeleteRow
		var txErr error
		account, txErr = queries.LockAccountForDelete(ctx, userID)
		if errors.Is(txErr, sql.ErrNoRows) {
			return ErrNotFound
		}
		if txErr != nil {
			return fmt.Errorf("lock account: %w", txErr)
		}
		var siteIDs []uint64
		siteIDs, txErr = queries.LockSitesOfOwner(ctx, &userID)
		if txErr != nil {
			return fmt.Errorf("lock sites: %w", txErr)
		}
		for _, siteID := range siteIDs {
			txErr = requireChanged(queries.ArchiveOwnSite(ctx, store.ArchiveOwnSiteParams{
				Now:       sql.NullTime{Time: now, Valid: true},
				OwnerName: sql.NullString{String: account.Username, Valid: true},
				ID:        siteID,
				OwnerID:   &userID,
			}))
			if txErr != nil {
				return fmt.Errorf("archive site %d: %w", siteID, txErr)
			}
			_, txErr = queries.QueueJob(ctx, store.QueueJobParams{SiteID: siteID, Action: store.JobsActionRemove, CreatedAt: now})
			if txErr != nil {
				return fmt.Errorf("queue removal: %w", txErr)
			}
		}
		archived = len(siteIDs)
		txErr = requireChanged(queries.DeleteUser(ctx, userID))
		if txErr != nil {
			return txErr
		}
		return audit.Write(ctx, queries, now, adminEntry(admin, audit.ActionAccountDelete, account.Username, client, map[string]string{
			"sites": strconv.Itoa(archived),
		}))
	})
	if err != nil {
		return 0, err
	}
	return archived, nil
}

// ArchivedSites returns one page of archived sites, newest first, and
// whether there are more.
func (s *Service) ArchivedSites(ctx context.Context, page int, pageSize int) ([]ArchivedSite, bool, error) {
	if page < 1 {
		page = 1
	}
	var rows []store.ListArchivedSitesRow
	var err error
	rows, err = s.queries.ListArchivedSites(ctx, store.ListArchivedSitesParams{
		Limit:  int32(pageSize + 1),          // #nosec G115 -- a small page size from the caller
		Offset: int32((page - 1) * pageSize), // #nosec G115 -- page is capped by the caller
	})
	if err != nil {
		return nil, false, fmt.Errorf("list archived sites: %w", err)
	}
	var more bool = len(rows) > pageSize
	if more {
		rows = rows[:pageSize]
	}
	var sites []ArchivedSite = make([]ArchivedSite, 0, len(rows))
	for _, row := range rows {
		sites = append(sites, ArchivedSite{
			ID:          row.ID,
			Name:        row.Name,
			FormerOwner: row.ArchivedOwner.String,
			SiteType:    string(row.SiteType),
			ArchivedAt:  row.ArchivedAt.Time,
		})
	}
	return sites, more, nil
}

// TransferSite gives an archived site to an existing account, as if that
// account created it: the account must be active, and unless it is an
// admin, not blocked and under its site limit; it must not already have a
// site of that name. The site gets a free port, starts stopped and never
// deployed: the former owner's deployments, build logs, metrics and
// container log are deleted, so the new owner can't read them (the site's
// files and data folder go with the site). A site whose removal job hasn't
// run yet can't be transferred. The admin's entry is in their log; the new
// owner sees "site_receive" from "admin".
func (s *Service) TransferSite(ctx context.Context, admin Identity, siteID uint64, username string, assign PortAssigner, client Client) (Transfer, error) {
	var target string = strings.TrimSpace(username)
	if target == "" {
		return Transfer{}, FieldErrors{"targetUsername": "enter the username of the account"}
	}
	if len([]rune(target)) > maxUsernameRunes {
		return Transfer{}, FieldErrors{"targetUsername": "there is no account with this username"}
	}
	var now time.Time = s.clock()
	var result Transfer
	var err error = s.inTx(ctx, func(queries *store.Queries) error {
		var site store.LockArchivedSiteRow
		var txErr error
		site, txErr = queries.LockArchivedSite(ctx, siteID)
		if errors.Is(txErr, sql.ErrNoRows) {
			return ErrNotFound
		}
		if txErr != nil {
			return fmt.Errorf("lock site: %w", txErr)
		}
		_, txErr = queries.OpenJobForSite(ctx, siteID)
		if txErr == nil {
			return &TransferError{Reason: "the site's old container is still being removed; try again in a minute"}
		}
		if !errors.Is(txErr, sql.ErrNoRows) {
			return fmt.Errorf("read jobs: %w", txErr)
		}
		var account store.LockTransferTargetRow
		account, txErr = queries.LockTransferTarget(ctx, target)
		if errors.Is(txErr, sql.ErrNoRows) {
			return FieldErrors{"targetUsername": "there is no account with this username"}
		}
		if txErr != nil {
			return fmt.Errorf("lock account: %w", txErr)
		}
		txErr = checkTransferTarget(ctx, queries, account)
		if txErr != nil {
			return txErr
		}
		var taken bool
		taken, txErr = queries.SiteNameTaken(ctx, store.SiteNameTakenParams{OwnerID: &account.ID, Name: site.Name})
		if txErr != nil {
			return fmt.Errorf("check name: %w", txErr)
		}
		if taken {
			return &TransferError{Reason: "the account " + account.Username + " already has a site named " + site.Name}
		}
		var port uint16
		port, txErr = assign(ctx, queries)
		if txErr != nil {
			return txErr
		}
		txErr = deleteSiteHistory(ctx, queries, siteID)
		if txErr != nil {
			return txErr
		}
		txErr = requireChanged(queries.TransferArchivedSite(ctx, store.TransferArchivedSiteParams{
			OwnerID: &account.ID, HostPort: &port, Now: now, ID: siteID,
		}))
		if txErr != nil {
			return txErr
		}
		var portText string = strconv.FormatUint(uint64(port), 10)
		txErr = audit.Write(ctx, queries, now, audit.Entry{
			UserID: userIDPointer(admin.UserID), Action: audit.ActionSiteTransfer, SiteID: &siteID, IP: client.IP,
			Detail: map[string]string{"site": site.Name, "from": site.ArchivedOwner.String, "account": account.Username, "port": portText},
		})
		if txErr != nil {
			return txErr
		}
		txErr = audit.Write(ctx, queries, now, audit.Entry{
			UserID: &account.ID, Action: audit.ActionSiteReceive, SiteID: &siteID, IP: audit.SourceAdmin,
			Detail: map[string]string{"name": site.Name, "port": portText, "by": "an admin"},
		})
		if txErr != nil {
			return txErr
		}
		result = Transfer{SiteName: site.Name, Username: account.Username, Port: port}
		return nil
	})
	if err != nil {
		return Transfer{}, err
	}
	return result, nil
}

// checkTransferTarget applies the rules of creating a site to the account
// that receives one.
func checkTransferTarget(ctx context.Context, queries *store.Queries, account store.LockTransferTargetRow) error {
	if account.Status != store.UsersStatusActive {
		return &TransferError{Reason: "the account " + account.Username + " is disabled; enable it first"}
	}
	if account.IsAdmin {
		return nil
	}
	if account.SiteCreationBlocked {
		return &TransferError{Reason: "creating new sites is blocked for " + account.Username + "; allow it on the account's profile first"}
	}
	var used int64
	var err error
	used, err = queries.CountOwnSites(ctx, &account.ID)
	if err != nil {
		return fmt.Errorf("count sites: %w", err)
	}
	if used >= int64(account.MaxSites) {
		return &TransferError{Reason: "the account " + account.Username + " has reached its site limit of " +
			strconv.FormatUint(uint64(account.MaxSites), 10) + "; raise it on the account's profile first"}
	}
	return nil
}

// deleteSiteHistory removes what the site's former owner left in the
// database: jobs, deployments with their build logs, usage samples and
// container log lines.
func deleteSiteHistory(ctx context.Context, queries *store.Queries, siteID uint64) error {
	var steps []func(context.Context, uint64) error = []func(context.Context, uint64) error{
		queries.DeleteJobsForSite,
		queries.DeleteDeploymentsForSite,
		queries.DeleteMetricsForSite,
		queries.DeleteContainerLogsForSite,
		queries.DeleteLogWatchForSite,
	}
	for _, step := range steps {
		var err error = step(ctx, siteID)
		if err != nil {
			return fmt.Errorf("delete the former owner's history: %w", err)
		}
	}
	return nil
}
