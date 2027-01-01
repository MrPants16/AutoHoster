// Package portproxy is the sites' port proxy (ROADMAP Phase 3, PLANNING.md
// §5). `autohoster proxy` (proxy.go) owns every site's public port and
// sends its requests to the site's current container, which only listens
// on this machine. A deploy starts the new container next to the old one
// and then changes the route, so the port never stops answering. The
// executor changes the routes through MySQL (routes.go).
package portproxy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/db/store"
)

// Timings of the proxy.
const (
	defaultPollInterval time.Duration = 250 * time.Millisecond
	heartbeatEvery      time.Duration = 2 * time.Second
	queryTimeout        time.Duration = 5 * time.Second
	// databaseRetry is the pause after a failed read: the routes stay as
	// they are, so the sites keep working without MySQL.
	databaseRetry time.Duration = time.Second
	dialTimeout   time.Duration = 5 * time.Second
	// readHeaderTimeout bounds slow clients; idleTimeout is longer than a
	// reverse proxy's usual keep-alive (60–75 s), so the reverse proxy
	// closes idle connections, never this side in the middle of a request.
	readHeaderTimeout time.Duration = 30 * time.Second
	idleTimeout       time.Duration = 3 * time.Minute
	// closeTimeout is how long requests may finish when a port is closed
	// or the proxy stops.
	closeTimeout    time.Duration = 5 * time.Second
	maxErrorBytes   int           = 255
	maxHeaderBytes  int           = 64 << 10
	badGatewayBody  string        = "The site isn't answering right now.\n"
	forwardedFor    string        = "X-Forwarded-For"
	forwardedHost   string        = "X-Forwarded-Host"
	forwardedProto  string        = "X-Forwarded-Proto"
	forwardedHeader string        = "Forwarded"
)

// Options configure a Proxy.
type Options struct {
	DB           *sql.DB
	BindAddr     netip.Addr // address the sites' ports listen on
	Logger       *slog.Logger
	PollInterval time.Duration // how often the routes are read
}

// Proxy listens on the sites' ports.
type Proxy struct {
	options   Options
	queries   *store.Queries
	forwarder *httputil.ReverseProxy
	routes    map[uint64]*siteRoute // only used by Run's goroutine
	closing   sync.WaitGroup
}

// backend is one container address and the requests running on it.
type backend struct {
	address  string
	inFlight atomic.Int64
}

// siteRoute is one site's open port.
type siteRoute struct {
	port     uint16
	server   *http.Server
	mutex    sync.Mutex
	current  *backend
	earlier  []*backend // still finishing requests
	openFail string     // why the newest port can't be opened
}

// backendKey is the context key of a request's backend address.
type backendKey struct{}

// New returns a proxy; Run starts it.
func New(options Options) (*Proxy, error) {
	if options.DB == nil || options.Logger == nil || !options.BindAddr.IsValid() {
		return nil, errors.New("portproxy: DB, Logger and BindAddr are required")
	}
	if options.PollInterval <= 0 {
		options.PollInterval = defaultPollInterval
	}
	var proxy *Proxy = &Proxy{options: options, queries: store.New(options.DB), routes: map[uint64]*siteRoute{}}
	proxy.forwarder = &httputil.ReverseProxy{
		Rewrite: rewrite,
		// A new connection per request: sites close idle connections after
		// a few seconds (Node.js: 5 s), and a request sent at that moment
		// would fail. On this machine a connection costs next to nothing.
		Transport: &http.Transport{
			Proxy:              nil,
			DialContext:        (&net.Dialer{Timeout: dialTimeout}).DialContext,
			DisableKeepAlives:  true,
			DisableCompression: true,
		},
		ErrorHandler: proxy.badGateway,
		ErrorLog:     slog.NewLogLogger(options.Logger.Handler(), slog.LevelDebug),
	}
	return proxy, nil
}

// rewrite sends a request on to its backend. Host and the forwarding
// headers stay as the reverse proxy in front sent them, and the sender is
// added to X-Forwarded-For.
func rewrite(request *httputil.ProxyRequest) {
	var address string
	address, _ = request.In.Context().Value(backendKey{}).(string)
	request.Out.URL.Scheme = "http"
	request.Out.URL.Host = address
	request.Out.Host = request.In.Host
	// A query Go can't parse is the site's business: pass it unchanged.
	request.Out.URL.RawQuery = request.In.URL.RawQuery
	for _, name := range []string{forwardedHeader, forwardedHost, forwardedProto} {
		if values, ok := request.In.Header[name]; ok {
			request.Out.Header[name] = values
		}
	}
	var chain []string = append([]string(nil), request.In.Header.Values(forwardedFor)...)
	var client string
	var err error
	client, _, err = net.SplitHostPort(request.In.RemoteAddr)
	if err == nil {
		chain = append(chain, client)
	}
	if len(chain) > 0 {
		request.Out.Header.Set(forwardedFor, strings.Join(chain, ", "))
	}
}

