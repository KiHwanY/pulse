package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/hosts"
	"github.com/KiHwanY/pulse/internal/storage"
)

type fakeStore struct {
	points []storage.Point
	series []storage.SeriesKey
	err    error
	wait   func(context.Context)
	query  storage.Query
	host   string
}

func (f *fakeStore) Range(ctx context.Context, q storage.Query) ([]storage.Point, error) {
	if f.wait != nil {
		f.wait(ctx)
	} else {
		f.query = q
	}
	return f.points, f.err
}

func (f *fakeStore) Series(_ context.Context, host string) ([]storage.SeriesKey, error) {
	f.host = host
	return f.series, f.err
}

func apiNow() time.Time { return time.Date(2026, 1, 10, 5, 0, 30, 5e8, time.UTC) }

func apiHandler(t *testing.T, store *fakeStore) http.Handler {
	t.Helper()
	d := testDeps(t)
	d.Now = apiNow
	d.Store = store
	h, err := NewHandler(d)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestQueryFillsGapsWithNull(t *testing.T) {
	start := time.Date(2026, 1, 10, 5, 0, 0, 0, time.UTC)
	store := &fakeStore{points: []storage.Point{
		{At: start, Avg: 12.5, Min: 12, Max: 13, Count: 2},
		{At: start.Add(20 * time.Second), Avg: 0, Min: 0, Max: 0, Count: 1},
	}}
	res, body := serveRequest(t, apiHandler(t, store), "GET",
		"/api/v1/query?metric=cpu.usage_percent&from=2026-01-10T14:00:00%2B09:00&to=2026-01-10T05:00:30Z")
	want := `{"host":"web-1","metric":"cpu.usage_percent","label":"","unit":"percent",` +
		`"from":"2026-01-10T05:00:00Z","to":"2026-01-10T05:00:30Z","step_seconds":10,` +
		`"t":[1768021200,1768021210,1768021220],"avg":[12.5,null,0],"min":[12,null,0],"max":[13,null,0]}`
	if res.Code != 200 || body != want {
		t.Errorf("status %d\n got %s\nwant %s", res.Code, body, want)
	}
	if res.Header().Get("Content-Type") != "application/json" || res.Header().Get("Cache-Control") != "no-store" ||
		res.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("headers = %v", res.Header())
	}
}

func TestQueryDefaultsAndAutoStep(t *testing.T) {
	now := apiNow().Truncate(time.Second)
	tests := []struct {
		name, params string
		from, to     time.Time
		step         time.Duration
	}{
		{"default hour", "", now.Add(-time.Hour), now, 10 * time.Second},
		{"24 hours", "&from=2026-01-09T05:00:30Z", now.Add(-24 * time.Hour), now, 2 * time.Minute},
		{"7 days", "&from=2026-01-03T05:00:30Z", now.Add(-7 * 24 * time.Hour), now, 10 * time.Minute},
		{"7 days and the margin", "&from=2026-01-03T03:00:30Z", now.Add(-7*24*time.Hour - 2*time.Hour), now, 10 * time.Minute},
		{"raw is expired", "&from=2026-01-03T03:00:29Z", now.Add(-7*24*time.Hour - 2*time.Hour - time.Second), now, time.Hour},
		{"30 days", "&from=2025-12-11T05:00:30Z", now.Add(-30 * 24 * time.Hour), now, time.Hour},
		{"90 days", "&from=2025-10-12T05:00:30Z", now.Add(-90 * 24 * time.Hour), now, 2 * time.Hour},
		{"366 days", "&from=2025-01-09T05:00:30Z", now.Add(-366 * 24 * time.Hour), now, 12 * time.Hour},
		{"whole hours", "&step=5h", now.Add(-time.Hour), now, 5 * time.Hour},
		{"explicit step", "&step=1m", now.Add(-time.Hour), now, time.Minute},
		{"from follows to", "&to=2026-01-01T01:00:00Z", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC), time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{}
			res, body := serveRequest(t, apiHandler(t, store), "GET", "/api/v1/query?metric=disk.used_percent&label=/data&host=db"+tt.params)
			if res.Code != 200 {
				t.Fatalf("status %d: %s", res.Code, body)
			}
			want := storage.Query{Key: storage.SeriesKey{Host: "db", Metric: "disk.used_percent", Label: "/data"}, From: tt.from, To: tt.to, Step: tt.step}
			if store.query != want {
				t.Errorf("query = %+v, want %+v", store.query, want)
			}
		})
	}
}

