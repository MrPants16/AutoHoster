package portproxy

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/db/store"
)

// newTestProxy returns a proxy whose routes are applied by the test; the
// database is never used.
func newTestProxy(t *testing.T) *Proxy {
	t.Helper()
	var database *sql.DB
	var err error
	database, err = sql.Open("mysql", "unused:unused@tcp(127.0.0.1:1)/unused")
	if err != nil {
		t.Fatal(err)
	}
	var proxy *Proxy
	proxy, err = New(Options{DB: database, BindAddr: netip.MustParseAddr("127.0.0.1"), Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		proxy.closeAll()
		_ = database.Close()
	})
	return proxy
}

// newSite is a container stand-in.
func newSite(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	var site *httptest.Server = httptest.NewServer(handler)
	t.Cleanup(site.Close)
	return site.Listener.Addr().String()
}

func textSite(t *testing.T, text string) string {
	t.Helper()
	return newSite(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, text) })
}

func freePort(t *testing.T) uint16 {
	t.Helper()
	var listener net.Listener
	var err error
	listener, err = (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	return listener.Addr().(*net.TCPAddr).AddrPort().Port()
}

func fetch(t *testing.T, port uint16, header http.Header) (int, string) {
	t.Helper()
	var request *http.Request
	var err error
	request, err = http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/a%%2Fb?x=1;y=2", port), nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range header {
		request.Header[name] = values
	}
	request.Host = "blog.example.com"
	var client *http.Client = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}
	var response *http.Response
	response, err = client.Do(request)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = response.Body.Close() }()
	var body []byte
	body, _ = io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}

// TestForwardedRequest: host, path, query and the forwarding headers reach
// the site as the reverse proxy sent them, plus the sender's address.
func TestForwardedRequest(t *testing.T) {
	var proxy *Proxy = newTestProxy(t)
	var target string = newSite(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "%s|%s|%s|%s|%s", r.Host, r.RequestURI, r.Header.Get("X-Forwarded-For"), r.Header.Get("X-Forwarded-Proto"), r.Header.Get("User-Agent")) // #nosec G705 -- plain text for the test itself
	})
	var port uint16 = freePort(t)
	proxy.apply(store.ProxyRoute{SiteID: 1, ListenPort: port, Target: target})
	var status, body = fetch(t, port, http.Header{"X-Forwarded-For": {"203.0.113.9"}, "X-Forwarded-Proto": {"https"}, "User-Agent": {"test"}})
	if status != http.StatusOK || body != "blog.example.com|/a%2Fb?x=1;y=2|203.0.113.9, 127.0.0.1|https|test" {
		t.Errorf("got %d %q", status, body)
	}
}

// TestSwitchKeepsRunningRequests: after a switch new requests go to the
// new target while one that started before finishes on the old one.
func TestSwitchKeepsRunningRequests(t *testing.T) {
	var proxy *Proxy = newTestProxy(t)
	var started chan struct{} = make(chan struct{})
	var release chan struct{} = make(chan struct{})
	var oldTarget string = newSite(t, func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(w, "old")
	})
	var port uint16 = freePort(t)
	proxy.apply(store.ProxyRoute{SiteID: 1, ListenPort: port, Target: oldTarget})
	var slow chan string = make(chan string, 1)
	go func() {
		var _, body = fetch(t, port, nil)
		slow <- body
	}()
	<-started
	proxy.apply(store.ProxyRoute{SiteID: 1, ListenPort: port, Target: textSite(t, "new")})
	if _, body := fetch(t, port, nil); body != "new" {
		t.Errorf("after the switch: %q", body)
	}
	if count := proxy.routes[1].draining(); count != 1 {
		t.Errorf("%d requests draining, want 1", count)
	}
	close(release)
	if body := <-slow; body != "old" {
		t.Errorf("the running request got %q", body)
	}
	// The client has its answer a moment before the request is counted out.
	var deadline time.Time = time.Now().Add(2 * time.Second)
	for proxy.routes[1].draining() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if count := proxy.routes[1].draining(); count != 0 {
		t.Errorf("%d requests draining at the end", count)
	}
}

