package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/metric"
)

// fakeDocker는 연결 없이 대답하는 전송 계층이다.
type fakeDocker struct {
	mu        sync.Mutex
	items     []item
	delay     map[string]time.Duration // ID별 stats의 응답 시간
	listDelay time.Duration
	broken    bool
	requests  []string
	active    int
	most      int
}

type item struct {
	ID, State, Status string
	Names             []string
	cpu               uint64
}

func id(n int) string { return fmt.Sprintf("%064x", n) }

func running(n int, name string) item {
	return item{ID: id(n), State: "running", Status: "Up 1 minute", Names: []string{"/" + name}, cpu: 1000}
}

func exited(n int, name string, code int) item {
	return item{ID: id(n), State: "exited", Status: fmt.Sprintf("Exited (%d) 1 minute ago", code), Names: []string{"/" + name}}
}

func (f *fakeDocker) set(items ...item) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items = slices.Clone(items)
}

func (f *fakeDocker) RoundTrip(r *http.Request) (*http.Response, error) {
	path := r.URL.Path
	f.mu.Lock()
	f.requests = append(f.requests, path)
	f.active++
	f.most = max(f.most, f.active)
	broken, delay := f.broken, time.Millisecond
	var answer any
	switch {
	case path == "/version":
		answer = map[string]string{"ApiVersion": "1.57", "MinAPIVersion": "1.40"}
	case strings.HasSuffix(path, "/containers/json"):
		answer, delay = slices.Clone(f.items), delay+f.listDelay
	default:
		key := strings.Split(path, "/")[3]
		delay += f.delay[key]
		for _, c := range f.items {
			if c.ID == key {
				// 호스트의 CPU 누적값은 시간에 비례한다.
				answer = map[string]any{
					"cpu_stats":    map[string]any{"cpu_usage": map[string]uint64{"total_usage": c.cpu}, "system_cpu_usage": time.Now().UnixNano()},
					"memory_stats": map[string]uint64{"usage": 100, "limit": 200},
				}
			}
		}
	}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.active--
		f.mu.Unlock()
	}()
	select {
	case <-time.After(delay):
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	status := http.StatusOK
	if answer == nil {
		status = http.StatusNotFound
	}
	if broken {
		status = http.StatusInternalServerError
	}
	body, err := json.Marshal(answer)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(body)), Request: r}, nil
}

const interval = 10 * time.Second

func newPoller(t *testing.T, transport http.RoundTripper) (*Poller, *bytes.Buffer) {
	t.Helper()
	began := time.Now()
	var logs bytes.Buffer
	p, err := New(Options{
		Socket: "/tmp/secret-path/docker.sock", Interval: interval, Logger: slog.New(slog.NewTextHandler(&logs, nil)),
		Read: func() collector.Reading { return collector.Reading{Wall: time.Now().Round(0), Mono: time.Since(began)} },
	})
	if err != nil {
		t.Fatal(err)
	}
	p.client.http.Transport = newReadOnly(transport)
	return p, &logs
}

// start는 가짜 시계로 Poller를 실행한다. synctest 안에서 부른다.
func start(t *testing.T, transport http.RoundTripper) (*Poller, *bytes.Buffer) {
	t.Helper()
	p, logs := newPoller(t, transport)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return p, logs
}

func names(c metric.Containers) string {
	var out []string
	for _, v := range c.List {
		out = append(out, v.Name)
	}
	return strings.Join(out, ",")
}

func TestPollerReadsBetweenCollections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeDocker{}
		f.set(running(1, "web"), exited(2, "old", 1), exited(3, "done", 0))
		p, _ := start(t, f)
		if s, c := p.Status(); s.State != metric.StateUnknown || len(c.List) != 0 || p.Take() != nil {
			t.Error("there is a result before the first read")
		}
		time.Sleep(interval) // synctest의 시계는 주기의 경계에서 시작한다
		s, c := p.Status()
		if s.State != metric.StateUp || s.LastSuccess.Second()%10 != 5 {
			t.Errorf("status = %+v, want up in the middle of the interval", s)
		}
		if names(c) != "old,web" || c.Stopped != 1 || c.List[0].Watched || !c.List[1].Watched {
			t.Errorf("containers = %+v", c)
		}
		if got := byMetric(p.Take()); len(got) != 2 || got[collector.MetricContainerMemPercent] != 50 {
			t.Errorf("first samples = %v, want memory only", got)
		}
		if p.Take() != nil {
			t.Error("the same samples were taken twice")
		}
		f.mu.Lock()
		f.items[0].cpu += uint64(interval) / 4
		f.mu.Unlock()
		time.Sleep(interval)
		if got := byMetric(p.Take()); got[collector.MetricContainerCPU] < 24.9 || got[collector.MetricContainerCPU] > 25.1 {
			t.Errorf("cpu = %v, want 25", got)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if n := len(f.requests); n != 5 { // 버전 1번, 목록과 stats 2번씩
			t.Errorf("%d requests, want 5: %v", n, f.requests)
		}
	})
}

