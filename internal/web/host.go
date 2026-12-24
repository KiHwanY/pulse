package web

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// requireKnownHost는 Host 헤더가 이 컴퓨터나 allowed를 가리킬 때만 통과시킨다.
// 외부 웹페이지가 자기 도메인을 127.0.0.1로 바꿔(DNS rebinding) 지표를 읽는
// 것을 막는다. SSH 터널의 로컬 포트는 다를 수 있어 포트는 검사하지 않는다.
func requireKnownHost(allowed []string, next http.Handler) http.Handler {
	names := make(map[string]bool, len(allowed))
	for _, name := range allowed {
		names[normalizeHost(name)] = true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if host := hostName(r.Host); !isLocalHost(host) && !names[normalizeHost(host)] {
			http.Error(w, "misdirected request", http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// hostName은 Host 헤더에서 포트와 대괄호를 뗀다.
func hostName(host string) string {
	if name, _, err := net.SplitHostPort(host); err == nil {
		return name
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		return host[1 : len(host)-1]
	}
	return host
}

func isLocalHost(name string) bool {
	if strings.EqualFold(name, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(name)
	return err == nil && addr.IsLoopback()
}

// normalizeHost는 같은 이름의 대소문자와 같은 IP의 여러 표기를 하나로 맞춘다.
func normalizeHost(name string) string {
	if addr, err := netip.ParseAddr(name); err == nil {
		return addr.Unmap().String()
	}
	return strings.ToLower(name)
}
