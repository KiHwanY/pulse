package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"syscall"
	"time"
)

const (
	queueCapacity  = 60
	maxQueued      = 3 // 이보다 많이 밀리면 저장이 늦은 것이다
	minRetryDelay  = time.Second
	maxRetryDelay  = time.Minute
	finalFlushTime = 5 * time.Second

	// 시계가 이만큼 연속으로 맞아야 보존 삭제를 시작한다. 시계가 잘못되어
	// 데이터를 대량으로 지우는 일을 막는다.
	clockTrustPeriod = time.Hour
	maxClockDrift    = time.Minute
)

// State는 수집이나 저장의 현재 상태다.
type State string

// 가능한 상태다.
const (
	StateUnknown State = "unknown" // 아직 시도하지 않음
	StateUp      State = "up"
	StateDown    State = "down"
)

// WriterOptions는 Writer의 설정이다.
type WriterOptions struct {
	Retention time.Duration // 0이면 삭제하지 않는다
	Read      func() (wall time.Time, mono time.Duration)
	Logger    *slog.Logger
}

// WriterStatus는 저장 상태다.
type WriterStatus struct {
	State               State
	LastSuccess         time.Time // 없으면 zero
	ConsecutiveFailures int
	Reason              string // "", "disk_full", "error"
	Queued              int
	Dropped             int // 대기열이 넘쳐 버린 배치 수
	Stats               Stats
}

// Delayed는 저장이 실패를 알리지 않고 멈췄는지 알려준다. 디스크가 응답하지
// 않으면 저장 호출이 돌아오지 않아 상태가 up으로 남는다.
func (s WriterStatus) Delayed() bool { return s.State != StateDown && s.Queued > maxQueued }

// Writer는 배치를 대기열에 받아 고루틴 하나에서 저장한다. 저장이 느리거나
// 실패해도 수집은 막히지 않는다.
type Writer struct {
	store  Store
	opts   WriterOptions
	wake   chan struct{}
	clock  clockCheck
	warned bool // 시계열 상한 경고를 이미 남겼는지

	alertsFailed bool // 알림 상태 저장이 실패하고 있다

	mu       sync.Mutex
	queue    []Batch
	inflight int // queue 앞쪽에서 지금 저장 중인 배치 수
	evicted  int // 저장 중에 밀려난 배치 수. 저장이 실패하면 버린 것이 된다
	latest   Batch
	alerts   []byte // 아직 저장하지 못한 알림 상태
	status   WriterStatus
}

// NewWriter는 Writer를 만든다. Run을 불러야 저장을 시작한다.
func NewWriter(s Store, o WriterOptions) *Writer {
	return &Writer{
		store:  s,
		opts:   o,
		wake:   make(chan struct{}, 1),
		status: WriterStatus{State: StateUnknown},
	}
}

// Enqueue는 배치를 대기열에 넣고 바로 돌아온다. 가득 차면 가장 오래된 배치를
// 버린다. 저장할 수 없는 배치는 묶음 전체를 막지 않도록 여기서 거른다.
func (w *Writer) Enqueue(b Batch) {
	if !validBatch(b) {
		w.opts.Logger.Warn("batch rejected: invalid host or time")
		return
	}

	w.mu.Lock()
	firstDrop := false
	if len(w.queue) >= queueCapacity {
		w.queue = w.queue[1:]
		if w.inflight > 0 {
			w.inflight--
			w.evicted++
		} else {
			firstDrop = w.status.Dropped == 0
			w.status.Dropped++
		}
	}
	w.queue = append(w.queue, b)
	w.latest = b
	w.mu.Unlock()

	if firstDrop {
		w.opts.Logger.Warn("write queue is full, dropping oldest batches", slog.Int("capacity", queueCapacity))
	}
	w.signal()
}

func (w *Writer) signal() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// SaveAlerts는 저장할 알림 상태를 맡기고 바로 돌아온다. 아직 저장하지 않은
// 이전 상태는 버린다.
func (w *Writer) SaveAlerts(state []byte) {
	w.mu.Lock()
	w.alerts = state
	w.mu.Unlock()
	w.signal()
}

// Latest는 마지막으로 받아들인 배치를 반환한다. 저장이 실패해도 갱신된다.
// Samples는 넘긴 쪽과 함께 쓰는 슬라이스이므로 양쪽 모두 고치면 안 된다.
func (w *Writer) Latest() (Batch, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.latest, !w.latest.At.IsZero()
}

// Status는 현재 저장 상태의 복사본을 반환한다. 데이터베이스를 건드리지 않아
// 저장이 멈춰 있어도 바로 돌아온다.
func (w *Writer) Status() WriterStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	status := w.status
	status.Queued = len(w.queue)
	return status
}

