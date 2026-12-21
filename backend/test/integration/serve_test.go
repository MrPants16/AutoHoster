//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/cli"
	dashboard "github.com/mrpants16/autohoster/backend/internal/server"
)

// lockedBuffer collects the command's log output from another goroutine.
type lockedBuffer struct {
	mutex  sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(data []byte) (int, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return b.buffer.Write(data)
}

func (b *lockedBuffer) String() string {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return b.buffer.String()
}

// serveEnviron is the environment for `autohoster serve` on a test database.
func serveEnviron(t *testing.T, database testDatabase, listenAddr string, sitesRoot string) []string {
	t.Helper()
	return []string{
		"AUTOHOSTER_BASE_URL=http://localhost",
		"AUTOHOSTER_LISTEN_ADDR=" + listenAddr,
		"AUTOHOSTER_DB_HOST=" + database.settings.Host,
		"AUTOHOSTER_DB_PORT=" + strconv.Itoa(int(database.settings.Port)),
		"AUTOHOSTER_DB_NAME=" + database.settings.Name,
		"AUTOHOSTER_DB_USER=" + database.settings.User,
		"AUTOHOSTER_DB_PASSWORD=" + string(database.settings.Password.Reveal()),
		"AUTOHOSTER_DB_TLS=skip-verify",
		"AUTOHOSTER_MASTER_KEY=" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32)),
		"AUTOHOSTER_SITES_ROOT=" + sitesRoot,
	}
}

func freeLocalAddr(t *testing.T) string {
	t.Helper()
	var listener net.Listener
	var err error
	listener, err = net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var addr string = listener.Addr().String()
	_ = listener.Close()
	return addr
}

func TestServeRefusesOutdatedSchema(t *testing.T) {
	var database testDatabase = newTestDatabase(t)
	var stderr *lockedBuffer = &lockedBuffer{}
	var code int = cli.Run(context.Background(), []string{"--env-file", "", "serve"}, io.Discard, stderr,
		serveEnviron(t, database, freeLocalAddr(t), t.TempDir()))
	if code == 0 || !strings.Contains(stderr.String(), "autohoster migrate") {
		t.Errorf("code %d, stderr %q", code, stderr.String())
	}
}

func TestServeAnswersHealthzAndHome(t *testing.T) {
	var database testDatabase = newTestDatabase(t)
	database.migrate(t)
	var sitesRoot string = t.TempDir()
	var err error = os.WriteFile(filepath.Join(sitesRoot, dashboard.SitesRootMarker), nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	var listenAddr string = freeLocalAddr(t)

	var ctx context.Context
	var cancel context.CancelFunc
	ctx, cancel = context.WithCancel(context.Background())
	var stderr *lockedBuffer = &lockedBuffer{}
	var done chan int = make(chan int, 1)
	go func() {
		done <- cli.Run(ctx, []string{"--env-file", "", "serve"}, io.Discard, stderr, serveEnviron(t, database, listenAddr, sitesRoot))
	}()

	var client *http.Client = &http.Client{Timeout: 3 * time.Second}
	var response *http.Response
	var deadline time.Time = time.Now().Add(10 * time.Second)
	for {
		response, err = client.Get("http://" + listenAddr + "/healthz")
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("serve never answered: %v\n%s", err, stderr.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	var body []byte
	body, _ = io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK || string(body) != "ok\n" {
		t.Errorf("/healthz: %d %q", response.StatusCode, body)
	}

	response, err = client.Get("http://" + listenAddr + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(response.Body)
	_ = response.Body.Close()
	// Not logged in: the client follows the redirect to the login page.
	if response.StatusCode != http.StatusOK || response.Request.URL.Path != "/login" || !strings.Contains(string(body), `action="/login"`) {
		t.Errorf("/: %d at %s", response.StatusCode, response.Request.URL.Path)
	}
	if response.Header.Get("Content-Security-Policy") == "" {
		t.Error("no CSP header")
	}

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("serve exit code %d\n%s", code, stderr.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("serve did not stop")
	}
	if strings.Contains(stderr.String(), string(database.settings.Password.Reveal())) {
		t.Error("logs contain the database password")
	}
}
