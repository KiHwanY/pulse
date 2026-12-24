package web

import (
	"net/http"
	"net/netip"
	"strings"
	"sync"
)

const (
	// 브라우저는 HTTP/1.1에서 주소당 6개까지만 연결한다. 실시간 연결이 모두
	// 차지하면 차트를 조회할 수 없으므로 2개를 남긴다.
	maxStreamsPerClient = 4
	maxStreams          = 12
)

// client는 시도 횟수와 실시간 연결을 나누어 세는 단위다. 접근을 허용하는 데는
// 쓰지 않는다. 빈 값은 이 컴퓨터에서 직접 연결한 것이다.
type client struct{ prefix netip.Prefix }

func (c client) String() string {
	switch {
	case !c.prefix.IsValid():
		return "loopback"
	case c.prefix.IsSingleIP():
		return c.prefix.Addr().String()
	default:
		return c.prefix.String()
	}
}

// clientOf는 요청을 보낸 클라이언트를 찾는다. 이 컴퓨터의 프록시를 거쳤으면
// 프록시가 덧붙인 X-Forwarded-For의 마지막 값을 쓴다. 앞의 값은 클라이언트가
// 꾸밀 수 있다.
func clientOf(r *http.Request) client {
	remote, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return client{}
	}
	addr := remote.Addr().Unmap()
	if addr.IsLoopback() {
		forwarded := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
		last := strings.TrimSpace(forwarded[strings.LastIndex(forwarded, ",")+1:])
		if addr, err = netip.ParseAddr(last); err != nil {
			return client{}
		}
		if addr = addr.Unmap(); addr.IsLoopback() {
			return client{}
		}
	}
	bits := addr.BitLen()
	if addr.Is6() {
		bits = 64 // 한 사용자가 이만큼을 통째로 받는다
	}
	prefix, err := addr.WithZone("").Prefix(bits)
	if err != nil {
		return client{}
	}
	return client{prefix}
}

// streamSlots는 실시간 연결의 수를 클라이언트별로, 그리고 전체로 제한한다.
type streamSlots struct {
	mu    sync.Mutex
	total int
	held  map[client]int
}

func (s *streamSlots) take(from client) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.total >= maxStreams || s.held[from] >= maxStreamsPerClient {
		return false
	}
	s.total++
	s.held[from]++
	return true
}

func (s *streamSlots) release(from client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.total--
	if s.held[from]--; s.held[from] == 0 {
		delete(s.held, from)
	}
}
