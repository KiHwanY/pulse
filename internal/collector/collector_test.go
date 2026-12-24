package collector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KiHwanY/pulse/internal/metric"
)

// fakeSource는 호출 횟수를 세고, 이름별로 정한 동작을 먼저 실행한다.
type fakeSource struct {
	mu     sync.Mutex
	hooks  map[string]func(context.Context) error
	calls  map[string][]time.Time
	mounts []Mount
}

func newFakeSource() *fakeSource {
	return &fakeSource{
		hooks:  map[string]func(context.Context) error{},
		calls:  map[string][]time.Time{},
		mounts: []Mount{{"d1", "/", "apfs"}, {"d2", "/Volumes/b", "apfs"}},
	}
}

func (f *fakeSource) hook(name string, fn func(context.Context) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hooks[name] = fn
}

func (f *fakeSource) call(ctx context.Context, name string) (n int, err error) {
	f.mu.Lock()
	f.calls[name] = append(f.calls[name], time.Now())
	n, fn := len(f.calls[name]), f.hooks[name]
	f.mu.Unlock()
	if fn != nil {
		return n, fn(ctx)
	}
	return n, nil
}

func (f *fakeSource) callTimes(name string) []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls[name])
}

func (f *fakeSource) CPUTimes(ctx context.Context) (CPUTimes, error) {
	n, err := f.call(ctx, "cpu")
	return CPUTimes{Total: float64(n * 100), Idle: float64(n * 60)}, err
}

func (f *fakeSource) Memory(ctx context.Context) (Memory, error) {
	_, err := f.call(ctx, "memory")
	return Memory{Used: 1, Total: 4, Percent: 25}, err
}

func (f *fakeSource) Swap(ctx context.Context) (Swap, error) {
	_, err := f.call(ctx, "swap")
	return Swap{}, err
}

func (f *fakeSource) Mounts(ctx context.Context) ([]Mount, error) {
	_, err := f.call(ctx, "disk")
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.mounts), err
}

func (f *fakeSource) DiskUsage(ctx context.Context, path string) (DiskUsage, error) {
	_, err := f.call(ctx, "disk:"+path)
	return DiskUsage{Used: 1, Total: 2, Percent: 50}, err
}

func (f *fakeSource) NetCounters(ctx context.Context) ([]NetCounter, error) {
	n, err := f.call(ctx, "network")
	return []NetCounter{{"en0", uint64(n) * 1000, uint64(n) * 100}}, err //nolint:gosec // 호출 횟수라 음수가 아니다
}

type fakeSink struct {
	mu      sync.Mutex
	batches []metric.Batch
}

func (s *fakeSink) Enqueue(b metric.Batch) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.batches = append(s.batches, b)
}

// count는 지표가 담긴 배치 수다.
func (s *fakeSink) count(name, label string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, b := range s.batches {
		if slices.ContainsFunc(b.Samples, func(x metric.Sample) bool { return x.Metric == name && x.Label == label }) {
			n++
		}
	}
	return n
}

type fixture struct {
	source *fakeSource
	sink   *fakeSink
	c      *Collector
	extra  func() []metric.Sample
	jump   atomic.Int64 // 벽시계에 더할 나노초
}

// runCollector는 가짜 시계에서 수집을 시작하고, 끝나면 멈춘 호출까지 풀어 준다.
func runCollector(t *testing.T, setup func(*fixture), test func(*testing.T, *fixture)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		f := &fixture{source: newFakeSource(), sink: &fakeSink{}}
		setup(f)
		start := time.Now()
		c, err := New(Options{
			Host: "h", Interval: interval, Source: f.source, Sink: f.sink, Logger: slog.New(slog.DiscardHandler), Extra: f.extra,
			Read: func() Reading {
				elapsed := time.Since(start)
				return reading(elapsed+time.Duration(f.jump.Load()), elapsed)
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		c.goos = "darwin"
		f.c = c
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- c.Run(ctx) }()

		time.Sleep(time.Second) // 주기 경계와 겹치지 않게 어긋나게 둔다
		test(t, f)

		cancel()
		synctest.Wait()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		default:
			t.Error("Run waited for a blocked call")
		}
	})
}

func cycles(n int) {
	time.Sleep(time.Duration(n) * interval)
	synctest.Wait()
}

func (f *fixture) status(t *testing.T, name string) ProbeStatus {
	t.Helper()
	for _, s := range f.c.Status() {
		if s.Name == name {
			return s
		}
	}
	return ProbeStatus{}
}

