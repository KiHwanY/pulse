package web

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// NewServer는 느리거나 비정상적인 클라이언트가 자원을 붙잡지 못하도록 제한을
// 둔 HTTP 서버를 만든다.
func NewServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
}

// Serve는 ctx가 취소될 때까지 요청을 처리한다. 취소되면 새 연결을 받지 않고
// 진행 중인 요청을 shutdownTimeout까지 기다린 뒤 반환한다. 시간을 넘기면
// 연결을 강제로 닫고 에러를 반환한다.
func Serve(ctx context.Context, srv *http.Server, ln net.Listener, shutdownTimeout time.Duration, log *slog.Logger) error {
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	select {
	case err := <-serveErr:
		return fmt.Errorf("serve http: %w", err)
	case <-ctx.Done():
	}

	log.Info("shutdown started", slog.Duration("timeout", shutdownTimeout))
	// ctx는 이미 취소됐으므로 취소만 떼어 낸 새 제한 시간을 쓴다.
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		return errors.Join(fmt.Errorf("shut down http server: %w", err), srv.Close())
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve http: %w", err)
	}
	log.Info("http server stopped")
	return nil
}
