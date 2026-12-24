// Package ingest는 에이전트의 보고만 받는 HTTP 서버다. 외부에 열릴 수 있으므로
// 대시보드(web)를 import하지 않고 경로도 하나만 둔다.
package ingest

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KiHwanY/pulse/internal/hosts"
	"github.com/KiHwanY/pulse/internal/report"
	"github.com/KiHwanY/pulse/internal/setting"
)

const (
	maxConcurrent = 8
	maxPerHost    = 2  // 에이전트는 하나씩 보낸다. 끊긴 요청이 아직 남아 있을 때를 위해 하나 더 둔다
	burst         = 10 // 1초에 1회씩 채워지고 여기까지 모인다
	logEvery      = time.Minute

	busySeconds = 1 // 잠깐 바쁜 경우의 Retry-After
	fullSeconds = 5 // 저장이 밀린 경우의 Retry-After
)

// Options는 수신 핸들러의 설정이다. 모든 항목이 필수다.
type Options struct {
	Token  setting.Secret
	Hosts  *hosts.Registry
	Read   func() (wall time.Time, mono time.Duration)
	Logger *slog.Logger
}

type handler struct {
	Options
	token  [sha256.Size]byte
	slots  chan struct{} // 동시에 처리하는 보고 수를 제한한다
	limits limits

	badToken, notListed *throttle
}

// NewHandler는 보고를 받는 핸들러를 만든다.
func NewHandler(o Options) (http.Handler, error) {
	if !o.Token.IsSet() || o.Hosts == nil || o.Read == nil || o.Logger == nil {
		return nil, errors.New("ingest: all options are required")
	}
	h := &handler{
		Options:   o,
		token:     sha256.Sum256([]byte(o.Token.Reveal())),
		slots:     make(chan struct{}, maxConcurrent),
		limits:    limits{buckets: map[string]*bucket{}},
		badToken:  &throttle{read: o.Read},
		notListed: &throttle{read: o.Read},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+report.Path("{host}"), h.report)
	return mux, nil
}

// report는 값싼 확인부터 한다. 본문은 토큰, 목록, 빈도, 동시 처리 수를 모두
// 통과한 뒤에만 읽는다.
func (h *handler) report(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		if skipped, ok := h.badToken.allow(); ok {
			h.Logger.WarnContext(r.Context(), "report refused: wrong or missing agent token",
				slog.String("remote", remoteIP(r.RemoteAddr)), slog.Int("skipped", skipped))
		}
		w.Header().Set("WWW-Authenticate", "Bearer")
		h.refuse(w, r, http.StatusUnauthorized, "unauthorized", "a valid agent token is required")
		return
	}
	name := r.PathValue("host")
	if !h.Hosts.Allowed(name) {
		if setting.ValidateHostName(name) != nil {
			name = "(invalid name)"
		}
		if skipped, ok := h.notListed.allow(); ok {
			h.Logger.WarnContext(r.Context(), "report refused: host is not in ingest.hosts",
				slog.String("host", name), slog.String("remote", remoteIP(r.RemoteAddr)), slog.Int("skipped", skipped))
		}
		h.refuse(w, r, http.StatusForbidden, "host_not_allowed", "this host is not in the server's list")
		return
	}
	if _, mono := h.Read(); !h.limits.take(name, mono) {
		w.Header().Set("Retry-After", strconv.Itoa(busySeconds))
		h.refuse(w, r, http.StatusTooManyRequests, "too_many_reports", "reports are sent too often")
		return
	}
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		w.Header().Set("Retry-After", strconv.Itoa(busySeconds))
		h.refuse(w, r, http.StatusServiceUnavailable, "busy", "too many reports at once")
		return
	}
	if !h.limits.enter(name) {
		w.Header().Set("Retry-After", strconv.Itoa(busySeconds))
		h.refuse(w, r, http.StatusServiceUnavailable, "busy", "too many reports of this host at once")
		return
	}
	defer h.limits.leave(name)
	h.accept(w, r, name)
}

func (h *handler) accept(w http.ResponseWriter, r *http.Request, name string) {
	rep, err := report.Decode(http.MaxBytesReader(w, r.Body, report.MaxBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			h.refuse(w, r, http.StatusRequestEntityTooLarge, "too_large", "the report is too large")
			return
		}
		h.refuse(w, r, http.StatusBadRequest, "invalid_report", "the report is not valid")
		h.Logger.DebugContext(r.Context(), "invalid report", slog.String("host", name), slog.Any("error", err))
		return
	}

	result, err := h.Hosts.Accept(name, rep)
	switch {
	case err == nil:
		h.writeJSON(w, r, http.StatusOK, result)
	case errors.Is(err, hosts.ErrConflict):
		h.writeError(w, r, http.StatusConflict, "name_conflict", "another agent is using this host name")
	case errors.Is(err, hosts.ErrBusy):
		w.Header().Set("Retry-After", strconv.Itoa(fullSeconds))
		h.writeError(w, r, http.StatusServiceUnavailable, "busy", "the write queue is full")
	default:
		h.Logger.ErrorContext(r.Context(), "report failed", slog.String("host", name), slog.Any("error", err))
		h.writeError(w, r, http.StatusInternalServerError, "internal", "internal server error")
	}
}

// authorized는 양쪽의 해시를 비교해 토큰의 길이도 드러나지 않게 한다.
func (h *handler) authorized(r *http.Request) bool {
	given, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	sum := sha256.Sum256([]byte(given))
	return subtle.ConstantTimeCompare(sum[:], h.token[:]) == 1 && ok
}

// refuse는 본문을 다 읽지 않고 거부한다. 연결을 닫지 않으면 서버가 남은 본문을
// 읽어 버린다.
func (h *handler) refuse(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	w.Header().Set("Connection", "close")
	h.writeError(w, r, status, code, message)
}

func (h *handler) writeError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	h.writeJSON(w, r, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func (h *handler) writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		h.Logger.DebugContext(r.Context(), "write response", slog.Any("error", err))
	}
}

func remoteIP(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return "unknown"
	}
	return host
}

// limits는 호스트별 보고 빈도와 동시 처리 수를 제한한다. 허용한 이름만 들어오므로 커지지 않는다.
type limits struct {
	mu      sync.Mutex
	buckets map[string]*bucket
}

type bucket struct {
	tokens float64
	at     time.Duration
	active int
}

// enter는 take를 통과한 호스트의 자리를 잡는다. 본문을 천천히 보내는 호스트
// 하나가 다른 호스트의 자리까지 차지하지 못하게 한다.
func (l *limits) enter(name string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[name]
	if b.active >= maxPerHost {
		return false
	}
	b.active++
	return true
}

func (l *limits) leave(name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buckets[name].active--
}

func (l *limits) take(name string, mono time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[name]
	if b == nil {
		b = &bucket{tokens: burst, at: mono}
		l.buckets[name] = b
	}
	b.tokens = min(burst, b.tokens+(mono-b.at).Seconds())
	b.at = mono
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// throttle은 같은 로그를 1분에 한 줄로 줄인다.
type throttle struct {
	read func() (time.Time, time.Duration)

	mu      sync.Mutex
	started bool
	last    time.Duration
	skipped int
}

// allow가 true면 기록할 차례다. skipped는 그동안 줄인 횟수다.
func (t *throttle) allow() (skipped int, ok bool) {
	_, mono := t.read()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.started && mono-t.last < logEvery {
		t.skipped++
		return 0, false
	}
	skipped = t.skipped
	t.started, t.last, t.skipped = true, mono, 0
	return skipped, true
}
