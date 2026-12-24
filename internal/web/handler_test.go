package web

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	assets "github.com/KiHwanY/pulse/web"
)

func testDeps(t *testing.T) Deps {
	t.Helper()
	static, err := assets.Static()
	if err != nil {
		t.Fatal(err)
	}
	return Deps{
		Logger:          slog.New(slog.DiscardHandler),
		Static:          static,
		Location:        time.FixedZone("KST", 9*60*60),
		Now:             time.Now,
		Store:           &fakeStore{},
		Retention:       7 * 24 * time.Hour,
		RollupRetention: 90 * 24 * time.Hour,
		Status:          emptyStatus,
		Done:            t.Context().Done(),
		Read:            testRead,
	}
}

// testRead는 움직이지 않는 시계다.
func testRead() (time.Time, time.Duration) { return time.Time{}, 0 }

func serveRequest(t *testing.T, h http.Handler, method, path string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), method, path, nil)
	req.Host = "localhost:8080" // 기본값 example.com은 Host 검증에 걸린다
	h.ServeHTTP(rec, req)
	return rec, rec.Body.String()
}

func TestRoutes(t *testing.T) {
	h, err := NewHandler(testDeps(t))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		method, path string
		status       int
		contentType  string
		contains     string
	}{
		{"GET", "/healthz", 200, "application/json", `{"status":"ok"}`},
		{"GET", "/", 200, "text/html", "<html"},
		{"GET", "/fragments/status", 200, "text/html", "가동 시간"},
		{"GET", "/static/htmx.min.js", 200, "text/javascript", "htmx"},
		{"GET", "/static/app.css", 200, "text/css", "main"},
		{"GET", "/static/app.js", 200, "text/javascript", "uPlot"},
		{"GET", "/static/uPlot.iife.min.js", 200, "text/javascript", "uPlot"},
		{"GET", "/static/uPlot.min.css", 200, "text/css", "uplot"},
		{"GET", "/static/htmx-ext-sse.min.js", 200, "text/javascript", "sse"},
		{"GET", "/static/LICENSES.txt", 200, "text/plain", "Leon Sorokin"},
		{"GET", "/static/favicon.svg", 200, "image/svg+xml", "<svg"},
		{"GET", "/static/", 404, "", ""},
		{"GET", "/static/missing.js", 404, "", ""},
		{"GET", "/static/README.md", 404, "", ""},
		{"GET", "/missing", 404, "", ""},
		{"POST", "/", 405, "", ""},
		{"POST", "/healthz", 405, "", ""},
		{"POST", "/events", 405, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			res, body := serveRequest(t, h, tt.method, tt.path)
			if res.Code != tt.status {
				t.Errorf("status = %d, want %d", res.Code, tt.status)
			}
			if ct := res.Header().Get("Content-Type"); !strings.HasPrefix(ct, tt.contentType) {
				t.Errorf("Content-Type = %q, want prefix %q", ct, tt.contentType)
			}
			if !strings.Contains(body, tt.contains) {
				t.Errorf("body does not contain %q", tt.contains)
			}
			if res.Header().Get("Content-Security-Policy") != "default-src 'self'" ||
				res.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Errorf("security headers missing: %v", res.Header())
			}
		})
	}
}

func TestHealthzIsNotCached(t *testing.T) {
	h, err := NewHandler(testDeps(t))
	if err != nil {
		t.Fatal(err)
	}
	res, body := serveRequest(t, h, "GET", "/healthz")
	if body != `{"status":"ok"}` || res.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("body = %q, Cache-Control = %q", body, res.Header().Get("Cache-Control"))
	}
}

func TestStatusUsesConfiguredTimezoneAndUptime(t *testing.T) {
	d := testDeps(t)
	now := time.Date(2026, 1, 1, 15, 0, 0, 0, time.UTC)
	d.Now = func() time.Time { return now }
	h, err := NewHandler(d)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(90 * time.Second)

	_, body := serveRequest(t, h, "GET", "/fragments/status")
	for _, want := range []string{`data-clock="00:01:30 KST"`, "1m30s"} {
		if !strings.Contains(body, want) {
			t.Errorf("fragment does not contain %q: %s", want, body)
		}
	}
	if strings.Contains(body, "<html") {
		t.Error("fragment must not be a full page")
	}
}

func TestIndexLoadsNothingExternal(t *testing.T) {
	h, err := NewHandler(testDeps(t))
	if err != nil {
		t.Fatal(err)
	}
	_, body := serveRequest(t, h, "GET", "/")
	if m := regexp.MustCompile(`(?:src|href)="(?:https?:)?//[^"]*"`).FindString(body); m != "" {
		t.Errorf("page refers to an external resource: %s", m)
	}
}

func TestNewHandlerRequiresAllDependencies(t *testing.T) {
	full := testDeps(t)
	tests := map[string]func(*Deps){
		"logger":   func(d *Deps) { d.Logger = nil },
		"static":   func(d *Deps) { d.Static = nil },
		"location": func(d *Deps) { d.Location = nil },
		"now":      func(d *Deps) { d.Now = nil },
		"store":    func(d *Deps) { d.Store = nil },
		"status":   func(d *Deps) { d.Status = nil },
		"done":     func(d *Deps) { d.Done = nil },
		"read":     func(d *Deps) { d.Read = nil },
	}
	for name, remove := range tests {
		t.Run(name, func(t *testing.T) {
			d := full
			remove(&d)
			if _, err := NewHandler(d); err == nil {
				t.Error("NewHandler succeeded, want an error")
			}
		})
	}
}