func TestAutoStepStaysWithinLimits(t *testing.T) {
	to := apiNow()
	for _, interval := range []time.Duration{5, 6, 10, 12, 15, 20, 30, 60} {
		interval *= time.Second
		for hours := 1; hours <= 366*24; hours += 1 + hours/200 {
			from := to.Add(-time.Duration(hours) * time.Hour)
			step := autoStep(from, to, interval)
			if n := countPoints(from, to, step); step < interval || n > autoStepPoints {
				t.Fatalf("interval %s, %dh: step %s gives %d points", interval, hours, step, n)
			}
		}
	}
}

func TestAPIRejectsBadParameters(t *testing.T) {
	const secret = "SECRET-INPUT"
	tests := []struct {
		name, path, parameter string
	}{
		{"missing metric", "query", "metric"},
		{"bad from", "query?metric=m&from=" + secret, "from"},
		{"bad to", "query?metric=m&to=" + secret, "to"},
		{"from after to", "query?metric=m&from=2026-01-02T00:00:00Z&to=2026-01-01T00:00:00Z", "from"},
		{"from equals to", "query?metric=m&from=2026-01-01T00:00:00Z&to=2026-01-01T00:00:00Z", "from"},
		{"too long", "query?metric=m&from=2025-01-01T00:00:00Z&to=2026-01-02T00:00:01Z", "from"},
		{"step below interval", "query?metric=m&step=1s", "step"},
		{"step fraction", "query?metric=m&step=10500ms", "step"},
		{"step above a day", "query?metric=m&step=25h", "step"},
		{"step not whole hours", "query?metric=m&step=90m", "step"},
		{"step garbage", "query?metric=m&step=" + secret, "step"},
		{"too many points", "query?metric=m&from=2026-01-01T00:00:00Z&to=2026-01-08T00:00:00Z&step=10s", "step"},
		{"2001 points", "query?metric=m&from=2026-01-01T00:00:00Z&to=2026-01-02T09:21:00Z&step=1m", "step"},
		{"year before 1", "query?metric=m&to=0000-01-01T00:30:00Z", "to"},
		{"year after 9999 in UTC", "query?metric=m&from=9999-12-31T23:00:00-01:00&to=9999-12-31T23:30:00-01:00", "to"},
		{"unknown parameter", "query?metric=m&" + secret + "=1", ""},
		{"duplicate", "query?metric=m&metric=n", "metric"},
		{"malformed", "query?metric=%zz" + secret, ""},
		{"long label", "query?metric=m&label=" + strings.Repeat("a", 256), "label"},
		{"series unknown", "series?x=1", ""},
		{"status unknown", "status?x=" + secret, ""},
		{"hosts unknown", "hosts?x=" + secret, ""},
	}
	h := apiHandler(t, &fakeStore{})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, body := serveRequest(t, h, "GET", "/api/v1/"+tt.path)
			var got errorBody
			if err := json.Unmarshal([]byte(body), &got); err != nil {
				t.Fatalf("body %q: %v", body, err)
			}
			if res.Code != 400 || got.Error.Code != "invalid_parameter" || got.Error.Parameter != tt.parameter || got.Error.Message == "" {
				t.Errorf("status %d, body %s", res.Code, body)
			}
			if strings.Contains(body, secret) {
				t.Errorf("response echoes the input: %s", body)
			}
		})
	}
}

func TestQueryAllows2000Points(t *testing.T) {
	res, body := serveRequest(t, apiHandler(t, &fakeStore{}), "GET",
		"/api/v1/query?metric=m&from=2026-01-01T00:00:00Z&to=2026-01-02T09:20:00Z&step=1m")
	var got struct{ T []int64 }
	if err := json.Unmarshal([]byte(body), &got); err != nil || res.Code != 200 || len(got.T) != maxQueryPoints {
		t.Errorf("status %d, %d points, %v", res.Code, len(got.T), err)
	}
}

