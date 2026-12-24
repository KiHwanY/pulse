package docker

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/metric"
)

const (
	maxCycleLength = 5 * time.Second
	steadyRetry    = time.Minute
	settleAfter    = time.Minute // 새 컨테이너를 넣기까지 기다리는 시간
	loopWindow     = 10 * time.Minute
	loopCount      = 3
	maxTroubled    = 25 // 먼저 넣는 이상 컨테이너의 수
	troubleMemory  = 10 * time.Minute
)

// Options는 Poller의 설정이다. 모든 항목이 필수다.
type Options struct {
	Socket   string // 절대 경로
	Interval time.Duration
	Read     func() collector.Reading
	Logger   *slog.Logger
}

// Poller는 자기 고루틴에서 Docker를 읽는다. 호스트 수집은 준비된 값만 꺼내
// 가므로 Docker가 멈춰도 늦어지지 않는다.
type Poller struct {
	Options
	client *client
	parser parser
	id     *regexp.Regexp

	// 아래는 Run의 고루틴만 쓴다.
	version string // 비어 있으면 다시 확인한다
	known   map[string]*tracked
	trouble map[string]*trouble // 이름별. 상한을 넘을 때 남길 것을 고른다
	listed  bool                // 목록을 한 번이라도 읽었다
	offset  int                 // 이번에 먼저 읽을 컨테이너의 위치
	warned  bool
	retryAt time.Duration

	mu      sync.Mutex
	status  collector.ProbeStatus
	list    metric.Containers
	ready   []metric.Sample // 아직 꺼내지 않은 값
	readyAt time.Time
}

// tracked는 컨테이너 하나(ID별)에 대해 기억하는 것이다. 같은 이름으로 다시 만든
// 컨테이너는 ID가 달라 누적값이 섞이지 않는다.
type tracked struct {
	settled  bool // 값과 상태에 넣는다
	seenAt   time.Duration
	state    string
	watched  bool
	restarts []time.Duration // 최근의 재시작 흔적
	prev     counters
}

// New는 Poller를 만든다. 소켓에는 Run에서 연결한다.
func New(o Options) (*Poller, error) {
	if o.Socket == "" || o.Interval <= 0 || o.Read == nil || o.Logger == nil {
		return nil, errors.New("docker: all options are required")
	}
	return &Poller{
		Options: o,
		client:  newClient(o.Socket),
		parser:  newParser(),
		id:      regexp.MustCompile(`^[0-9a-f]{64}$`),
		known:   map[string]*tracked{},
		trouble: map[string]*trouble{},
		status:  collector.ProbeStatus{Name: collector.ProbeDocker, State: metric.StateUnknown},
	}, nil
}

// Take는 아직 꺼내지 않은 값을 반환한다. 절전에서 깨어났을 때처럼 오래된 값은
// 버린다.
func (p *Poller) Take() []metric.Sample {
	now := p.Read().Wall
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.ready
	p.ready = nil
	if now.Sub(p.readyAt).Abs() > 2*p.Interval {
		return nil
	}
	return out
}

// Status는 수집 상태와 컨테이너를 함께 반환한다. 읽지 못하고 있으면 컨테이너는
// 비어 있다.
func (p *Poller) Status() (collector.ProbeStatus, metric.Containers) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.status, p.list
}

// Join은 다른 수집 항목의 상태 뒤에 Docker를 붙인다. p가 nil이면 켜지 않은
// 것이다.
func (p *Poller) Join(probes []collector.ProbeStatus) ([]collector.ProbeStatus, metric.Containers) {
	if p == nil {
		return probes, metric.Containers{}
	}
	status, containers := p.Status()
	return append(probes, status), containers
}

// Run은 ctx가 취소될 때까지 수집 주기의 가운데마다 읽는다. 다음 수집 전에
// 끝나야 값이 그 배치에 들어간다.
func (p *Poller) Run(ctx context.Context) {
	defer p.client.close()
	timer := time.NewTimer(p.untilNext(0))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		started := p.Read().Mono
		p.cycle(ctx)
		if ctx.Err() != nil {
			return
		}
		// 타이머가 조금 일찍 깨어나도 같은 주기를 두 번 읽지 않게 한다.
		timer.Reset(p.untilNext(max(p.Interval/2-(p.Read().Mono-started), 0)))
	}
}

