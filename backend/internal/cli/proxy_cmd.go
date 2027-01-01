package cli

import (
	"context"
	"database/sql"
	"log/slog"

	"github.com/mrpants16/autohoster/backend/internal/config"
	"github.com/mrpants16/autohoster/backend/internal/portproxy"
)

// runProxy runs the sites' port proxy (ROADMAP Phase 3) until a stop
// signal. It is a process of its own, so the dashboard and the executor
// can restart or be updated while the sites stay reachable.
func (a *app) runProxy(ctx context.Context, args []string) int {
	if !a.parseNoFlags("proxy", args) {
		return exitUsage
	}
	var settings config.Config
	var logger *slog.Logger
	var code int
	var ok bool
	settings, logger, code, ok = a.loadConfig(config.CommandProxy)
	if !ok {
		return code
	}
	var database *sql.DB
	database, ok = openRuntimeDB(ctx, settings, logger)
	if !ok {
		return exitError
	}
	defer func() { _ = database.Close() }()
	var proxy *portproxy.Proxy
	var err error
	proxy, err = portproxy.New(portproxy.Options{DB: database, BindAddr: settings.Executor.SiteBindAddr, Logger: logger})
	if err == nil {
		err = proxy.Run(ctx)
	}
	if err != nil {
		logger.Error("the port proxy can't run", "err", err)
		return exitError
	}
	return exitOK
}
