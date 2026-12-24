// Package collector는 이 컴퓨터의 지표를 주기적으로 수집한다. 항목 하나가
// 실패하거나 멈춰도 나머지는 계속 수집한다.
package collector

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"math"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/KiHwanY/pulse/internal/metric"
)

const (
	baseProbes     = 5 // cpu, memory, swap, network, disk
	maxCycleLength = 5 * time.Second
)

// Sink는 수집한 배치를 받는다. Enqueue는 막히지 않아야 한다.
type Sink interface{ Enqueue(b metric.Batch) }

// Options는 Collector의 설정이다. Extra를 빼고 모두 필수다.
type Options struct {
	Host     string
	Interval time.Duration
	Source   Source
	Sink     Sink
	Read     func() Reading
	Logger   *slog.Logger
	// Extra는 다른 곳에서 모은 값을 같은 배치에 더한다. 배치를 넘기기 직전에
	// 부르며 막히지 않아야 한다.
	Extra func() []metric.Sample
}

// Collector는 주기마다 모든 항목을 읽어 배치 하나로 넘긴다.
type Collector struct {
	Options
	goos    string
	results chan outcome
	cycle   int
	samples []metric.Sample // 이번 주기에 모은 값
	listed  bool            // 이번 주기에 마운트 목록을 읽었다
	cpu     cpuRate
	net     netRate
	warned  map[string]bool // 한 번만 남기는 경고

	mu    sync.Mutex // 아래 probe의 상태를 Status와 함께 쓸 때 보호한다
	base  []*probe
	disks map[string]*probe // 마운트 경로별
}

// New는 Collector를 만든다. Run을 불러야 수집을 시작한다.
func New(o Options) (*Collector, error) {
	if o.Host == "" || o.Interval <= 0 || o.Source == nil || o.Sink == nil || o.Read == nil || o.Logger == nil {
		return nil, errors.New("collector: all options are required")
	}
	c := &Collector{
		Options: o,
		goos:    runtime.GOOS,
		results: make(chan outcome, baseProbes+maxMounts),
		warned:  map[string]bool{},
		disks:   map[string]*probe{},
	}
	c.base = []*probe{
		newProbe("cpu", newTask(timed(o.Read, o.Source.CPUTimes), c.useCPU)),
		newProbe("memory", newTask(o.Source.Memory, c.useMemory)),
		newProbe("swap", newTask(o.Source.Swap, c.useSwap)),
		newProbe("network", newTask(timed(o.Read, o.Source.NetCounters), c.useNetwork)),
		newProbe("disk", newTask(o.Source.Mounts, c.useMounts)),
	}
	return c, nil
}

func newProbe(name string, run task) *probe {
	return &probe{run: run, status: ProbeStatus{Name: name, State: metric.StateUnknown}}
}

// timedValue는 값과 읽기 직전의 시각이다.
type timedValue[T any] struct {
	at    Reading
	value T
}

func timed[T any](clock func() Reading, read func(context.Context) (T, error)) func(context.Context) (timedValue[T], error) {
	return func(ctx context.Context) (timedValue[T], error) {
		at := clock()
		v, err := read(ctx)
		return timedValue[T]{at, v}, err
	}
}

// Status는 모든 항목의 상태를 복사해 반환한다. 동시에 불러도 된다.
func (c *Collector) Status() []ProbeStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]ProbeStatus, 0, len(c.base)+len(c.disks))
	for _, p := range c.base {
		out = append(out, p.status)
	}
	for _, path := range slices.Sorted(maps.Keys(c.disks)) {
		if p := c.disks[path]; !p.gone {
			out = append(out, p.status)
		}
	}
	return out
}

// Run은 ctx가 취소될 때까지 주기마다 수집한다. 멈춘 호출은 기다리지 않는다.
func (c *Collector) Run(ctx context.Context) error {
	next := c.Read().Wall.Truncate(c.Interval).Add(c.Interval)
	timer := time.NewTimer(next.Sub(c.Read().Wall))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}

		now := c.Read()
		at := now.Wall.Round(c.Interval)
		c.collect(ctx, now, at)
		if ctx.Err() != nil {
			return nil
		}

		// 지나간 주기는 건너뛴다. 시계가 뒤로 갔으면 새 시각에 다시 맞춘다.
		next = at.Add(c.Interval)
		wall := c.Read().Wall
		if wait := next.Sub(wall); wait <= 0 || wait > 2*c.Interval {
			next = wall.Truncate(c.Interval).Add(c.Interval)
		}
		timer.Reset(next.Sub(wall))
	}
}

