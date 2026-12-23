package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KiHwanY/pulse/internal/config"
)

const testToken = "test-secret-123"

func envFrom(values map[string]string) config.LookupEnv {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}

func TestRunExitCodes(t *testing.T) {
	t.Chdir(t.TempDir()) // 개발자의 pulse.yaml이 섞이지 않게 한다

	var lc net.ListenConfig
	busy, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := busy.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})

	tests := []struct {
		name     string
		args     []string
		env      map[string]string
		wantCode int
		wantText string
	}{
		{"help", []string{"-h"}, nil, exitOK, "-print-config"},
		{"print config", []string{"-print-config"}, nil, exitOK, "127.0.0.1:8080"},
		{"unknown flag", []string{"-nope"}, nil, exitConfig, "nope"},
		{"positional argument", []string{"serve"}, nil, exitConfig, "positional"},
		{"missing config file", []string{"-config", "missing.yaml"}, nil, exitConfig, "missing.yaml"},
		{"external address", nil, map[string]string{"PULSE_LISTEN": "0.0.0.0:8080"}, exitConfig, "server.listen"},
		{"external address creates no database", nil, map[string]string{"PULSE_LISTEN": "0.0.0.0:1", "PULSE_STORAGE_PATH": "never/pulse.db"}, exitConfig, "server.listen"},
		{"storage is a folder", nil, map[string]string{"PULSE_STORAGE_PATH": "."}, exitError, "storage.path"},
		{"port in use", nil, map[string]string{"PULSE_LISTEN": busy.Addr().String()}, exitError, "listen on"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := run(t.Context(), tt.args, envFrom(tt.env), &stdout, &stderr)
			if code := exitCode(err); code != tt.wantCode {
				t.Errorf("exit code = %d, want %d (err: %v)", code, tt.wantCode, err)
			}
			text := stdout.String()
			if err != nil {
				text += err.Error()
			}
			if !strings.Contains(text, tt.wantText) {
				t.Errorf("output %q does not contain %q", text, tt.wantText)
			}
		})
	}
}

// cancelOnStart는 서버가 시작되면 ctx를 취소해 시작과 종료 로그를 모두
// 남기게 하는 버퍼다.
type cancelOnStart struct {
	bytes.Buffer
	cancel context.CancelFunc
}

func (c *cancelOnStart) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("server started")) {
		c.cancel()
	}
	return c.Buffer.Write(p)
}

func TestSecretsNeverAppearInOutput(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, format := range []string{"text", "json"} {
		env := envFrom(map[string]string{
			"PULSE_TELEGRAM_BOT_TOKEN": testToken, "PULSE_AGENT_TOKEN": testToken,
			"PULSE_LOG_LEVEL": "debug", "PULSE_LOG_FORMAT": format, "PULSE_LISTEN": "127.0.0.1:0",
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var stdout bytes.Buffer
		stderr := cancelOnStart{cancel: cancel}
		if err := run(ctx, []string{"-print-config"}, env, &stdout, &stderr); err != nil {
			t.Fatalf("print config: %v", err)
		}

		if err := run(ctx, nil, env, &stdout, &stderr); err != nil {
			t.Fatalf("run: %v", err)
		}
		if !strings.Contains(stderr.String(), "shutdown complete") {
			t.Errorf("format %s: shutdown log is missing: %s", format, stderr.String())
		}

		output := stdout.String() + stderr.String()
		if strings.Contains(output, testToken) {
			t.Errorf("format %s: output leaks the token: %s", format, output)
		}
		if !strings.Contains(stdout.String(), "[REDACTED]") || !strings.Contains(stderr.String(), "[REDACTED]") {
			t.Errorf("format %s: masked token is missing: %s", format, output)
		}
	}
}

// startServer는 서버를 실행하고 주소와 종료 함수를 반환한다.
func startServer(t *testing.T, env map[string]string) (addr string, stop func() string) {
	t.Helper()
	env["PULSE_LISTEN"], env["PULSE_LOG_FORMAT"] = "127.0.0.1:0", "json"
	ctx, cancel := context.WithCancel(t.Context())
	logs := &startWatcher{addr: make(chan string, 1)}
	done := make(chan error, 1)
	go func() { done <- run(ctx, nil, envFrom(env), io.Discard, logs) }()
	select {
	case addr = <-logs.addr:
	case err := <-done:
		cancel()
		t.Fatalf("server did not start: %v", err)
	}
	return addr, func() string {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("run: %v", err)
		}
		return logs.String()
	}
}

// startWatcher는 시작 로그에서 주소를 꺼낸다.
type startWatcher struct {
	bytes.Buffer
	addr chan string
}

func (w *startWatcher) Write(p []byte) (int, error) {
	var line struct{ Msg, Addr string }
	if err := json.Unmarshal(p, &line); err == nil && line.Msg == "server started" {
		w.addr <- line.Addr
	}
	return w.Buffer.Write(p)
}

func getJSON(t *testing.T, url string, out any) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	err = errors.Join(json.NewDecoder(res.Body).Decode(out), res.Body.Close())
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d, %v", url, res.StatusCode, err)
	}
}

