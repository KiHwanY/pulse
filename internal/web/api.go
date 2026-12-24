package web

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/storage"
)

const (
	maxConcurrentQueries = 4
	queryTimeout         = 5 * time.Second
	maxQueryPeriod       = 366 * 24 * time.Hour
	maxQueryPoints       = 2000
	autoStepPoints       = 1100
	maxStep              = 24 * time.Hour
	maxNameLength        = 255
	// 원본 보존 기간과 똑같은 기간의 화면이 요청하는 사이의 몇 초 때문에 1시간
	// 간격으로 바뀌지 않게 하는 여유다. 원본은 블록이 끝나야 지워진다.
	rawMargin = 2 * time.Hour
)

var errHostNotFound = errors.New("no such host")

// paramError는 잘못된 요청이다. 입력한 값은 담지 않는다.
type paramError struct{ parameter, message string }

func (e paramError) Error() string { return e.parameter + ": " + e.message }

type errorBody struct {
	Error struct {
		Code      string `json:"code"`
		Parameter string `json:"parameter,omitempty"`
		Message   string `json:"message"`
	} `json:"error"`
}

func (h *handler) writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		h.Logger.ErrorContext(r.Context(), "encode response", slog.String("path", r.URL.Path), slog.Any("error", err))
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	h.write(w, r, body)
}

func (h *handler) writeError(w http.ResponseWriter, r *http.Request, status int, code, parameter, message string) {
	var body errorBody
	body.Error.Code, body.Error.Parameter, body.Error.Message = code, parameter, message
	h.writeJSON(w, r, status, body)
}

// fail은 에러를 알맞은 상태 코드로 바꾼다. 내부 원인은 로그에만 남긴다.
func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	var bad paramError
	switch {
	case errors.As(err, &bad):
		h.writeError(w, r, http.StatusBadRequest, "invalid_parameter", bad.parameter, bad.message)
	case errors.Is(err, errHostNotFound):
		h.writeError(w, r, http.StatusNotFound, "host_not_found", "host", "no such host")
	case errors.Is(err, storage.ErrSeriesNotFound):
		h.writeError(w, r, http.StatusNotFound, "series_not_found", "", "no such series")
	case r.Context().Err() != nil:
		h.Logger.DebugContext(r.Context(), "client left before the response", slog.String("path", r.URL.Path))
	case errors.Is(err, context.DeadlineExceeded):
		h.writeError(w, r, http.StatusGatewayTimeout, "query_timeout", "", "query took too long")
	default:
		h.Logger.ErrorContext(r.Context(), "api request failed", slog.String("path", r.URL.Path), slog.Any("error", err))
		h.writeError(w, r, http.StatusInternalServerError, "internal", "", "internal server error")
	}
}

// limitQueries는 동시 조회 수와 조회 시간을 제한한다.
func (h *handler) limitQueries(next func(ctx context.Context, w http.ResponseWriter, r *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		select {
		case h.queries <- struct{}{}:
			defer func() { <-h.queries }()
		default:
			w.Header().Set("Retry-After", "1")
			h.writeError(w, r, http.StatusServiceUnavailable, "busy", "", "too many concurrent queries")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), queryTimeout)
		defer cancel()
		if err := next(ctx, w, r); err != nil {
			h.fail(w, r, err)
		}
	}
}

// parseParams는 허용한 파라미터만 한 번씩 받는다.
func parseParams(rawQuery string, allowed ...string) (map[string]string, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, paramError{"", "query string is malformed"}
	}
	params := map[string]string{}
	for name, list := range values {
		if !slices.Contains(allowed, name) {
			return nil, paramError{"", "unknown parameter; allowed parameters are listed in the API documentation"}
		}
		if len(list) != 1 {
			return nil, paramError{name, "must be given once"}
		}
		params[name] = list[0]
	}
	return params, nil
}

