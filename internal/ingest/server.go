package ingest

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	maxConns       = 64
	maxConnsPerIP  = 16
	certCheckEvery = time.Minute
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
		ErrorLog: log.New(&errorLog{
			logger: logger, handshake: throttle{read: read}, other: throttle{read: read},
		}, "", 0),
	}
}

// errorLog는 http.Server의 로그를 줄인다. 외부에 연 포트는 스캔을 계속 받아
// TLS 실패가 연결마다 남는다.
type errorLog struct {
	logger           *slog.Logger
	handshake, other throttle
}

func (e *errorLog) Write(p []byte) (int, error) {
	text := strings.TrimSpace(string(p))
	t := &e.other // 핸들러의 panic 같은 드문 오류가 스캔에 묻히지 않게 따로 센다
	if strings.Contains(text, "TLS handshake error") {
		t = &e.handshake
	}
	if skipped, ok := t.allow(); ok {
		e.logger.Warn("ingest server error", slog.String("detail", text), slog.Int("skipped", skipped))
	}
	return len(p), nil
}

// NewListener는 연결 수를 제한하고, cert가 있으면 TLS를 쓴다. 제한은 TLS
// 연결보다 먼저 적용된다.
func NewListener(ln net.Listener, cert *Certificate) net.Listener {
	ln = &limitListener{Listener: ln, perIP: map[netip.Addr]int{}}
	if cert == nil {
		return ln
	}
	return tls.NewListener(ln, &tls.Config{
		MinVersion:     tls.VersionTLS12,
		NextProtos:     []string{"http/1.1"}, // HTTP/2의 디버그 로그에는 토큰이 나온다
		GetCertificate: cert.get,
	})
}

// limitListener는 상한을 넘는 연결을 받자마자 닫는다. 기다리게 하면 느린 연결이
// 새 연결을 모두 막는다.
type limitListener struct {
	net.Listener

	mu    sync.Mutex
	total int
	perIP map[netip.Addr]int
}

func (l *limitListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if ip := connIP(conn); l.take(ip) {
			return &limitConn{Conn: conn, release: sync.OnceFunc(func() { l.release(ip) })}, nil
		}
		_ = conn.Close() // 상한을 넘은 연결이다. 닫지 못해도 할 수 있는 일이 없다
	}
}

func connIP(conn net.Conn) netip.Addr {
	addr, err := netip.ParseAddrPort(conn.RemoteAddr().String())
	if err != nil {
		return netip.Addr{} // 알 수 없는 주소끼리 한 IP로 센다
	}
	return addr.Addr().Unmap()
}

// take는 연결의 자리를 잡는다. 프록시와 터널이 모두 루프백에서 오므로 루프백은
// IP별로 세지 않는다.
func (l *limitListener) take(ip netip.Addr) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.total >= maxConns || !ip.IsLoopback() && l.perIP[ip] >= maxConnsPerIP {
		return false
	}
	l.total++
	l.perIP[ip]++
	return true
}

func (l *limitListener) release(ip netip.Addr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.total--
	if l.perIP[ip]--; l.perIP[ip] == 0 {
		delete(l.perIP, ip)
	}
}

type limitConn struct {
	net.Conn
	release func()
}

func (c *limitConn) Close() error {
	defer c.release()
	return c.Conn.Close()
}

// Certificate는 파일이 바뀌면 다시 읽는 TLS 인증서다. 인증서를 갱신한 뒤
// 재시작을 잊어도 에이전트가 끊기지 않는다.
type Certificate struct {
	certPath, keyPath string
	read              func() (time.Time, time.Duration)
	logger            *slog.Logger

	mu      sync.Mutex
	current *tls.Certificate
	version string
	checked time.Duration
}

// LoadCertificate는 인증서와 키를 읽고 짝이 맞는지 확인한다. 에러에는 경로를
// 담지 않는다.
func LoadCertificate(certPath, keyPath string, read func() (time.Time, time.Duration), logger *slog.Logger) (*Certificate, error) {
	c := &Certificate{certPath: certPath, keyPath: keyPath, read: read, logger: logger}
	version, err := c.fileVersion()
	if err != nil {
		return nil, err
	}
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, withoutPath(err)
	}
	c.current, c.version = &pair, version
	_, c.checked = read()

	if info, err := os.Stat(keyPath); err == nil && info.Mode().Perm()&0o077 != 0 {
		logger.Warn("TLS key file is accessible to other users", slog.String("mode", info.Mode().Perm().String()))
	}
	return c, nil
}

func (c *Certificate) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	_, mono := c.read()
	c.mu.Lock()
	defer c.mu.Unlock()
	if mono-c.checked < certCheckEvery {
		return c.current, nil
	}
	c.checked = mono
	version, err := c.fileVersion()
	if err == nil && version == c.version {
		return c.current, nil
	}
	var pair tls.Certificate
	if err == nil {
		pair, err = tls.LoadX509KeyPair(c.certPath, c.keyPath)
	}
	if err != nil {
		c.logger.Warn("reload TLS certificate failed, using the previous one", slog.Any("error", withoutPath(err)))
		return c.current, nil
	}
	c.current, c.version = &pair, version
	c.logger.Info("TLS certificate reloaded")
	return c.current, nil
}

// fileVersion은 두 파일의 수정 시각과 크기다.
func (c *Certificate) fileVersion() (string, error) {
	var version string
	for _, path := range []string{c.certPath, c.keyPath} {
		info, err := os.Stat(path)
		if err != nil {
			return "", withoutPath(err)
		}
		version += fmt.Sprintf("%d/%d ", info.ModTime().UnixNano(), info.Size())
	}
	return version, nil
}

// withoutPath는 파일 에러에서 원인만 남긴다.
func withoutPath(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}
