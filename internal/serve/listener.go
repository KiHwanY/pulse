package serve

import (
	"crypto/tls"
	"net"
	"net/netip"
	"sync"
)

const (
	maxConns      = 64
	maxConnsPerIP = 16
)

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