// parseQuery는 step을 그 호스트의 수집 주기에 맞춘다. 더 잘게 나누면 점 사이가
// 모두 비어 보인다. 목록에서 뺀 호스트의 지난 값도 조회할 수 있으며 이 서버의
// 주기를 쓴다.
func parseQuery(rawQuery string, now time.Time, data StatusData, retention time.Duration) (storage.Query, error) {
	params, err := parseParams(rawQuery, "metric", "label", "host", "from", "to", "step")
	if err != nil {
		return storage.Query{}, err
	}
	q := storage.Query{Key: storage.SeriesKey{Host: params["host"], Metric: params["metric"], Label: params["label"]}}
	if q.Key.Metric == "" {
		return q, paramError{"metric", "is required"}
	}
	if q.Key.Host == "" {
		q.Key.Host = data.Hosts[0].Name
	}
	interval := data.Hosts[0].Interval
	if host, err := data.host(q.Key.Host); err == nil {
		interval = host.Interval
	}
	for name, value := range map[string]string{"metric": q.Key.Metric, "label": q.Key.Label, "host": q.Key.Host} {
		if len(value) > maxNameLength {
			return q, paramError{name, "must be at most 255 bytes"}
		}
	}

	q.To = now.UTC().Truncate(time.Second)
	if q.To, err = parseTime(params, "to", q.To); err != nil {
		return q, err
	}
	if q.From, err = parseTime(params, "from", q.To.Add(-time.Hour)); err != nil {
		return q, err
	}
	if !q.From.Before(q.To) {
		return q, paramError{"from", "must be before to"}
	}
	if q.To.Sub(q.From) > maxQueryPeriod {
		return q, paramError{"from", "period must be at most 366 days"}
	}

	text, given := params["step"]
	if !given {
		smallest := interval
		if q.From.Before(now.Truncate(time.Second).Add(-retention - rawMargin)) {
			smallest = time.Hour // 앞부분은 원본이 지워져 1시간 요약만 있다
		}
		q.Step = autoStep(q.From, q.To, smallest)
		return q, nil
	}
	q.Step, err = time.ParseDuration(text)
	if err != nil || q.Step%time.Second != 0 || q.Step < interval || q.Step > maxStep {
		return q, paramError{"step", "must be whole seconds between the collection interval and 24h"}
	}
	if q.Step > time.Hour && q.Step%time.Hour != 0 {
		return q, paramError{"step", "must be whole hours above 1h"}
	}
	if countPoints(q.From, q.To, q.Step) > maxQueryPoints {
		return q, paramError{"step", "is too small for the period; at most 2000 points are returned"}
	}
	return q, nil
}

// parseTime은 초 단위로 내린 UTC 시각을 반환한다.
func parseTime(params map[string]string, name string, fallback time.Time) (time.Time, error) {
	text, given := params[name]
	if !given {
		return fallback, nil
	}
	t, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return time.Time{}, paramError{name, "must be an RFC 3339 time"}
	}
	t = t.UTC().Truncate(time.Second)
	// UTC로 바꾸면 응답에 쓸 수 없는 연도가 될 수 있다.
	if t.Year() < 1 || t.Year() > 9999 {
		return time.Time{}, paramError{name, "is out of range"}
	}
	return t, nil
}

// autoStep은 smallest 이상에서 점이 autoStepPoints개 이하가 되는 가장 작은
// 간격을 고른다.
func autoStep(from, to time.Time, smallest time.Duration) time.Duration {
	for _, step := range []time.Duration{
		smallest, 10 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute,
		5 * time.Minute, 10 * time.Minute, 15 * time.Minute, 30 * time.Minute,
		time.Hour, 2 * time.Hour, 3 * time.Hour, 6 * time.Hour, 12 * time.Hour,
	} {
		if step >= smallest && countPoints(from, to, step) <= autoStepPoints {
			return step
		}
	}
	return maxStep
}

// firstPoint는 from이 속한 구간의 시작이다. 구간은 Unix 시각의 배수다.
func firstPoint(from time.Time, step time.Duration) int64 {
	seconds := int64(step / time.Second)
	offset := from.Unix() % seconds
	if offset < 0 {
		offset += seconds
	}
	return from.Unix() - offset
}

func countPoints(from, to time.Time, step time.Duration) int64 {
	seconds := int64(step / time.Second)
	return (to.Unix() - firstPoint(from, step) + seconds - 1) / seconds
}

type queryResponse struct {
	Host   string     `json:"host"`
	Metric string     `json:"metric"`
	Label  string     `json:"label"`
	Unit   string     `json:"unit"`
	From   time.Time  `json:"from"`
	To     time.Time  `json:"to"`
	Step   int64      `json:"step_seconds"`
	T      []int64    `json:"t"`
	Avg    []*float64 `json:"avg"`
	Min    []*float64 `json:"min"`
	Max    []*float64 `json:"max"`
}

func (h *handler) apiQuery(ctx context.Context, w http.ResponseWriter, r *http.Request) error {
	q, err := parseQuery(r.URL.RawQuery, h.Now(), h.Status(), h.Retention)
	if err != nil {
		return err
	}
	points, err := h.Store.Range(ctx, q)
	if err != nil {
		return err
	}
	h.writeJSON(w, r, http.StatusOK, buildQueryResponse(q, points))
	return nil
}