func TestAPIErrorCodes(t *testing.T) {
	tests := []struct {
		err    error
		status int
		code   string
	}{
		{storage.ErrSeriesNotFound, 404, "series_not_found"},
		{context.DeadlineExceeded, 504, "query_timeout"},
		{errors.New("secret detail"), 500, "internal"},
	}
	for _, tt := range tests {
		res, body := serveRequest(t, apiHandler(t, &fakeStore{err: tt.err}), "GET", "/api/v1/query?metric=m")
		if res.Code != tt.status || !strings.Contains(body, `"code":"`+tt.code+`"`) || strings.Contains(body, "secret") {
			t.Errorf("%v: status %d, body %s", tt.err, res.Code, body)
		}
	}
	res, _ := serveRequest(t, apiHandler(t, &fakeStore{}), "POST", "/api/v1/query?metric=m")
	if res.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: status %d", res.Code)
	}
}

func TestConcurrentQueriesAreLimited(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	h := apiHandler(t, &fakeStore{wait: func(context.Context) { entered <- struct{}{}; <-release }})
	done := make(chan int, maxConcurrentQueries)
	for range maxConcurrentQueries {
		go func() {
			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), "GET", "/api/v1/query?metric=m", nil)
			req.Host = "localhost"
			h.ServeHTTP(rec, req)
			done <- rec.Code
		}()
		<-entered
	}
	res, body := serveRequest(t, h, "GET", "/api/v1/series")
	if res.Code != 503 || res.Header().Get("Retry-After") != "1" || !strings.Contains(body, `"busy"`) {
		t.Errorf("status %d, body %s", res.Code, body)
	}
	if res, _ := serveRequest(t, h, "GET", "/api/v1/status"); res.Code != 200 {
		t.Errorf("status API is limited too: %d", res.Code)
	}
	close(release)
	for range maxConcurrentQueries {
		if code := <-done; code != 200 {
			t.Errorf("blocked query finished with %d", code)
		}
	}
	if res, _ := serveRequest(t, h, "GET", "/api/v1/series"); res.Code != 200 {
		t.Errorf("slots were not released: %d", res.Code)
	}
}

func TestSeriesAPI(t *testing.T) {
	store := &fakeStore{series: []storage.SeriesKey{{Host: "a", Metric: "mem.used_bytes"}, {Host: "a", Metric: "other", Label: "/x"}}}
	_, body := serveRequest(t, apiHandler(t, store), "GET", "/api/v1/series?host=a")
	want := `{"series":[{"host":"a","metric":"mem.used_bytes","label":"","unit":"bytes"},{"host":"a","metric":"other","label":"/x","unit":""}]}`
	if body != want || store.host != "a" {
		t.Errorf("host %q, body %s", store.host, body)
	}
	if _, body := serveRequest(t, apiHandler(t, &fakeStore{}), "GET", "/api/v1/series"); body != `{"series":[]}` {
		t.Errorf("empty body = %s", body)
	}
}

