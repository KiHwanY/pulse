package serve

import (
	"io"
	"net"
	"strings"
	"testing"
)

// fakeListener는 정해진 주소에서 온 연결을 차례로 내준다.
type fakeListener struct {
	net.Listener
	remotes []string
}

type fakeConn struct {
	net.Conn
	remote string
	closed bool
}

func (c *fakeConn) RemoteAddr() net.Addr { return fakeAddr(c.remote) }
func (c *fakeConn) Close() error         { c.closed = true; return nil }

type fakeAddr string

func (fakeAddr) Network() string  { return "tcp" }
func (a fakeAddr) String() string { return string(a) }

func (l *fakeListener) Accept() (net.Conn, error) {
	if len(l.remotes) == 0 {
		return nil, io.EOF
	}
	c := &fakeConn{remote: l.remotes[0]}
	l.remotes = l.remotes[1:]
	return c, nil
}

func TestConnectionLimits(t *testing.T) {
	repeat := func(remote string, n int) []string { return strings.Split(strings.Repeat(remote+" ", n-1)+remote, " ") }
	fake := &fakeListener{}
	ln := NewListener(fake, nil)
	accept := func(remotes ...string) (conns []net.Conn) {
		fake.remotes = remotes
		for {
			conn, err := ln.Accept()
			if err != nil {
				return conns
			}
			conns = append(conns, conn)
		}
	}
	first := accept(repeat("192.0.2.1:1000", 20)...)
	if len(first) != maxConnsPerIP {
		t.Errorf("one address holds %d connections", len(first))
	}
	if n := len(accept(repeat("[::ffff:192.0.2.1]:1000", 2)...)); n != 0 {
		t.Error("the mapped form of the address is counted separately")
	}
	local := accept(repeat("127.0.0.1:1000", 60)...)
	if len(local) != maxConns-maxConnsPerIP {
		t.Errorf("loopback holds %d connections", len(local))
	}
	if n := len(accept("192.0.2.2:1000")); n != 0 {
		t.Error("the total limit is not applied")
	}
	for range 2 { // 두 번 닫아도 자리는 하나만 돌아온다
		if err := first[0].Close(); err != nil {
			t.Error(err)
		}
	}
	if n := len(accept("192.0.2.2:1000", "192.0.2.3:1000")); n != 1 {
		t.Errorf("%d connections fit after closing one", n)
	}
}
