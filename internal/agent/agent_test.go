package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/metric"
	"github.com/KiHwanY/pulse/internal/report"
	"github.com/KiHwanY/pulse/internal/setting"
)

const testToken = "test-agent-token-0123456789abcdef"

func envFrom(values map[string]string) setting.LookupEnv {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}

func TestLoadConfig(t *testing.T) {
	valid := map[string]string{envServerURL: "https://pulse.example.com", setting.EnvAgentToken: testToken, setting.EnvHostName: "web-1"}
	cfg, err := LoadConfig(envFrom(valid))
	if err != nil || cfg.Interval != 10*time.Second || cfg.Host != "web-1" || cfg.Log != (setting.Log{Level: "info", Format: "text"}) {
		t.Fatalf("config = %+v, %v", cfg, err)
	}
	out, err := json.Marshal(cfg)
	if err != nil || strings.Contains(string(out), testToken) || !strings.Contains(string(out), "[REDACTED]") || !strings.Contains(string(out), `"10s"`) {
		t.Errorf("printed %s, %v", out, err)
	}

	const secret = "SECRET-INPUT"
	for key, values := range map[string][]string{
		envServerURL: {
			"", secret, "http://192.0.2.1:1", "http://localhost:1", "http://127.0.0.1", "http://127.0.0.1:1/", "https://", "https://a/", "https://a/x",
			"https://a?x=1", "https://a#x", "https://u:p@a", "https://a:", "https://a:0", "https://a:99999", "HTTPS://a", "ftp://a", "https://a b",
		},
		setting.EnvAgentToken:      {"", strings.Repeat("a", 31), strings.Repeat("a", 257), testToken + "\n", testToken + " x"},
		setting.EnvHostName:        {secret + "/x"},
		setting.EnvCollectInterval: {"7s", secret},
		setting.EnvDockerSocket:    {secret, "unix:///" + secret, "tcp://127.0.0.1:2375", "/" + strings.Repeat("a", 103)},
		setting.EnvLogLevel:        {secret},
		setting.EnvLogFormat:       {secret},
	} {
		for _, value := range values {
			env := map[string]string{}
			for k, v := range valid {
				env[k] = v
			}
			env[key] = value
			if _, err := LoadConfig(envFrom(env)); err == nil || !strings.Contains(err.Error(), key) || strings.Contains(err.Error(), secret) {
				t.Errorf("%s=%q: error = %v", key, value, err)
			}
		}
	}
	for _, value := range []string{"https://a:8443", "https://192.0.2.1", "https://[2001:db8::1]:8443", "https://[2001:db8::1]", "http://127.0.0.1:8081", "http://[::1]:8081"} {
		if !validServerURL(value) {
			t.Errorf("%s is refused", value)
		}
	}
}

// fakeServer는 받은 보고를 기억하고 정해진 순서로 답한다.
type fakeServer struct {
	start time.Time

	mu      sync.Mutex
	reports []report.Report
	at      []time.Duration
	reply   func(n int) (status int, retryAfter, body string) // nil이면 모두 받는다. status 0은 연결 실패
}

