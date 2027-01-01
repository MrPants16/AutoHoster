package server

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/audit"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/web/components"
)

// Ranges of the admin's limits; the same ones are CHECKed in MySQL.
const (
	minCPUMilli    uint64 = 100
	maxCPUMilli    uint64 = 16_000
	minMemoryMiB   uint64 = 64
	maxMemoryMiB   uint64 = 65_536
	minPids        uint64 = 32
	maxPids        uint64 = 4096
	maxDataWarnMiB uint64 = 1 << 20 // 1 TiB
)

// limitsView reads the saved limits for the form; the form starts with the
// .env defaults while none are saved.
func (s *Server) limitsView(ctx context.Context) (components.LimitsView, error) {
	var saved store.GetLimitSettingsRow
	var err error
	saved, err = s.options.Queries.GetLimitSettings(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return components.LimitsView{CPUs: "1", MemoryMiB: "512", Pids: "256", DataWarnMiB: "0"}, nil
	}
	if err != nil {
		return components.LimitsView{}, err
	}
	return components.LimitsView{
		Saved: true, CPUs: strconv.FormatFloat(float64(saved.CpuMilli)/1000, 'f', -1, 64),
		MemoryMiB: strconv.FormatUint(uint64(saved.MemoryMib), 10), Pids: strconv.FormatUint(uint64(saved.Pids), 10),
		DataWarnMiB: strconv.FormatUint(uint64(saved.DataWarnMib), 10), UpdatedAt: saved.UpdatedAt, UpdatedBy: saved.UpdatedByName.String,
	}, nil
}

// dataWarnBytes is the size from which a data folder gets a ⚠ in the admin
// tables (0 = never). A failed read only hides the mark.
func (s *Server) dataWarnBytes(ctx context.Context) uint64 {
	if s.options.Queries == nil {
		return 0
	}
	var saved store.GetLimitSettingsRow
	var err error
	saved, err = s.options.Queries.GetLimitSettings(ctx)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			s.logger.Warn("can't read the data size warning", "err", err)
		}
		return 0
	}
	return uint64(saved.DataWarnMib) << 20
}

// parseLimits checks the posted limits. The errors are keyed by field.
func parseLimits(view components.LimitsView) (store.SaveLimitSettingsParams, map[string]string) {
	var errs map[string]string = map[string]string{}
	var number = func(field string, text string, min uint64, max uint64) uint32 {
		var value uint64
		var err error
		value, err = strconv.ParseUint(text, 10, 32)
		if err != nil || value < min || value > max {
			errs[field] = "enter a whole number from " + strconv.FormatUint(min, 10) + " to " + strconv.FormatUint(max, 10)
			return 0
		}
		return uint32(value)
	}
	var out store.SaveLimitSettingsParams
	var cpus float64
	var err error
	cpus, err = strconv.ParseFloat(strings.ReplaceAll(view.CPUs, ",", "."), 64)
	var milli float64 = math.Round(cpus * 1000)
	if err != nil || math.IsNaN(milli) || milli < float64(minCPUMilli) || milli > float64(maxCPUMilli) {
		errs["defaultCpus"] = "enter a number from 0.1 to 16"
	} else {
		out.CpuMilli = uint32(milli)
	}
	out.MemoryMib = number("defaultMemoryMiB", view.MemoryMiB, minMemoryMiB, maxMemoryMiB)
	out.Pids = number("defaultPids", view.Pids, minPids, maxPids)
	out.DataWarnMib = number("dataWarnMiB", view.DataWarnMiB, 0, maxDataWarnMiB)
	return out, errs
}

// handleSetLimits saves the limits of every site's container
// (POST /admin/settings/limits, needs re-authentication).
func (s *Server) handleSetLimits(w http.ResponseWriter, r *http.Request) {
	var identity accounts.Identity = identityOf(r)
	var limits components.LimitsView = components.LimitsView{
		CPUs:      strings.TrimSpace(r.PostFormValue("defaultCpus")),
		MemoryMiB: strings.TrimSpace(r.PostFormValue("defaultMemoryMiB")),
		Pids:      strings.TrimSpace(r.PostFormValue("defaultPids")),
		// An empty warning size means none.
		DataWarnMiB: strings.TrimSpace(r.PostFormValue("dataWarnMiB")),
	}
	if limits.DataWarnMiB == "" {
		limits.DataWarnMiB = "0"
	}
	var params store.SaveLimitSettingsParams
	var errs map[string]string
	params, errs = parseLimits(limits)
	if len(errs) > 0 {
		limits.Errors = errs
		s.renderSettings(w, r, http.StatusUnprocessableEntity, components.SettingsView{Limits: limits})
		return
	}
	var now time.Time = s.options.Now().UTC()
	params.UpdatedAt = now
	params.UpdatedBy = &identity.UserID
	var err error = s.inTx(r.Context(), func(queries *store.Queries) error {
		var txErr error = queries.SaveLimitSettings(r.Context(), params)
		if txErr != nil {
			return txErr
		}
		return audit.Write(r.Context(), queries, now, audit.Entry{
			UserID: &identity.UserID, Action: audit.ActionLimitsChange, IP: ClientIP(r.Context()).String(),
			Detail: map[string]string{"cpus": limits.CPUs, "memoryMiB": limits.MemoryMiB, "pids": limits.Pids, "dataWarnMiB": limits.DataWarnMiB},
		})
	})
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	redirect(w, r, "/admin/settings?done=limits")
}
