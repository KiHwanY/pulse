package web

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KiHwanY/pulse/internal/alert"
	"github.com/KiHwanY/pulse/internal/metric"
	"github.com/KiHwanY/pulse/internal/serve"
	"github.com/KiHwanY/pulse/internal/storage"
)

// streamWriter는 받은 이벤트와 쓰기 제한 시간을 기록한다. block이면 쓰기가
// 제한 시간까지 막혔다가 실패한다.
type streamWriter struct {
	header http.Header
	block  bool

	mu       sync.Mutex
	code     int
	body     bytes.Buffer
	deadline time.Time
	limits   []time.Duration // 쓸 때마다 남아 있던 시간
}

func (w *streamWriter) Header() http.Header { return w.header }

func (w *streamWriter) WriteHeader(code int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.code = code
}

func (w *streamWriter) SetWriteDeadline(t time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deadline = t
	return nil
}

func (w *streamWriter) FlushError() error { return nil }

func (w *streamWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	left := time.Until(w.deadline)
	w.limits = append(w.limits, left)
	if w.block && w.code == 0 {
		time.Sleep(left)
		return 0, os.ErrDeadlineExceeded
	}
	return w.body.Write(p)
}

func (w *streamWriter) events() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Count(w.body.String(), "event: status\n")
}

func (w *streamWriter) idleDeadline() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.deadline
}

// connect는 핸들러를 별도 고루틴에서 부르고, 끝나면 닫히는 채널을 준다.
func connect(ctx context.Context, h http.Handler, block bool) (*streamWriter, <-chan struct{}) {
	w := &streamWriter{header: http.Header{}, block: block}
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/events", nil)
	r.Host = "localhost:8080"
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(w, r)
	}()
	return w, done
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func TestEventsSendsChangesAndKeepsAlive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var data atomic.Pointer[StatusData]
		set := func(change func(*StatusData)) {
			next := healthyStatus()
			if old := data.Load(); old != nil {
				next = *old
				next.Hosts = slices.Clone(old.Hosts)
				next.Hosts[0].Collectors = slices.Clone(old.Hosts[0].Collectors)
				next.SavedAt = maps.Clone(old.SavedAt)
			}
			change(&next)
			data.Store(&next)
		}
		set(func(d *StatusData) { *d = hostsStatus() })
		stopped := make(chan struct{})
		d := testDeps(t)
		d.Done = stopped
		d.Status = func() StatusData { return *data.Load() }
		h, err := NewHandler(d)
		if err != nil {
			t.Fatal(err)
		}
		w, done := connect(t.Context(), h, false)
		synctest.Wait()
		if got := w.body.String(); !strings.HasPrefix(got, "retry: 2000\n\nevent: status\ndata: <div") || !strings.HasSuffix(got, "\n\n") {
			t.Errorf("first bytes = %q", got)
		}
		if w.header.Get("Content-Type") != "text/event-stream" || w.header.Get("Cache-Control") != "no-store" || w.header.Get("X-Accel-Buffering") != "no" {
			t.Errorf("headers = %v", w.header)
		}

		want := 1
		changes := map[string]func(*StatusData){
			"new batch":         func(d *StatusData) { d.Hosts[0].Latest.At = d.Hosts[0].Latest.At.Add(10 * time.Second) },
			"saved":             func(d *StatusData) { d.SavedAt["web-1"] = d.SavedAt["web-1"].Add(10 * time.Second) },
			"storage delayed":   func(d *StatusData) { d.Storage.Delayed = true },
			"other host down":   func(d *StatusData) { d.Hosts[1].State = storage.StateDown },
			"other host clock":  func(d *StatusData) { d.Hosts[1].Skew = time.Hour },
			"name conflict":     func(d *StatusData) { d.Hosts[2].Conflict = true },
			"storage down":      func(d *StatusData) { d.Storage.State = storage.StateDown },
			"storage reason":    func(d *StatusData) { d.Storage.Reason = "disk_full" },
			"collector down":    func(d *StatusData) { d.Hosts[0].Collectors[0].State = storage.StateDown },
			"collector reason":  func(d *StatusData) { d.Hosts[0].Collectors[0].Reason = "stuck" },
			"alert":             func(d *StatusData) { d.Alerts.Active = alertStatus().Active },
			"rule has no value": func(d *StatusData) { d.Alerts.Rules = map[string]alert.RuleStatus{"web-1": {NoValue: []string{"a"}}} },
			"delivery":          func(d *StatusData) { d.Alerts.Delivery.State = alert.DeliveryDown },
			"container state": func(d *StatusData) {
				d.Hosts[0].Containers.List = []metric.Container{{Name: "web", State: metric.ContainerRunning}}
			},
			"container count":   func(d *StatusData) { d.Hosts[0].Containers.Stopped = 7 },
			"collector removed": func(d *StatusData) { d.Hosts[0].Collectors = d.Hosts[0].Collectors[:len(d.Hosts[0].Collectors)-1] },
		}
		for name, change := range changes {
			set(change)
			time.Sleep(streamPoll)
			synctest.Wait()
			if want++; w.events() != want {
				t.Fatalf("%s: %d events, want %d", name, w.events(), want)
			}
		}

		// 보낼 만한 변화가 아니면 15초를 기다린다.
		set(func(d *StatusData) {
			d.Hosts[0].Collectors[0].LastAttempt = time.Now()
			d.Storage.LastSuccess = time.Now() // 다른 호스트의 새 값과 저장이다
			d.Hosts[1].Latest.At, d.SavedAt["web-2"] = time.Now(), time.Now()
			d.Hosts[1].Containers.Stopped = 9
		})
		time.Sleep(streamKeepAlive - time.Nanosecond)
		synctest.Wait()
		if w.events() != want {
			t.Errorf("%d events before the keep-alive, want %d", w.events(), want)
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if w.events() != want+1 {
			t.Errorf("%d events after the keep-alive, want %d", w.events(), want+1)
		}

		if !w.idleDeadline().IsZero() {
			t.Error("write deadline stays set while idle")
		}
		for _, left := range w.limits {
			if left != streamWriteTimeout {
				t.Errorf("write limit = %s, want %s", left, streamWriteTimeout)
			}
		}

		close(stopped)
		synctest.Wait()
		if !isClosed(done) {
			t.Error("connection outlives the server")
		}
		if left := time.Until(w.idleDeadline()); left != streamWriteTimeout {
			t.Errorf("closing limit = %s, want %s", left, streamWriteTimeout)
		}
	})
}

func TestEventsReleasesSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := testDeps(t)
		d.Done = make(chan struct{})
		h, err := NewHandler(d)
		if err != nil {
			t.Fatal(err)
		}
		ctx, leave := context.WithCancel(t.Context())
		defer leave()

		// 읽지 않는 브라우저는 5초 뒤에 끊는다.
		var blocked []<-chan struct{}
		for range maxStreamsPerClient {
			_, done := connect(ctx, h, true)
			blocked = append(blocked, done)
		}
		synctest.Wait()
		w, done := connect(ctx, h, false)
		synctest.Wait()
		if !isClosed(done) || w.code != http.StatusServiceUnavailable || w.header.Get("Retry-After") != "5" {
			t.Errorf("extra connection: code %d, headers %v", w.code, w.header)
		}
		time.Sleep(streamWriteTimeout)
		synctest.Wait()
		for i, done := range blocked {
			if !isClosed(done) {
				t.Errorf("blocked connection %d is still open", i)
			}
		}

		// 브라우저가 떠나면 바로 자리를 돌려준다.
		for range 2 {
			var open []<-chan struct{}
			round, leaveRound := context.WithCancel(ctx)
			for range maxStreamsPerClient {
				w, done := connect(round, h, false)
				synctest.Wait()
				if w.events() != 1 {
					t.Errorf("connection got %d events, code %d", w.events(), w.code)
				}
				open = append(open, done)
			}
			leaveRound()
			synctest.Wait()
			for _, done := range open {
				if !isClosed(done) {
					t.Error("connection is still open after the browser left")
				}
			}
		}
	})
}

