package serve

import (
	"log"
	"log/slog"
	"strings"
	"sync"
	"time"
)

const logEvery = time.Minute

// Throttle은 같은 로그를 1분에 한 줄로 줄인다.
type Throttle struct {
	read func() (time.Time, time.Duration)

	mu      sync.Mutex
	started bool
	last    time.Duration
	skipped int
}

// NewThrottle은 read의 단조 시각으로 간격을 재는 Throttle을 만든다.
func NewThrottle(read func() (time.Time, time.Duration)) *Throttle { return &Throttle{read: read} }

// Allow가 true면 기록할 차례다. skipped는 그동안 줄인 횟수다.
func (t *Throttle) Allow() (skipped int, ok bool) {
	_, mono := t.read()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.started && mono-t.last < logEvery {
		t.skipped++
		return 0, false
	}
	skipped = t.skipped
	t.started, t.last, t.skipped = true, mono, 0
	return skipped, true
}

// NewErrorLog는 http.Server의 로그를 줄인다. 외부에 연 포트는 스캔을 계속 받아
// TLS 실패가 연결마다 남는다. name은 로그에 적을 서버 이름이다.
func NewErrorLog(name string, read func() (time.Time, time.Duration), logger *slog.Logger) *log.Logger {
	return log.New(&errorLog{name: name, logger: logger, handshake: NewThrottle(read), other: NewThrottle(read)}, "", 0)
}

type errorLog struct {
	name             string
	logger           *slog.Logger
	handshake, other *Throttle
}

func (e *errorLog) Write(p []byte) (int, error) {
	text := strings.TrimSpace(string(p))
	t := e.other // 핸들러의 panic 같은 드문 오류가 스캔에 묻히지 않게 따로 센다
	if strings.Contains(text, "TLS handshake error") {
		t = e.handshake
	}
	if skipped, ok := t.Allow(); ok {
		e.logger.Warn(e.name+" server error", slog.String("detail", text), slog.Int("skipped", skipped))
	}
	return len(p), nil
}
