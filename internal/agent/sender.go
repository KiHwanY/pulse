package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/metric"
	"github.com/KiHwanY/pulse/internal/outbound"
	"github.com/KiHwanY/pulse/internal/report"
	"github.com/KiHwanY/pulse/internal/setting"
)

const (
	requestTimeout  = 10 * time.Second
	maxResponseSize = 64 << 10

	minBackoff    = time.Second
	maxBackoff    = time.Minute
	fixDelay      = time.Minute // 사람이 고쳐야 하는 실패의 재시도 간격
	maxRetryAfter = 5 * time.Minute
	drainDelay    = time.Second // 밀린 배치를 나눠 보내는 간격. 서버의 빈도 상한에 맞춘다

	// 서버의 유휴 제한 75초보다 먼저 닫아, 닫히는 연결에 보내지 않게 한다.
	idleTimeout = 70 * time.Second
)

// 전송이 실패한 이유다. 응답을 받지 못한 경우는 outbound의 것을 쓴다.
const (
	reasonAuth        = "auth"         // 토큰이 다르다
	reasonNotListed   = "not_listed"   // 서버의 ingest.hosts에 없다
	reasonConflict    = "conflict"     // 같은 이름의 다른 에이전트가 있다
	reasonRejected    = "rejected"     // 서버가 형식을 거부했다
	reasonBusy        = "busy"         // 서버가 잠시 받지 못한다
	reasonBadResponse = "bad_response" // Pulse 서버의 응답이 아니다
)

// failure는 전송 실패 하나다. 에러 원문과 서버가 보낸 문자열은 담지 않는다.
type failure struct {
	reason     string
	status     int
	retryAfter time.Duration // 0이면 백오프를 따른다
}

func (f *failure) needsFix() bool {
	switch f.reason {
	case reasonAuth, reasonNotListed, reasonConflict, reasonRejected, outbound.ReasonTLS:
		return true
	default:
		return false
	}
}

// sender는 버퍼의 배치를 한 번에 요청 하나씩 보낸다.
type sender struct {
	client   *http.Client
	url      string
	token    setting.Secret
	instance string
	interval time.Duration
	buffer   *buffer
	probes   func() ([]collector.ProbeStatus, metric.Containers)
	now      func() time.Time
	random   func() float64 // [0, 1)
	logger   *slog.Logger

	failing  string // 지금 실패 중인 이유. 정상이면 빈 문자열
	refusing string // 서버가 배치를 버리고 있는 이유. 없으면 빈 문자열
}

// run은 ctx가 취소될 때까지 보낸다. 새 배치가 없어도 주기의 1.5배마다 빈
// 보고를 보내 살아 있음을 알린다.
func (s *sender) run(ctx context.Context) {
	idle := s.interval * 3 / 2
	timer := time.NewTimer(idle)
	defer timer.Stop()
	var backoff time.Duration
	wake := s.buffer.wake
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-timer.C:
		}
		select { // 이번에 함께 보낼 배치의 신호를 지워 빈 보고가 뒤따르지 않게 한다
		case <-s.buffer.wake:
		default:
		}
		fail := s.send(ctx)
		if ctx.Err() != nil {
			return
		}
		s.logResult(ctx, fail)

		switch {
		case fail == nil && s.buffer.empty():
			backoff, wake = 0, s.buffer.wake
			timer.Reset(idle)
		case fail == nil:
			backoff, wake = 0, nil
			timer.Reset(drainDelay)
		default:
			// 기다리는 동안 새 배치는 버퍼에만 쌓는다.
			var wait time.Duration
			wait, backoff = s.retryDelay(fail, backoff)
			wake = nil
			timer.Reset(wait)
		}
	}
}

// retryDelay는 서버가 살아난 순간 모든 에이전트가 몰리지 않도록 백오프를
// 50~100 % 사이로 흩뜨린다.
func (s *sender) retryDelay(f *failure, last time.Duration) (wait, backoff time.Duration) {
	if f.retryAfter > 0 {
		return min(max(f.retryAfter, minBackoff), maxRetryAfter), last
	}
	backoff = min(max(2*last, minBackoff), maxBackoff)
	return time.Duration(float64(backoff) * (1 + s.random()) / 2), backoff
}