func TestEventsRejectsOtherSites(t *testing.T) {
	h, err := NewHandler(testDeps(t))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		site, host string
		status     int
	}{
		{"", "127.0.0.1:8080", 200},
		{"none", "127.0.0.1:8080", 200},
		{"same-origin", "127.0.0.1:8080", 200},
		{"same-site", "127.0.0.1:8080", 403},
		{"cross-site", "127.0.0.1:8080", 403},
		{"", "evil.example", 421},
	}
	for _, tt := range tests {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodHead, "/events", nil) // HEAD는 바로 끝난다
		req.Host = tt.host
		if tt.site != "" {
			req.Header.Set("Sec-Fetch-Site", tt.site)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tt.status || rec.Header().Get("Content-Security-Policy") != "default-src 'self'" {
			t.Errorf("site %q host %q: status %d, want %d", tt.site, tt.host, rec.Code, tt.status)
		}
	}
}

func TestEventsKeepsMultilineDataTogether(t *testing.T) {
	got := string(statusEvent("a\nb\r\nc\rd"))
	if want := "event: status\ndata: a\ndata: b\ndata: c\ndata: d\n\n"; got != want {
		t.Errorf("event = %q, want %q", got, want)
	}

	data := healthyStatus()
	data.Hosts[0].Collectors = append(data.Hosts[0].Collectors, up("disk:"+awkwardPath))
	_, fragment := serveRequest(t, dashboardHandler(t, data, &fakeStore{}), "GET", "/fragments/status")
	event := strings.TrimSuffix(string(statusEvent(fragment)), "\n\n")
	for line := range strings.SplitSeq(event, "\n") {
		if strings.Contains(line, "\r") || !strings.HasPrefix(line, "data: ") && line != "event: status" {
			t.Errorf("broken event line %q", line)
		}
	}
}

// TestEventsOnRealServer는 실제 연결에서 WriteTimeout을 넘겨 유지되고, 서버를
// 끄면 바로 끝나는지 확인한다.
func TestEventsOnRealServer(t *testing.T) {
	var batches atomic.Int64
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	d := testDeps(t)
	d.Done = ctx.Done()
	d.Status = func() StatusData {
		data := healthyStatus()
		data.Hosts[0].Latest.At = data.Hosts[0].Latest.At.Add(time.Duration(batches.Load()) * time.Second)
		return data
	}
	h, err := NewHandler(d)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(h, testRead, slog.New(slog.DiscardHandler))
	srv.WriteTimeout = 200 * time.Millisecond

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- serve.Run(ctx, "http", srv, ln, 5*time.Second, slog.New(slog.DiscardHandler)) }()

	var streams []*bufio.Scanner
	for range maxStreamsPerClient {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ln.Addr().String()+"/events", nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }() // 서버가 먼저 닫는다
		if res.StatusCode != http.StatusOK {
			t.Fatalf("status %d", res.StatusCode)
		}
		streams = append(streams, bufio.NewScanner(res.Body))
	}
	waitEvent := func(s *bufio.Scanner) {
		t.Helper()
		for s.Scan() {
			if s.Text() == "event: status" {
				return
			}
		}
		t.Fatalf("connection ended: %v", s.Err())
	}
	for range 3 { // 전송 간격은 1초로 WriteTimeout보다 길다
		for _, s := range streams {
			waitEvent(s)
		}
		batches.Add(1)
	}

	began := time.Now()
	stop()
	if err := <-served; err != nil {
		t.Errorf("Run: %v", err)
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("shutdown took %s", took)
	}
	for _, s := range streams {
		for s.Scan() { // 남은 내용을 읽고 정상적으로 끝나는지 본다
		}
		if err := s.Err(); err != nil && err != io.EOF { //nolint:errorlint // Scanner는 감싸지 않은 에러를 준다
			t.Errorf("connection did not end cleanly: %v", err)
		}
	}
}
