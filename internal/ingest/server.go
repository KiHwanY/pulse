package ingest

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/KiHwanY/pulse/internal/serve"
)

// NewServer는 느리거나 비정상적인 클라이언트가 자원을 붙잡지 못하게 제한을 둔
// 서버를 만든다. 주소는 리스너가 정한다.
func NewServer(h http.Handler, read func() (time.Time, time.Duration), logger *slog.Logger) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second, // TLS 연결에도 적용된다
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       75 * time.Second, // 가장 긴 수집 주기 60초보다 길게 둔다
		MaxHeaderBytes:    8 << 10,
		ErrorLog:          serve.NewErrorLog("ingest", read, logger),
	}
}