// badGateway answers when the container doesn't.
func (p *Proxy) badGateway(w http.ResponseWriter, r *http.Request, err error) {
	p.options.Logger.Debug("a site didn't answer", "path", r.URL.Path, "err", err)
	if r.Context().Err() != nil {
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusBadGateway)
	_, _ = io.WriteString(w, badGatewayBody)
}

// acquire picks the backend for a request and counts it there. The lock
// makes sure that a request is counted before a switch looks.
func (r *siteRoute) acquire() *backend {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.current.inFlight.Add(1)
	return r.current
}

// switchTo sends new requests to address from now on.
func (r *siteRoute) switchTo(address string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if r.current.address == address {
		return
	}
	r.earlier = append(r.earlier, r.current)
	r.current = &backend{address: address}
}

// draining counts the requests still running on earlier backends.
func (r *siteRoute) draining() uint32 {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	var total int64 = 0
	var busy []*backend
	for _, old := range r.earlier {
		var count int64 = old.inFlight.Load()
		if count > 0 {
			busy = append(busy, old)
			total += count
		}
	}
	r.earlier = busy
	return uint32(min(total, 1<<31)) // #nosec G115 -- clamped, never negative
}

// Run serves the routes until ctx ends.
func (p *Proxy) Run(ctx context.Context) error {
	var err error = p.withTimeout(ctx, p.queries.StartProxyState)
	if err != nil {
		return fmt.Errorf("report the start: %w", err)
	}
	p.options.Logger.Info("port proxy started", "addr", p.options.BindAddr.String())
	var lastSeen time.Time = time.Now()
	var failing bool = false
	for {
		var delay time.Duration = p.options.PollInterval
		err = p.sync(ctx)
		if err == nil && time.Since(lastSeen) >= heartbeatEvery {
			err = p.withTimeout(ctx, p.queries.TouchProxyState)
			lastSeen = time.Now()
		}
		if err != nil && ctx.Err() == nil {
			delay = databaseRetry
			if !failing {
				p.options.Logger.Error("MySQL doesn't answer; the sites keep their current routes", "err", err)
			}
		} else if failing && err == nil {
			p.options.Logger.Info("MySQL answers again")
		}
		failing = err != nil
		select {
		case <-ctx.Done():
			p.closeAll()
			p.options.Logger.Info("port proxy stopped")
			return nil
		case <-time.After(delay):
		}
	}
}

// withTimeout runs a query with its own deadline.
func (p *Proxy) withTimeout(ctx context.Context, query func(context.Context) error) error {
	var queryCtx context.Context
	var cancel context.CancelFunc
	queryCtx, cancel = context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	return query(queryCtx)
}

// sync reads the routes, applies what changed and reports it.
func (p *Proxy) sync(ctx context.Context) error {
	var rows []store.ProxyRoute
	var err error = p.withTimeout(ctx, func(queryCtx context.Context) error {
		var readErr error
		rows, readErr = p.queries.ListProxyRoutes(queryCtx)
		return readErr
	})
	if err != nil {
		return err
	}
	var wanted map[uint64]bool = map[uint64]bool{}
	for _, row := range rows {
		wanted[row.SiteID] = true
	}
	// Close first: a port may move from one site to another.
	for siteID, route := range p.routes {
		if !wanted[siteID] {
			p.options.Logger.Info("port closed", "site", siteID, "port", route.port)
			p.close(route)
			delete(p.routes, siteID)
		}
	}
	// Twice, because a port can move between two sites: the first pass
	// frees it, the second opens it.
	for range 2 {
		for _, row := range rows {
			p.apply(row)
		}
	}
	for _, row := range rows {
		err = p.report(ctx, row)
		if err != nil {
			return err
		}
	}
	return nil
}

