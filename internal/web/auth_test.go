package web

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KiHwanY/pulse/internal/setting"
)

const testPassword = "test-secret-web-0123456789"

// authFixture는 비밀번호를 켠 핸들러와 손으로 움직이는 시계다.
type authFixture struct {
	handler http.Handler
	mono    time.Duration
	log     strings.Builder
}

func newAuthFixture(t *testing.T, allowed ...string) *authFixture {
	t.Helper()
	f := &authFixture{}
	d := testDeps(t)
	d.Password = setting.NewSecret(testPassword)
	d.AllowedHosts = allowed
	d.Read = func() (time.Time, time.Duration) { return time.Time{}, f.mono }
	d.Logger = slog.New(slog.NewTextHandler(&f.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var err error
	if f.handler, err = NewHandler(d); err != nil {
		t.Fatal(err)
	}
	return f
}

type visit struct {
	method, path, remote, authorization string
	forwarded                           []string
}

func basic(user, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

func (f *authFixture) do(t *testing.T, v visit) *httptest.ResponseRecorder {
	t.Helper()
	if v.method == "" {
		v.method = http.MethodGet
	}
	if v.path == "" {
		v.path = "/static/app.css"
	}
	if v.remote == "" {
		v.remote = "127.0.0.1:1000"
	}
	r := httptest.NewRequestWithContext(t.Context(), v.method, v.path, nil)
	r.Host, r.RemoteAddr = "localhost:8080", v.remote
	if v.authorization != "" {
		r.Header.Set("Authorization", v.authorization)
	}
	for _, value := range v.forwarded {
		r.Header.Add("X-Forwarded-For", value)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

// exhaust는 남은 횟수를 모두 쓴다.
func (f *authFixture) exhaust(t *testing.T, v visit) {
	t.Helper()
	for i := range authBurst {
		v.authorization = basic(authUser, fmt.Sprintf("exhaust-%d", i))
		if code := f.do(t, v).Code; code != http.StatusUnauthorized {
			t.Fatalf("wrong password %d = %d", i, code)
		}
	}
}

func TestAuthProtectsEveryPath(t *testing.T) {
	f := newAuthFixture(t)
	paths := []string{
		"/", "/fragments/status", "/events", "/api/v1/query?metric=cpu.usage_percent", "/api/v1/series", "/api/v1/status",
		"/api/v1/containers", "/api/v1/hosts", "/static/app.js", "/static/", "/none", "//healthz", "/healthz/",
	}
	for _, path := range paths {
		var first string
		for name, authorization := range map[string]string{
			"none": "", "wrong password": basic(authUser, "wrong"), "wrong user": basic("admin", testPassword), "empty": basic("", ""),
			"bearer": "Bearer " + testPassword, "broken": "Basic !!!",
		} {
			for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
				w := f.do(t, visit{method: method, path: path, authorization: authorization})
				got := fmt.Sprint(w.Code, w.Header(), w.Body)
				if first == "" {
					first = got
				}
				if w.Code != http.StatusUnauthorized || got != first {
					t.Errorf("%s %s, %s: %s\nwant %s", method, path, name, got, first)
				}
				h := w.Header()
				if h.Get("WWW-Authenticate") != `Basic realm="Pulse", charset="UTF-8"` || h.Get("Cache-Control") != "no-store" ||
					h.Get("Content-Security-Policy") != "default-src 'self'" || h.Get("X-Content-Type-Options") != "nosniff" {
					t.Errorf("%s: headers = %v", path, h)
				}
			}
			f.mono += time.Hour
		}
		if strings.HasPrefix(path, "/api/") && !strings.Contains(first, `{"error":{"code":"unauthorized"`) {
			t.Errorf("%s: response = %s", path, first)
		}
	}
	if log := f.log.String(); strings.Contains(log, testPassword) || strings.Contains(log, "admin") || strings.Contains(log, base64.StdEncoding.EncodeToString([]byte(authUser+":"+testPassword))) {
		t.Errorf("log = %s", log)
	}
}

func TestAuthAccepts(t *testing.T) {
	f := newAuthFixture(t)
	good := basic(authUser, testPassword)
	for path, want := range map[string]int{"/": 200, "/api/v1/status": 200, "/static/app.js": 200, "/none": 404} {
		if w := f.do(t, visit{path: path, authorization: good}); w.Code != want {
			t.Errorf("%s = %d, want %d", path, w.Code, want)
		}
	}
	if w := f.do(t, visit{path: "/healthz"}); w.Code != http.StatusOK || w.Header().Get("WWW-Authenticate") != "" {
		t.Errorf("healthz = %d", w.Code)
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		for _, path := range []string{"/", "/healthz", "/fragments/status", "/events", "/api/v1/query", "/api/v1/series", "/api/v1/status", "/api/v1/containers", "/api/v1/hosts", "/static/app.js"} {
			if w := f.do(t, visit{method: method, path: path, authorization: good}); w.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s = %d", method, path, w.Code)
			}
		}
	}
	if f.log.Len() != 0 {
		t.Errorf("log = %s", f.log.String())
	}
}

func TestAuthLimitsAttempts(t *testing.T) {
	f := newAuthFixture(t)
	good := visit{authorization: basic(authUser, testPassword)}
	for range 50 { // 맞는 값과 빈 요청은 세지 않는다
		f.do(t, good)
		f.do(t, visit{})
	}
	f.exhaust(t, visit{})
	for _, v := range []visit{good, {authorization: basic(authUser, "another")}, {path: "/api/v1/status", authorization: good.authorization}} {
		w := f.do(t, v)
		if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "6" || w.Header().Get("WWW-Authenticate") != "" ||
			w.Header().Get("Cache-Control") != "no-store" || strings.HasPrefix(v.path, "/api/") != strings.Contains(w.Body.String(), `"too_many_attempts"`) {
			t.Errorf("after ten failures: %d %v %s", w.Code, w.Header(), w.Body)
		}
	}
	if code := f.do(t, visit{}).Code; code != http.StatusUnauthorized {
		t.Errorf("without credentials = %d", code)
	}
	if code := f.do(t, visit{authorization: basic(authUser, "exhaust-9")}).Code; code != http.StatusUnauthorized {
		t.Errorf("the same wrong password again = %d", code)
	}
	f.mono += authRefill - time.Millisecond
	if code := f.do(t, good).Code; code != http.StatusTooManyRequests {
		t.Errorf("just before the refill = %d", code)
	}
	f.mono += 2 * time.Millisecond
	if code := f.do(t, good).Code; code != http.StatusOK {
		t.Errorf("after the refill = %d", code)
	}
	if n := strings.Count(f.log.String(), "\n"); n != 1 {
		t.Errorf("%d log lines in a minute", n)
	}
	f.mono += time.Minute
	f.do(t, visit{authorization: basic(authUser, "later")})
	if log := f.log.String(); strings.Count(log, "\n") != 2 || !strings.Contains(log, "client=loopback skipped=14") {
		t.Errorf("log = %s", log)
	}
}

// 옛 비밀번호를 계속 보내는 탭이 같은 주소의 사용자를 막지 않는다.
func TestAuthIgnoresRepeatedPassword(t *testing.T) {
	f := newAuthFixture(t)
	for i := range 100 {
		if code := f.do(t, visit{authorization: basic(authUser, "old-password")}).Code; code != http.StatusUnauthorized {
			t.Fatalf("attempt %d = %d", i, code)
		}
	}
	if code := f.do(t, visit{authorization: basic(authUser, testPassword)}).Code; code != http.StatusOK {
		t.Errorf("right password = %d", code)
	}
}

func TestAuthSeparatesClients(t *testing.T) {
	for _, tt := range []struct {
		name          string
		first, second visit
		shared        bool
	}{
		{"proxied clients", visit{forwarded: []string{"192.0.2.1"}}, visit{forwarded: []string{"192.0.2.2"}}, false},
		{"tunnel and proxied", visit{forwarded: []string{"192.0.2.1"}}, visit{}, false},
		{"last value counts", visit{forwarded: []string{"192.0.2.1, 192.0.2.9"}}, visit{forwarded: []string{"192.0.2.2, 192.0.2.9"}}, true},
		{"last header counts", visit{forwarded: []string{"192.0.2.1", "192.0.2.9"}}, visit{forwarded: []string{"192.0.2.9"}}, true},
		{"broken value", visit{forwarded: []string{"192.0.2.1, unknown"}}, visit{}, true},
		{"proxied loopback", visit{forwarded: []string{"127.0.0.1"}}, visit{}, true},
		{"direct remote ignores the header", visit{remote: "192.0.2.1:1", forwarded: []string{"192.0.2.8"}}, visit{remote: "192.0.2.1:2", forwarded: []string{"192.0.2.9"}}, true},
		{"direct remotes", visit{remote: "192.0.2.1:1"}, visit{remote: "192.0.2.2:1"}, false},
		{"mapped address", visit{remote: "[::ffff:192.0.2.1]:1"}, visit{remote: "192.0.2.1:1"}, true},
		{"ipv6 network", visit{remote: "[2001:db8::1]:1"}, visit{remote: "[2001:db8::ffff:2]:1"}, true},
		{"ipv6 networks", visit{remote: "[2001:db8::1]:1"}, visit{remote: "[2001:db8:0:1::1]:1"}, false},
	} {
		f := newAuthFixture(t)
		f.exhaust(t, tt.first)
		tt.second.authorization = basic(authUser, testPassword)
		want := http.StatusOK
		if tt.shared {
			want = http.StatusTooManyRequests
		}
		if code := f.do(t, tt.second).Code; code != want {
			t.Errorf("%s: second client = %d, want %d", tt.name, code, want)
		}
	}
}

func TestAuthRemembersLimitedClients(t *testing.T) {
	g := newGate(setting.NewSecret(testPassword), nil)
	var mono time.Duration
	g.read = func() (time.Time, time.Duration) { return time.Time{}, mono }
	try := func(n int, password string) verdict {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		r.RemoteAddr = fmt.Sprintf("10.0.%d.%d:1", n/256, n%256)
		r.SetBasicAuth(authUser, password)
		return g.check(r, clientOf(r))
	}
	for i := range maxAuthPeers {
		if got := try(i, testPassword); got != authPassed || len(g.peers) != 0 {
			t.Fatalf("right password = %v, %d remembered", got, len(g.peers))
		}
	}
	for i := range maxAuthPeers {
		try(i, "wrong")
	}
	for i := range authBurst { // 자리가 없는 클라이언트는 함께 센다
		if got := try(maxAuthPeers+i, fmt.Sprintf("wrong-%d", i)); got != authWrong {
			t.Fatalf("extra client %d = %v", i, got)
		}
	}
	if got := try(maxAuthPeers+50, testPassword); got != authLimited || len(g.peers) != maxAuthPeers {
		t.Errorf("extra client = %v, %d remembered", got, len(g.peers))
	}
	if got := try(0, testPassword); got != authPassed {
		t.Errorf("remembered client = %v", got)
	}
	tunnel := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	tunnel.RemoteAddr = "127.0.0.1:1"
	tunnel.SetBasicAuth(authUser, testPassword)
	if got := g.check(tunnel, clientOf(tunnel)); got != authPassed {
		t.Errorf("tunnel during the attack = %v", got)
	}
	mono += authRefill // 모두 다시 채워졌다
	if got := try(maxAuthPeers+50, testPassword); got != authPassed || len(g.peers) != 0 {
		t.Errorf("after the refill = %v, %d remembered", got, len(g.peers))
	}
}

func TestHostAllowList(t *testing.T) {
	f := newAuthFixture(t, "Pulse.Example.com", "192.0.2.10", "2001:db8::1")
	for host, want := range map[string]int{
		"pulse.example.com": 200, "PULSE.example.COM:8443": 200, "192.0.2.10:1": 200, "[2001:DB8:0::1]:443": 200, "[2001:db8::1]": 200,
		"localhost": 200, "127.0.0.1:8080": 200,
		"example.com": 421, "a.pulse.example.com": 421, "pulse.example.com.evil.example": 421, "192.0.2.11": 421, "": 421,
	} {
		for _, path := range []string{"/healthz", "/static/app.js"} {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			r.Host = host
			r.SetBasicAuth(authUser, testPassword)
			w := httptest.NewRecorder()
			f.handler.ServeHTTP(w, r)
			if w.Code != want {
				t.Errorf("Host %q %s = %d, want %d", host, path, w.Code, want)
			}
		}
	}
}

func TestEventsLimitPerClientAndInTotal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := testDeps(t)
		d.Done = make(chan struct{})
		h, err := NewHandler(d)
		if err != nil {
			t.Fatal(err)
		}
		open := func(address string) (code int, leave func()) {
			ctx, cancel := context.WithCancel(t.Context())
			w := &streamWriter{header: http.Header{}}
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/events", nil)
			r.Host, r.RemoteAddr = "localhost", "127.0.0.1:1"
			r.Header.Set("X-Forwarded-For", address)
			go h.ServeHTTP(w, r)
			synctest.Wait()
			return w.code, func() { cancel(); synctest.Wait() }
		}
		var leaves []func()
		for _, address := range []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"} {
			for range maxStreamsPerClient {
				code, leave := open(address)
				if code != 0 {
					t.Errorf("%s = %d", address, code)
				}
				leaves = append(leaves, leave)
			}
			if code, _ := open(address); code != http.StatusServiceUnavailable {
				t.Errorf("fifth connection of %s = %d", address, code)
			}
		}
		if code, _ := open("192.0.2.4"); code != http.StatusServiceUnavailable {
			t.Errorf("connection %d = %d", maxStreams+1, code)
		}
		leaves[0]()
		code, leave := open("192.0.2.4")
		if code != 0 {
			t.Errorf("after one left = %d", code)
		}
		for _, leave := range append(leaves, leave) {
			leave()
		}
	})
}