func (f *fakeServer) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Authorization") != "Bearer "+testToken || r.URL.String() != "https://pulse.example.com/ingest/v1/hosts/web-1/report" {
		return nil, fmt.Errorf("unexpected request %s", r.URL)
	}
	rep, err := report.Decode(r.Body)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	n := len(f.reports)
	f.reports = append(f.reports, rep)
	f.at = append(f.at, time.Since(f.start))
	status, retryAfter, body := http.StatusOK, "", fmt.Sprintf(`{"accepted":%d,"rejected":0,"reason":""}`, len(rep.Batches))
	if f.reply != nil {
		if s, after, b := f.reply(n); s != http.StatusOK || b != "" {
			status, retryAfter, body = s, after, b
		}
	}
	if status == 0 {
		return nil, errors.New("connection refused with " + testToken)
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": {retryAfter}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

type fixture struct {
	*sender
	server *fakeServer
	log    *strings.Builder
}

func newFixture(reply func(n int) (int, string, string)) *fixture {
	start := time.Now()
	f := &fixture{server: &fakeServer{start: start, reply: reply}, log: &strings.Builder{}}
	logger := slog.New(slog.NewTextHandler(f.log, nil))
	buf := newBuffer(func() time.Duration { return time.Since(start) }, logger)
	f.sender = newSender(Config{ServerURL: "https://pulse.example.com", Token: setting.NewSecret(testToken), Host: "web-1", Interval: 10 * time.Second},
		buf, func() ([]collector.ProbeStatus, metric.Containers) {
			return []collector.ProbeStatus{{Name: "cpu", State: metric.StateUp}}, metric.Containers{}
		}, logger)
	f.client = &http.Client{Transport: f.server}
	f.random = func() float64 { return 1 } // 대기 시간이 정확히 두 배씩 늘어난다
	return f
}

// start는 전송을 시작하고, 멈춘 뒤 돌아오는 함수를 반환한다.
func (f *fixture) start(t *testing.T) (stop func()) {
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); f.run(ctx) }()
	return func() { cancel(); <-done }
}

func (f *fixture) collect(n int) {
	for range n {
		f.buffer.Enqueue(metric.Batch{Host: "web-1", At: time.Now(), Samples: []metric.Sample{{Metric: collector.MetricCPUUsage, Value: 1}}})
		synctest.Wait()
		time.Sleep(10 * time.Second)
	}
}

func seconds(at []time.Duration) (out []float64) {
	for _, d := range at {
		out = append(out, d.Seconds())
	}
	return out
}

func TestSenderSendsEveryBatchAndHeartbeats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(nil)
		stop := f.start(t)
		f.collect(3)
		time.Sleep(40 * time.Second)
		stop()
		// 새 배치가 없으면 15초마다 빈 보고를 보낸다.
		if want := []float64{0, 10, 20, 35, 50, 65}; !slices.Equal(seconds(f.server.at), want) {
			t.Errorf("sent at %v, want %v", seconds(f.server.at), want)
		}
		for i, r := range f.server.reports {
			if want := 1; i >= 3 && len(r.Batches) != 0 || i < 3 && len(r.Batches) != want || len(r.Collectors) != 1 || r.Instance != f.instance {
				t.Errorf("report %d = %+v", i, r)
			}
		}
		if f.log.Len() != 0 {
			t.Errorf("log = %s", f.log)
		}
	})
}

func TestSenderBacksOffAndDrainsNewestFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(nil)
		up := false
		f.server.reply = func(int) (int, string, string) {
			if up {
				return http.StatusOK, "", ""
			}
			return 0, "", ""
		}
		stop := f.start(t)
		f.collect(50)
		if want := []float64{0, 1, 3, 7, 15, 31, 63, 123, 183}; !slices.Equal(seconds(f.server.at[:9]), want) {
			t.Errorf("retries at %v, want %v", seconds(f.server.at[:9]), want)
		}
		f.server.mu.Lock()
		up = true
		failed := len(f.server.reports)
		f.server.mu.Unlock()
		time.Sleep(time.Minute)
		stop()

		got := f.server.reports[failed:]
		if len(got) < 2 || len(got[0].Batches) != 30 || len(got[1].Batches) != 20 || f.server.at[failed+1]-f.server.at[failed] != drainDelay {
			t.Fatalf("%d reports after recovery", len(got))
		}
		newest := got[0].Batches[0].At
		for i, b := range slices.Concat(got[0].Batches, got[1].Batches) {
			if b.At != newest-int64(i)*10 {
				t.Fatalf("batch %d is from %d", i, b.At)
			}
		}
		if log := f.log.String(); strings.Count(log, "\n") != 2 || !strings.Contains(log, "reason=network") || !strings.Contains(log, "recovered") || strings.Contains(log, testToken) {
			t.Errorf("log = %s", log)
		}
	})
}