func TestCollectsStoresAndServes(t *testing.T) {
	t.Chdir(t.TempDir())
	env := map[string]string{"PULSE_COLLECT_INTERVAL": "5s", "PULSE_HOST_NAME": "test-host"}
	addr, stop := startServer(t, env)

	// 같은 데이터베이스로는 두 번째 서버를 띄울 수 없다.
	err := run(t.Context(), nil, envFrom(map[string]string{"PULSE_LISTEN": "127.0.0.1:0"}), io.Discard, io.Discard)
	if exitCode(err) != exitError || !strings.Contains(err.Error(), "storage.path: database is in use by another process") {
		t.Errorf("second server: %v", err)
	}

	type point struct{ Avg []*float64 }
	saved := func(addr string) (n int) {
		var p point
		getJSON(t, "http://"+addr+"/api/v1/query?metric=mem.used_percent", &p)
		for _, v := range p.Avg {
			if v != nil {
				n++
			}
		}
		return n
	}
	var status struct {
		Host    string
		Storage struct{ State string }
	}
	// 조회 구간은 끝 시각을 포함하지 않아 저장 직후에는 아직 보이지 않을 수 있다.
	for deadline := time.Now().Add(15 * time.Second); status.Storage.State != "up" || saved(addr) == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("nothing was saved: %+v", status)
		}
		getJSON(t, "http://"+addr+"/api/v1/status", &status)
	}
	before := saved(addr)
	if status.Host != "test-host" || before == 0 {
		t.Errorf("status = %+v, %d points", status, before)
	}

	logs := stop()
	order := []string{"shutdown started", "http server stopped", "shutdown complete"}
	last := -1
	for _, message := range order {
		i := strings.Index(logs, message)
		if i <= last {
			t.Errorf("%q is missing or out of order in %s", message, logs)
		}
		last = i
	}

	if strings.Contains(logs, "accessible to other users") {
		t.Error("warned about a private database")
	}

	if err := os.Chmod("data/pulse.db", 0o644); err != nil { //nolint:gosec // 넓은 권한의 경고를 시험한다
		t.Fatal(err)
	}
	addr, stop = startServer(t, env)
	if after := saved(addr); after < before {
		t.Errorf("%d points after restart, had %d", after, before)
	}
	if logs := stop(); !strings.Contains(logs, "accessible to other users") {
		t.Errorf("no warning about database permissions in %s", logs)
	}
}

func TestShutdownEndsLiveConnections(t *testing.T) {
	t.Chdir(t.TempDir())
	addr, stop := startServer(t, map[string]string{"PULSE_HOST_NAME": "test-host"})
	for range 4 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/events", nil)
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
	}
	began := time.Now()
	logs := stop()
	if took := time.Since(began); took > 2*time.Second || !strings.Contains(logs, "http server stopped") {
		t.Errorf("shutdown took %s: %s", took, logs)
	}
}

