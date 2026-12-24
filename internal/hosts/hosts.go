// Package hosts는 이 서버와 다른 호스트의 최근 값과 상태를 메모리에 둔다.
// 저장이 멈춰도 상태 판단, 화면, 알림이 계속되게 하기 위해서다.
package hosts

import (
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/metric"
	"github.com/KiHwanY/pulse/internal/report"
)

const (
	// MaxNames는 다른 호스트의 최대 개수다.
	MaxNames = 15

	// 에이전트의 재시도 간격은 최대 60초다. 그보다 길게 기다려 서버의 재시작이
	// 다운으로 보이지 않게 한다.
	startGrace     = 90 * time.Second
	minDownAfter   = 30 * time.Second
	conflictMemory = 5 * time.Minute

	maxSkew  = time.Minute   // 시계가 이보다 다르면 배치를 버린다
	maxAge   = 2 * time.Hour // 에이전트의 버퍼는 1시간이다
	maxAhead = time.Minute
)

// 보고를 받지 않은 이유다.
var (
	ErrUnknownHost = errors.New("host is not in the list")
	ErrConflict    = errors.New("another agent is using this host name")
	ErrBusy        = errors.New("write queue is full")
)

// Status는 호스트 하나의 상태다. 슬라이스는 함께 쓰므로 고치면 안 된다.
type Status struct {
	Name       string
	Local      bool
	State      metric.State            // unknown(확인 중), up, down. 이 서버는 항상 up
	Interval   time.Duration           // 보고받은 수집 주기. 아직 모르면 이 서버의 주기
	LastSeen   time.Time               // 마지막 보고를 받은 서버 시각. 없으면 zero
	Skew       time.Duration           // 에이전트 시계 - 서버 시계
	Conflict   bool                    // 최근에 같은 이름의 다른 에이전트를 거부했다
	Collectors []collector.ProbeStatus // 컨테이너를 수집하면 docker가 있다
	Containers metric.Containers
	Latest     metric.Batch  // 시각이 가장 늦은 배치. 없으면 At이 zero
	BatchAge   time.Duration // Latest를 받은 뒤 지난 시간(단조 시계). 아직 없으면 첫 보고나 시작부터 센다
}

// Rejecting은 시계가 많이 달라 값을 버리고 있는지 알려준다.
func (s Status) Rejecting() bool { return s.Skew.Abs() > maxSkew }

// Docker는 컨테이너 수집의 상태를 찾는다. 켜지 않은 호스트면 ok가 false다.
func (s Status) Docker() (status collector.ProbeStatus, ok bool) {
	i := slices.IndexFunc(s.Collectors, func(p collector.ProbeStatus) bool { return p.Name == collector.ProbeDocker })
	if i < 0 {
		return collector.ProbeStatus{}, false
	}
	return s.Collectors[i], true
}

// Queue는 배치를 저장할 곳이다. storage.Writer가 구현한다.
type Queue interface {
	Enqueue(b metric.Batch)
	Offer(batches []metric.Batch) bool
}

// Options는 Registry의 설정이다. 모든 항목이 필수다.
type Options struct {
	Local    string
	Interval time.Duration
	Names    []string                                            // 허용한 다른 호스트
	Probes   func() ([]collector.ProbeStatus, metric.Containers) // 이 서버의 수집 상태
	Read     func() (wall time.Time, mono time.Duration)
	Queue    Queue
	Logger   *slog.Logger
}

// Registry는 허용한 호스트의 목록과 상태다. 목록은 바뀌지 않는다.
type Registry struct {
	opts    Options
	started time.Duration

	mu    sync.Mutex
	hosts []*host // 이 서버가 처음, 나머지는 설정 순서
}

type host struct {
	status   Status
	seen     bool
	seenAt   time.Duration
	latestAt time.Duration

	instance, previous string // 지금 받는 에이전트와 방금 밀려난 에이전트
	refused            bool
	refusedAt          time.Duration
}

// New는 Registry를 만든다.
func New(o Options) (*Registry, error) {
	if o.Local == "" || o.Interval <= 0 || o.Probes == nil || o.Read == nil || o.Queue == nil || o.Logger == nil {
		return nil, errors.New("hosts: all options are required")
	}
	if len(o.Names) > MaxNames {
		return nil, errors.New("hosts: too many hosts")
	}
	r := &Registry{opts: o}
	_, r.started = o.Read()
	for _, name := range append([]string{o.Local}, o.Names...) {
		if r.find(name) != nil {
			return nil, errors.New("hosts: host names must be unique")
		}
		r.hosts = append(r.hosts, &host{latestAt: r.started, status: Status{Name: name, Local: name == o.Local, Interval: o.Interval}})
	}
	return r, nil
}

func (r *Registry) find(name string) *host {
	i := slices.IndexFunc(r.hosts, func(h *host) bool { return h.status.Name == name })
	if i < 0 {
		return nil
	}
	return r.hosts[i]
}

// Allowed는 보고를 받을 수 있는 이름인지 알려준다. 이 서버의 이름은 받지 않는다.
func (r *Registry) Allowed(name string) bool {
	h := r.find(name)
	return h != nil && !h.status.Local
}