func TestStatusAPI(t *testing.T) {
	d := testDeps(t)
	when := apiNow()
	d.Status = func() StatusData {
		return StatusData{
			Hosts: []hosts.Status{
				{Name: "web-1", Local: true, Interval: 10 * time.Second, State: storage.StateUp,
					Collectors: []collector.ProbeStatus{{Name: "disk:/b", State: storage.StateDown, LastAttempt: when, ConsecutiveFailures: 1, Reason: "stuck"}}},
				{Name: "web-2", Interval: time.Minute, State: storage.StateDown, LastSeen: when, Skew: -1600 * time.Millisecond, Conflict: true},
			},
			Storage: storage.WriterStatus{State: storage.StateUp, LastSuccess: when, Queued: 1, Dropped: 2, Stats: storage.Stats{FileBytes: 3, Series: 4}},
		}
	}
	h, err := NewHandler(d)
	if err != nil {
		t.Fatal(err)
	}
	_, body := serveRequest(t, h, "GET", "/api/v1/status")
	want := `{"host":"web-1","interval_seconds":10,"collectors":[{"name":"disk:/b","state":"down","last_attempt":"2026-01-10T05:00:30Z",` +
		`"last_success":null,"consecutive_failures":1,"reason":"stuck"}],"storage":{"state":"up","last_success":"2026-01-10T05:00:30Z",` +
		`"consecutive_failures":0,"reason":"","queued_batches":1,"dropped_batches":2,"file_bytes":3,"series":4}}`
	if body != want {
		t.Errorf("got  %s\nwant %s", body, want)
	}
	if _, body := serveRequest(t, h, "GET", "/api/v1/status?host=web-2"); !strings.HasPrefix(body, `{"host":"web-2","interval_seconds":60,"collectors":[],"storage":{"state":"up"`) {
		t.Errorf("web-2 = %s", body)
	}
	if res, body := serveRequest(t, h, "GET", "/api/v1/status?host=SECRET"); res.Code != 404 || !strings.Contains(body, "host_not_found") || strings.Contains(body, "SECRET") {
		t.Errorf("unknown host: %d %s", res.Code, body)
	}

	_, body = serveRequest(t, h, "GET", "/api/v1/hosts")
	want = `{"hosts":[{"name":"web-1","local":true,"state":"up","interval_seconds":10,"last_seen":null,"clock_skew_seconds":0,"name_conflict":false},` +
		`{"name":"web-2","local":false,"state":"down","interval_seconds":60,"last_seen":"2026-01-10T05:00:30Z","clock_skew_seconds":-2,"name_conflict":true}]}`
	if body != want {
		t.Errorf("got  %s\nwant %s", body, want)
	}
}

// 이 서버의 주기로 나누면 주기가 긴 호스트는 점 사이가 모두 비어 보인다.
func TestAPIQueryUsesTheHostsInterval(t *testing.T) {
	d := testDeps(t)
	store := &fakeStore{}
	d.Now, d.Store, d.Status = apiNow, store, hostsStatus // web-2의 주기는 60초다
	h, err := NewHandler(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		query  string
		status int
		step   time.Duration
	}{
		{"&host=web-2", 200, time.Minute}, {"&host=web-2&step=60s", 200, time.Minute}, {"&host=web-2&step=10s", 400, 0},
		{"", 200, 10 * time.Second}, {"&host=removed", 200, 10 * time.Second},
	} {
		store.query = storage.Query{}
		if res, body := serveRequest(t, h, "GET", "/api/v1/query?metric=mem.used_percent"+tt.query); res.Code != tt.status || store.query.Step != tt.step {
			t.Errorf("%s: status %d, step %s: %s", tt.query, res.Code, store.query.Step, body)
		}
	}
}

func TestHostHeaderIsChecked(t *testing.T) {
	h := apiHandler(t, &fakeStore{})
	for host, want := range map[string]int{
		"localhost": 200, "LOCALHOST:9999": 200, "127.0.0.1": 200, "127.1.2.3:80": 200, "[::1]": 200, "[::1]:8080": 200,
		"": 421, "evil.example": 421, "evil.example:8080": 421, "localhost.evil.example": 421, "192.168.0.1": 421,
		"0.0.0.0": 421, "[::]:80": 421, "localhost:1:2": 421,
	} {
		for _, path := range []string{"/", "/healthz", "/api/v1/status"} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), "GET", path, nil)
			req.Host = host
			h.ServeHTTP(rec, req)
			if rec.Code != want {
				t.Errorf("Host %q %s: status %d, want %d", host, path, rec.Code, want)
			}
			if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Errorf("Host %q %s: security headers missing", host, path)
			}
		}
	}
}

func TestParseParams(t *testing.T) {
	got, err := parseParams(url.Values{"a": {"1"}, "b": {""}}.Encode(), "a", "b", "c")
	if err != nil || !reflect.DeepEqual(got, map[string]string{"a": "1", "b": ""}) {
		t.Errorf("got %v, %v", got, err)
	}
}
