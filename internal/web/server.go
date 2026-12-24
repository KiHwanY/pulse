package web

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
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
// 연결을 강제로 닫고 에러를 반환한다. name은 로그와 에러에 적을 서버 이름이다.
func Serve(ctx context.Context, name string, srv *http.Server, ln net.Listener, shutdownTimeout time.Duration, log *slog.Logger) error {
	// Shutdown은 아직 아무것도 보내지 않은 연결을 5초 동안 기다린다.
	unused := &unusedConns{conns: map[net.Conn]bool{}}
	srv.ConnState = unused.track
	srv.RegisterOnShutdown(unused.close)

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	select {
	case err := <-serveErr:
		return fmt.Errorf("serve %s: %w", name, err)
	case <-ctx.Done():
	}

	// ctx는 이미 취소됐으므로 취소만 떼어 낸 새 제한 시간을 쓴다.
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		return errors.Join(fmt.Errorf("shut down %s server: %w", name, err), srv.Close())
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve %s: %w", name, err)
	}
	log.Info(name + " server stopped")
	return nil
}

// unusedConns는 요청을 아직 보내지 않은 연결이다. 브라우저가 미리 열어 두거나
// 외부에서 포트를 스캔할 때 생긴다.
type unusedConns struct {
	mu     sync.Mutex
	conns  map[net.Conn]bool
	closed bool
}

func (u *unusedConns) track(conn net.Conn, state http.ConnState) {
	u.mu.Lock()
	defer u.mu.Unlock()
	switch {
	case state != http.StateNew:
		delete(u.conns, conn)
	case u.closed:
		_ = conn.Close() // 종료가 시작된 뒤에 들어왔다. 닫지 못해도 할 수 있는 일이 없다
	default:
		u.conns[conn] = true
	}
}

func (u *unusedConns) close() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.closed = true
	for conn := range u.conns {
		_ = conn.Close()
	}
}