// telegramServer는 받은 메시지를 기억하고 status로 답한다.
func telegramServer(t *testing.T, status int) (url string, texts func() []string) {
	t.Helper()
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var message struct{ Text string }
		err := json.NewDecoder(r.Body).Decode(&message)
		mu.Lock()
		got = append(got, message.Text)
		mu.Unlock()
		w.WriteHeader(status)
		if _, writeErr := io.WriteString(w, `{"ok":true}`); err != nil || writeErr != nil {
			t.Errorf("mock: %v, %v", err, writeErr)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}

func TestAlertsSurviveRestart(t *testing.T) {
	t.Chdir(t.TempDir())
	url, texts := telegramServer(t, http.StatusOK)
	env := map[string]string{
		"PULSE_COLLECT_INTERVAL": "5s", "PULSE_HOST_NAME": "test-host", "PULSE_CONFIG": "pulse.yaml",
		"PULSE_TELEGRAM_BOT_TOKEN": testToken, "PULSE_TELEGRAM_CHAT_ID": "1001", "PULSE_TELEGRAM_API_URL": url,
	}
	writeRule := func(threshold int) {
		rule := fmt.Sprintf("alerts:\n  rules:\n    - {name: 시험, metric: mem.used_percent, threshold: %d, for: 5s}\n", threshold)
		if err := os.WriteFile("pulse.yaml", []byte(rule), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	waitFor := func(n int) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); len(texts()) < n; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("got %q, want %d messages", texts(), n)
			}
		}
	}

	writeRule(0)
	_, stop := startServer(t, env)
	waitFor(1)
	logs := stop()
	writeRule(100)
	_, stop = startServer(t, env)
	waitFor(2)
	logs += stop()

	got := texts()
	if len(got) != 2 || !strings.HasPrefix(got[0], "[경고] test-host · 시험\n현재 ") || !strings.HasPrefix(got[1], "[복구] test-host · 시험\n") {
		t.Errorf("messages = %q", got)
	}
	if strings.Contains(logs, testToken) || !strings.Contains(logs, "test server on this computer") {
		t.Errorf("logs = %s", logs)
	}
}

func TestTestTelegramFlag(t *testing.T) {
	t.Chdir(t.TempDir())
	good, texts := telegramServer(t, http.StatusOK)
	bad, _ := telegramServer(t, http.StatusUnauthorized)
	for _, tt := range []struct {
		name, url, chat string
		wantCode        int
		wantText        string
	}{
		{"sent", good, "1001", exitOK, "sent"},
		{"rejected", bad, "1001", exitError, "auth"},
		{"no chat id", good, "", exitConfig, "PULSE_TELEGRAM_CHAT_ID"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var stdout bytes.Buffer
			err := run(t.Context(), []string{"-test-telegram"}, envFrom(map[string]string{
				"PULSE_TELEGRAM_BOT_TOKEN": testToken, "PULSE_TELEGRAM_CHAT_ID": tt.chat,
				"PULSE_TELEGRAM_API_URL": tt.url, "PULSE_HOST_NAME": "test-host",
			}), &stdout, io.Discard)
			text := stdout.String()
			if err != nil {
				text += err.Error()
			}
			if exitCode(err) != tt.wantCode || !strings.Contains(text, tt.wantText) || strings.Contains(text, testToken) {
				t.Errorf("exit code %d, output %q", exitCode(err), text)
			}
		})
	}
	if got := texts(); len(got) != 1 || !strings.HasPrefix(got[0], "[시험] test-host") {
		t.Errorf("messages = %q", got)
	}
	if _, err := os.Stat("data"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("database folder: %v", err)
	}
}

func TestHostName(t *testing.T) {
	if name, err := hostName("configured"); err != nil || name != "configured" {
		t.Errorf("got %q, %v", name, err)
	}
}
