package agent

import (
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/KiHwanY/pulse/internal/metric"
)

const (
	bufferCapacity = 360
	bufferAge      = time.Hour
)

// buffer는 아직 보내지 못한 배치를 메모리에 둔다. 수집을 막지 않는다.
type buffer struct {
	mono   func() time.Duration
	logger *slog.Logger
	wake   chan struct{} // 새 배치가 들어왔다

	mu      sync.Mutex
	items   []buffered // 오래된 것부터
	nextID  uint64
	dropped bool // 버렸다는 로그를 이미 남겼는지
}

type buffered struct {
	id    uint64
	at    time.Duration
	batch metric.Batch
}

func newBuffer(mono func() time.Duration, logger *slog.Logger) *buffer {
	return &buffer{mono: mono, logger: logger, wake: make(chan struct{}, 1)}
}

// Enqueue는 collector.Sink를 구현한다.
func (b *buffer) Enqueue(batch metric.Batch) {
	now := b.mono()
	b.mu.Lock()
	b.trim(now, bufferCapacity-1)
	b.nextID++
	b.items = append(b.items, buffered{b.nextID, now, batch})
	b.mu.Unlock()
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// trim은 1시간이 지난 배치와 capacity를 넘는 배치를 오래된 것부터 버린다. mu를
// 잡고 부른다.
func (b *buffer) trim(now time.Duration, capacity int) {
	n := max(0, len(b.items)-capacity)
	for n < len(b.items) && now-b.items[n].at > bufferAge {
		n++
	}
	if n == 0 {
		return
	}
	b.items = slices.Delete(b.items, 0, n)
	if !b.dropped {
		b.dropped = true
		b.logger.Warn("buffer is full, dropping the oldest samples")
	}
}

// newest는 최신 배치부터 최대 limit개를 반환한다. 오래된 것부터 보내면 복구
// 직후 서버가 지난 값을 현재 값으로 본다.
func (b *buffer) newest(limit int) []buffered {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.trim(b.mono(), bufferCapacity)
	out := slices.Clone(b.items[max(0, len(b.items)-limit):])
	slices.Reverse(out)
	return out
}

func (b *buffer) remove(sent []buffered) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.items = slices.DeleteFunc(b.items, func(item buffered) bool {
		return slices.ContainsFunc(sent, func(s buffered) bool { return s.id == item.id })
	})
}

func (b *buffer) empty() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.items) == 0
}
