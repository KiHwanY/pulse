package web

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// requireLocalHost는 Host 헤더가 이 컴퓨터를 가리킬 때만 통과시킨다. 외부
// 웹페이지가 자기 도메인을 127.0.0.1로 바꿔(DNS rebinding) 지표를 읽는 것을
// 막는다. SSH 터널의 로컬 포트는 다를 수 있어 포트는 검사하지 않는다.
func requireLocalHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLocalHost(r.Host) {
			http.Error(w, "misdirected request", http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isLocalHost(host string) bool {
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}