func TestPollerWaitsForNewContainers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeDocker{}
		f.set(running(1, "web"))
		p, _ := start(t, f)
		time.Sleep(interval)
		f.set(running(2, "web"), running(3, "job")) // web은 다시 만들어졌다
		time.Sleep(interval)
		if _, c := p.Status(); names(c) != "" || c.Omitted != 0 {
			t.Errorf("new containers appeared at once: %+v", c)
		}
		f.set(running(2, "web"))
		time.Sleep(5 * interval)
		if _, c := p.Status(); names(c) != "" {
			t.Errorf("appeared after 50s: %+v", c)
		}
		time.Sleep(interval)
		if _, c := p.Status(); names(c) != "web" {
			t.Errorf("after a minute = %+v, want web", c)
		}
	})
}

func TestPollerLimitsContainers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeDocker{}
		items := []item{exited(1000, "aaa-old", 1)}
		for i := range 60 {
			items = append(items, running(i, fmt.Sprintf("c%02d", i)))
		}
		f.set(items...)
		p, logs := start(t, f)
		time.Sleep(3 * interval)
		_, c := p.Status()
		if len(c.List) != metric.MaxContainers || c.Omitted != 10 || c.Stopped != 1 || c.List[0].Name != "c00" || c.List[49].Name != "c49" {
			t.Errorf("%d containers (%s), %d omitted, %d stopped", len(c.List), names(c), c.Omitted, c.Stopped)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.most > maxParallel {
			t.Errorf("%d parallel requests", f.most)
		}
		if n := strings.Count(logs.String(), "too many containers"); n != 1 {
			t.Errorf("%d warnings, want 1", n)
		}
	})
}

func TestPollerSlowContainers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeDocker{delay: map[string]time.Duration{}}
		var items []item
		for i := range 10 {
			items = append(items, running(i, fmt.Sprintf("c%d", i)))
			if i < 5 {
				f.delay[id(i)] = time.Hour
			}
		}
		f.set(items...)
		p, _ := start(t, f)
		seen := map[string]bool{}
		for range 4 {
			time.Sleep(interval)
			for _, s := range p.Take() {
				seen[s.Label] = true
			}
		}
		// 느린 것이 앞을 모두 차지해도 나머지는 차례가 돌아온다.
		for i := 5; i < 10; i++ {
			if name := fmt.Sprintf("c%d", i); !seen[name] {
				t.Errorf("%s was never read", name)
			}
		}
		if s, _ := p.Status(); s.State != metric.StateUp {
			t.Errorf("status = %+v", s)
		}
	})
}

func TestPollerFailureAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeDocker{}
		f.set(running(1, "web"))
		p, logs := start(t, f)
		time.Sleep(interval)
		if s, c := p.Status(); s.State != metric.StateUp || names(c) != "web" {
			t.Fatalf("status = %+v, %+v", s, c)
		}
		f.mu.Lock()
		f.listDelay = time.Hour
		f.mu.Unlock()
		time.Sleep(interval)
		if s, c := p.Status(); s.State != metric.StateDown || s.Reason != reasonTimeout || len(c.List) != 0 || s.LastSuccess.IsZero() { // 옛 목록으로 알리지 않는다
			t.Errorf("status = %+v, %+v", s, c)
		}
		time.Sleep(20 * time.Minute)
		s, _ := p.Status()
		if s.ConsecutiveFailures < 11 || s.ConsecutiveFailures > 16 {
			t.Errorf("%d failures in 20 minutes, want backoff", s.ConsecutiveFailures)
		}
		f.mu.Lock()
		f.listDelay = 0
		f.mu.Unlock()
		time.Sleep(6 * time.Minute)
		if s, c := p.Status(); s.State != metric.StateUp || s.ConsecutiveFailures != 0 || names(c) != "web" {
			t.Errorf("status = %+v, %+v", s, c)
		}
		if n := strings.Count(logs.String(), "\n"); n != 2 || strings.Contains(logs.String(), "secret-path") {
			t.Errorf("logs = %s, want two lines without the path", logs)
		}
	})
}

