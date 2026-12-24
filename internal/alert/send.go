package alert

import (
	"context"
	"fmt"
	"time"

	"github.com/KiHwanY/pulse/internal/outbound"
)

// 발송이 실패한 이유다.
const (
	ReasonAuth        = "auth"         // 토큰
	ReasonChat        = "chat"         // 대화 ID나 권한
	ReasonChatMoved   = "chat_moved"   // 그룹의 ID가 바뀜
	ReasonRateLimited = "rate_limited" // 전송 제한
	ReasonTimeout     = outbound.ReasonTimeout
	ReasonDNS         = outbound.ReasonDNS
	ReasonTLS         = outbound.ReasonTLS
	ReasonNetwork     = outbound.ReasonNetwork
	ReasonServer      = "server"
	ReasonBadResponse = "bad_response"
)

const (
	sendInterval  = 3 * time.Second // 대화 하나에 초당 1건, 그룹에 분당 20건을 넘지 않게 한다
	minSendDelay  = time.Second
	maxSendDelay  = 5 * time.Minute
	maxRetryAfter = time.Hour
)

// Sender는 메시지 하나를 보낸다. 실패는 *SendError로 반환한다.
type Sender interface {
	Send(ctx context.Context, text string) error
}

// SendError는 발송 실패다. 토큰이 섞일 수 있는 외부 문자열은 담지 않는다.
type SendError struct {
	Reason     string
	Status     int           // HTTP 상태 코드. 응답을 받지 못했으면 0
	RetryAfter time.Duration // 텔레그램이 정한 대기. 없으면 0
}

func (e *SendError) Error() string {
	if e.Status == 0 {
		return "send message: " + e.Reason
	}
	return fmt.Sprintf("send message: %s (http status %d)", e.Reason, e.Status)
}

// needsFix는 토큰이나 권한처럼 사람이 고쳐야 하는 실패인지 알려준다.
func (e *SendError) needsFix() bool {
	return e.Status >= 400 && e.Status < 500 && e.Reason != ReasonRateLimited
}

// retryDelay는 다음 시도까지 기다릴 시간이다. last는 직전 백오프이고, 두 번째
// 값이 새 백오프다.
func (e *SendError) retryDelay(last time.Duration) (wait, backoff time.Duration) {
	backoff = min(max(last*2, minSendDelay), maxSendDelay)
	switch {
	case e.RetryAfter > 0:
		return min(max(e.RetryAfter, minSendDelay), maxRetryAfter), backoff
	case e.needsFix():
		return maxSendDelay, backoff
	default:
		return backoff, backoff
	}
}