// untilNext는 적어도 skip이 지난 뒤 처음 오는 주기의 가운데까지 남은 시간이다.
func (p *Poller) untilNext(skip time.Duration) time.Duration {
	wall := p.Read().Wall
	from := wall.Add(skip)
	next := from.Truncate(p.Interval).Add(p.Interval / 2)
	if !next.After(from) {
		next = next.Add(p.Interval)
	}
	return next.Sub(wall)
}

func (p *Poller) cycle(ctx context.Context) {
	now := p.Read()
	if now.Mono+p.Interval/2 < p.retryAt {
		return
	}
	cycleCtx, cancel := context.WithTimeout(ctx, min(p.Interval*2/5, maxCycleLength))
	defer cancel()

	items, err := p.fetch(cycleCtx)
	if err != nil {
		if ctx.Err() == nil { // 종료 때문에 끊긴 요청은 실패가 아니다
			p.fail(now, reasonOf(err))
		}
		return
	}
	selected, stopped, omitted := p.choose(items, now)
	values, err := p.measure(cycleCtx, selected, now)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		p.fail(now, reasonOf(err))
		return
	}

	list := metric.Containers{List: make([]metric.Container, 0, len(selected)), Stopped: stopped, Omitted: omitted}
	for _, s := range selected {
		s.Looping = s.track.looping(now.Mono)
		list.List = append(list.List, s.Container)
	}
	slices.SortFunc(list.List, func(a, b metric.Container) int { return cmp.Compare(a.Name, b.Name) })
	p.succeed(now, list, values)
}

func (p *Poller) fetch(ctx context.Context) ([]summary, error) {
	if p.version == "" {
		version, err := p.client.version(ctx)
		if err != nil {
			return nil, err
		}
		p.version = version
	}
	return p.client.list(ctx, p.version)
}

// candidate는 목록에 넣을 수 있는 컨테이너다.
type candidate struct {
	metric.Container
	id      string
	track   *tracked
	rank    int
	beganAt time.Duration // 이상이 생긴 때. rankTroubled일 때만 쓴다
}

// 상한을 넘을 때 남길 순서다. 꺼진 것을 알리려면 이상이 있는 것부터 남겨야 한다.
// 다만 지우지 않은 실패 컨테이너가 쌓여도 실행 중인 것을 모두 밀어내지는 않게 한다.
const (
	rankTroubled = iota // 최대 maxTroubled개
	rankNormal
	rankMoreTroubled
	rankLongExited // 예전부터 꺼져 있던 것
)

// trouble은 이름 하나의 최근 이상이다. 같은 이름으로 다시 만들어도 이어진다.
type trouble struct {
	beganAt, lastAt time.Duration
	active          bool
}

// troubled는 지금 이상이 있는지 알려준다. 예전부터 꺼져 있던 것은 빼고 센다.
func (c candidate) troubled() bool {
	return c.Watched && c.Failed() || c.Health == metric.HealthUnhealthy
}

// exited는 꺼졌으면 1이다. 이름이 겹치면 실행 중인 것을 남긴다.
func (c candidate) exited() int {
	if c.State == metric.ContainerExited {
		return 1
	}
	return 0
}

// noteTrouble은 이름별로 이상이 생긴 때를 기억한다. 살아난 뒤에도 잠시 기억해
// 복구를 확인하기 전에 목록에서 빠지지 않게 한다.
func (p *Poller) noteTrouble(candidates []candidate, now time.Duration) {
	troubled := map[string]bool{}
	for _, c := range candidates {
		if c.troubled() {
			troubled[c.Name] = true
		}
	}
	for name := range troubled {
		t := p.trouble[name]
		if t == nil {
			t = &trouble{}
			p.trouble[name] = t
		}
		if !t.active {
			t.active, t.beganAt = true, now
		}
		t.lastAt = now
	}
	for name, t := range p.trouble {
		if !troubled[name] {
			t.active = false
			if now-t.lastAt > troubleMemory {
				delete(p.trouble, name)
			}
		}
	}
}