// TestWebSocketUpgrade: an upgraded connection passes through both ways
// and counts as a running request.
func TestWebSocketUpgrade(t *testing.T) {
	var proxy *Proxy = newTestProxy(t)
	var target string = newSite(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "websocket" {
			t.Errorf("no upgrade header: %v", r.Header)
		}
		var conn, stream, err = w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = stream.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		_ = stream.Flush()
		var line string
		line, _ = stream.ReadString('\n')
		_, _ = stream.WriteString("echo " + line)
		_ = stream.Flush()
	})
	var port uint16 = freePort(t)
	proxy.apply(store.ProxyRoute{SiteID: 1, ListenPort: port, Target: target})
	var conn net.Conn
	var err error
	conn, err = (&net.Dialer{}).DialContext(t.Context(), "tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(conn, "GET /ws HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	var reader *bufio.Reader = bufio.NewReader(conn)
	var response *http.Response
	response, err = http.ReadResponse(reader, nil)
	if err != nil || response.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v %v", response, err)
	}
	_ = response.Body.Close()
	proxy.routes[1].switchTo("127.0.0.1:1")
	if count := proxy.routes[1].draining(); count != 1 {
		t.Errorf("open WebSocket not counted: %d", count)
	}
	_, _ = io.WriteString(conn, "hello\n")
	var line string
	line, _ = reader.ReadString('\n')
	if line != "echo hello\n" {
		t.Errorf("got %q", line)
	}
}

// TestPortChangesAndProblems: a port moves, a taken port is reported and
// opened later, a dead container gives 502, a target elsewhere is refused.
func TestPortChangesAndProblems(t *testing.T) {
	var proxy *Proxy = newTestProxy(t)
	var target string = textSite(t, "ok")
	var first uint16 = freePort(t)
	proxy.apply(store.ProxyRoute{SiteID: 1, ListenPort: first, Target: target})

	var blocker net.Listener
	var err error
	blocker, err = (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var second uint16 = blocker.Addr().(*net.TCPAddr).AddrPort().Port()
	var moved store.ProxyRoute = store.ProxyRoute{SiteID: 1, ListenPort: second, Target: target}
	proxy.apply(moved)
	if problem := proxy.routes[1].openFail; !strings.Contains(problem, "address already in use") {
		t.Errorf("taken port: %q", problem)
	}
	if _, body := fetch(t, first, nil); body != "ok" {
		t.Errorf("the old port closed although the new one is taken: %q", body)
	}
	_ = blocker.Close()
	proxy.apply(moved)
	if _, body := fetch(t, second, nil); body != "ok" || proxy.routes[1].openFail != "" {
		t.Errorf("new port: %q %q", body, proxy.routes[1].openFail)
	}
	if status, _ := fetch(t, first, nil); status != 0 {
		t.Errorf("the old port still answers: %d", status)
	}

	proxy.apply(store.ProxyRoute{SiteID: 1, ListenPort: second, Target: fmt.Sprintf("127.0.0.1:%d", freePort(t))})
	if status, body := fetch(t, second, nil); status != http.StatusBadGateway || body != badGatewayBody {
		t.Errorf("dead container: %d %q", status, body)
	}
	for _, bad := range []string{"", "192.168.1.1:80", "127.0.0.1:0", "localhost:80", "169.254.169.254:80"} {
		if checkTarget(bad) == nil {
			t.Errorf("target %q accepted", bad)
		}
	}
	proxy.apply(store.ProxyRoute{SiteID: 2, ListenPort: freePort(t), Target: "192.168.1.1:80"})
	if proxy.routes[2].openFail == "" || proxy.routes[2].server != nil {
		t.Error("a route to another machine was opened")
	}
}

// TestRunNeedsDatabase: without MySQL at the start there is nothing to serve.
func TestRunNeedsDatabase(t *testing.T) {
	var ctx context.Context
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if newTestProxy(t).Run(ctx) == nil {
		t.Error("Run without a database didn't fail")
	}
}