// 401과 429의 JSON은 다른 API 오류와 같은 모양이다.
func TestAuthErrorBody(t *testing.T) {
	f := newAuthFixture(t)
	var body errorBody
	if err := json.Unmarshal(f.do(t, visit{path: "/api/v1/hosts"}).Body.Bytes(), &body); err != nil || body.Error.Code != "unauthorized" || body.Error.Message == "" {
		t.Errorf("body = %+v, %v", body, err)
	}
}

// 동시에 보내도 정한 횟수만 비교한다.
func TestAuthCountsConcurrentAttempts(t *testing.T) {
	g := newGate(setting.NewSecret(testPassword), testRead)
	var wrong, limited atomic.Int64
	var wg sync.WaitGroup
	for i := range 200 {
		wg.Go(func() {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
			r.SetBasicAuth(authUser, fmt.Sprintf("wrong-%d", i))
			switch g.check(r, clientOf(r)) {
			case authWrong:
				wrong.Add(1)
			case authLimited:
				limited.Add(1)
			}
		})
	}
	wg.Wait()
	if wrong.Load() != authBurst || limited.Load() != 200-authBurst {
		t.Errorf("%d wrong, %d limited", wrong.Load(), limited.Load())
	}
}

func TestServerLimits(t *testing.T) {
	var log strings.Builder
	srv := NewServer(http.NotFoundHandler(), testRead, slog.New(slog.NewTextHandler(&log, nil)))
	if srv.ReadHeaderTimeout != 5*time.Second || srv.ReadTimeout != 10*time.Second || srv.WriteTimeout != 15*time.Second ||
		srv.IdleTimeout != 60*time.Second || srv.MaxHeaderBytes != 64<<10 {
		t.Errorf("limits = %+v", srv)
	}
	srv.ErrorLog.Print("boom")
	if !strings.Contains(log.String(), "http server error") {
		t.Errorf("log = %s", log.String())
	}
}
