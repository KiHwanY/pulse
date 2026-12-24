package web

import (
	"crypto/sha256"
	"crypto/subtle"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/KiHwanY/pulse/internal/serve"
	"github.com/KiHwanY/pulse/internal/setting"
)

const (
	authUser     = "pulse"
	authBurst    = 10              // 이만큼 틀릴 수 있고
	authRefill   = 6 * time.Second // 이 간격으로 한 번씩 다시 채운다
	maxAuthPeers = 1024            // 기억하는 클라이언트 수
)

// verdict는 요청 하나의 판정이다.
type verdict int

const (
	authPassed verdict = iota
	authMissing
	authWrong
	authLimited
)

// gate는 비밀번호를 확인하고 클라이언트마다 시도 횟수를 제한한다.
type gate struct {
	want   credentials
	read   func() (time.Time, time.Duration)
	failed *serve.Throttle

	mu     sync.Mutex
	peers  map[client]*attempts
	local  attempts // 이 컴퓨터와 SSH 터널. 외부의 공격이 peers를 채워도 막히지 않게 따로 둔다
	shared attempts // peers가 가득 찼을 때 나머지를 묶어 센다
}

// attempts는 클라이언트 하나의 남은 횟수다.
type attempts struct {
	left  float64
	at    time.Duration
	wrong credentials // 직전에 틀린 값
}

// credentials는 이름과 비밀번호의 해시다. 길이도 드러나지 않게 해시끼리 비교한다.
type credentials struct{ user, password [sha256.Size]byte }

func newCredentials(user, password string) credentials {
	return credentials{sha256.Sum256([]byte(user)), sha256.Sum256([]byte(password))}
}

func (c credentials) equal(other credentials) bool {
	user := subtle.ConstantTimeCompare(c.user[:], other.user[:])
	password := subtle.ConstantTimeCompare(c.password[:], other.password[:])
	return user&password == 1
}

func newGate(password setting.Secret, read func() (time.Time, time.Duration)) *gate {
	return &gate{
		want:   newCredentials(authUser, password.Reveal()),
		read:   read,
		failed: serve.NewThrottle(read),
		peers:  map[client]*attempts{},
		local:  attempts{left: authBurst},
		shared: attempts{left: authBurst},
	}
}

func (g *gate) check(r *http.Request, from client) verdict {
	user, password, ok := r.BasicAuth()
	if !ok {
		return authMissing
	}
	given := newCredentials(user, password)

	g.mu.Lock()
	defer g.mu.Unlock()
	_, now := g.read()
	a, known := g.find(from, now)
	a.refill(now)
	switch {
	case given.equal(a.wrong):
		// 비밀번호를 바꾼 뒤 옛 값을 계속 보내는 탭이 같은 주소의 사용자를 막지 않게 한다.
		return authWrong
	case a.left < 1:
		return authLimited // 맞는지도 알려주지 않는다. 구별되면 제한이 아니다
	case given.equal(g.want):
		return authPassed
	}
	a.left--
	a.wrong = given
	if !known {
		g.peers[from] = a
	}
	return authWrong
}

// find는 클라이언트의 기록을 찾는다. known이 false면 아직 기억하지 않은 새
// 기록이다. 틀린 클라이언트만 기억한다.
func (g *gate) find(from client, now time.Duration) (a *attempts, known bool) {
	if from == (client{}) {
		return &g.local, true
	}
	if a := g.peers[from]; a != nil {
		return a, true
	}
	if len(g.peers) >= maxAuthPeers {
		for key, old := range g.peers {
			if old.refill(now); old.left >= authBurst {
				delete(g.peers, key)
			}
		}
	}
	if len(g.peers) >= maxAuthPeers {
		return &g.shared, true
	}
	return &attempts{left: authBurst, at: now}, false
}

func (a *attempts) refill(now time.Duration) {
	a.left = min(authBurst, a.left+float64(now-a.at)/float64(authRefill))
	a.at = now
}

// requirePassword는 /healthz를 뺀 모든 요청에 비밀번호를 요구한다.
func (h *handler) requirePassword(next http.Handler) http.Handler {
	g := newGate(h.Password, h.Read)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == healthPath {
			next.ServeHTTP(w, r)
			return
		}
		from := clientOf(r)
		result := g.check(r, from)
		if result == authPassed {
			next.ServeHTTP(w, r)
			return
		}
		if result != authMissing {
			if skipped, ok := g.failed.Allow(); ok {
				h.Logger.WarnContext(r.Context(), "dashboard login failed", slog.String("client", from.String()), slog.Int("skipped", skipped))
			}
		}
		if result == authLimited {
			w.Header().Set("Retry-After", "6")
			h.refuse(w, r, http.StatusTooManyRequests, "too_many_attempts", "too many wrong passwords, try again later")
			return
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="Pulse", charset="UTF-8"`)
		h.refuse(w, r, http.StatusUnauthorized, "unauthorized", "a valid password is required")
	})
}

// refuse는 API에는 JSON으로, 나머지에는 짧은 글로 답한다.
func (h *handler) refuse(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		h.writeError(w, r, status, code, "", message)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, message, status)
}
