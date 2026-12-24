package ingest

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/hosts"
	"github.com/KiHwanY/pulse/internal/metric"
	"github.com/KiHwanY/pulse/internal/report"
	"github.com/KiHwanY/pulse/internal/setting"
)

const (
	testToken = "test-agent-token-0123456789abcdef"
	instance  = "11111111111111111111111111111111"
)

type fakeQueue struct{ full bool }

func (*fakeQueue) Enqueue(metric.Batch)        {}
func (q *fakeQueue) Offer([]metric.Batch) bool { return !q.full }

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

type fixture struct {
	handler http.Handler
	hosts   *hosts.Registry
	queue   fakeQueue
	log     lockedLog
	logger  *slog.Logger

	mu   sync.Mutex
	mono time.Duration
}

func (f *fixture) read() (time.Time, time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return time.Date(2026, 12, 23, 5, 0, 0, 0, time.UTC).Add(f.mono), f.mono
}

func (f *fixture) pass(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mono += d
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{}
	f.logger = slog.New(slog.NewTextHandler(&f.log, nil))
	f.useHosts(t, "web-1", "web-2")
	return f
}

// useHosts는 핸들러를 새로 만들어 받을 호스트를 바꾼다.
func (f *fixture) useHosts(t *testing.T, names ...string) {
	t.Helper()
	var err error
	f.hosts, err = hosts.New(hosts.Options{
		Local: "main", Interval: 10 * time.Second, Names: names, Read: f.read, Queue: &f.queue, Logger: f.logger,
		Probes: func() ([]collector.ProbeStatus, metric.Containers) { return nil, metric.Containers{} },
	})
	if err != nil {
		t.Fatal(err)
	}
	f.handler, err = NewHandler(Options{Token: setting.NewSecret(testToken), Hosts: f.hosts, Read: f.read, Logger: f.logger})
	if err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) body(t *testing.T, instance string) string {
	t.Helper()
	wall, _ := f.read()
	data, err := json.Marshal(report.New(instance, 10*time.Second, wall, nil, metric.Containers{},
		[]metric.Batch{{At: wall, Samples: []metric.Sample{{Metric: collector.MetricCPUUsage, Value: 1}}}}))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (f *fixture) post(t *testing.T, host, authorization string, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, report.Path(host), body)
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

// unreadable은 읽으면 시험이 실패하는 본문이다.
type unreadable struct{ t *testing.T }

func (u unreadable) Read([]byte) (int, error) {
	u.t.Error("the body was read before the request was allowed")
	return 0, io.EOF
}

func TestIngestStatusCodes(t *testing.T) {
	const good = "Bearer " + testToken
	f := newFixture(t)
	check := func(name string, w *httptest.ResponseRecorder, status int, code string) {
		t.Helper()
		if w.Code != status || !strings.Contains(w.Body.String(), code) {
			t.Errorf("%s: %d %s; want %d %s", name, w.Code, w.Body, status, code)
		}
	}

	var first string
	for _, authorization := range []string{"", "Bearer wrong", testToken, "Basic " + testToken, good + "x", "Bearer "} {
		w := f.post(t, "web-1", authorization, unreadable{t})
		check(authorization, w, http.StatusUnauthorized, "unauthorized")
		if w.Header().Get("WWW-Authenticate") != "Bearer" || w.Header().Get("Connection") != "close" {
			t.Errorf("headers = %v", w.Header())
		}
		if first == "" {
			first = w.Body.String()
		}
		if w.Body.String() != first {
			t.Error("responses differ between a wrong and a missing token")
		}
	}
	for _, host := range []string{"main", "web-9", "%0a"} {
		check(host, f.post(t, host, good, unreadable{t}), http.StatusForbidden, "host_not_allowed")
	}

	check("accepted", f.post(t, "web-1", good, strings.NewReader(f.body(t, instance))), http.StatusOK, `{"accepted":1,"rejected":0,"reason":""}`)
	w := f.post(t, "web-1", good, strings.NewReader(`{"instance":"SECRET-INPUT"}`))
	check("invalid", w, http.StatusBadRequest, "invalid_report")
	if strings.Contains(w.Body.String(), "SECRET-INPUT") {
		t.Error("the response repeats the input")
	}
	check("too large", f.post(t, "web-1", good, strings.NewReader(strings.Repeat(" ", report.MaxBody+1))), http.StatusRequestEntityTooLarge, "too_large")
	check("largest", f.post(t, "web-1", good, strings.NewReader(f.body(t, instance)+strings.Repeat(" ", report.MaxBody-len(f.body(t, instance))))), http.StatusOK, "accepted")
	other := strings.Repeat("2", 32)
	check("restarted", f.post(t, "web-1", good, strings.NewReader(f.body(t, other))), http.StatusOK, "accepted")
	check("conflict", f.post(t, "web-1", good, strings.NewReader(f.body(t, instance))), http.StatusConflict, "name_conflict")
	f.queue.full = true
	w = f.post(t, "web-1", good, strings.NewReader(f.body(t, other)))
	check("queue is full", w, http.StatusServiceUnavailable, "busy")
	if w.Header().Get("Retry-After") != "5" {
		t.Errorf("Retry-After = %q", w.Header().Get("Retry-After"))
	}
	if strings.Contains(f.log.String(), testToken) {
		t.Error("the log contains the token")
	}
}

func TestIngestHasOnePath(t *testing.T) {
	f := newFixture(t)
	for _, target := range []string{"/", "/healthz", "/events", "/fragments/status", "/static/app.js", "/api/v1/hosts", "/api/v1/status", "/api/v1/query?metric=cpu.usage_percent"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			r := httptest.NewRequestWithContext(t.Context(), method, target, unreadable{t})
			r.Header.Set("Authorization", "Bearer "+testToken)
			w := httptest.NewRecorder()
			f.handler.ServeHTTP(w, r)
			if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "web-1") {
				t.Errorf("%s %s = %d %s", method, target, w.Code, w.Body)
			}
		}
	}
}