func (s *sender) logResult(ctx context.Context, f *failure) {
	before := s.failing
	if f == nil {
		s.failing = ""
		if before != "" {
			s.logger.Info("sending to the server recovered")
		}
		return
	}
	s.failing = f.reason
	// 실패 중에 원인이 바뀌면 사람이 고쳐야 하는 것만 다시 남긴다.
	if before != "" && (before == f.reason || !f.needsFix()) {
		return
	}
	level := slog.LevelWarn
	if f.reason == reasonRejected {
		level = slog.LevelError
	}
	s.logger.Log(ctx, level, "sending to the server is failing", slog.String("reason", f.reason), slog.Int("http_status", f.status))
}

// send는 보고 하나를 보낸다. 서버가 받았거나 다시 보내도 소용없는 배치는
// 버퍼에서 지운다.
func (s *sender) send(ctx context.Context) *failure {
	batches, body, err := s.encode()
	if err != nil {
		s.buffer.remove(batches)
		return &failure{reason: reasonRejected}
	}
	result, fail := s.post(ctx, body)
	if fail != nil {
		if fail.reason == reasonRejected {
			s.buffer.remove(batches)
		}
		return fail
	}
	s.buffer.remove(batches)

	if result.Rejected > 0 && result.Reason != s.refusing {
		reason := report.ReasonOutOfRange
		if result.Reason == report.ReasonClockSkew {
			reason = report.ReasonClockSkew
		}
		s.logger.Warn("the server is dropping samples, check the clock", slog.String("reason", reason), slog.Int("batches", result.Rejected))
	}
	if result.Rejected > 0 || result.Accepted > 0 {
		s.refusing = result.Reason
	}
	return nil
}

// encode는 크기 상한에 들어갈 만큼만 담는다.
func (s *sender) encode() ([]buffered, []byte, error) {
	for limit := report.MaxBatches; ; limit /= 2 {
		items := s.buffer.newest(limit)
		batches := make([]metric.Batch, 0, len(items))
		for _, item := range items {
			batches = append(batches, item.batch)
		}
		probes, containers := s.probes()
		body, err := json.Marshal(report.New(s.instance, s.interval, s.now(), probes, containers, batches))
		if err != nil {
			return items, nil, fmt.Errorf("encode report: %w", err)
		}
		if len(body) <= report.MaxBody || limit <= 1 {
			return items, body, nil
		}
	}
}

func (s *sender) post(ctx context.Context, body []byte) (report.Result, *failure) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return report.Result{}, &failure{reason: outbound.ReasonNetwork}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.token.Reveal())

	res, err := s.client.Do(req)
	if err != nil {
		return report.Result{}, &failure{reason: outbound.Reason(err)}
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponseSize))
	if closeErr := res.Body.Close(); err == nil {
		err = closeErr
	}
	if err != nil && res.StatusCode == http.StatusOK {
		return report.Result{}, &failure{reason: outbound.Reason(err), status: res.StatusCode}
	}
	return classify(res, data)
}

func classify(res *http.Response, body []byte) (report.Result, *failure) {
	fail := &failure{status: res.StatusCode}
	switch res.StatusCode {
	case http.StatusOK:
		// 프록시의 안내 페이지를 성공으로 보면 배치를 잃는다.
		var result struct {
			Accepted, Rejected *int
			Reason             string
		}
		if err := json.Unmarshal(body, &result); err == nil && result.Accepted != nil && result.Rejected != nil {
			return report.Result{Accepted: *result.Accepted, Rejected: *result.Rejected, Reason: result.Reason}, nil
		}
		fail.reason = reasonBadResponse
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		fail.reason = reasonRejected
	case http.StatusUnauthorized:
		fail.reason, fail.retryAfter = reasonAuth, fixDelay
	case http.StatusForbidden:
		fail.reason, fail.retryAfter = reasonNotListed, fixDelay
	case http.StatusConflict:
		fail.reason, fail.retryAfter = reasonConflict, fixDelay
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		fail.reason = reasonBusy
		if seconds, err := strconv.ParseUint(res.Header.Get("Retry-After"), 10, 31); err == nil {
			fail.retryAfter = max(time.Duration(seconds)*time.Second, minBackoff)
		}
	default:
		fail.reason = reasonBadResponse
	}
	return report.Result{}, fail
}