// buildQueryResponse는 데이터가 없는 구간을 null로 채운다.
func buildQueryResponse(q storage.Query, points []storage.Point) queryResponse {
	unit, _ := collector.Unit(q.Key.Metric)
	n := countPoints(q.From, q.To, q.Step)
	out := queryResponse{
		Host: q.Key.Host, Metric: q.Key.Metric, Label: q.Key.Label, Unit: unit,
		From: q.From, To: q.To, Step: int64(q.Step / time.Second),
		T: make([]int64, n), Avg: make([]*float64, n), Min: make([]*float64, n), Max: make([]*float64, n),
	}
	first := firstPoint(q.From, q.Step)
	for i := range out.T {
		out.T[i] = first + int64(i)*out.Step
	}
	for i := range points {
		p := &points[i]
		slot := (p.At.Unix() - first) / out.Step
		if slot >= 0 && slot < n {
			out.Avg[slot], out.Min[slot], out.Max[slot] = &p.Avg, &p.Min, &p.Max
		}
	}
	return out
}

type seriesItem struct {
	Host   string `json:"host"`
	Metric string `json:"metric"`
	Label  string `json:"label"`
	Unit   string `json:"unit"`
}

func (h *handler) apiSeries(ctx context.Context, w http.ResponseWriter, r *http.Request) error {
	params, err := parseParams(r.URL.RawQuery, "host")
	if err != nil {
		return err
	}
	keys, err := h.Store.Series(ctx, params["host"])
	if err != nil {
		return err
	}
	items := make([]seriesItem, 0, len(keys))
	for _, k := range keys {
		unit, _ := collector.Unit(k.Metric)
		items = append(items, seriesItem{k.Host, k.Metric, k.Label, unit})
	}
	h.writeJSON(w, r, http.StatusOK, map[string]any{"series": items})
	return nil
}

type statusResponse struct {
	Host       string          `json:"host"`
	Interval   int64           `json:"interval_seconds"`
	Collectors []collectorItem `json:"collectors"`
	Storage    storageItem     `json:"storage"`
}

type collectorItem struct {
	Name        string        `json:"name"`
	State       storage.State `json:"state"`
	LastAttempt *time.Time    `json:"last_attempt"`
	LastSuccess *time.Time    `json:"last_success"`
	Failures    int           `json:"consecutive_failures"`
	Reason      string        `json:"reason"`
}

func newCollectorItem(c collector.ProbeStatus) collectorItem {
	return collectorItem{c.Name, c.State, optionalTime(c.LastAttempt), optionalTime(c.LastSuccess), c.ConsecutiveFailures, c.Reason}
}

type storageItem struct {
	State       storage.State `json:"state"`
	LastSuccess *time.Time    `json:"last_success"`
	Failures    int           `json:"consecutive_failures"`
	Reason      string        `json:"reason"`
	Queued      int           `json:"queued_batches"`
	Dropped     int           `json:"dropped_batches"`
	FileBytes   int64         `json:"file_bytes"`
	Series      int           `json:"series"`
}

func (h *handler) apiStatus(w http.ResponseWriter, r *http.Request) {
	data := h.Status()
	name, err := parseHost(r.URL.RawQuery, data)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	host, err := data.host(name)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	s := data.Storage
	out := statusResponse{
		Host: host.Name, Interval: int64(host.Interval / time.Second), Collectors: make([]collectorItem, 0, len(host.Collectors)),
		Storage: storageItem{
			State: s.State, LastSuccess: optionalTime(s.LastSuccess), Failures: s.ConsecutiveFailures, Reason: s.Reason,
			Queued: s.Queued, Dropped: s.Dropped, FileBytes: s.Stats.FileBytes, Series: s.Stats.Series,
		},
	}
	for _, c := range host.Collectors {
		out.Collectors = append(out.Collectors, newCollectorItem(c))
	}
	h.writeJSON(w, r, http.StatusOK, out)
}

type hostItem struct {
	Name     string        `json:"name"`
	Local    bool          `json:"local"`
	State    storage.State `json:"state"`
	Interval int64         `json:"interval_seconds"`
	LastSeen *time.Time    `json:"last_seen"` // 이 서버는 보고를 받지 않으므로 null
	Skew     int64         `json:"clock_skew_seconds"`
	Conflict bool          `json:"name_conflict"`
}

func (h *handler) apiHosts(w http.ResponseWriter, r *http.Request) {
	if _, err := parseParams(r.URL.RawQuery); err != nil {
		h.fail(w, r, err)
		return
	}
	data := h.Status()
	items := make([]hostItem, 0, len(data.Hosts))
	for _, s := range data.Hosts {
		items = append(items, hostItem{
			s.Name, s.Local, s.State, int64(s.Interval / time.Second), optionalTime(s.LastSeen),
			int64(s.Skew.Round(time.Second) / time.Second), s.Conflict,
		})
	}
	h.writeJSON(w, r, http.StatusOK, map[string]any{"hosts": items})
}

// optionalTime은 zero 시각을 null로 바꾸고, 나머지는 초 단위로 내린다.
func optionalTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC().Truncate(time.Second)
	return &t
}