func TestIngestRateLimit(t *testing.T) {
	f := newFixture(t)
	send := func(host string) *httptest.ResponseRecorder {
		return f.post(t, host, "Bearer "+testToken, strings.NewReader(f.body(t, instance)))
	}
	for i := range burst {
		if w := send("web-1"); w.Code != http.StatusOK {
			t.Fatalf("report %d = %d", i, w.Code)
		}
	}
	if w := f.post(t, "web-1", "Bearer "+testToken, unreadable{t}); w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "1" {
		t.Errorf("over the limit = %d %v", w.Code, w.Header())
	}
	if w := send("web-2"); w.Code != http.StatusOK {
		t.Errorf("another host = %d", w.Code)
	}
	f.pass(time.Second)
	if a, b := send("web-1").Code, send("web-1").Code; a != http.StatusOK || b != http.StatusTooManyRequests {
		t.Errorf("after a second = %d, %d", a, b)
	}
	f.pass(time.Hour)
	for range burst {
		send("web-1")
	}
	if w := send("web-1"); w.Code != http.StatusTooManyRequests {
		t.Errorf("tokens pile up over the burst: %d", w.Code)
	}
}

func TestIngestConcurrencyLimit(t *testing.T) {
	f := newFixture(t)
	names := []string{"web-1", "web-2"}
	for i := range maxConcurrent {
		names = append(names, fmt.Sprintf("h%d", i))
	}
	f.useHosts(t, names...)
	var pipes []*io.PipeWriter
	var done sync.WaitGroup
	hold := func(host string) {
		reader, writer := io.Pipe()
		pipes = append(pipes, writer)
		done.Go(func() { f.post(t, host, "Bearer "+testToken, reader) })
		if _, err := writer.Write([]byte("{")); err != nil { // 읽기 시작할 때까지 기다린다
			t.Fatalf("%s: %v", host, err)
		}
	}
	wantBusy := func(host string) {
		t.Helper()
		if w := f.post(t, host, "Bearer "+testToken, unreadable{t}); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "1" {
			t.Errorf("%s over the limit = %d %v", host, w.Code, w.Header())
		}
	}
	for range maxPerHost {
		hold("web-1")
	}
	wantBusy("web-1")
	if w := f.post(t, "web-2", "Bearer "+testToken, strings.NewReader(f.body(t, instance))); w.Code != http.StatusOK {
		t.Errorf("one slow host blocks the others: %d", w.Code)
	}
	for i := range maxConcurrent - maxPerHost {
		hold(fmt.Sprintf("h%d", i))
	}
	wantBusy("web-2")
	for _, p := range pipes {
		if err := p.Close(); err != nil {
			t.Error(err)
		}
	}
	done.Wait()
	for _, host := range []string{"web-1", "web-2"} {
		if w := f.post(t, host, "Bearer "+testToken, strings.NewReader(f.body(t, instance))); w.Code != http.StatusOK {
			t.Errorf("%s after the others finished = %d", host, w.Code)
		}
	}
}