func TestSenderHandlesResponses(t *testing.T) {
	for _, tt := range []struct {
		status     int
		retryAfter string
		body       string
		reason     string
		wait       float64
		kept       bool
	}{
		{http.StatusUnauthorized, "", "", "auth", 60, true},
		{http.StatusForbidden, "", "", "not_listed", 60, true},
		{http.StatusConflict, "", "", "conflict", 60, true},
		{http.StatusBadRequest, "", "", "rejected", 1, false},
		{http.StatusRequestEntityTooLarge, "", "", "rejected", 1, false},
		{http.StatusTooManyRequests, "7", "", "busy", 7, true},
		{http.StatusServiceUnavailable, "0", "", "busy", 1, true},
		{http.StatusServiceUnavailable, "99999999", "", "busy", 300, true},
		{http.StatusServiceUnavailable, "", "", "busy", 1, true},
		{http.StatusMovedPermanently, "", "", "bad_response", 1, true},
		{http.StatusNotFound, "", "", "bad_response", 1, true},
		{http.StatusBadGateway, "", "SERVER-TEXT", "bad_response", 1, true},
		{http.StatusOK, "", "<html>SERVER-TEXT</html>", "bad_response", 1, true},
		{http.StatusOK, "", "{}", "bad_response", 1, true},
	} {
		synctest.Test(t, func(t *testing.T) {
			f := newFixture(func(n int) (int, string, string) {
				if n == 0 {
					return tt.status, tt.retryAfter, tt.body
				}
				return http.StatusOK, "", ""
			})
			stop := f.start(t)
			f.collect(1)
			time.Sleep(6 * time.Minute)
			stop()
			if got := f.server.at[1].Seconds(); got != tt.wait {
				t.Errorf("%d: retried after %vs, want %vs", tt.status, got, tt.wait)
			}
			if kept := len(f.server.reports[1].Batches) == 1; kept != tt.kept {
				t.Errorf("%d: batch kept = %v", tt.status, kept)
			}
			if log := f.log.String(); strings.Count(log, "\n") != 2 || !strings.Contains(log, "reason="+tt.reason+" ") || strings.Contains(log, "SERVER-TEXT") {
				t.Errorf("%d: log = %s", tt.status, log)
			}
		})
	}
}

func TestSenderWarnsOnceWhenSamplesAreDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(func(n int) (int, string, string) {
			if n < 5 {
				return http.StatusOK, "", `{"accepted":0,"rejected":1,"reason":"clock_skew"}`
			}
			return http.StatusOK, "", ""
		})
		stop := f.start(t)
		f.collect(8)
		stop()
		if log := f.log.String(); strings.Count(log, "\n") != 1 || !strings.Contains(log, "clock_skew") || !f.buffer.empty() || f.refusing != "" {
			t.Errorf("log = %s", log)
		}
	})
}

func TestSenderStopsDuringRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(nil)
		f.client = &http.Client{Transport: hangingTransport{}}
		stop := f.start(t)
		f.collect(2)
		began := time.Now()
		stop()
		if time.Since(began) != 0 {
			t.Errorf("stopping took %s", time.Since(began))
		}
		if log := f.log.String(); strings.Count(log, "reason=timeout") != 1 {
			t.Errorf("log = %s", log)
		}
	})
}

type hangingTransport struct{}

func (hangingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func TestSenderKeepsReportsUnderTheLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(nil)
		big := metric.Batch{At: time.Now()}
		for i := range 85 {
			big.Samples = append(big.Samples, metric.Sample{Metric: collector.MetricDiskPercent, Label: fmt.Sprintf("%0255d", i), Value: 1})
		}
		for range 30 {
			f.buffer.Enqueue(big)
		}
		stop := f.start(t)
		time.Sleep(20 * time.Second)
		stop()
		total := 0
		for _, r := range f.server.reports { // Decode가 크기를 이미 확인하지는 않으므로 다시 잰다
			body, err := json.Marshal(r)
			if err != nil || len(body) > report.MaxBody {
				t.Errorf("report is %d bytes, %v", len(body), err)
			}
			total += len(r.Batches)
		}
		if total != 30 {
			t.Errorf("%d batches arrived", total)
		}
	})
}