func (f *fixture) wantState(t *testing.T, name string, state metric.State, reason string, failures int) {
	t.Helper()
	if s := f.status(t, name); s.State != state || s.Reason != reason || s.ConsecutiveFailures != failures {
		t.Errorf("%s = %+v, want %s/%q/%d", name, s, state, reason, failures)
	}
}

func TestCollectorSavesAllMetrics(t *testing.T) {
	runCollector(t, func(*fixture) {}, func(t *testing.T, f *fixture) {
		f.wantState(t, "cpu", metric.StateUnknown, "", 0)
		cycles(3)
		for metric, want := range map[[2]string]int{
			{MetricCPUUsage, ""}: 2, {MetricNetReceive, "en0"}: 2, {MetricNetTransmit, "en0"}: 2, // 첫 주기는 기준값
			{MetricMemUsed, ""}: 3, {MetricMemTotal, ""}: 3, {MetricMemPercent, ""}: 3,
			{MetricDiskUsed, "/"}: 3, {MetricDiskTotal, "/Volumes/b"}: 3, {MetricDiskPercent, "/"}: 3,
			{MetricSwapPercent, ""}: 0, // 스왑이 없다
		} {
			if got := f.sink.count(metric[0], metric[1]); got != want {
				t.Errorf("%v: %d batches, want %d", metric, got, want)
			}
		}
		for i, b := range f.sink.batches {
			if want := reading(time.Duration(i+1)*interval, 0).Wall; !b.At.Equal(want) || b.Host != "h" {
				t.Errorf("batch %d: %s %s, want %s", i, b.Host, b.At, want)
			}
			for _, s := range b.Samples {
				if want := map[string]float64{MetricCPUUsage: 40, MetricNetReceive: 100, MetricNetTransmit: 10}[s.Metric]; want != 0 && math.Abs(s.Value-want) > 1e-9 {
					t.Errorf("%s = %v, want %v", s.Metric, s.Value, want)
				}
			}
		}
		names := []string{}
		for _, s := range f.c.Status() {
			names = append(names, s.Name)
			if s.State != metric.StateUp || s.LastSuccess.IsZero() {
				t.Errorf("status = %+v", s)
			}
		}
		if want := []string{"cpu", "memory", "swap", "network", "disk", "disk:/", "disk:/Volumes/b"}; !slices.Equal(names, want) {
			t.Errorf("names = %v", names)
		}
	})
}

// 컨테이너 값은 호스트 값과 같은 배치에 들어가야 한다. 따로 저장하면 한쪽이
// 덮어써진다.
func TestCollectorAddsExtraSamples(t *testing.T) {
	runCollector(t, func(f *fixture) {
		f.extra = func() []metric.Sample {
			return []metric.Sample{{Metric: MetricContainerCPU, Label: "web", Value: 7}}
		}
	}, func(t *testing.T, f *fixture) {
		cycles(3)
		if len(f.sink.batches) != 3 || f.sink.count(MetricContainerCPU, "web") != 3 || f.sink.count(MetricMemUsed, "") != 3 {
			t.Errorf("%d batches, %d container values", len(f.sink.batches), f.sink.count(MetricContainerCPU, "web"))
		}
	})
}

func TestProbeBlocked(t *testing.T) {
	const bad = "disk:/Volumes/b"
	release := make(map[string]chan struct{})
	runCollector(t, func(f *fixture) {
		release[bad] = make(chan struct{})
		// ctx를 무시하는 시스템 호출을 흉내 낸다.
		f.source.hook(bad, func(context.Context) error { <-release[bad]; return nil })
	}, func(t *testing.T, f *fixture) {
		time.Sleep(interval + 5*time.Second) // 첫 주기의 제한 시간(5초)이 지난 뒤
		synctest.Wait()
		f.wantState(t, bad, metric.StateDown, reasonTimeout, 1)
		cycles(99)
		f.wantState(t, bad, metric.StateDown, reasonStuck, 1)
		if n := len(f.source.callTimes(bad)); n != 1 {
			t.Errorf("blocked call was started %d times", n)
		}
		for metric, label := range map[string]string{MetricMemUsed: "", MetricDiskUsed: "/"} {
			if n := f.sink.count(metric, label); n < 100 {
				t.Errorf("%s saved in %d cycles, want at least 100", metric, n)
			}
		}
		for metric, label := range map[string]string{MetricCPUUsage: "", MetricNetReceive: "en0"} {
			if n := f.sink.count(metric, label); n < 99 { // 첫 주기는 기준값
				t.Errorf("%s saved in %d cycles, want at least 99", metric, n)
			}
		}

		f.source.hook(bad, nil)
		close(release[bad])
		cycles(1)
		f.wantState(t, bad, metric.StateUp, "", 0)
		if f.sink.count(MetricDiskUsed, "/Volumes/b") != 1 {
			t.Error("late result was saved or the retry was missed")
		}
	})
}