func TestIngestLogsAreThrottled(t *testing.T) {
	f := newFixture(t)
	for range 1000 {
		f.post(t, "web-1", "Bearer wrong-secret-value", unreadable{t})
	}
	f.post(t, "web-9", "Bearer "+testToken, unreadable{t}) // 원인마다 따로 센다
	if log := f.log.String(); strings.Count(log, "\n") != 2 || !strings.Contains(log, "192.0.2.1") || !strings.Contains(log, "host=web-9") || strings.Contains(log, "wrong-secret-value") {
		t.Errorf("log = %s", log)
	}
	f.pass(logEvery)
	f.post(t, "web-1", "", unreadable{t})
	if log := f.log.String(); strings.Count(log, "\n") != 3 || !strings.Contains(log, "skipped=999") {
		t.Errorf("log after a minute = %s", log)
	}

	errorLog := NewServer(f.handler, f.read, f.logger).ErrorLog
	for i := range 1000 {
		errorLog.Printf("http: TLS handshake error from 192.0.2.1:%d: EOF", i)
	}
	errorLog.Print("http: panic serving 192.0.2.1:1: boom")
	if log := f.log.String(); strings.Count(log, "TLS handshake error") != 1 || strings.Count(log, "boom") != 1 {
		t.Errorf("server log = %s", log)
	}
}

// fakeListener는 정해진 주소에서 온 연결을 차례로 내준다.
type fakeListener struct {
	net.Listener
	remotes []string
}

type fakeConn struct {
	net.Conn
	remote string
	closed bool
}

func (c *fakeConn) RemoteAddr() net.Addr { return fakeAddr(c.remote) }
func (c *fakeConn) Close() error         { c.closed = true; return nil }

type fakeAddr string

func (fakeAddr) Network() string  { return "tcp" }
func (a fakeAddr) String() string { return string(a) }

func (l *fakeListener) Accept() (net.Conn, error) {
	if len(l.remotes) == 0 {
		return nil, io.EOF
	}
	c := &fakeConn{remote: l.remotes[0]}
	l.remotes = l.remotes[1:]
	return c, nil
}

func TestIngestConnectionLimits(t *testing.T) {
	repeat := func(remote string, n int) []string { return strings.Split(strings.Repeat(remote+" ", n-1)+remote, " ") }
	fake := &fakeListener{}
	ln := NewListener(fake, nil)
	accept := func(remotes ...string) (conns []net.Conn) {
		fake.remotes = remotes
		for {
			conn, err := ln.Accept()
			if err != nil {
				return conns
			}
			conns = append(conns, conn)
		}
	}
	first := accept(repeat("192.0.2.1:1000", 20)...)
	if len(first) != maxConnsPerIP {
		t.Errorf("one address holds %d connections", len(first))
	}
	if n := len(accept(repeat("[::ffff:192.0.2.1]:1000", 2)...)); n != 0 {
		t.Error("the mapped form of the address is counted separately")
	}
	local := accept(repeat("127.0.0.1:1000", 60)...)
	if len(local) != maxConns-maxConnsPerIP {
		t.Errorf("loopback holds %d connections", len(local))
	}
	if n := len(accept("192.0.2.2:1000")); n != 0 {
		t.Error("the total limit is not applied")
	}
	for range 2 { // 두 번 닫아도 자리는 하나만 돌아온다
		if err := first[0].Close(); err != nil {
			t.Error(err)
		}
	}
	if n := len(accept("192.0.2.2:1000", "192.0.2.3:1000")); n != 1 {
		t.Errorf("%d connections fit after closing one", n)
	}
}

func TestIngestTimeouts(t *testing.T) {
	f := newFixture(t)
	srv := NewServer(f.handler, f.read, f.logger)
	if srv.ReadHeaderTimeout != 5*time.Second || srv.ReadTimeout != 10*time.Second || srv.WriteTimeout != 10*time.Second ||
		srv.IdleTimeout != 75*time.Second || srv.MaxHeaderBytes != 8<<10 {
		t.Errorf("limits = %+v", srv)
	}
	srv.ReadHeaderTimeout, srv.ReadTimeout, srv.IdleTimeout = 200*time.Millisecond, 400*time.Millisecond, 200*time.Millisecond
	addr := serve(t, srv, nil)

	head := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Length: 10\r\n", report.Path("web-1"), testToken)
	for name, sent := range map[string]string{"nothing": "", "headers": head, "body": head + "\r\n{"} {
		conn := dial(t, addr)
		if _, err := conn.Write([]byte(sent)); err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		if _, err := io.Copy(io.Discard, conn); errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 3*time.Second {
			t.Errorf("%s: the connection stayed open", name)
		}
	}

	conn := dial(t, addr)
	if _, err := conn.Write([]byte(head + "X-Long: " + strings.Repeat("a", 16<<10) + "\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("large header = %d", resp.StatusCode)
	}
}

// serve는 실제 루프백 포트에서 서버를 실행하고 주소를 반환한다.
func serve(t *testing.T, srv *http.Server, cert *Certificate) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(NewListener(ln, cert)) }()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	})
	return ln.Addr().String()
}

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()
	var d net.Dialer
	conn, err := d.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return conn
}