// collect는 한 주기를 실행한다. 제한 시간 안에 온 결과만 배치로 넘긴다.
func (c *Collector) collect(ctx context.Context, now Reading, at time.Time) {
	cycleCtx, cancel := context.WithTimeout(ctx, min(c.Interval/2, maxCycleLength))
	defer cancel()

	c.cycle++
	c.samples = nil
	c.listed = false
	c.drainLate()

	pending := 0
	for _, p := range c.base {
		pending += c.begin(cycleCtx, p, now)
	}
	for pending > 0 {
		select {
		case <-cycleCtx.Done():
			pending = 0
		case out := <-c.results:
			if out.cycle != c.cycle {
				c.settleLate(out)
				continue
			}
			if out.err != nil && ctx.Err() != nil {
				return // 종료 때문에 끊긴 호출이다
			}
			pending--
			reason := reasonError
			if cycleCtx.Err() != nil {
				reason = reasonTimeout // 제한 시간이 지나 끊긴 호출이다
			}
			c.settle(out, now, reason)
			if out.probe == c.base[baseProbes-1] && c.listed {
				for _, path := range slices.Sorted(maps.Keys(c.disks)) {
					pending += c.begin(cycleCtx, c.disks[path], now)
				}
			}
		}
	}
	if ctx.Err() != nil {
		return // 종료 중에 끊긴 호출은 실패로 세지 않는다
	}
	c.markTimeouts(now)

	if c.Extra != nil {
		c.samples = append(c.samples, c.Extra()...)
	}
	if !metric.ValidTime(at) {
		c.warnOnce("clock", "clock is not set, samples are not saved")
		return
	}
	if len(c.samples) > 0 {
		c.Sink.Enqueue(metric.Batch{Host: c.Host, At: at.UTC(), Samples: c.samples})
	}
}

// Backoff는 연속 실패 n회 뒤의 대기 시간이다. Docker 수집도 같은 간격을 쓴다.
func Backoff(interval time.Duration, failures int) time.Duration { return backoff(interval, failures) }

// begin은 시도할 때가 된 항목을 시작하고, 시작한 개수를 반환한다.
func (c *Collector) begin(ctx context.Context, p *probe, now Reading) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p.gone || !p.due(now.Mono, c.Interval) {
		return 0
	}
	p.start(ctx, c.cycle, now, c.results)
	return 1
}

// drainLate는 지난 주기에 늦게 돌아온 호출을 정리한다.
func (c *Collector) drainLate() {
	for {
		select {
		case out := <-c.results:
			c.settleLate(out)
		default:
			return
		}
	}
}

// settleLate는 늦은 결과를 버린다. 성공했으면 대기 없이 다시 시도하게 하고,
// 제한 시간에 끊긴 호출처럼 실패했으면 정해 둔 대기를 그대로 지킨다.
func (c *Collector) settleLate(out outcome) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out.probe.running = false
	if out.err == nil {
		out.probe.retryAt = 0
	} else {
		out.probe.status.Reason = reasonTimeout // 더는 멈춰 있지 않다
	}
	if out.probe.gone {
		maps.DeleteFunc(c.disks, func(_ string, p *probe) bool { return p == out.probe })
	}
}

// settle은 제시간에 온 결과를 반영한다. reason은 실패했을 때의 원인이다.
func (c *Collector) settle(out outcome, now Reading, reason string) {
	if out.err == nil {
		out.apply()
	}
	c.mu.Lock()
	before := out.probe.status.State
	out.probe.running = false
	if out.err == nil {
		out.probe.succeed(now)
	} else {
		out.probe.fail(now, c.Interval, reason)
	}
	c.mu.Unlock()
	c.logChange(before, out.probe.status, out.err)
}

