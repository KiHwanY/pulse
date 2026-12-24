package ingest

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KiHwanY/pulse/internal/report"
	"github.com/KiHwanY/pulse/internal/serve"
	"github.com/KiHwanY/pulse/internal/serve/servetest"
)

func TestTLSServer(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "cert"), filepath.Join(dir, "key")
	parsed := servetest.WriteCertificate(t, certPath, keyPath, 1)
	cert, err := serve.LoadCertificate(certPath, keyPath, f.read, f.logger)
	if err != nil {
		t.Fatal(err)
	}
	addr := listenAndServe(t, NewServer(f.handler, f.read, f.logger), cert)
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
