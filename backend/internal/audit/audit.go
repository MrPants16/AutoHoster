// Package audit writes the append-only audit log (who did what, when, from
// where). The runtime MySQL account can only insert and read audit_log, so
// entries can't be changed or deleted from AutoHoster.
package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/db/store"
)

// Action names. They are stored as text, so never rename one.
const (
	ActionInviteCreate      string = "invite_create"
	ActionRegister          string = "register"
	ActionLoginOK           string = "login_ok"
	ActionLoginFail         string = "login_fail"
	ActionTOTPFail          string = "totp_fail"
	ActionLogout            string = "logout"
	ActionReauthOK          string = "reauth_ok"
	ActionReauthFail        string = "reauth_fail"
	ActionPasswordChange    string = "password_change"
	ActionTOTPReset         string = "totp_reset"
	ActionSessionRevoke     string = "session_revoke"
	ActionSessionsRevokeAll string = "sessions_revoke_all"
	ActionResetLinkCreate   string = "reset_link_create"
	ActionResetComplete     string = "reset_complete"
	ActionInviteRevoke      string = "invite_revoke"
	ActionAccountLimit      string = "account_limit"
	ActionAccountBlock      string = "account_block"
	ActionAccountUnblock    string = "account_unblock"
	ActionAccountDisable    string = "account_disable"
	ActionAccountEnable     string = "account_enable"
	ActionPortRangeChange   string = "port_range_change"
	ActionPortsReassign     string = "ports_reassign"
	ActionSitePortChange    string = "site_port_change"
	ActionSiteCreate        string = "site_create"
	ActionSiteEdit          string = "site_edit"
	ActionSiteDelete        string = "site_delete"
	ActionSiteCheck         string = "site_check"
	ActionSiteRebuild       string = "site_rebuild"
	ActionSiteStart         string = "site_start"
	ActionSiteStop          string = "site_stop"
	ActionSiteRestart       string = "site_restart"
	ActionSiteRollback      string = "site_rollback"
	ActionSiteFilesUpload   string = "site_files_upload"
	ActionSiteFilesDelete   string = "site_files_delete"
	// A site's secrets. The details never hold a value, only names.
	ActionSiteEnvSet          string = "site_env_set"
	ActionSiteEnvDelete       string = "site_env_delete"
	ActionSiteWebhookRotate   string = "site_webhook_rotate"
	ActionSiteDeployKeyRotate string = "site_deploy_key_rotate"
	ActionLimitsChange        string = "limits_change"
	// An admin's Start / Stop / Restart of a user's site. The admin's own
	// entry; the owner gets a site_start / site_stop / site_restart entry
	// with "admin" as its source (never the admin's name or address).
	ActionAdminSiteStart   string = "admin_site_start"
	ActionAdminSiteStop    string = "admin_site_stop"
	ActionAdminSiteRestart string = "admin_site_restart"
	// An admin deleted an account (its sites were archived).
	ActionAccountDelete string = "account_delete"
	// An admin gave an archived site to an account. The admin's own entry;
	// the new owner gets site_receive with "admin" as its source.
	ActionSiteTransfer string = "site_transfer"
	ActionSiteReceive  string = "site_receive"
)

// AccountActions are the account-level events admins see for every account
// (PLANNING.md §4.5). Everything else is visible only to its own account.
var AccountActions []string = []string{
	ActionInviteCreate, ActionRegister, ActionLoginOK, ActionLoginFail,
	ActionResetLinkCreate, ActionResetComplete, ActionInviteRevoke, ActionAccountLimit,
	ActionAccountBlock, ActionAccountUnblock, ActionAccountDisable, ActionAccountEnable,
	ActionPortRangeChange, ActionPortsReassign, ActionLimitsChange, ActionAdminSiteStart, ActionAdminSiteStop, ActionAdminSiteRestart,
	ActionAccountDelete, ActionSiteTransfer,
}

// AllActions lists every action, for the audit page's filter.
var AllActions []string = []string{
	ActionInviteCreate, ActionRegister, ActionLoginOK, ActionLoginFail, ActionTOTPFail,
	ActionLogout, ActionReauthOK, ActionReauthFail, ActionPasswordChange, ActionTOTPReset,
	ActionSessionRevoke, ActionSessionsRevokeAll, ActionResetLinkCreate, ActionResetComplete,
	ActionInviteRevoke, ActionAccountLimit, ActionAccountBlock, ActionAccountUnblock,
	ActionAccountDisable, ActionAccountEnable, ActionPortRangeChange, ActionPortsReassign,
	ActionSitePortChange, ActionSiteCreate, ActionSiteEdit, ActionSiteDelete, ActionSiteCheck,
	ActionSiteRebuild, ActionSiteStart, ActionSiteStop, ActionSiteRestart, ActionSiteRollback,
	ActionSiteEnvSet, ActionSiteEnvDelete, ActionSiteWebhookRotate, ActionSiteDeployKeyRotate, ActionLimitsChange,
	ActionSiteFilesUpload, ActionSiteFilesDelete, ActionAdminSiteStart, ActionAdminSiteStop, ActionAdminSiteRestart,
	ActionAccountDelete, ActionSiteTransfer, ActionSiteReceive,
}

// SourceCLI is the "IP" of entries made with the autohoster command line.
const SourceCLI string = "cli"

// SourceAdmin is the "IP" of entries in an account's log about something an
// admin did to it (e.g. moved a site to another port): the account learns
// that an admin acted, never the admin's address.
const SourceAdmin string = "admin"

// maxIPLength is the size of the ip column.
const maxIPLength int = 45

// Entry is one audit log line.
type Entry struct {
	// UserID is the account that acted (or was acted on, e.g. a failed
	// login); nil if unknown.
	UserID *uint64
	Action string
	SiteID *uint64
	// IP is the client address, SourceCLI or SourceAdmin.
	IP string
	// Detail is stored as JSON. It must never contain secrets, passwords,
	// tokens or file paths of other users' sites.
	Detail map[string]string
}

// Write stores an entry. Pass the transaction's queries when the entry
// belongs to a change, so both are stored or neither.
func Write(ctx context.Context, queries *store.Queries, now time.Time, entry Entry) error {
	var detail []byte
	if len(entry.Detail) > 0 {
		var err error
		detail, err = json.Marshal(entry.Detail)
		if err != nil {
			return fmt.Errorf("audit: encode detail: %w", err)
		}
	}
	var ip string = entry.IP
	if len(ip) > maxIPLength {
		ip = ip[:maxIPLength]
	}
	var err error = queries.InsertAuditLog(ctx, store.InsertAuditLogParams{
		UserID:    entry.UserID,
		Action:    entry.Action,
		SiteID:    entry.SiteID,
		Ip:        ip,
		Detail:    detail,
		CreatedAt: now.UTC(),
	})
	if err != nil {
		return fmt.Errorf("audit: write %s: %w", entry.Action, err)
	}
	return nil
}
