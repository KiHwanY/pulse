package serve

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

type serverFixture struct {
	url     string
	entered chan struct{} // 요청이 핸들러에 들어오면 닫힌다
	release chan struct{} // 닫으면 핸들러가 응답한다
	stop    context.CancelFunc
	done    chan error
	logs    *bytes.Buffer // done에서 값을 받은 뒤에만 읽는다
}

// startServer는 release가 닫힐 때까지 응답을 미루는 서버를 띄운다.
func startServer(t *testing.T, shutdownTimeout time.Duration) *serverFixture {
	t.Helper()
	f := &serverFixture{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		done:    make(chan error, 1),
		logs:    &bytes.Buffer{},
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(f.entered)
		<-f.release
		if _, err := io.WriteString(w, "finished"); err != nil {
			t.Logf("write: %v", err)
		}
	})

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.url = "http://" + ln.Addr().String()

	ctx, cancel := context.WithCancel(t.Context())
	f.stop = cancel
	t.Cleanup(cancel)
	go func() {
		f.done <- Run(ctx, "http", &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}, ln, shutdownTimeout, slog.New(slog.NewTextHandler(f.logs, nil)))
	}()
	return f
}

func (f *serverFixture) waitDone(t *testing.T) error {
	t.Helper()
	select {
	case err := <-f.done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
		return nil
	}
}

type result struct {
	body string
	err  error
}

func (f *serverFixture) get(ctx context.Context) <-chan result {
	out := make(chan result, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.url, nil)
		if err != nil {
			out <- result{err: err}
			return
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			out <- result{err: err}
			return
		}
		body, err := io.ReadAll(res.Body)
		out <- result{string(body), errors.Join(err, res.Body.Close())}
	}()
	return out
}

func TestRunFinishesInFlightRequest(t *testing.T) {
	f := startServer(t, 5*time.Second)
	response := f.get(t.Context())
	<-f.entered

	f.stop()
	select {
	case err := <-f.done:
		t.Fatalf("Run returned before the request finished: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(f.release)

	if r := <-response; r.err != nil || r.body != "finished" {
		t.Errorf("in-flight request: body=%q err=%v", r.body, r.err)
	}
	if err := f.waitDone(t); err != nil {
		t.Errorf("Run: %v", err)
	}
	if !strings.Contains(f.logs.String(), "http server stopped") {
		t.Errorf("logs do not name the stopped server: %s", f.logs)
	}
}

func TestRunForcesCloseAfterTimeout(t *testing.T) {
	f := startServer(t, 50*time.Millisecond)
	defer close(f.release)
	response := f.get(t.Context())
	<-f.entered

	f.stop()
	if err := f.waitDone(t); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Run = %v, want deadline exceeded", err)
	}
	if r := <-response; r.err == nil {
		t.Error("connection was not closed")
	}
	if strings.Contains(f.logs.String(), "http server stopped") {
		t.Error("forced shutdown must not be logged as complete")
	}
}

func TestRunReturnsListenerError(t *testing.T) {
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	err = Run(t.Context(), "http", &http.Server{Handler: http.NotFoundHandler(), ReadHeaderTimeout: time.Second}, ln, time.Second, slog.New(slog.DiscardHandler))
	if !errors.Is(err, net.ErrClosed) {
		t.Errorf("Run = %v, want net.ErrClosed", err)
	}
}

// 요청을 보내지 않은 연결이 종료를 늦추지 않아야 한다.
func TestRunClosesUnusedConnections(t *testing.T) {
	f := startServer(t, time.Second)
	var d net.Dialer
	conn, err := d.DialContext(t.Context(), "tcp", strings.TrimPrefix(f.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }() // 서버가 먼저 닫는다
	response := f.get(t.Context())      // 뒤에 연 연결이 처리되면 앞의 것도 받아들여졌다
	<-f.entered
	close(f.release)
	if r := <-response; r.err != nil {
		t.Fatal(r.err)
	}
	f.stop()
	if err := f.waitDone(t); err != nil {
		t.Errorf("Run: %v", err)
	}
}