// 목록을 읽은 뒤 꺼진 컨테이너 때문에 수집 실패가 되지 않는다.
func TestPollerContainerGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, _ := start(t, roundTrip(func(r *http.Request) (*http.Response, error) {
			status, body := http.StatusOK, `{"ApiVersion":"1.57"}`
			switch {
			case strings.HasSuffix(r.URL.Path, "/json"):
				body = `[{"Id":"` + idA + `","Names":["/web"],"State":"running"},{"Id":"` + idB[1:] + `","Names":["/bad-id"],"State":"running"}]`
			case strings.HasSuffix(r.URL.Path, "/stats"):
				status = http.StatusNotFound
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		}))
		time.Sleep(interval)
		if s, c := p.Status(); s.State != metric.StateUp || names(c) != "web" || p.Take() != nil {
			t.Errorf("status = %+v, %+v", s, c)
		}
	})
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPollerDropsStaleSamples(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeDocker{}
		f.set(running(1, "web"))
		p, _ := start(t, f)
		time.Sleep(interval)
		f.mu.Lock()
		f.broken = true
		f.mu.Unlock()
		time.Sleep(3 * interval)
		if got := p.Take(); got != nil {
			t.Errorf("stale samples = %v", got)
		}
	})
}

func TestPollerLooping(t *testing.T) {
	const minute = time.Minute
	see := func(states ...string) func(*tracked) {
		return func(t *tracked) {
			for i, s := range states {
				t.see(s, time.Duration(i)*minute)
			}
		}
	}
	for name, tt := range map[string]struct {
		play func(*tracked)
		now  time.Duration
		want bool
	}{
		"steady":              {see("running", "running", "running", "running"), 4 * minute, false},
		"twice":               {see("running", "restarting", "running", "restarting"), 4 * minute, false},
		"three times":         {see("restarting", "running", "restarting", "running", "restarting"), 5 * minute, true},
		"exit and back":       {see("exited", "running", "exited", "running", "exited", "running"), 6 * minute, true},
		"first at ten minute": {see("restarting", "restarting", "restarting"), 10 * minute, true},
		"past ten minutes":    {see("restarting", "restarting", "restarting"), 10*minute + time.Second, false},
		"one check": {func(t *tracked) {
			t.see("exited", 0)
			t.see("running", minute)
			t.restart(minute) // 같은 확인에서 CPU 누적값도 줄었다
			t.see("exited", 2*minute)
			t.see("running", 3*minute)
		}, 3 * minute, false},
	} {
		tr := &tracked{}
		tt.play(tr)
		if got := tr.looping(tt.now); got != tt.want {
			t.Errorf("%s: looping = %v, want %v", name, got, tt.want)
		}
	}
}

func TestPollerDetectsRestartByCPU(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeDocker{}
		p, _ := start(t, f)
		for i := range 4 {
			c := running(1, "web")
			c.cpu = uint64(1000 - 100*i)
			f.set(c)
			time.Sleep(interval)
			if _, list := p.Status(); list.List[0].Looping != (i == 3) {
				t.Errorf("read %d: looping = %v", i, list.List[0].Looping)
			}
		}
	})
}

// 취소하면 진행 중인 요청을 끊는다. 고루틴이 남으면 synctest가 실패한다.
// 재시작하는 순간에는 상태가 running이어도 stats가 비어 있을 수 있다.
func TestPollerDetectsRestartAfterEmptyStats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeDocker{}
		web := running(1, "web")
		p, _ := start(t, f)
		for i := range uint64(loopCount) {
			for _, cpu := range []uint64{1000 - i, 0} {
				web.cpu = cpu
				f.set(web)
				time.Sleep(interval)
			}
		}
		web.cpu = 500
		f.set(web)
		time.Sleep(interval)
		if _, c := p.Status(); len(c.List) != 1 || !c.List[0].Looping {
			t.Errorf("containers = %+v, want looping", c)
		}
	})
}