// Run은 ctx가 취소될 때까지 대기열을 저장한다. 취소되면 남은 배치를 한 번 더
// 저장하고 끝나며, 그 저장이 실패하면 에러를 반환한다.
func (w *Writer) Run(ctx context.Context) error {
	w.refreshStats(ctx)

	retry := time.NewTimer(0)
	retry.Stop()
	defer retry.Stop()
	delay := time.Duration(0)

	for {
		// 재시도를 기다리는 동안에는 새 배치가 와도 바로 쓰지 않는다.
		wake := w.wake
		if delay > 0 {
			wake = nil
		}
		select {
		case <-ctx.Done():
			return w.finalFlush(ctx)
		case <-wake:
		case <-retry.C:
		}
		if ctx.Err() != nil {
			continue // select가 취소보다 다른 신호를 먼저 골랐다
		}

		if err := w.flush(ctx); err != nil {
			if ctx.Err() != nil {
				continue // 종료 중이다. 위에서 마지막 저장을 한다
			}
			delay = min(max(delay*2, minRetryDelay), maxRetryDelay)
			retry.Reset(delay)
			continue
		}
		delay = 0
		w.flushAlerts(ctx)
		w.maintain(ctx)
		w.refreshStats(ctx)
	}
}

func (w *Writer) finalFlush(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalFlushTime)
	defer cancel()
	err := w.flush(ctx)
	w.flushAlerts(ctx)
	if err != nil {
		return fmt.Errorf("save remaining batches: %w", err)
	}
	return nil
}

// flushAlerts는 맡아 둔 알림 상태를 저장한다. 실패하면 다음 저장 때 다시
// 시도하고, 지표의 저장 상태에는 영향을 주지 않는다.
func (w *Writer) flushAlerts(ctx context.Context) {
	w.mu.Lock()
	state := w.alerts
	w.alerts = nil
	w.mu.Unlock()
	if state == nil {
		return
	}
	err := w.store.PutAlertState(ctx, state)
	if err != nil {
		w.mu.Lock()
		if w.alerts == nil {
			w.alerts = state
		}
		w.mu.Unlock()
		if !w.alertsFailed && ctx.Err() == nil {
			w.opts.Logger.Warn("save alert state failed", slog.Any("error", err))
		}
	}
	w.alertsFailed = err != nil
}

// flush는 대기열에 있는 배치를 트랜잭션 하나로 저장한다. 실패하면 배치는
// 대기열에 그대로 남는다. 같은 시각은 덮어쓰므로 다시 저장해도 중복되지 않는다.
func (w *Writer) flush(ctx context.Context) error {
	w.mu.Lock()
	batches := append([]Batch(nil), w.queue...)
	w.inflight = len(batches)
	w.mu.Unlock()
	if len(batches) == 0 {
		return nil
	}

	result, err := w.store.Append(ctx, batches)
	wall, _ := w.opts.Read()

	w.mu.Lock()
	before := w.status.State
	if err == nil {
		w.queue = w.queue[w.inflight:]
		w.status.State = StateUp
		w.status.LastSuccess = wall
		w.status.ConsecutiveFailures = 0
		w.status.Reason = ""
	} else {
		w.status.Dropped += w.evicted
		w.status.State = StateDown
		w.status.ConsecutiveFailures++
		w.status.Reason = failureReason(err)
	}
	w.inflight, w.evicted = 0, 0
	w.mu.Unlock()

	switch {
	case err != nil && before != StateDown:
		w.opts.Logger.Warn("storage is down", slog.Any("error", err))
	case err == nil && before == StateDown:
		w.opts.Logger.Info("storage recovered", slog.Int("batches", len(batches)))
	}
	if result.Dropped > 0 && !w.warned {
		w.warned = true
		w.opts.Logger.Warn("samples dropped: too many series or invalid names or values", slog.Int("samples", result.Dropped))
	}
	return err
}

func failureReason(err error) string {
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		return "disk_full"
	}
	return "error"
}

// maintain의 실패는 저장을 막지 않는다. 다음 주기에 다시 시도한다.
func (w *Writer) maintain(ctx context.Context) {
	wall, mono := w.opts.Read()
	request := MaintainRequest{Now: wall}
	if w.clock.trusted(wall, mono) {
		request.Retention = w.opts.Retention
	}
	if _, err := w.store.Maintain(ctx, request); err != nil && ctx.Err() == nil {
		w.opts.Logger.Warn("storage maintenance failed", slog.Any("error", err))
	}
}

func (w *Writer) refreshStats(ctx context.Context) {
	stats, err := w.store.Stats(ctx)
	if err != nil {
		if ctx.Err() == nil {
			w.opts.Logger.Warn("read storage stats failed", slog.Any("error", err))
		}
		return
	}
	w.mu.Lock()
	w.status.Stats = stats
	w.mu.Unlock()
}

// clockCheck는 벽시계가 단조 시계와 같은 속도로 흘렀는지 지켜본다.
type clockCheck struct {
	started  bool
	lastWall time.Time
	lastMono time.Duration
	since    time.Duration // 이때부터 계속 맞았다
}

func (c *clockCheck) trusted(wall time.Time, mono time.Duration) bool {
	drift := wall.Sub(c.lastWall) - (mono - c.lastMono)
	if !c.started || drift.Abs() > maxClockDrift {
		c.since = mono
	}
	c.started, c.lastWall, c.lastMono = true, wall, mono
	return mono-c.since >= clockTrustPeriod
}
