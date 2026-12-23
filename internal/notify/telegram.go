package notify

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/KiHwanY/pulse/internal/alert"
	"github.com/KiHwanY/pulse/internal/config"
)

const (
	requestTimeout  = 10 * time.Second
	maxResponseSize = 64 << 10
)

// Telegram은 대화 하나에 메시지를 보낸다.
//
// 토큰이 요청 주소에 들어가므로, 표준 라이브러리의 에러를 감싸거나 출력하지
// 않는다. 종류만 골라 alert.SendError로 새로 만든다.
type Telegram struct {
	client        *http.Client
	baseURL       string
	token, chatID config.Secret
}

var _ alert.Sender = (*Telegram)(nil)

// NewTelegram은 baseURL의 Bot API를 부르는 Telegram을 만든다.
func NewTelegram(baseURL string, token, chatID config.Secret) *Telegram {
	// GODEBUG=http2debug는 HTTP/2 요청의 경로를 로그로 남긴다. 토큰이 새지
	// 않도록 HTTP/1만 쓴다.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	return &Telegram{
		client: &http.Client{
			Transport: &http.Transport{
				Proxy:           http.ProxyFromEnvironment,
				Protocols:       protocols,
				IdleConnTimeout: 30 * time.Second,
			},
			// 리다이렉트를 따라가면 Referer에 토큰이 실릴 수 있다.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		baseURL: baseURL,
		token:   token,
		chatID:  chatID,
	}
}

type sendMessage struct {
	ChatID             string             `json:"chat_id"`
	Text               string             `json:"text"`
	LinkPreviewOptions linkPreviewOptions `json:"link_preview_options"`
}

type linkPreviewOptions struct {
	IsDisabled bool `json:"is_disabled"`
}

// response의 description은 외부에서 온 문자열이라 읽지 않는다.
type response struct {
	OK         bool `json:"ok"`
	Parameters struct {
		RetryAfter      int64 `json:"retry_after"`
		MigrateToChatID int64 `json:"migrate_to_chat_id"`
	} `json:"parameters"`
}

// Send는 일반 텍스트 메시지 하나를 보낸다. 실패는 *alert.SendError다.
func (t *Telegram) Send(ctx context.Context, text string) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	body, err := json.Marshal(sendMessage{t.chatID.Reveal(), text, linkPreviewOptions{IsDisabled: true}})
	if err != nil {
		return &alert.SendError{Reason: alert.ReasonNetwork}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.baseURL+"/bot"+t.token.Reveal()+"/sendMessage", bytes.NewReader(body))
	if err != nil {
		return &alert.SendError{Reason: alert.ReasonNetwork}
	}
	req.Header.Set("Content-Type", "application/json")

	res, err := t.client.Do(req)
	if err != nil {
		return &alert.SendError{Reason: transportReason(err)}
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponseSize))
	if closeErr := res.Body.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return &alert.SendError{Reason: transportReason(err), Status: res.StatusCode}
	}
	return classify(res.StatusCode, data)
}

// classify는 HTTP 상태 코드로 결과를 나눈다. 본문의 error_code는 바뀔 수
// 있다고 문서에 적혀 있어 쓰지 않는다.
func classify(status int, body []byte) error {
	var parsed response
	valid := json.Unmarshal(body, &parsed) == nil
	if status == http.StatusOK && valid && parsed.OK {
		return nil
	}

	failure := &alert.SendError{Status: status}
	switch {
	case status == http.StatusTooManyRequests:
		failure.Reason = alert.ReasonRateLimited
		// 지나치게 큰 값은 곱셈이 넘칠 수 있다. 어차피 부르는 쪽에서 자른다.
		failure.RetryAfter = time.Duration(min(max(parsed.Parameters.RetryAfter, 0), 24*60*60)) * time.Second
	case status >= http.StatusInternalServerError:
		failure.Reason = alert.ReasonServer
	case parsed.Parameters.MigrateToChatID != 0:
		failure.Reason = alert.ReasonChatMoved
	case status == http.StatusUnauthorized, status == http.StatusNotFound:
		failure.Reason = alert.ReasonAuth
	case status == http.StatusBadRequest, status == http.StatusForbidden:
		failure.Reason = alert.ReasonChat
	default:
		failure.Reason = alert.ReasonBadResponse
	}
	return failure
}

// transportReason은 에러의 종류만 고른다.
func transportReason(err error) string {
	var (
		dnsErr       *net.DNSError
		netErr       net.Error
		certErr      *tls.CertificateVerificationError
		recordErr    tls.RecordHeaderError
		authorityErr x509.UnknownAuthorityError
	)
	switch {
	case errors.As(err, &dnsErr):
		return alert.ReasonDNS
	case errors.As(err, &certErr), errors.As(err, &recordErr), errors.As(err, &authorityErr), errors.Is(err, http.ErrSchemeMismatch):
		return alert.ReasonTLS
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return alert.ReasonTimeout
	default:
		return alert.ReasonNetwork
	}
}