// 상한을 넘으면 이상이 생긴 것, 실행 중인 것, 예전부터 꺼져 있던 것 순서로
// 남긴다.
func TestPollerLimitOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeDocker{}
		sick := running(62, "z-sick")
		sick.Status = "Up 1 minute (unhealthy)"
		items := []item{running(60, "z-died"), exited(61, "a-old", 1), sick}
		for i := range metric.MaxContainers {
			items = append(items, running(i+1, fmt.Sprintf("m%02d", i)))
		}
		f.set(items...)
		p, _ := start(t, f)
		check := func(when string, omitted int, in, out []string) {
			t.Helper()
			time.Sleep(interval)
			_, c := p.Status()
			got := "," + names(c) + ","
			for _, name := range in {
				if !strings.Contains(got, ","+name+",") {
					t.Errorf("%s: %s is missing in %s", when, name, got)
				}
			}
			for _, name := range out {
				if strings.Contains(got, ","+name+",") {
					t.Errorf("%s: %s is in %s", when, name, got)
				}
			}
			if len(c.List) != metric.MaxContainers || c.Stopped != 1 || c.Omitted != omitted {
				t.Errorf("%s: %d containers, stopped %d, omitted %d", when, len(c.List), c.Stopped, c.Omitted)
			}
		}
		check("start", 2, []string{"z-sick", "m48"}, []string{"z-died", "a-old", "m49"})
		items[0] = exited(60, "z-died", 1)
		f.set(items...)
		check("died", 2, []string{"z-sick", "z-died", "m47"}, []string{"a-old", "m48"})

		// 다시 살아나도 10분 동안은 남아 복구를 알릴 수 있다.
		items[0] = running(60, "z-died")
		f.set(items...)
		time.Sleep(troubleMemory - interval)
		check("recovered ten minutes ago", 2, []string{"z-died"}, []string{"m48"})
		check("recovered longer ago", 2, []string{"m48"}, []string{"z-died"})
	})
}

// 이상이 있는 것은 늦게 생긴 것부터 25개까지만 먼저 남긴다.
func TestPollerLimitsTroubled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeDocker{}
		var items []item
		for i := range 30 {
			items = append(items, running(i+1, fmt.Sprintf("a%02d", i)))
		}
		for i := range 30 {
			items = append(items, running(i+101, fmt.Sprintf("m%02d", i)))
		}
		f.set(items...)
		p, _ := start(t, f)
		time.Sleep(interval)
		for _, i := range []int{29, 28} { // 이름과 반대 순서로 꺼진다
			items[i] = exited(i+1, items[i].Names[0][1:], 1)
			f.set(items...)
			time.Sleep(interval)
		}
		for i := range 28 {
			items[i] = exited(i+1, items[i].Names[0][1:], 1)
		}
		f.set(items...)
		time.Sleep(interval)
		_, c := p.Status()
		var want []string
		for i := range 25 {
			want = append(want, fmt.Sprintf("a%02d", i))
		}
		for i := range 25 {
			want = append(want, fmt.Sprintf("m%02d", i))
		}
		if got := names(c); got != strings.Join(want, ",") || c.Omitted != 10 || c.Stopped != 0 {
			t.Errorf("containers = %s, omitted %d, stopped %d", got, c.Omitted, c.Stopped)
		}
	})
}

// 정상인 것이 적으면 25개를 넘는 이상도 남은 자리에 들어간다. 먼저 생긴 이상이
// 밀려난다.
func TestPollerFillsWithOlderTroubles(t *testing.T) {
	p, _ := newPoller(t, &fakeDocker{})
	var cs []candidate
	for i := range 27 {
		name := fmt.Sprintf("a%02d", i)
		cs = append(cs, candidate{Container: metric.Container{Name: name, State: metric.ContainerExited, ExitCode: 1, Watched: true}})
		p.trouble[name] = &trouble{beganAt: time.Duration(i), active: true}
	}
	cs = append(cs, candidate{Container: metric.Container{Name: "ok", State: metric.ContainerRunning}},
		candidate{Container: metric.Container{Name: "old", State: metric.ContainerExited, ExitCode: 1}})
	var got []string
	for _, c := range p.arrange(cs, time.Minute) {
		got = append(got, c.Name)
	}
	if text := strings.Join(got, ","); !strings.HasPrefix(text, "a26,a25,") || !strings.HasSuffix(text, ",a02,ok,a01,a00,old") {
		t.Errorf("order = %s", text)
	}
}

