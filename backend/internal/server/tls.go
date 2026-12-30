package server

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"sync"
	"time"
)

// certCheckInterval is how often the certificate files are checked for a
// renewal, at most (checked during a handshake, never in the background).
const certCheckInterval time.Duration = 30 * time.Second

// certReloader serves the dashboard's certificate and loads it again when
// the files change, so a renewed certificate (certbot, acme.sh, your own
// CA) is used without a restart. If the new files can't be loaded (a
// renewal is half written, say), it keeps serving the old certificate and
// tries again later.
type certReloader struct {
	certFile string
	keyFile  string
	logger   *slog.Logger
	now      func() time.Time

	mu          sync.Mutex
	certificate *tls.Certificate
	certModTime time.Time
	keyModTime  time.Time
	lastCheck   time.Time
}

// newCertReloader loads the certificate once; an error here stops serve.
func newCertReloader(certFile string, keyFile string, logger *slog.Logger) (*certReloader, error) {
	var reloader *certReloader = &certReloader{certFile: certFile, keyFile: keyFile, logger: logger, now: time.Now}
	var err error = reloader.load()
	if err != nil {
		return nil, err
	}
	return reloader, nil
}

// modTimes reads both files' modification times.
func (c *certReloader) modTimes() (time.Time, time.Time, error) {
	var certInfo fs.FileInfo
	var keyInfo fs.FileInfo
	var err error
	certInfo, err = os.Stat(c.certFile)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	keyInfo, err = os.Stat(c.keyFile)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return certInfo.ModTime(), keyInfo.ModTime(), nil
}

// load reads both files. The caller holds mu, or nothing else runs yet.
func (c *certReloader) load() error {
	var certModTime time.Time
	var keyModTime time.Time
	var err error
	certModTime, keyModTime, err = c.modTimes()
	if err != nil {
		return fmt.Errorf("TLS certificate: %w", err)
	}
	var certificate tls.Certificate
	certificate, err = tls.LoadX509KeyPair(c.certFile, c.keyFile)
	if err != nil {
		return fmt.Errorf("TLS certificate: %w", err)
	}
	if certificate.Leaf == nil {
		return errors.New("TLS certificate: the file has no certificate")
	}
	c.certificate = &certificate
	c.certModTime = certModTime
	c.keyModTime = keyModTime
	c.lastCheck = c.now()
	var remaining time.Duration = certificate.Leaf.NotAfter.Sub(c.now())
	if remaining < 14*24*time.Hour {
		c.logger.Warn("the dashboard's TLS certificate expires soon", slog.Time("notAfter", certificate.Leaf.NotAfter))
	}
	return nil
}

// getCertificate is tls.Config.GetCertificate.
func (c *certReloader) getCertificate(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.now().Sub(c.lastCheck) < certCheckInterval {
		return c.certificate, nil
	}
	c.lastCheck = c.now()
	var certModTime time.Time
	var keyModTime time.Time
	var err error
	certModTime, keyModTime, err = c.modTimes()
	if err == nil && certModTime.Equal(c.certModTime) && keyModTime.Equal(c.keyModTime) {
		return c.certificate, nil
	}
	err = c.load()
	if err != nil {
		c.logger.Warn("TLS certificate changed but can't be loaded; still serving the old one", slog.Any("error", err))
		return c.certificate, nil
	}
	c.logger.Info("TLS certificate reloaded", slog.Time("notAfter", c.certificate.Leaf.NotAfter))
	return c.certificate, nil
}

// tlsConfig is the dashboard's TLS setup: TLS 1.2 or newer with Go's
// default (modern, forward-secret) cipher suites.
func (c *certReloader) tlsConfig() *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: c.getCertificate,
	}
}
