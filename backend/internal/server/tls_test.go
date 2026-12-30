package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeCertificate writes a self-signed certificate for 127.0.0.1 with a
// serial number, and returns it.
func writeCertificate(t *testing.T, certFile string, keyFile string, serial int64, modified time.Time) *x509.Certificate {
	t.Helper()
	var key *ecdsa.PrivateKey
	var err error
	key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var template *x509.Certificate = &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "autohoster.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(90 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"autohoster.test"},
	}
	var der []byte
	der, err = x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	var keyDER []byte
	keyDER, err = x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	if err == nil {
		err = os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600)
	}
	if err == nil {
		err = os.Chtimes(certFile, modified, modified)
	}
	if err == nil {
		err = os.Chtimes(keyFile, modified, modified)
	}
	if err != nil {
		t.Fatal(err)
	}
	var parsed *x509.Certificate
	parsed, err = x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func TestCertReloader(t *testing.T) {
	var dir string = t.TempDir()
	var certFile string = filepath.Join(dir, "cert.pem")
	var keyFile string = filepath.Join(dir, "key.pem")
	var start time.Time = time.Now().Add(-time.Hour).Truncate(time.Second)
	var first *x509.Certificate = writeCertificate(t, certFile, keyFile, 1, start)

	var reloader *certReloader
	var err error
	reloader, err = newCertReloader(certFile, keyFile, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	var now time.Time = time.Now()
	reloader.now = func() time.Time { return now }

	// A real handshake: TLS 1.2+ and this certificate.
	var backend *httptest.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	backend.TLS = reloader.tlsConfig()
	backend.StartTLS()
	defer backend.Close()
	var serial func(maxVersion uint16) (int64, error) = func(maxVersion uint16) (int64, error) {
		var pool *x509.CertPool = x509.NewCertPool()
		var current *tls.Certificate
		current, _ = reloader.getCertificate(nil)
		pool.AddCert(current.Leaf)
		var client *http.Client = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
			RootCAs: pool, ServerName: "autohoster.test", MaxVersion: maxVersion, MinVersion: tls.VersionTLS10, // #nosec G402 -- checks that old versions are refused
		}}}
		var response *http.Response
		var requestErr error
		response, requestErr = client.Get(backend.URL)
		if requestErr != nil {
			return 0, requestErr
		}
		_ = response.Body.Close()
		return response.TLS.PeerCertificates[0].SerialNumber.Int64(), nil
	}
	var got int64
	got, err = serial(0)
	if err != nil || got != first.SerialNumber.Int64() {
		t.Fatalf("first certificate: serial %d (%v)", got, err)
	}
	if _, err = serial(tls.VersionTLS11); err == nil {
		t.Error("TLS 1.1 was accepted")
	}

	// A renewal is picked up once the check interval has passed.
	writeCertificate(t, certFile, keyFile, 2, start.Add(time.Minute))
	var current *tls.Certificate
	current, _ = reloader.getCertificate(nil)
	if current.Leaf.SerialNumber.Int64() != 1 {
		t.Error("reloaded before the check interval")
	}
	now = now.Add(certCheckInterval + time.Second)
	current, _ = reloader.getCertificate(nil)
	if current.Leaf.SerialNumber.Int64() != 2 {
		t.Errorf("renewal not picked up: serial %d", current.Leaf.SerialNumber.Int64())
	}

	// A broken renewal keeps the old certificate.
	if err = os.WriteFile(certFile, []byte("half written"), 0o600); err != nil {
		t.Fatal(err)
	}
	now = now.Add(certCheckInterval + time.Second)
	current, _ = reloader.getCertificate(nil)
	if current == nil || current.Leaf.SerialNumber.Int64() != 2 {
		t.Error("a broken certificate file replaced the working one")
	}

	// Broken files at startup stop serve.
	if _, err = newCertReloader(certFile, keyFile, slog.New(slog.DiscardHandler)); err == nil {
		t.Error("a broken certificate was accepted at startup")
	}
}
