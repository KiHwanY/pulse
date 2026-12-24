package hosts

import (
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/metric"
	"github.com/KiHwanY/pulse/internal/report"
)

const (
	first  = "11111111111111111111111111111111"
	second = "22222222222222222222222222222222"
	third  = "33333333333333333333333333333333"
)

type fakeQueue struct {
	full  bool
	saved []metric.Batch
}

func (q *fakeQueue) Enqueue(b metric.Batch) { q.saved = append(q.saved, b) }

func (q *fakeQueue) Offer(batches []metric.Batch) bool {
	if !q.full {
		q.saved = append(q.saved, batches...)
	}
	return !q.full
}

type fixture struct {
	*Registry
	t     *testing.T
	wall  time.Time
	mono  time.Duration
	queue fakeQueue
	log   strings.Builder
}

func newFixture(t *testing.T) *fixture {
	f := &fixture{t: t, wall: time.Date(2026, 12, 23, 5, 0, 0, 0, time.UTC), mono: time.Hour}
	r, err := New(Options{
		Local: "main", Interval: 10 * time.Second, Names: []string{"web-1", "web-2"},
		Probes: func() ([]collector.ProbeStatus, metric.Containers) {
			return []collector.ProbeStatus{{Name: "cpu", State: metric.StateUp}}, metric.Containers{}
		},
		Read:  func() (time.Time, time.Duration) { return f.wall, f.mono },
		Queue: &f.queue, Logger: slog.New(slog.NewTextHandler(&f.log, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.Registry = r
	return f
}

func (f *fixture) pass(d time.Duration) { f.wall, f.mono = f.wall.Add(d), f.mono+d }

// send는 시계가 skew만큼 다른 에이전트의 보고를 보낸다. ages는 배치가 에이전트의
// 현재 시각보다 얼마나 이전인지다.
func (f *fixture) send(instance string, interval, skew time.Duration, ages ...time.Duration) (report.Result, error) {
	now := f.wall.Add(skew)
	var batches []metric.Batch
	for _, age := range ages {
		batches = append(batches, metric.Batch{At: now.Add(-age), Samples: []metric.Sample{{Metric: collector.MetricCPUUsage, Value: age.Seconds()}}})
	}
	return f.Accept("web-1", report.New(instance, interval, now, []collector.ProbeStatus{{Name: "swap", State: metric.StateDown}}, metric.Containers{}, batches))
}

func (f *fixture) web1() Status { return f.Snapshot()[1] }

func (f *fixture) wantState(when string, want metric.State) {
	f.t.Helper()
	if s := f.web1(); s.State != want {
		f.t.Errorf("%s: state = %s, want %s", when, s.State, want)
	}
}

func TestHostsState(t *testing.T) {
	f := newFixture(t)
	f.wantState("at start", metric.StateUnknown)
	f.pass(startGrace - time.Second)
	f.wantState("89s", metric.StateUnknown)
	f.pass(time.Second)
	f.wantState("90s", metric.StateDown)

	for _, tt := range []struct{ interval, limit time.Duration }{
		{5 * time.Second, 30 * time.Second}, {10 * time.Second, 30 * time.Second}, {60 * time.Second, 180 * time.Second},
	} {
		if _, err := f.send(first, tt.interval, 0); err != nil { // 배치가 없어도 살아 있다는 증거다
			t.Fatal(err)
		}
		f.pass(tt.limit)
		f.wantState("at the limit", metric.StateUp)
		f.wall = f.wall.Add(24 * time.Hour) // 벽시계가 바뀌어도 상태는 그대로다
		f.wantState("clock jumped forward", metric.StateUp)
		f.wall = f.wall.Add(-48 * time.Hour)
		f.wantState("clock jumped back", metric.StateUp)
		f.pass(time.Second)
		f.wantState("over the limit", metric.StateDown)
	}
	all := f.Snapshot()
	if len(all) != 3 || all[0].Name != "main" || !all[0].Local || all[0].State != metric.StateUp || all[0].Collectors[0].Name != "cpu" ||
		all[1].Interval != time.Minute || all[1].Collectors[0].Name != "swap" || all[2].State != metric.StateDown || !all[2].LastSeen.IsZero() {
		t.Errorf("snapshot = %+v", all)
	}
}

func TestHostsContainers(t *testing.T) {
	f := newFixture(t)
	probes := []collector.ProbeStatus{{Name: "cpu", State: metric.StateUp}, {Name: collector.ProbeDocker, State: metric.StateUp}}
	list := metric.Containers{List: []metric.Container{{Name: "web", State: metric.ContainerRunning}}, Stopped: 2}
	batch := metric.Batch{At: f.wall, Samples: []metric.Sample{{Metric: collector.MetricCPUUsage, Value: 1}, {Metric: collector.MetricContainerCPU, Label: "web", Value: 2}}}
	if _, err := f.Accept("web-1", report.New(first, 10*time.Second, f.wall, probes, list, []metric.Batch{batch})); err != nil {
		t.Fatal(err)
	}
	s := f.web1()
	if docker, ok := s.Docker(); !ok || docker.State != metric.StateUp || len(s.Containers.List) != 1 || s.Containers.Stopped != 2 {
		t.Errorf("status = %+v", s)
	}
	// 호스트 지표와 컨테이너 지표가 배치 하나로 저장된다.
	if len(f.queue.saved) != 1 || len(f.queue.saved[0].Samples) != 2 {
		t.Errorf("saved = %+v", f.queue.saved)
	}
	if _, err := f.send(first, 10*time.Second, 0); err != nil { // Docker를 끄고 다시 시작했다
		t.Fatal(err)
	}
	if _, ok := f.web1().Docker(); ok || len(f.web1().Containers.List) != 0 {
		t.Error("containers remain after docker was turned off")
	}
}

func TestHostsClock(t *testing.T) {
	for _, tt := range []struct {
		name               string
		skew, age          time.Duration
		accepted, rejected int
		reason             string
	}{
		{"right", 0, 0, 1, 0, ""},
		{"60s fast", time.Minute, 0, 1, 0, ""},
		{"60s slow", -time.Minute, 0, 1, 0, ""},
		{"61s fast", 61 * time.Second, 0, 0, 1, report.ReasonClockSkew},
		{"61s slow", -61 * time.Second, 0, 0, 1, report.ReasonClockSkew},
		{"2h old", 0, 2 * time.Hour, 1, 0, ""},
		{"over 2h old", 0, 2*time.Hour + time.Second, 0, 1, report.ReasonOutOfRange},
		{"1m ahead", 0, -time.Minute, 1, 0, ""},
		{"over 1m ahead", 0, -61 * time.Second, 0, 1, report.ReasonOutOfRange},
	} {
		f := newFixture(t)
		got, err := f.send(first, 10*time.Second, tt.skew, tt.age)
		if want := (report.Result{Accepted: tt.accepted, Rejected: tt.rejected, Reason: tt.reason}); err != nil || got != want || len(f.queue.saved) != tt.accepted {
			t.Errorf("%s: %+v, %v, saved %d; want %+v", tt.name, got, err, len(f.queue.saved), want)
		}
		s := f.web1()
		if s.State != metric.StateUp || s.Skew != tt.skew || s.Rejecting() != (tt.reason == report.ReasonClockSkew) || len(s.Collectors) != 1 {
			t.Errorf("%s: status = %+v", tt.name, s)
		}
	}

	f := newFixture(t)
	for _, skew := range []time.Duration{0, time.Hour, time.Hour, 0} {
		if _, err := f.send(first, 10*time.Second, skew, 0); err != nil {
			t.Fatal(err)
		}
	}
	if log := f.log.String(); strings.Count(log, "clock is off") != 1 || strings.Count(log, "right again") != 1 {
		t.Errorf("log = %s", log)
	}
}

func TestHostsLatest(t *testing.T) {
	f := newFixture(t)
	if s := f.web1(); !s.Latest.At.IsZero() || s.BatchAge != 0 {
		t.Errorf("before the first report: %+v", s)
	}
	// 최신 묶음부터 오므로 뒤에 온 과거 값은 현재 값이 아니다.
	for _, ages := range [][]time.Duration{{20 * time.Second, 0, 10 * time.Second}, {40 * time.Second}} {
		if _, err := f.send(first, 10*time.Second, -40*time.Second, ages...); err != nil {
			t.Fatal(err)
		}
		f.pass(5 * time.Second)
	}
	if s := f.web1(); s.Latest.Samples[0].Value != 0 || s.Latest.Host != "web-1" || s.BatchAge != 10*time.Second || len(f.queue.saved) != 4 {
		t.Errorf("latest = %+v, age %v", s.Latest, s.BatchAge)
	}

	f.queue.full = true // 저장이 멈춰도 현재 값은 갱신한다
	if _, err := f.send(first, 10*time.Second, 0, 0); !errors.Is(err, ErrBusy) {
		t.Errorf("error = %v", err)
	}
	if s := f.web1(); s.BatchAge != 0 || !s.LastSeen.Equal(f.wall) {
		t.Errorf("after a full queue: %+v", s)
	}

	local := metric.Batch{Host: "main", At: f.wall}
	f.Enqueue(local)
	local.At = f.wall.Add(-24 * time.Hour) // 이 서버의 시계가 뒤로 갔다
	f.Enqueue(local)
	f.pass(3 * time.Second)
	if s := f.Snapshot()[0]; !s.Latest.At.Equal(local.At) || s.BatchAge != 3*time.Second {
		t.Errorf("local = %+v", s)
	}
}

// 앞서 있던 시계가 바로잡혀도 새 값이 현재 값이 되어야 한다.
func TestHostsLatestAfterClockMovesBack(t *testing.T) {
	const interval = 10 * time.Second
	for name, change := range map[string]func(f *fixture) (skew time.Duration){
		"both clocks": func(f *fixture) time.Duration { f.wall = f.wall.Add(-24 * time.Hour); return 0 },
		"agent only":  func(*fixture) time.Duration { return -55 * time.Second },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			send := func(skew time.Duration, ages ...time.Duration) {
				t.Helper()
				if result, err := f.send(first, interval, skew, ages...); err != nil || result.Accepted != len(ages) {
					t.Fatalf("result = %+v, %v", result, err)
				}
			}
			send(0, 0)
			skew := change(f)
			f.pass(interval)
			send(skew, 2*time.Second)
			if s := f.web1(); s.BatchAge != 0 || s.Latest.Samples[0].Value != 2 {
				t.Errorf("latest = %+v, age %s", s.Latest, s.BatchAge)
			}
			f.pass(time.Second)
			send(skew, 40*time.Second) // 밀린 값은 여전히 현재 값이 아니다
			if s := f.web1(); s.BatchAge != time.Second || s.Latest.Samples[0].Value != 2 {
				t.Errorf("after an old batch: %+v, age %s", s.Latest, s.BatchAge)
			}
		})
	}
}

func TestHostsNameConflict(t *testing.T) {
	f := newFixture(t)
	send := func(instance string, want error) {
		t.Helper()
		if _, err := f.send(instance, 10*time.Second, 0, 0); !errors.Is(err, want) {
			t.Errorf("%s: error = %v, want %v", instance[:1], err, want)
		}
		f.pass(5 * time.Second)
	}
	send(first, nil)
	send(second, nil) // 다시 시작한 에이전트
	send(second, nil)
	if f.web1().Conflict {
		t.Error("a restart is not a conflict")
	}
	for range 3 {
		send(first, ErrConflict)
		send(second, nil)
	}
	if n := len(f.queue.saved); n != 6 || !f.web1().Conflict || strings.Count(f.log.String(), "same host name") != 1 {
		t.Errorf("saved %d, status %+v, log %s", n, f.web1(), f.log.String())
	}
	f.pass(conflictMemory)
	if f.web1().Conflict {
		t.Error("the conflict is remembered for too long")
	}
	send(first, nil) // 새 에이전트가 멈췄으므로 남은 쪽을 받는다
	send(second, ErrConflict)
	send(third, nil)
}

func TestHostsAllowed(t *testing.T) {
	f := newFixture(t)
	for name, want := range map[string]bool{"web-1": true, "web-2": true, "main": false, "web-3": false, "": false} {
		if f.Allowed(name) != want {
			t.Errorf("Allowed(%q) = %v", name, !want)
		}
		if _, err := f.Accept(name, report.Report{}); errors.Is(err, ErrUnknownHost) == want {
			t.Errorf("Accept(%q) = %v", name, err)
		}
	}
	for _, names := range [][]string{{"main"}, {"a", "a"}, make([]string, MaxNames+1)} {
		o := f.opts
		o.Names = names
		if _, err := New(o); err == nil {
			t.Errorf("New accepted %q", names)
		}
	}
	if _, err := New(Options{Local: "main"}); err == nil {
		t.Error("New accepted missing options")
	}
}
