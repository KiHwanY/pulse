package serve

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KiHwanY/pulse/internal/serve/servetest"
)

// fixture는 손으로 움직이는 시계와 로그다.
type fixture struct {
	log lockedLog

	mu   sync.Mutex
	mono time.Duration
}

func (f *fixture) logger() *slog.Logger { return slog.New(slog.NewTextHandler(&f.log, nil)) }

func (f *fixture) read() (time.Time, time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return time.Time{}, f.mono
}

func (f *fixture) pass(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mono += d
}

// lockedLog는 여러 고루틴이 쓰는 로그를 모은다.
type lockedLog struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

func TestTLSCertificateReload(t *testing.T) {
	f := &fixture{}
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "cert"), filepath.Join(dir, "key")
	servetest.WriteCertificate(t, certPath, keyPath, 1)
	cert, err := LoadCertificate(certPath, keyPath, f.read, f.logger())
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
		servetest.WriteCertificate(t, certPath, keyPath, serial)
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
	f := &fixture{}
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	servetest.WriteCertificate(t, path("cert1"), path("key1"), 1)
	servetest.WriteCertificate(t, path("cert2"), path("key2"), 2)
	for name, files := range map[string][2]string{"missing": {"none", "key1"}, "pair": {"cert1", "key2"}, "swapped": {"key1", "cert1"}} {
		if _, err := LoadCertificate(path(files[0]), path(files[1]), f.read, f.logger()); err == nil || strings.Contains(err.Error(), dir) {
			t.Errorf("%s: error = %v", name, err)
		}
	}
	if err := os.Chmod(path("key1"), 0o644); err != nil { //nolint:gosec // 느슨한 권한을 알려주는지 확인한다
		t.Fatal(err)
	}
	if _, err := LoadCertificate(path("cert1"), path("key1"), f.read, f.logger()); err != nil || !strings.Contains(f.log.String(), "accessible to other users") {
		t.Errorf("error = %v, log = %s", err, f.log.String())
	}
}