func TestProbeBackoff(t *testing.T) {
	runCollector(t, func(f *fixture) {
		f.source.hook("memory", func(context.Context) error { return errors.New("boom") })
	}, func(t *testing.T, f *fixture) {
		cycles(180)
		times := f.source.callTimes("memory")
		gaps := []time.Duration{}
		for i := 1; i < len(times); i++ {
			gaps = append(gaps, times[i].Sub(times[i-1])/time.Second)
		}
		if want := []time.Duration{10, 20, 40, 80, 160, 300, 300, 300, 300}; !slices.Equal(gaps, want) {
			t.Errorf("gaps = %v, want %v", gaps, want)
		}
		f.wantState(t, "memory", metric.StateDown, reasonError, len(times))
		if n := f.sink.count(MetricCPUUsage, ""); n < 178 {
			t.Errorf("cpu saved %d times", n)
		}

		f.source.hook("memory", nil)
		cycles(30)
		f.wantState(t, "memory", metric.StateUp, "", 0)
		before := len(f.source.callTimes("memory"))
		cycles(5)
		if n := len(f.source.callTimes("memory")) - before; n != 5 {
			t.Errorf("after recovery: %d calls in 5 cycles", n)
		}
	})
}

func TestProbeTimeoutHonoursContext(t *testing.T) {
	runCollector(t, func(f *fixture) {
		f.source.hook("network", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
	}, func(t *testing.T, f *fixture) {
		time.Sleep(interval + 5*time.Second)
		synctest.Wait()
		f.wantState(t, "network", metric.StateDown, reasonTimeout, 1)
		if f.sink.count(MetricMemUsed, "") != 1 {
			t.Error("other metrics were not saved in the same cycle")
		}
		// 끊긴 호출이 늦게 에러로 돌아와도 백오프는 유지된다. 616초까지의 시도는
		// 10, 20, 40, 80, 160, 320초이고 다음은 620초다.
		cycles(60)
		if n := len(f.source.callTimes("network")); n != 6 {
			t.Errorf("%d calls in 61 cycles, want 6", n)
		}
	})
}

func TestProbePanicIsContained(t *testing.T) {
	runCollector(t, func(f *fixture) {
		f.source.hook("cpu", func(context.Context) error { panic("boom") })
	}, func(t *testing.T, f *fixture) {
		cycles(1)
		f.wantState(t, "cpu", metric.StateDown, reasonError, 1)
		f.wantState(t, "memory", metric.StateUp, "", 0)
	})
}

func TestProbeMountList(t *testing.T) {
	const bad = "disk:/Volumes/b"
	release := map[string]chan struct{}{}
	runCollector(t, func(*fixture) {}, func(t *testing.T, f *fixture) {
		cycles(1)
		f.wantState(t, "disk:/", metric.StateUp, "", 0)

		f.source.hook("disk", func(context.Context) error { return errors.New("boom") })
		cycles(1)
		f.wantState(t, "disk", metric.StateDown, reasonError, 1)
		f.wantState(t, "disk:/", metric.StateUnknown, "", 0)

		// 멈춘 마운트가 목록에서 사라지면 상태에서 빠지고, 돌아온 뒤 정리된다.
		release[bad] = make(chan struct{})
		f.source.hook("disk", nil)
		f.source.hook(bad, func(context.Context) error { <-release[bad]; return nil })
		cycles(2)
		f.wantState(t, "disk:/", metric.StateUp, "", 0)
		f.source.mu.Lock()
		f.source.mounts = f.source.mounts[:1]
		f.source.mu.Unlock()
		cycles(2)
		if s := f.status(t, bad); s.Name != "" {
			t.Errorf("removed mount is still listed: %+v", s)
		}
		close(release[bad])
		cycles(2)
		if n := len(f.c.disks); n != 1 {
			t.Errorf("%d disk probes remain, want 1", n)
		}
	})
}

func TestProbeDownMountStaysDown(t *testing.T) {
	const bad = "disk:/Volumes/b"
	runCollector(t, func(f *fixture) {
		f.source.hook(bad, func(context.Context) error { return errors.New("boom") })
	}, func(t *testing.T, f *fixture) {
		cycles(4) // 10, 20, 40초에 실패했고 다음 시도는 80초다
		f.source.hook("disk", func(context.Context) error { return errors.New("boom") })
		cycles(1)
		f.wantState(t, bad, metric.StateDown, reasonError, 3)
		f.wantState(t, "disk:/", metric.StateUnknown, "", 0)
	})
}

func TestProbeCallsAreCapped(t *testing.T) {
	var release chan struct{}
	var running, peak atomic.Int64
	mounts := func(f *fixture, prefix string, blocked bool) {
		list := []Mount{}
		for i := range maxMounts {
			path := fmt.Sprintf("/Volumes/%s%02d", prefix, i)
			list = append(list, Mount{path, path, "apfs"})
			f.source.hook("disk:"+path, func(context.Context) error {
				peak.Store(max(peak.Load(), running.Add(1)))
				if blocked {
					<-release
				}
				running.Add(-1)
				return nil
			})
		}
		f.source.mu.Lock()
		f.source.mounts = list
		f.source.mu.Unlock()
	}
	runCollector(t, func(f *fixture) {
		release = make(chan struct{}) // synctest 안에서 만들어야 가짜 시계가 진행된다
		mounts(f, "old", true)
	}, func(t *testing.T, f *fixture) {
		cycles(2)
		mounts(f, "new", false)
		cycles(5)
		if n := peak.Load(); n != maxMounts {
			t.Errorf("%d calls at once, want %d", n, maxMounts)
		}
		if n := len(f.source.callTimes("disk:/Volumes/new00")); n != 0 {
			t.Errorf("new mount was started %d times over the limit", n)
		}
		close(release)
		cycles(2)
		f.wantState(t, "disk:/Volumes/new15", metric.StateUp, "", 0)
		if n := len(f.c.disks); n != maxMounts {
			t.Errorf("%d disk probes remain", n)
		}
	})
}

func TestCollectorClockJump(t *testing.T) {
	runCollector(t, func(*fixture) {}, func(t *testing.T, f *fixture) {
		cycles(3)
		f.jump.Store(int64(-time.Hour))
		cycles(4)
		last := f.sink.batches[len(f.sink.batches)-1].At
		if want := reading(7*interval-time.Hour, 0).Wall; last.Sub(want).Abs() > interval {
			t.Errorf("last batch at %s, want about %s", last, want)
		}
		// 시계가 바뀐 주기에는 차이로 계산하는 값이 없다.
		if cpu, mem := f.sink.count(MetricCPUUsage, ""), f.sink.count(MetricMemUsed, ""); mem-cpu != 2 {
			t.Errorf("cpu %d, memory %d batches; want 2 fewer cpu", cpu, mem)
		}

		f.jump.Store(int64(-10 * 365 * 24 * time.Hour)) // 2020년 이전
		saved := len(f.sink.batches)
		cycles(3)
		if len(f.sink.batches) != saved {
			t.Error("batches were saved with an unset clock")
		}
	})
}

func TestNewRequiresAllOptions(t *testing.T) {
	if _, err := New(Options{Host: "h", Interval: interval}); err == nil {
		t.Error("New succeeded without dependencies")
	}
}

func TestSystemSource(t *testing.T) {
	src := SystemSource{}
	ctx := t.Context()
	if c, err := src.CPUTimes(ctx); err != nil || c.Total <= 0 || c.Idle > c.Total {
		t.Errorf("cpu = %+v, %v", c, err)
	}
	if m, err := src.Memory(ctx); err != nil || m.Used == 0 || m.Used > m.Total {
		t.Errorf("memory = %+v, %v", m, err)
	}
	if _, err := src.Swap(ctx); err != nil {
		t.Errorf("swap: %v", err)
	}
	if _, err := src.Mounts(ctx); err != nil {
		t.Errorf("mounts: %v", err)
	}
	if u, err := src.DiskUsage(ctx, "/"); err != nil || u.Total == 0 {
		t.Errorf("disk = %+v, %v", u, err)
	}
	if n, err := src.NetCounters(ctx); err != nil || len(n) == 0 {
		t.Errorf("network = %v, %v", n, err)
	}
}
