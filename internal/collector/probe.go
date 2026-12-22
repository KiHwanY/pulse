package collector

import (
	"context"
	"fmt"
	"time"

	"github.com/KiHwanY/pulse/internal/storage"
)

const maxBackoff = 5 * time.Minute

// 수집 실패의 원인이다.
const (
	reasonTimeout = "timeout" // 제한 시간을 넘김
	reasonStuck   = "stuck"   // 제한 시간을 넘긴 호출이 아직 돌아오지 않음
	reasonError   = "error"
)

// ProbeStatus는 수집 항목 하나의 상태다.
type ProbeStatus struct {
	Name                string // cpu, memory, swap, network, disk, disk:/경로
	State               storage.State
	LastAttempt         time.Time // 없으면 zero
	LastSuccess         time.Time // 없으면 zero
	ConsecutiveFailures int
	Reason              string // "", "timeout", "stuck", "error"
}

// task는 지표를 읽고, 결과를 반영할 함수를 반환한다. task는 별도 고루틴에서,
// 반환된 함수는 수집 루프에서 실행된다. 늦게 돌아온 결과의 함수는 버려진다.
type task func(ctx context.Context) (apply func(), err error)

// newTask는 읽기와 반영을 묶는다.
func newTask[T any](read func(context.Context) (T, error), use func(T)) task {
	return func(ctx context.Context) (func(), error) {
		v, err := read(ctx)
		if err != nil {
			return nil, err
		}
		return func() { use(v) }, nil
	}
}

// probe는 독립된 수집 항목 하나다. 수집 루프만 고친다.
type probe struct {
	run     task
	status  ProbeStatus
	running bool          // 호출이 아직 돌아오지 않았다
	retryAt time.Duration // 이 시각(단조 시계) 전에는 다시 시도하지 않는다
	gone    bool          // 마운트가 사라졌다. 호출이 돌아오면 지운다
}

type outcome struct {
	probe *probe
	cycle int
	apply func()
	err   error
}

// start는 호출을 고루틴에서 시작한다. 시스템 호출은 취소할 수 없어 이
// 고루틴은 ctx가 취소돼도 남을 수 있다. 그래서 항목마다 하나만 띄우고,
// results의 버퍼는 전체 항목 수 이상이어야 한다. 그러면 듣는 쪽이 없어도
// 전송이 막히지 않는다.
func (p *probe) start(ctx context.Context, cycle int, at Reading, results chan<- outcome) {
	p.running = true
	p.status.LastAttempt = at.Wall
	go func() {
		out := outcome{probe: p, cycle: cycle}
		defer func() {
			if r := recover(); r != nil {
				out.apply, out.err = nil, fmt.Errorf("panic: %v", r)
			}
			results <- out
		}()
		out.apply, out.err = p.run(ctx)
	}()
}

// due는 이번 주기에 시도할지 알려준다. 주기마다 깨어나는 시각이 조금씩
// 어긋나도 한 주기를 더 기다리지 않도록 반 주기를 여유로 둔다.
func (p *probe) due(now, interval time.Duration) bool {
	return !p.running && now+interval/2 >= p.retryAt
}

func (p *probe) succeed(at Reading) {
	p.status.State = storage.StateUp
	p.status.LastSuccess = at.Wall
	p.status.ConsecutiveFailures = 0
	p.status.Reason = ""
	p.retryAt = 0
}

func (p *probe) fail(at Reading, interval time.Duration, reason string) {
	p.status.State = storage.StateDown
	p.status.ConsecutiveFailures++
	p.status.Reason = reason
	p.retryAt = at.Mono + backoff(interval, p.status.ConsecutiveFailures)
}

// backoff는 연속 실패 n회 뒤의 대기 시간이다: 주기 × 2^(n-1), 최대 5분.
func backoff(interval time.Duration, failures int) time.Duration {
	delay := interval
	for range failures - 1 {
		if delay >= maxBackoff {
			break
		}
		delay *= 2
	}
	return min(delay, maxBackoff)
}
