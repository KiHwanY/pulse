package docker

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	idA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	idB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// shortDir는 유닉스 소켓의 경로 한계(103바이트) 안에 드는 임시 폴더다.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "pulse.") //nolint:usetesting // t.TempDir은 경로가 길다
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}

// serveSocket은 임시 소켓에 가짜 API를 띄우고 연결 수를 센다.
func serveSocket(t *testing.T, handler http.HandlerFunc) (socket string, connections *atomic.Int32) {
	t.Helper()
	socket = filepath.Join(shortDir(t), "d.sock")
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	connections = &atomic.Int32{}
	srv := httptest.NewUnstartedServer(handler)
	_ = srv.Listener.Close()
	srv.Listener = ln
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			connections.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return socket, connections
}

func TestReadOnlyRejectsBeforeConnecting(t *testing.T) {
	socket, connections := serveSocket(t, func(http.ResponseWriter, *http.Request) {})
	c := newClient(socket)
	defer c.close()
	stats := "/v1.57/containers/" + idA + "/stats?stream=false&one-shot=1"
	for _, tt := range []struct{ method, path, body string }{
		{"POST", "/version", ""},
		{"PUT", "/version", ""},
		{"DELETE", "/v1.57/containers/json?all=1", ""},
		{"HEAD", "/version", ""},
		{"POST", stats, ""},
		{"GET", "/version", "body"},
		{"GET", "/version?x=1", ""},
		{"GET", "/containers/json?all=1", ""},
		{"GET", "/v1.57/containers/json", ""},
		{"GET", "/v1.57/containers/" + idA + "/json", ""},
		{"GET", "/v1.57/containers/" + idA + "/stats", ""},
		{"GET", "/v1.57/containers/" + idA + "/exec", ""},
		{"GET", "/v1.57/containers/" + idA[1:] + "/stats?stream=false&one-shot=1", ""},
		{"GET", "/v1.57/containers/" + strings.ToUpper(idA) + "/stats?stream=false&one-shot=1", ""},
		{"GET", "/v1.57/containers/web/stats?stream=false&one-shot=1", ""},
		{"GET", "/v1.57/images/json", ""},
		{"GET", "/v1.57/exec/" + idA + "/json", ""},
		{"GET", stats + "&x=1", ""},
	} {
		var body io.Reader
		if tt.body != "" {
			body = strings.NewReader(tt.body)
		}
		req, err := http.NewRequestWithContext(t.Context(), tt.method, "http://docker"+tt.path, body)
		if err != nil {
			t.Fatal(err)
		}
		res, err := c.http.Do(req)
		if err == nil {
			_ = res.Body.Close()
			t.Errorf("%s %s was sent", tt.method, tt.path)
		}
	}
	if n := connections.Load(); n != 0 {
		t.Errorf("%d connections were made", n)
	}
	for _, path := range []string{"/version", "/v1.41/containers/json?all=1", stats} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://docker"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := c.http.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = res.Body.Close()
	}
}

func TestReadOnlyIgnoresRedirectAndProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	var paths atomic.Int32
	socket, _ := serveSocket(t, func(w http.ResponseWriter, r *http.Request) {
		paths.Add(1)
		http.Redirect(w, r, "/v1.57/containers/json?all=1", http.StatusFound)
	})
	c := newClient(socket)
	defer c.close()
	if _, err := c.version(t.Context()); err == nil || !strings.Contains(err.Error(), "302") {
		t.Errorf("err = %v, want status 302", err)
	}
	if n := paths.Load(); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}

func TestVersionNegotiation(t *testing.T) {
	for _, tt := range []struct{ newest, oldest, want string }{
		{"1.40", "1.12", ""},
		{"1.41", "1.12", "1.41"},
		{"1.44", "1.44", "1.44"},
		{"1.57", "1.40", "1.57"},
		{"1.60", "1.44", "1.57"},
		{"1.60", "1.58", ""},
		{"2.0", "1.40", "1.57"},
		{"2.5", "2.0", ""},
		{"1.50", "", "1.50"},
		{"1.50", "x", ""},
		{"", "", ""},
		{"1", "", ""},
		{"1.-5", "", ""},
	} {
		got, err := negotiate(tt.newest, tt.oldest)
		if got != tt.want || (err != nil) != (tt.want == "") {
			t.Errorf("negotiate(%q, %q) = %q, %v; want %q", tt.newest, tt.oldest, got, err, tt.want)
		}
	}
}

func TestListErrors(t *testing.T) {
	reply := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	for name, tt := range map[string]struct {
		handler http.HandlerFunc
		ok      bool
	}{
		"empty":     {reply(200, "[]"), true},
		"status":    {reply(500, "[]"), false},
		"not json":  {reply(200, "secret-value"), false},
		"too large": {reply(200, "["+strings.Repeat(" ", maxListBody)+"]"), false},
	} {
		t.Run(name, func(t *testing.T) {
			socket, _ := serveSocket(t, tt.handler)
			c := newClient(socket)
			defer c.close()
			_, err := c.list(t.Context(), "1.57")
			if (err == nil) != tt.ok {
				t.Errorf("err = %v, want ok %v", err, tt.ok)
			}
			if err != nil && strings.Contains(err.Error(), "secret-value") {
				t.Error("the error has the response body")
			}
		})
	}
}

func TestVersionFailureReasons(t *testing.T) {
	dir := shortDir(t)
	closed := filepath.Join(dir, "closed.sock")
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "unix", closed)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	locked, _ := serveSocket(t, func(http.ResponseWriter, *http.Request) {})
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	slow, _ := serveSocket(t, func(http.ResponseWriter, *http.Request) { <-release })
	t.Cleanup(func() { close(release) })
	old, _ := serveSocket(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"ApiVersion":"1.40"}`) })
	broken, _ := serveSocket(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) })

	for want, socket := range map[string]string{
		reasonNotFound: filepath.Join(dir, "none.sock"), reasonPermission: locked, reasonRefused: closed,
		reasonTimeout: slow, reasonUnsupported: old, reasonError: broken,
	} {
		if want == reasonPermission && os.Geteuid() == 0 {
			continue // root는 권한과 관계없이 연결된다
		}
		c := newClient(socket)
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		_, err := c.version(ctx)
		cancel()
		c.close()
		if err == nil || reasonOf(err) != want {
			t.Errorf("reason = %q (%v), want %q", reasonOf(err), err, want)
		}
	}
}

func TestListParsing(t *testing.T) {
	socket, _ := serveSocket(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `[
			{"Id":"1","Names":["/other/alias","/web"],"State":"running","Status":"Up 2 hours (healthy)","Labels":{"a":"b"}},
			{"Id":"2","Names":["/api"],"State":"running","Status":"Up 2 hours (healthy)","Health":{"Status":"unhealthy","FailingStreak":3}},
			{"Id":"3","Names":["/job"],"State":"exited","Status":"Exited (137) 5 minutes ago","Health":{"Status":"unhealthy"}},
			{"Id":"4","Names":null,"State":"created","Status":"Created"}]`)
	})
	c := newClient(socket)
	defer c.close()
	items, err := c.list(t.Context(), "1.57")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, item := range items {
		v := newParser().container(item)
		got = append(got, strings.Join([]string{v.Name, v.State, v.Health}, " "))
	}
	if want := []string{"web running healthy", "api running unhealthy", "job exited ", " created "}; !slices.Equal(got, want) {
		t.Errorf("list = %q, want %q", got, want)
	}
}
