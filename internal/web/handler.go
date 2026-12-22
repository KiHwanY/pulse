// Package web은 대시보드의 HTTP 서버, 핸들러, templ 컴포넌트를 담는다.
package web

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/a-h/templ"

	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/storage"
)

// Store는 조회 API가 쓰는 저장소 기능이다.
type Store interface {
	Range(ctx context.Context, q storage.Query) ([]storage.Point, error)
	Series(ctx context.Context, host string) ([]storage.SeriesKey, error)
}

// StatusData는 수집과 저장의 현재 상태다.
type StatusData struct {
	Collectors []collector.ProbeStatus
	Storage    storage.WriterStatus
}

// Deps는 핸들러가 쓰는 의존성이다. 모든 항목이 필수다.
type Deps struct {
	Logger   *slog.Logger
	Static   fs.FS            // /static/ 으로 제공할 파일
	Location *time.Location   // 화면 표시 타임존
	Now      func() time.Time // 현재 시각
	Store    Store
	Status   func() StatusData
	Host     string        // 이 서버의 호스트 이름. 조회의 기본값
	Interval time.Duration // 수집 주기
}

type handler struct {
	Deps
	startedAt time.Time
	queries   chan struct{} // 동시 조회 수를 제한한다
}

// NewHandler는 모든 경로를 등록한 핸들러를 만든다. 가동 시간은 이 호출
// 시점부터 센다.
func NewHandler(d Deps) (http.Handler, error) {
	if d.Logger == nil || d.Static == nil || d.Location == nil || d.Now == nil ||
		d.Store == nil || d.Status == nil || d.Host == "" || d.Interval <= 0 {
		return nil, errors.New("web: all dependencies are required")
	}
	h := &handler{Deps: d, startedAt: d.Now(), queries: make(chan struct{}, maxConcurrentQueries)}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", h.healthz)
	mux.HandleFunc("GET /{$}", h.index)
	mux.HandleFunc("GET /fragments/status", h.statusFragment)
	mux.HandleFunc("GET /api/v1/query", h.limitQueries(h.apiQuery))
	mux.HandleFunc("GET /api/v1/series", h.limitQueries(h.apiSeries))
	mux.HandleFunc("GET /api/v1/status", h.apiStatus)
	mux.Handle("GET /static/", http.StripPrefix("/static/", withoutListing(http.FileServerFS(d.Static))))
	return securityHeaders(requireLocalHost(mux)), nil
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

// withoutListing은 폴더 요청에 파일 목록 대신 404를 돌려준다.
func withoutListing(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "" || strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *handler) healthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	h.write(w, r, []byte(`{"status":"ok"}`))
}

func (h *handler) index(w http.ResponseWriter, r *http.Request) {
	h.render(w, r, indexPage(h.status())) //nolint:contextcheck // templ 컴포넌트는 ctx를 Render에서 받는다
}

func (h *handler) statusFragment(w http.ResponseWriter, r *http.Request) {
	h.render(w, r, statusView(h.status()))
}

// statusData는 상태 영역에 표시할 값이다.
type statusData struct {
	Time   string
	Uptime string
}

func (h *handler) status() statusData {
	now := h.Now()
	return statusData{
		Time:   now.In(h.Location).Format("2006-01-02 15:04:05 MST"),
		Uptime: now.Sub(h.startedAt).Truncate(time.Second).String(),
	}
}

// render는 버퍼에 먼저 그린다. 중간에 실패해도 반쪽짜리 화면 대신 500을
// 돌려주기 위해서다.
func (h *handler) render(w http.ResponseWriter, r *http.Request, c templ.Component) {
	var buf bytes.Buffer
	if err := c.Render(r.Context(), &buf); err != nil {
		h.Logger.ErrorContext(r.Context(), "render page", slog.String("path", r.URL.Path), slog.Any("error", err))
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	h.write(w, r, buf.Bytes())
}

func (h *handler) write(w http.ResponseWriter, r *http.Request, body []byte) {
	if _, err := w.Write(body); err != nil {
		// 대부분 클라이언트가 먼저 연결을 끊은 경우다.
		h.Logger.DebugContext(r.Context(), "write response", slog.String("path", r.URL.Path), slog.Any("error", err))
	}
}
