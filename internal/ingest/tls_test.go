package ingest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KiHwanY/pulse/internal/report"
)

// writeCertificate는 127.0.0.1의 자체 서명 인증서를 만든다. serial로 어느
// 인증서인지 구별한다.
func writeCertificate(t *testing.T, certPath, keyPath string, serial int64) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	for path, block := range map[string]*pem.Block{certPath: {Type: "CERTIFICATE", Bytes: der}, keyPath: {Type: "PRIVATE KEY", Bytes: keyDER}} {
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func TestTLSServer(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "cert"), filepath.Join(dir, "key")
	parsed := writeCertificate(t, certPath, keyPath, 1)
	cert, err := LoadCertificate(certPath, keyPath, f.read, f.logger)
	if err != nil {
		t.Fatal(err)
	}
	addr := serve(t, NewServer(f.handler, f.read, f.logger), cert)
	roots := x509.NewCertPool()
	roots.AddCert(parsed)

	post := func(scheme string, config *tls.Config) (resp http.Response, err error) {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, scheme+"://"+addr+report.Path("web-1"), strings.NewReader(f.body(t, instance)))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+testToken)
		transport := &http.Transport{TLSClientConfig: config, ForceAttemptHTTP2: true}
		t.Cleanup(transport.CloseIdleConnections)
		res, err := (&http.Client{Transport: transport}).Do(r)
		if err != nil {
			return http.Response{}, err
		}
		return *res, res.Body.Close()
	}
	resp, err := post("https", &tls.Config{RootCAs: roots})
	if err != nil || resp.StatusCode != http.StatusOK || resp.ProtoMajor != 1 || resp.TLS.Version < tls.VersionTLS12 {
		t.Fatalf("https = %+v, %v", resp, err)
	}
	if resp, err := post("http", nil); err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Errorf("plain http = %+v, %v", resp, err)
	}
	for name, config := range map[string]*tls.Config{
		"unknown issuer": {},
		"wrong name":     {RootCAs: roots, ServerName: "example.com"},
		"old version":    {RootCAs: roots, MaxVersion: tls.VersionTLS11},
	} {
		if _, err := post("https", config); err == nil {
			t.Errorf("%s: the connection succeeded", name)
		}
	}
}

func TestTLSCertificateReload(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "cert"), filepath.Join(dir, "key")
	writeCertificate(t, certPath, keyPath, 1)
	cert, err := LoadCertificate(certPath, keyPath, f.read, f.logger)
	if err != nil {
		t.Fatal(err)
	}
	check := func(when string, want int64) {
		t.Helper()
		got, err := cert.get(nil)
		if err != nil || got.Leaf.SerialNumber.Int64() != want {
			t.Errorf("%s: certificate %v, %v; want %d", when, got.Leaf.SerialNumber, err, want)
		}
	}
	changed := func(serial int64) {
		writeCertificate(t, certPath, keyPath, serial)
		at := time.Now().Add(time.Duration(serial) * time.Hour)
		for _, path := range []string{certPath, keyPath} {
			if err := os.Chtimes(path, at, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	changed(2)
	f.pass(certCheckEvery - time.Second)
	check("before a minute", 1)
	f.pass(time.Second)
	check("after a minute", 2)

	if err := os.WriteFile(certPath, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.pass(certCheckEvery)
	check("broken file", 2)
	if err := os.Remove(certPath); err != nil {
		t.Fatal(err)
	}
	f.pass(certCheckEvery)
	check("missing file", 2)
	changed(3)
	f.pass(certCheckEvery)
	check("fixed", 3)
	if log := f.log.String(); strings.Count(log, "reload TLS certificate failed") != 2 || strings.Contains(log, dir) {
		t.Errorf("log = %s", log)
	}
}

func TestTLSCertificateErrors(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	writeCertificate(t, path("cert1"), path("key1"), 1)
	writeCertificate(t, path("cert2"), path("key2"), 2)
	for name, files := range map[string][2]string{"missing": {"none", "key1"}, "pair": {"cert1", "key2"}, "swapped": {"key1", "cert1"}} {
		if _, err := LoadCertificate(path(files[0]), path(files[1]), f.read, f.logger); err == nil || strings.Contains(err.Error(), dir) {
			t.Errorf("%s: error = %v", name, err)
		}
	}
	if err := os.Chmod(path("key1"), 0o644); err != nil { //nolint:gosec // 느슨한 권한을 알려주는지 확인한다
		t.Fatal(err)
	}
	if _, err := LoadCertificate(path("cert1"), path("key1"), f.read, f.logger); err != nil || !strings.Contains(f.log.String(), "accessible to other users") {
		t.Errorf("error = %v, log = %s", err, f.log.String())
	}
}