// apply brings one site's port and target up to date.
func (p *Proxy) apply(row store.ProxyRoute) {
	var route *siteRoute = p.routes[row.SiteID]
	var err error = checkTarget(row.Target)
	if err != nil {
		if route == nil {
			route = &siteRoute{current: &backend{}}
			p.routes[row.SiteID] = route
		}
		route.openFail = err.Error()
		return
	}
	if route == nil {
		route = &siteRoute{current: &backend{address: row.Target}}
		p.routes[row.SiteID] = route
	}
	if route.current.address != row.Target {
		p.options.Logger.Info("route switched", "site", row.SiteID, "port", row.ListenPort, "target", row.Target)
		route.switchTo(row.Target)
	}
	if route.server != nil && route.port == row.ListenPort {
		route.openFail = ""
		return
	}
	// The new port opens before the old one closes.
	var server *http.Server
	server, err = p.listen(route, row.ListenPort)
	if err != nil {
		if route.openFail == "" {
			p.options.Logger.Error("can't open a site's port", "site", row.SiteID, "port", row.ListenPort, "err", err)
		}
		route.openFail = err.Error()
		return
	}
	p.close(route)
	route.server = server
	route.port = row.ListenPort
	route.openFail = ""
	p.options.Logger.Info("port opened", "site", row.SiteID, "port", row.ListenPort, "target", row.Target)
}

// report writes back what was applied, if that is news.
func (p *Proxy) report(ctx context.Context, row store.ProxyRoute) error {
	var route *siteRoute = p.routes[row.SiteID]
	var draining uint32 = route.draining()
	var problem string = route.openFail
	if len(problem) > maxErrorBytes {
		problem = strings.ToValidUTF8(problem[:maxErrorBytes], "")
	}
	if row.AppliedGeneration == row.Generation && row.Draining == draining && row.Error.String == problem {
		return nil
	}
	return p.withTimeout(ctx, func(queryCtx context.Context) error {
		return p.queries.AckProxyRoute(queryCtx, store.AckProxyRouteParams{
			SiteID: row.SiteID, Generation: row.Generation, Draining: draining,
			Error: sql.NullString{String: problem, Valid: problem != ""},
		})
	})
}

// listen opens a site's port.
func (p *Proxy) listen(route *siteRoute, port uint16) (*http.Server, error) {
	var listener net.Listener
	var err error
	listener, err = (&net.ListenConfig{}).Listen(context.Background(), "tcp", netip.AddrPortFrom(p.options.BindAddr, port).String())
	if err != nil {
		return nil, fmt.Errorf("port %s: %w", strconv.Itoa(int(port)), plainListenError(err))
	}
	// No read or write timeout: uploads, downloads, event streams and
	// WebSockets may take as long as the site lets them.
	var server *http.Server = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var target *backend = route.acquire()
			defer target.inFlight.Add(-1)
			p.forwarder.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), backendKey{}, target.address)))
		}),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(p.options.Logger.Handler(), slog.LevelDebug),
	}
	go func() {
		var serveErr error = server.Serve(listener)
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			p.options.Logger.Error("a site's port stopped", "port", port, "err", serveErr)
		}
	}()
	return server, nil
}

// plainListenError drops the address from a listen error (it is named
// already).
func plainListenError(err error) error {
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Err != nil {
		return opErr.Err
	}
	return err
}

// close stops accepting on a route's port at once and lets its requests
// finish for a moment in the background.
func (p *Proxy) close(route *siteRoute) {
	var server *http.Server = route.server
	if server == nil {
		return
	}
	route.server = nil
	var stopped chan struct{} = make(chan struct{})
	p.closing.Go(func() {
		var ctx context.Context
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		// Shutdown closes the listener before it waits.
		server.RegisterOnShutdown(func() { close(stopped) })
		var err error = server.Shutdown(ctx)
		if err != nil {
			_ = server.Close()
		}
	})
	// The port must be free before another site may open it.
	<-stopped
}

// closeAll closes every port and waits for the last requests.
func (p *Proxy) closeAll() {
	for siteID, route := range p.routes {
		p.close(route)
		delete(p.routes, siteID)
	}
	p.closing.Wait()
}

// checkTarget refuses a target that isn't a container published on this
// machine, so a wrong row can't turn the proxy on another host.
func checkTarget(target string) error {
	var address netip.AddrPort
	var err error
	address, err = netip.ParseAddrPort(target)
	if err != nil || !address.Addr().IsLoopback() || address.Port() == 0 {
		return fmt.Errorf("the target %q is not a port on this machine", target)
	}
	return nil
}