// arrange는 남길 순서로 정렬하고 겹치는 이름을 뺀다.
func (p *Poller) arrange(candidates []candidate, now time.Duration) []candidate {
	p.noteTrouble(candidates, now)
	for i := range candidates {
		c := &candidates[i]
		c.rank = rankNormal
		if t := p.trouble[c.Name]; t != nil {
			c.rank, c.beganAt = rankTroubled, t.beganAt
		} else if c.State == metric.ContainerExited {
			c.rank = rankLongExited
		}
	}
	order := func(a, b candidate) int {
		return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(b.beganAt, a.beganAt), cmp.Compare(a.Name, b.Name),
			cmp.Compare(a.exited(), b.exited()))
	}
	slices.SortFunc(candidates, order)
	names := map[string]bool{}
	candidates = slices.DeleteFunc(candidates, func(c candidate) bool {
		seen := names[c.Name] // 이름을 바꾸는 순간에는 겹칠 수 있다
		names[c.Name] = true
		return seen
	})
	for i := maxTroubled; i < len(candidates) && candidates[i].rank == rankTroubled; i++ {
		candidates[i].rank = rankMoreTroubled
	}
	slices.SortFunc(candidates, order)
	return candidates
}

// choose는 기억을 새 목록에 맞추고, 상태를 보여줄 컨테이너를 고른다. 의도한
// 중지와 만들기만 한 것은 수만 센다.
func (p *Poller) choose(items []summary, now collector.Reading) (selected []candidate, stopped, omitted int) {
	present := make(map[string]bool, len(items))
	for _, item := range items {
		c := p.parser.container(item)
		if c.Name == "" || !p.id.MatchString(item.ID) || present[item.ID] {
			continue
		}
		present[item.ID] = true
		t := p.known[item.ID]
		if t == nil {
			t = &tracked{seenAt: now.Mono, settled: !p.listed} // 시작할 때 이미 있던 것은 바로 넣는다
			p.known[item.ID] = t
		}
		t.see(c.State, now.Mono)
		// 재배포 중의 임시 이름과 짧은 작업이 시계열을 만들지 않게 한다.
		if t.settled = t.settled || now.Mono-t.seenAt >= settleAfter; !t.settled {
			continue
		}
		c.Watched = t.watched
		switch c.State {
		case metric.ContainerRunning, metric.ContainerPaused, metric.ContainerRestarting:
			selected = append(selected, candidate{Container: c, id: item.ID, track: t})
		case metric.ContainerExited:
			if c.Failed() {
				selected = append(selected, candidate{Container: c, id: item.ID, track: t})
			} else {
				stopped++
			}
		case "removing":
		default:
			stopped++
		}
	}
	p.listed = true
	for id := range p.known {
		if !present[id] {
			delete(p.known, id)
		}
	}

	selected = p.arrange(selected, now.Mono)
	if len(selected) > metric.MaxContainers {
		for _, c := range selected[metric.MaxContainers:] {
			if c.rank == rankLongExited {
				stopped++
			} else {
				omitted++
			}
		}
		selected = selected[:metric.MaxContainers]
	}
	if omitted > 0 && !p.warned {
		p.warned = true
		p.Logger.Warn("too many containers, some are not collected", slog.Int("limit", metric.MaxContainers))
	}
	return selected, stopped, omitted
}

// see는 목록에서 본 상태를 기억한다.
func (t *tracked) see(state string, now time.Duration) {
	switch state {
	case metric.ContainerRestarting:
		t.restart(now)
		t.watched = true
	case metric.ContainerRunning, metric.ContainerPaused:
		if t.state == metric.ContainerExited {
			t.restart(now)
		}
		t.watched = true
	}
	t.state = state
}

