package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KiHwanY/pulse/internal/alert"
	"github.com/KiHwanY/pulse/internal/setting"
)

const testToken = "123456:TEST-token_x"

func client(url string) *Telegram {
	return NewTelegram(url, setting.NewSecret(testToken), setting.NewSecret("-1001"))
}

// check는 실패의 종류를 확인하고, 어떤 출력에도 토큰이 없는지 본다.
func check(t *testing.T, err error, reason string) {
	t.Helper()
	var failure *alert.SendError
	if !errors.As(err, &failure) || failure.Reason != reason {
		t.Fatalf("error = %v, want reason %s", err, reason)
	}
	for _, format := range []string{"%v", "%+v", "%#v"} {
		if text := fmt.Sprintf(format, err); strings.Contains(text, "TEST-token") || strings.Contains(text, "secret description") {
			t.Errorf("%s leaks: %s", format, text)
		}
	}
}

func TestTelegramRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if r.Method != http.MethodPost || r.URL.Path != "/bot"+testToken+"/sendMessage" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s %s %v", r.Method, r.URL.Path, r.Header)
		}
		var got map[string]any
		if err := json.Unmarshal(body, &got); err != nil {
			t.Error(err)
		}
		preview, _ := got["link_preview_options"].(map[string]any)
		if len(got) != 3 || got["chat_id"] != "-1001" || got["text"] != "한글\n<b>_" || preview["is_disabled"] != true {
			t.Errorf("body = %s", body)
		}
		_, _ = io.WriteString(w, `{"ok":true,"result":{}}`)
	}))
	defer srv.Close()
	if err := client(srv.URL).Send(t.Context(), "한글\n<b>_"); err != nil {
		t.Error(err)
	}
}

func TestTelegramReasons(t *testing.T) {
	failed := `{"ok":false,"error_code":1,"description":"secret description"}`
	tests := []struct {
		name   string
		status int
		body   string
		reason string
		after  time.Duration
	}{
		{"unauthorized", 401, failed, alert.ReasonAuth, 0},
		{"not found", 404, failed, alert.ReasonAuth, 0},
		{"bad request", 400, failed, alert.ReasonChat, 0},
		{"forbidden", 403, failed, alert.ReasonChat, 0},
		{"moved", 400, `{"ok":false,"parameters":{"migrate_to_chat_id":-1002}}`, alert.ReasonChatMoved, 0},
		{"rate limited", 429, `{"ok":false,"parameters":{"retry_after":7}}`, alert.ReasonRateLimited, 7 * time.Second},
		{"rate limited without a time", 429, "slow down", alert.ReasonRateLimited, 0},
		{"huge retry time", 429, `{"ok":false,"parameters":{"retry_after":9223372036854775807}}`, alert.ReasonRateLimited, 24 * time.Hour},
		{"server error", 502, "<html>", alert.ReasonServer, 0},
		{"other client error", 405, failed, alert.ReasonBadResponse, 0},
		{"not json", 200, "<html>", alert.ReasonBadResponse, 0},
		{"not ok", 200, failed, alert.ReasonBadResponse, 0},
		{"too large", 200, `{"ok":true,"result":"` + strings.Repeat("a", maxResponseSize) + `"}`, alert.ReasonBadResponse, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer srv.Close()
			err := client(srv.URL).Send(t.Context(), "x")
			check(t, err, tt.reason)
			var failure *alert.SendError
			if !errors.As(err, &failure) || failure.RetryAfter != tt.after || failure.Status != tt.status {
				t.Errorf("failure = %+v", failure)
			}
		})
	}
}

func TestTelegramDoesNotFollowRedirects(t *testing.T) {
	var reached atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	defer other.Close()
	for _, status := range []int{301, 302, 307, 308} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", other.URL)
			w.WriteHeader(status)
		}))
		check(t, client(srv.URL).Send(t.Context(), "x"), alert.ReasonBadResponse)
		srv.Close()
	}
	if reached.Load() != 0 {
		t.Errorf("%d requests followed the redirect", reached.Load())
	}
}

func TestTelegramConnectionFailures(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	check(t, client(closed.URL).Send(t.Context(), "x"), alert.ReasonNetwork)

	cut := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	defer cut.Close()
	check(t, client(cut.URL).Send(t.Context(), "x"), alert.ReasonNetwork)

	secure := httptest.NewUnstartedServer(http.NotFoundHandler())
	secure.Config.ErrorLog = log.New(io.Discard, "", 0)
	secure.StartTLS()
	defer secure.Close()
	check(t, client(secure.URL).Send(t.Context(), "x"), alert.ReasonTLS) // 믿지 않는 인증서
	check(t, client(strings.Replace(cut.URL, "http:", "https:", 1)).Send(t.Context(), "x"), alert.ReasonTLS)

	noName := client("http://127.0.0.1:1")
	noName.client.Transport = failingTransport{&net.DNSError{Err: "no such host", Name: "example.invalid"}}
	check(t, noName.Send(t.Context(), "x"), alert.ReasonDNS)
	check(t, client("http://[bad").Send(t.Context(), "x"), alert.ReasonNetwork)
}

func TestTelegramTimeout(t *testing.T) {
	release := make(chan struct{})
	slowHeaders := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer slowHeaders.Close()
	slowBody := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ok":`)
		_ = http.NewResponseController(w).Flush()
		<-release
	}))
	defer slowBody.Close()
	defer close(release)
	for _, url := range []string{slowHeaders.URL, slowBody.URL} {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		check(t, client(url).Send(ctx, "x"), alert.ReasonTimeout)
		cancel()
	}
}

type failingTransport struct{ err error }

func (f failingTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, f.err }

type hangingTransport struct{}

func (hangingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func TestTelegramLimitsEachRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tg := client("http://127.0.0.1:1")
		tg.client.Transport = hangingTransport{}
		began := time.Now()
		check(t, tg.Send(t.Context(), "x"), alert.ReasonTimeout)
		if took := time.Since(began); took != 10*time.Second {
			t.Errorf("gave up after %s", took)
		}
	})
}

func TestTelegramUsesHTTP1(t *testing.T) {
	var proto atomic.Value
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proto.Store(r.Proto)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	tg := client(srv.URL)
	transport, ok := tg.client.Transport.(*http.Transport)
	trusted, okTrusted := srv.Client().Transport.(*http.Transport)
	if !ok || !okTrusted {
		t.Fatal("unexpected transport")
	}
	transport.TLSClientConfig = trusted.TLSClientConfig.Clone()
	transport.TLSClientConfig.NextProtos = nil
	transport.ForceAttemptHTTP2 = true // TLS 설정을 넣으면 꺼지는 HTTP/2를 다시 허용해, Protocols만 막게 한다
	if err := tg.Send(t.Context(), "x"); err != nil {
		t.Fatal(err)
	}
	if proto.Load() != "HTTP/1.1" {
		t.Errorf("used %v", proto.Load())
	}
}
