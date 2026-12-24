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

	"github.com/KiHwanY/pulse/internal/alert"
	"github.com/KiHwanY/pulse/internal/hosts"
	"github.com/KiHwanY/pulse/internal/setting"
	"github.com/KiHwanY/pulse/internal/storage"
)

// Store는 조회 API가 쓰는 저장소 기능이다.
type Store interface {
	Range(ctx context.Context, q storage.Query) ([]storage.Point, error)
	Series(ctx context.Context, host string) ([]storage.SeriesKey, error)
}

// StatusData는 수집과 저장의 현재 상태다.
type StatusData struct {
	Hosts   []hosts.Status // 이 서버가 처음. 비어 있지 않고 목록은 바뀌지 않는다
	Storage storage.WriterStatus
	SavedAt map[string]time.Time // 호스트별 마지막 저장. 없으면 zero
	Alerts  alert.Status
}

// host는 이름이 비어 있으면 이 서버를, 목록에 없으면 에러를 반환한다.
func (d StatusData) host(name string) (hosts.Status, error) {
	if name == "" {
		return d.Hosts[0], nil
	}
	for _, h := range d.Hosts {
		if h.Name == name {
			return h, nil
		}
	}
	return hosts.Status{}, errHostNotFound
}

const healthPath = "/healthz" // 비밀번호 없이 연다. 외부 감시 도구가 쓴다

// Deps는 핸들러가 쓰는 의존성이다. Password와 AllowedHosts만 비워도 된다.
type Deps struct {
	Logger          *slog.Logger
	Static          fs.FS            // /static/ 으로 제공할 파일
	Location        *time.Location   // 화면 표시 타임존
	Now             func() time.Time // 현재 시각
	Store           Store
	Retention       time.Duration // 원본 보존 기간. 이보다 앞은 1시간 요약만 있다
	RollupRetention time.Duration // 요약 보존 기간. 이보다 긴 기간은 화면에 내놓지 않는다
	Status          func() StatusData
	Done            <-chan struct{} // 닫히면 실시간 연결을 끝낸다
	Password        setting.Secret  // 비어 있으면 인증하지 않는다. config가 외부 접속과의 조합을 막는다
	AllowedHosts    []string        // 루프백 외에 받을 Host 이름
	Read            func() (wall time.Time, mono time.Duration)
}

type handler struct {
	Deps
	startedAt time.Time
	queries   chan struct{} // 동시 조회 수를 제한한다
	streams   streamSlots
}

// NewHandler는 모든 경로를 등록한 핸들러를 만든다. 가동 시간은 이 호출
// 시점부터 센다.
func NewHandler(d Deps) (http.Handler, error) {
	if d.Logger == nil || d.Static == nil || d.Location == nil || d.Now == nil ||
		d.Store == nil || d.Status == nil || d.Done == nil || d.Read == nil || d.Retention <= 0 || d.RollupRetention <= 0 {
		return nil, errors.New("web: all dependencies are required")
	}
	h := &handler{
		Deps:      d,
		startedAt: d.Now(),
		queries:   make(chan struct{}, maxConcurrentQueries),
		streams:   streamSlots{held: map[client]int{}},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET "+healthPath, h.healthz)
	mux.HandleFunc("GET /{$}", h.index)
	mux.HandleFunc("GET /fragments/status", h.statusFragment)
	mux.HandleFunc("GET /events", h.events)
	mux.HandleFunc("GET /api/v1/query", h.limitQueries(h.apiQuery))
	mux.HandleFunc("GET /api/v1/series", h.limitQueries(h.apiSeries))
	mux.HandleFunc("GET /api/v1/status", h.apiStatus)
	mux.HandleFunc("GET /api/v1/containers", h.apiContainers)
	mux.HandleFunc("GET /api/v1/hosts", h.apiHosts)
	mux.Handle("GET /static/", http.StripPrefix("/static/", withoutListing(http.FileServerFS(d.Static))))
	var next http.Handler = mux
	if d.Password.IsSet() {
		next = h.requirePassword(mux)
	}
	return securityHeaders(requireKnownHost(d.AllowedHosts, next)), nil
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

func (h *handler) statusFragment(w http.ResponseWriter, r *http.Request) {
	data := h.Status()
	name, err := parseHost(r.URL.RawQuery, data)
	if err != nil {
		failPage(w, err)
		return
	}
	h.render(w, r, statusSection(h.statusView(data, name))) //nolint:contextcheck // templ 컴포넌트는 ctx를 Render에서 받는다
}

// parseHost는 host 파라미터 하나만 받아 목록에 있는 이름으로 바꾼다.
func parseHost(rawQuery string, data StatusData) (string, error) {
	params, err := parseParams(rawQuery, "host")
	if err != nil {
		return "", err
	}
	host, err := data.host(params["host"])
	return host.Name, err
}

// failPage는 화면 요청의 잘못된 파라미터를 알려준다. 입력한 값은 담지 않는다.
func failPage(w http.ResponseWriter, err error) {
	if errors.Is(err, errHostNotFound) {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	http.Error(w, "invalid parameter: "+err.Error(), http.StatusBadRequest)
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
