// Package outbound는 토큰을 실어 밖으로 보내는 HTTP 클라이언트를 만든다.
// 텔레그램 발송과 에이전트의 전송이 함께 쓴다.
package outbound

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"time"
)

// 응답을 받지 못한 이유다.
const (
	ReasonTimeout = "timeout"
	ReasonDNS     = "dns"
	ReasonTLS     = "tls"
	ReasonNetwork = "network"
)

// NewClient는 토큰이 새지 않게 막은 클라이언트를 만든다. idle은 쉬는 연결을
// 유지하는 시간이다.
func NewClient(idle time.Duration) *http.Client {
	// GODEBUG=http2debug는 HTTP/2 요청의 경로와 헤더를 로그로 남긴다. 토큰이
	// 새지 않도록 HTTP/1만 쓴다.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	return &http.Client{
		Transport: &http.Transport{
			Proxy:           http.ProxyFromEnvironment,
			Protocols:       protocols,
			IdleConnTimeout: idle,
		},
		// 리다이렉트를 따라가면 다른 곳으로 토큰이 실려 갈 수 있다.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Reason은 에러의 종류만 고른다. 에러 원문에는 요청 주소가 들어 있어 감싸거나
// 출력하면 안 된다.
func Reason(err error) string {
	var (
		dnsErr       *net.DNSError
		netErr       net.Error
		certErr      *tls.CertificateVerificationError
		recordErr    tls.RecordHeaderError
		authorityErr x509.UnknownAuthorityError
	)
	switch {
	case errors.As(err, &dnsErr):
		return ReasonDNS
	case errors.As(err, &certErr), errors.As(err, &recordErr), errors.As(err, &authorityErr), errors.Is(err, http.ErrSchemeMismatch):
		return ReasonTLS
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return ReasonTimeout
	default:
		return ReasonNetwork
	}
}