// restart는 재시작의 흔적을 한 번의 확인에 하나만 남긴다. Docker는 재시작
// 간격을 0.1초에서 1분까지 늘리므로 상태만 보면 놓치거나 깜박인다.
func (t *tracked) restart(now time.Duration) {
	if n := len(t.restarts); n > 0 && t.restarts[n-1] == now {
		return
	}
	t.restarts = append(t.restarts, now)
	if len(t.restarts) > loopCount {
		t.restarts = slices.Delete(t.restarts, 0, len(t.restarts)-loopCount)
	}
}

func (t *tracked) looping(now time.Duration) bool {
	return len(t.restarts) == loopCount && now-t.restarts[0] <= loopWindow
}

// measurement는 컨테이너 하나를 읽은 결과다.
type measurement struct {
	at    collector.Reading
	stats stats
	err   error
	done  bool
}

// measure는 실행 중인 컨테이너의 지표를 읽는다. 하나라도 읽었거나 읽을 것이
// 없으면 에러가 아니다.
func (p *Poller) measure(ctx context.Context, selected []candidate, now collector.Reading) ([]metric.Sample, error) {
	running := slices.DeleteFunc(slices.Clone(selected), func(c candidate) bool { return c.State != metric.ContainerRunning })
	n := len(running)
	if n == 0 {
		return nil, nil
	}
	offset := p.offset % n
	results := make([]measurement, n)
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(maxParallel, n) {
		wg.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				at := p.Read()
				s, err := p.client.stats(ctx, p.version, running[(offset+i)%n].id)
				results[i] = measurement{at, s, err, true}
			}
		})
	}
	wg.Wait()

	var out []metric.Sample
	var firstErr error
	read, asked := 0, 0
	for i, r := range results {
		if !r.done {
			continue
		}
		asked++
		if r.err != nil {
			// 그 사이에 꺼지거나 삭제된 것은 실패가 아니다.
			if firstErr == nil && !errors.Is(r.err, errGone) {
				firstErr = r.err
			}
			continue
		}
		read++
		c := running[(offset+i)%n]
		cur, prev := r.stats.counters(r.at), c.track.prev
		if cur.cpu > 0 || prev.cpu == 0 { // 재시작하는 순간의 빈 값이 다음 비교를 가리지 않게 한다
			c.track.prev = cur
		}
		if cur.restarted(prev) {
			c.track.restart(now.Mono)
		}
		out = append(out, samples(c.Name, r.stats, prev, cur, collector.Steady(prev.at, cur.at, p.Interval))...)
	}
	if ctx.Err() != nil {
		p.offset = offset + asked // 시간이 모자라면 다음에는 못 읽은 것부터 읽는다
	}
	if read == 0 && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

func (p *Poller) succeed(now collector.Reading, list metric.Containers, values []metric.Sample) {
	p.retryAt = 0
	p.mu.Lock()
	recovered := p.status.State == metric.StateDown
	p.status = collector.ProbeStatus{Name: collector.ProbeDocker, State: metric.StateUp, LastAttempt: now.Wall, LastSuccess: now.Wall}
	p.list, p.ready, p.readyAt = list, values, now.Wall
	p.mu.Unlock()
	if recovered {
		p.Logger.Info("collector recovered", slog.String("name", collector.ProbeDocker))
	}
}

// retryDelay는 다음 시도까지의 시간이다. Docker의 재시작은 대개 1분 안에
// 끝나므로 그동안은 매 주기 시도하고, 그 뒤부터 간격을 늘린다.
func retryDelay(interval time.Duration, failures int) time.Duration {
	return collector.Backoff(interval, max(failures-int(steadyRetry/interval), 1))
}

func (p *Poller) fail(now collector.Reading, reason string) {
	p.version = "" // Docker가 바뀌었을 수 있다
	p.mu.Lock()
	first := p.status.State != metric.StateDown
	p.status.State, p.status.Reason, p.status.LastAttempt = metric.StateDown, reason, now.Wall
	p.status.ConsecutiveFailures++
	p.retryAt = now.Mono + retryDelay(p.Interval, p.status.ConsecutiveFailures)
	p.list = metric.Containers{}
	p.mu.Unlock()
	if first {
		p.Logger.Warn("collector is down", slog.String("name", collector.ProbeDocker), slog.String("reason", reason))
	}
}