// Enqueue는 이 서버가 수집한 배치를 받는다.
func (r *Registry) Enqueue(b metric.Batch) {
	_, mono := r.opts.Read()
	r.mu.Lock()
	// 이 서버의 시계는 뒤로 갈 수 있다. 시각과 관계없이 마지막에 받은 것을 쓴다.
	r.hosts[0].status.Latest, r.hosts[0].latestAt = b, mono
	r.mu.Unlock()
	r.opts.Queue.Enqueue(b)
}

// Accept는 형식 검증을 통과한 보고를 반영하고 배치를 저장 대기열에 넣는다.
// ErrBusy여도 상태와 최근 값은 갱신한다. 저장이 멈춰도 화면과 알림은 계속되어야
// 한다.
func (r *Registry) Accept(name string, rep report.Report) (report.Result, error) {
	if !r.Allowed(name) {
		return report.Result{}, ErrUnknownHost
	}
	wall, mono := r.opts.Read()
	skew := rep.SentAt.Sub(wall)
	batches, result := selectBatches(name, rep, wall, skew)

	r.mu.Lock()
	defer r.mu.Unlock()
	h := r.find(name)
	if rep.Instance == h.previous && h.state(mono, r.started) != metric.StateDown {
		if !h.conflict(mono) {
			r.opts.Logger.Warn("two agents use the same host name", slog.String("host", name))
		}
		h.refused, h.refusedAt = true, mono
		return report.Result{}, ErrConflict
	}
	if rep.Instance != h.instance {
		h.instance, h.previous = rep.Instance, h.instance
	}

	before := h.status.Rejecting()
	if !h.seen {
		h.latestAt = mono
	}
	h.seen, h.seenAt = true, mono
	h.status.LastSeen, h.status.Skew = wall, skew
	h.status.Interval, h.status.Collectors, h.status.Containers = rep.Interval(), rep.Probes(), rep.Containers()
	if len(batches) > 0 {
		newest := slices.MaxFunc(batches, func(a, b metric.Batch) int { return a.At.Compare(b.At) })
		if h.isCurrent(newest.At, rep) {
			h.status.Latest, h.latestAt = newest, mono
		}
	}
	if now := h.status.Rejecting(); now != before {
		if now {
			r.opts.Logger.Warn("agent clock is off, its values are not saved", slog.String("host", name), slog.Duration("skew", skew.Round(time.Second)))
		} else {
			r.opts.Logger.Info("agent clock is right again", slog.String("host", name))
		}
	}
	if len(batches) > 0 && !r.opts.Queue.Offer(batches) {
		return report.Result{}, ErrBusy
	}
	return result, nil
}

// isCurrent는 배치가 현재 값인지 알려준다. 밀린 과거 값은 현재 값이 아니다.
// 시계가 뒤로 바로잡히면 새 값의 시각이 지난 값보다 앞서므로, 방금 수집한
// 것이면 시각의 순서와 관계없이 현재 값으로 본다.
func (h *host) isCurrent(at time.Time, rep report.Report) bool {
	latest := h.status.Latest.At
	return at.After(latest) || !at.Equal(latest) && rep.SentAt.Sub(at) <= rep.Interval()
}

// selectBatches는 받을 수 있는 시각의 배치만 고른다. 미래의 배치는 보존 기간이
// 지나도 지워지지 않으므로 반드시 막아야 한다. 시각을 고쳐서 받지는 않는다.
// 다시 보낸 배치가 다른 시각에 저장되기 때문이다.
func selectBatches(name string, rep report.Report, wall time.Time, skew time.Duration) ([]metric.Batch, report.Result) {
	var result report.Result
	if skew.Abs() > maxSkew {
		if result.Rejected = len(rep.Batches); result.Rejected > 0 {
			result.Reason = report.ReasonClockSkew
		}
		return nil, result
	}
	batches := make([]metric.Batch, 0, len(rep.Batches))
	for _, raw := range rep.Batches {
		at := time.Unix(raw.At, 0)
		if at.Before(wall.Add(-maxAge)) || at.After(wall.Add(maxAhead)) || !metric.ValidTime(at) {
			result.Rejected++
			result.Reason = report.ReasonOutOfRange
			continue
		}
		result.Accepted++
		if b := raw.ForHost(name); len(b.Samples) > 0 {
			batches = append(batches, b)
		}
	}
	return batches, result
}

// state는 받은 시각(단조 시계)으로 판단한다. 벽시계가 바뀌어도 달라지지 않는다.
func (h *host) state(mono, started time.Duration) metric.State {
	switch {
	case h.status.Local:
		return metric.StateUp
	case h.seen && mono-h.seenAt <= max(3*h.status.Interval, minDownAfter):
		return metric.StateUp
	case !h.seen && mono-started < startGrace:
		return metric.StateUnknown
	default:
		return metric.StateDown
	}
}

func (h *host) conflict(mono time.Duration) bool {
	return h.refused && mono-h.refusedAt <= conflictMemory
}

// Snapshot은 모든 호스트의 현재 상태를 반환한다.
func (r *Registry) Snapshot() []Status {
	probes, containers := r.opts.Probes()
	_, mono := r.opts.Read()
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Status, 0, len(r.hosts))
	for _, h := range r.hosts {
		s := h.status
		s.State, s.Conflict = h.state(mono, r.started), h.conflict(mono)
		if s.Local {
			s.Collectors, s.Containers = probes, containers
		}
		if h.seen || s.Local {
			s.BatchAge = mono - h.latestAt
		}
		out = append(out, s)
	}
	return out
}