// containerBatch는 컨테이너 50개의 값을 호스트 지표 85개와 함께 담는다.
func containerBatch(at time.Time) metric.Batch {
	b := metric.Batch{At: at}
	for i := range 85 {
		b.Samples = append(b.Samples, metric.Sample{Metric: collector.MetricDiskPercent, Label: fmt.Sprintf("/mnt/volume-%02d", i), Value: 12.345678901234})
	}
	for i := range metric.MaxContainers {
		name := fmt.Sprintf("project-service-name-%02d", i)
		for _, m := range []string{
			collector.MetricContainerCPU, collector.MetricContainerMemUsed, collector.MetricContainerMemPercent,
			collector.MetricContainerNetReceive, collector.MetricContainerNetTransmit,
		} {
			b.Samples = append(b.Samples, metric.Sample{Metric: m, Label: name, Value: 12345.678901234})
		}
	}
	return b
}

func TestSenderSplitsContainerBacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(nil)
		var list metric.Containers
		for i := range metric.MaxContainers {
			list.List = append(list.List, metric.Container{Name: fmt.Sprintf("project-service-name-%02d", i), State: metric.ContainerRunning, Watched: true})
		}
		f.probes = func() ([]collector.ProbeStatus, metric.Containers) {
			return []collector.ProbeStatus{{Name: "cpu", State: metric.StateUp}, {Name: collector.ProbeDocker, State: metric.StateUp}}, list
		}
		for i := range bufferCapacity {
			f.buffer.Enqueue(containerBatch(time.Now().Add(-time.Duration(i) * 10 * time.Second)))
		}
		stop := f.start(t)
		time.Sleep(time.Minute)
		stop()
		total := 0
		for _, r := range f.server.reports {
			body, err := json.Marshal(r)
			if err != nil || len(body) > report.MaxBody {
				t.Errorf("report is %d bytes, %v", len(body), err)
			}
			total += len(r.Batches)
			if len(r.Containers().List) != metric.MaxContainers || len(r.Collectors) != 1 {
				t.Errorf("report has %d containers and %d collectors", len(r.Containers().List), len(r.Collectors))
			}
		}
		if total != bufferCapacity || !f.buffer.empty() {
			t.Errorf("%d batches arrived in %d reports", total, len(f.server.reports))
		}
	})
}

func TestBufferLimits(t *testing.T) {
	var now time.Duration
	var log strings.Builder
	b := newBuffer(func() time.Duration { return now }, slog.New(slog.NewTextHandler(&log, nil)))
	add := func(n int) {
		for range n {
			b.Enqueue(metric.Batch{At: time.Unix(int64(now/time.Second), 0)})
			now += 5 * time.Second
		}
	}
	add(bufferCapacity)
	if n := len(b.newest(1000)); n != bufferCapacity || log.Len() != 0 {
		t.Errorf("%d batches, log %s", n, log.String())
	}
	add(40)
	items := b.newest(1000)
	if len(items) != bufferCapacity || items[0].batch.At.Unix() != 399*5 || items[len(items)-1].batch.At.Unix() != 40*5 {
		t.Errorf("%d batches from %v to %v", len(items), items[0].batch.At.Unix(), items[len(items)-1].batch.At.Unix())
	}
	now += bufferAge - 5*time.Second
	if n := len(b.newest(1000)); n != 1 { // 마지막 배치가 정확히 1시간 됐다
		t.Errorf("%d batches after an hour", n)
	}
	b.remove(items[:1])
	if !b.empty() || strings.Count(log.String(), "\n") != 1 {
		t.Errorf("empty = %v, log = %s", b.empty(), log.String())
	}
}

func TestBufferMemory(t *testing.T) {
	b := newBuffer(func() time.Duration { return 0 }, slog.New(slog.DiscardHandler))
	heap := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	before := heap()
	for range bufferCapacity {
		b.Enqueue(containerBatch(time.Time{}))
	}
	used := int64(heap()) - int64(before) //nolint:gosec // 힙 크기는 int64를 넘지 않는다
	t.Logf("full buffer with 335 series uses %d KiB", used>>10)
	if used > 10<<20 || len(b.newest(1000)) != bufferCapacity {
		t.Errorf("full buffer uses %d bytes", used)
	}
}