// markTimeouts는 돌아오지 않은 호출을 down으로 바꾼다. 마운트 목록을 읽지
// 못했으면 정상이던 마운트는 unknown이 된다. 이미 실패한 마운트는 그대로 둔다.
func (c *Collector) markTimeouts(now Reading) {
	type change struct {
		before metric.State
		status ProbeStatus
	}
	var changes []change

	c.mu.Lock()
	for _, p := range slices.AppendSeq(slices.Clone(c.base), maps.Values(c.disks)) {
		before := p.status.State
		switch {
		case p.gone:
			continue
		case p.running && p.status.LastAttempt.Equal(now.Wall):
			p.fail(now, c.Interval, reasonTimeout)
		case p.running:
			p.status.Reason = reasonStuck
		case !c.listed && p.status.State == metric.StateUp && !slices.Contains(c.base, p):
			p.status.State = metric.StateUnknown
			p.status.Reason = ""
		}
		changes = append(changes, change{before, p.status})
	}
	c.mu.Unlock()

	for _, ch := range changes {
		c.logChange(ch.before, ch.status, errors.New(ch.status.Reason))
	}
}

func (c *Collector) logChange(before metric.State, status ProbeStatus, err error) {
	switch {
	case before != metric.StateDown && status.State == metric.StateDown:
		c.Logger.Warn("collector is down", slog.String("name", status.Name), slog.String("reason", status.Reason), slog.Any("error", err))
	case before == metric.StateDown && status.State == metric.StateUp:
		c.Logger.Info("collector recovered", slog.String("name", status.Name))
	}
}

func (c *Collector) warnOnce(key, message string) {
	if !c.warned[key] {
		c.warned[key] = true
		c.Logger.Warn(message)
	}
}

func (c *Collector) add(name, label string, value float64) {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return
	}
	c.samples = append(c.samples, metric.Sample{Metric: name, Label: label, Value: value})
}

func (c *Collector) useCPU(v timedValue[CPUTimes]) {
	if percent, ok := c.cpu.next(v.at, v.value, c.Interval); ok {
		c.add(MetricCPUUsage, "", percent)
	}
}

func (c *Collector) useMemory(m Memory) {
	c.add(MetricMemUsed, "", float64(m.Used))
	c.add(MetricMemTotal, "", float64(m.Total))
	c.add(MetricMemPercent, "", m.Percent)
}

func (c *Collector) useSwap(s Swap) {
	if s.Total > 0 {
		c.add(MetricSwapPercent, "", s.Percent)
	}
}

func (c *Collector) useNetwork(v timedValue[[]NetCounter]) {
	counters, truncated := selectInterfaces(c.goos, v.value)
	if truncated {
		c.warnOnce("interfaces", "too many network interfaces, some are not collected")
	}
	for _, s := range c.net.next(v.at, counters, c.Interval) {
		c.add(s.Metric, s.Label, s.Value)
	}
}

// useMounts는 마운트별 항목을 새 목록에 맞춘다. 사라진 마운트의 호출이 아직
// 멈춰 있으면 남겨 두어 전체 호출 수 상한에 포함한다.
func (c *Collector) useMounts(all []Mount) {
	mounts, truncated := selectMounts(c.goos, all)
	if truncated {
		c.warnOnce("mounts", "too many mounts, some are not collected")
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.listed = true
	for path, p := range c.disks {
		p.gone = !slices.ContainsFunc(mounts, func(m Mount) bool { return m.Path == path })
		if p.gone && !p.running {
			delete(c.disks, path)
		}
	}
	for _, m := range mounts {
		if _, ok := c.disks[m.Path]; ok || len(c.disks) >= maxMounts {
			continue
		}
		c.disks[m.Path] = newProbe("disk:"+m.Path, newTask(
			func(ctx context.Context) (DiskUsage, error) { return c.Source.DiskUsage(ctx, m.Path) },
			func(u DiskUsage) {
				c.add(MetricDiskUsed, m.Path, float64(u.Used))
				c.add(MetricDiskTotal, m.Path, float64(u.Total))
				c.add(MetricDiskPercent, m.Path, u.Percent)
			},
		))
	}
}