// 살아났다가 다시 꺼지면 새 이상으로 보고 맨 앞에 둔다. 이름이 겹치면 실행
// 중인 것을 남긴다.
func TestPollerTroubleBeginsAgain(t *testing.T) {
	p, _ := newPoller(t, &fakeDocker{})
	see := func(at time.Duration, states map[string]string) string {
		var cs []candidate
		for _, name := range []string{"a", "b"} {
			cs = append(cs, candidate{Container: metric.Container{Name: name, State: states[name], ExitCode: 1, Watched: true}})
		}
		var got []string
		for _, c := range p.arrange(cs, at) {
			got = append(got, c.Name)
		}
		return strings.Join(got, ",")
	}
	const up, down = metric.ContainerRunning, metric.ContainerExited
	for i, tt := range []struct{ a, b, want string }{{down, up, "a,b"}, {down, down, "b,a"}, {up, down, "b,a"}, {down, down, "a,b"}} {
		if got := see(time.Duration(i)*time.Minute, map[string]string{"a": tt.a, "b": tt.b}); got != tt.want {
			t.Errorf("step %d: order = %s, want %s", i, got, tt.want)
		}
	}
	same := []candidate{
		{Container: metric.Container{Name: "a", State: down, ExitCode: 1, Watched: true}},
		{Container: metric.Container{Name: "a", State: up}},
	}
	if got := p.arrange(same, 5*time.Minute); len(got) != 1 || got[0].State != up {
		t.Errorf("same name = %+v", got)
	}
}

// 같은 이름으로 다시 만들면 이상을 이어서 기억한다.
func TestPollerTroubleFollowsTheName(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeDocker{}
		items := []item{running(60, "z-web")}
		for i := range metric.MaxContainers {
			items = append(items, running(i+1, fmt.Sprintf("m%02d", i)))
		}
		f.set(items...)
		p, _ := start(t, f)
		time.Sleep(interval)
		items[0] = exited(60, "z-web", 1)
		f.set(items...)
		time.Sleep(interval)
		items[0] = running(70, "z-web")
		f.set(items...)
		time.Sleep(settleAfter + interval)
		if _, c := p.Status(); !strings.HasSuffix(names(c), ",z-web") || c.List[49].State != metric.ContainerRunning {
			t.Errorf("containers = %s", names(c))
		}
		if len(p.trouble) != 1 {
			t.Errorf("%d names are remembered", len(p.trouble))
		}
	})
}

// Docker가 잠깐 멈췄다 돌아오면 다음 주기에 다시 읽는다.
func TestPollerRecoversQuicklyFromShortOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeDocker{listDelay: time.Hour}
		f.set(running(1, "web"))
		p, _ := start(t, f)
		time.Sleep(50 * time.Second)
		if s, _ := p.Status(); s.State != metric.StateDown {
			t.Fatalf("status = %+v", s)
		}
		f.mu.Lock()
		f.listDelay = 0
		f.mu.Unlock()
		time.Sleep(interval)
		if s, _ := p.Status(); s.State != metric.StateUp {
			t.Errorf("status = %+v, want up in the next cycle", s)
		}
	})
}

func TestRetryDelay(t *testing.T) {
	for _, tt := range []struct {
		interval time.Duration
		failures int
		want     time.Duration
	}{
		{5 * time.Second, 1, 5 * time.Second}, {5 * time.Second, 13, 5 * time.Second}, {5 * time.Second, 14, 10 * time.Second},
		{time.Minute, 2, time.Minute}, {time.Minute, 3, 2 * time.Minute}, {5 * time.Second, 1000, 5 * time.Minute},
	} {
		if got := retryDelay(tt.interval, tt.failures); got != tt.want {
			t.Errorf("%s after %d failures = %s, want %s", tt.interval, tt.failures, got, tt.want)
		}
	}
}

func TestPollerStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeDocker{delay: map[string]time.Duration{id(1): time.Hour}}
		f.set(running(1, "web"))
		p, logs := newPoller(t, f)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			p.Run(ctx)
		}()
		time.Sleep(interval/2 + time.Second) // stats를 기다리는 중이다
		cancel()
		canceled := time.Now()
		if <-done; time.Since(canceled) != 0 {
			t.Errorf("stopped after %s", time.Since(canceled))
		}
		if f.active != 0 || len(f.requests) != 3 {
			t.Errorf("%d active of %v", f.active, f.requests)
		}
		if s, _ := p.Status(); s.State != metric.StateUnknown || logs.Len() != 0 {
			t.Errorf("shutdown was counted as a failure: %+v %s", s, logs)
		}
	})
}
