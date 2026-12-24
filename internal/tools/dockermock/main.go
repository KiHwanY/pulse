// Command dockermock은 개발과 QA에서 Docker 대신 쓰는 시험 서버다. 배포
// 바이너리에는 들어가지 않는다. 유닉스 소켓으로 받은 요청을 한 줄씩 JSON으로
// 출력하고, 별도의 루프백 포트로 컨테이너의 상태를 바꾼다.
//
//	go run ./internal/tools/dockermock -socket /tmp/pulse.x/d.sock -containers 20
//	curl -X POST '127.0.0.1:18095/exit?name=mock-01&code=1'
package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "dockermock:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("dockermock", flag.ContinueOnError)
	socket := flags.String("socket", "", "만들 유닉스 소켓의 경로")
	control := flags.String("control", "127.0.0.1:18095", "상태를 바꾸는 루프백 주소")
	count := flags.Int("containers", 20, "처음에 실행 중인 컨테이너 수. 이름은 mock-01부터")
	api := flags.String("api", "1.57", "ApiVersion")
	minAPI := flags.String("min-api", "1.40", "MinAPIVersion")
	secret := flags.String("secret", "mock-secret", "라벨과 명령에 넣을 값. Pulse가 읽지 않는지 확인할 때 쓴다")
	if err := flags.Parse(args); err != nil {
		return err
	}
	addr, err := netip.ParseAddrPort(*control)
	if err != nil || !addr.Addr().IsLoopback() {
		return errors.New("control must be a loopback address such as 127.0.0.1:18095")
	}
	if *socket == "" || *count < 0 {
		return errors.New("socket is required and containers must not be negative")
	}

	m := newMock(*api, *minAPI, *secret, out, time.Now)
	for i := range *count {
		m.start(fmt.Sprintf("mock-%02d", i+1))
	}
	var lc net.ListenConfig
	sock, err := lc.Listen(ctx, "unix", *socket)
	if err != nil {
		return fmt.Errorf("listen on the socket: %w", err)
	}
	ctl, err := lc.Listen(ctx, "tcp", *control)
	if err != nil {
		return errors.Join(fmt.Errorf("listen on the control address: %w", err), sock.Close())
	}

	done := make(chan error, 2)
	servers := []*http.Server{
		{Handler: http.HandlerFunc(m.serve), ReadHeaderTimeout: 5 * time.Second},
		{Handler: m.control(), ReadHeaderTimeout: 5 * time.Second},
	}
	go func() { done <- servers[0].Serve(sock) }()
	go func() { done <- servers[1].Serve(ctl) }()
	select {
	case <-ctx.Done():
	case err = <-done:
	}
	return errors.Join(err, servers[0].Close(), servers[1].Close())
}

// container는 가짜 컨테이너 하나다. 누적값은 실행된 시간에서 계산한다.
type container struct {
	id, name, state, health string
	code                    int
	index                   int // 값이 서로 다르게 한다
	started                 time.Time
	loop                    bool // 5초마다 꺼졌다 켜진다
}

type mock struct {
	api, minAPI, secret string
	now                 func() time.Time
	booted              time.Time

	mu         sync.Mutex
	out        io.Writer
	containers map[string]*container
	created    int
	frozen     chan struct{} // nil이 아니면 닫힐 때까지 대답하지 않는다
}

func newMock(api, minAPI, secret string, out io.Writer, now func() time.Time) *mock {
	return &mock{api: api, minAPI: minAPI, secret: secret, now: now, booted: now().Add(-time.Hour), out: out, containers: map[string]*container{}}
}

// start는 컨테이너를 만들거나 다시 켠다.
func (m *mock) start(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.containers[name]
	if c == nil {
		m.created++
		sum := sha256.Sum256(fmt.Appendf(nil, "%s %d", name, m.created))
		c = &container{id: hex.EncodeToString(sum[:]), name: name, index: m.created}
		m.containers[name] = c
	}
	c.state, c.code, c.loop, c.started = "running", 0, false, m.now()
}

// current는 재시작을 반복하는 컨테이너의 지금 상태를 계산한다. 5초 중 뒤의
// 2초는 restarting이다.
func (c *container) current(now time.Time) (state string, up time.Duration) {
	up = now.Sub(c.started)
	if !c.loop {
		return c.state, up
	}
	if up %= 5 * time.Second; up >= 3*time.Second {
		return "restarting", 0
	}
	return "running", up
}

func (m *mock) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	err := json.NewEncoder(m.out).Encode(map[string]any{
		"at": m.now().UTC().Format(time.RFC3339Nano), "method": r.Method, "path": r.URL.RequestURI(), "body": r.ContentLength != 0,
	})
	frozen := m.frozen
	m.mu.Unlock()
	if err != nil {
		http.Error(w, "cannot record the request", http.StatusInternalServerError)
		return
	}
	if frozen != nil {
		select {
		case <-frozen:
		case <-r.Context().Done():
			return
		}
	}
	answer, status := m.answer(r)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(answer) // 보내는 쪽이 끊었으면 할 일이 없다
}

func (m *mock) answer(r *http.Request) (any, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	versioned := regexp.MustCompile(`^/v1\.\d+(/.*)$`).FindStringSubmatch(r.URL.Path)
	switch {
	case r.Method != http.MethodGet:
	case r.URL.Path == "/version":
		return map[string]any{"ApiVersion": m.api, "MinAPIVersion": m.minAPI, "Version": "mock"}, http.StatusOK
	case versioned == nil:
	case versioned[1] == "/containers/json":
		return m.list(), http.StatusOK
	default:
		if id := regexp.MustCompile(`^/containers/([0-9a-f]{64})/stats$`).FindStringSubmatch(versioned[1]); id != nil {
			for _, c := range m.containers {
				if c.id == id[1] {
					return m.stats(c), http.StatusOK
				}
			}
		}
	}
	return map[string]string{"message": "not found"}, http.StatusNotFound
}

func (m *mock) sorted() []*container {
	list := make([]*container, 0, len(m.containers))
	for _, c := range m.containers {
		list = append(list, c)
	}
	slices.SortFunc(list, func(a, b *container) int { return cmp.Compare(b.index, a.index) }) // Docker처럼 새것부터
	return list
}

func (m *mock) list() []map[string]any {
	out := []map[string]any{}
	for _, c := range m.sorted() {
		state, _ := c.current(m.now())
		status := map[string]string{
			"running": "Up 5 minutes", "paused": "Up 5 minutes (Paused)", "restarting": "Restarting (1) 1 second ago", "created": "Created",
			"exited": fmt.Sprintf("Exited (%d) 5 minutes ago", c.code),
		}[state]
		switch {
		case state != "running" || c.health == "":
		case c.health == "starting":
			status += " (health: starting)"
		default:
			status += " (" + c.health + ")"
		}
		out = append(out, map[string]any{
			"Id": c.id, "Names": []string{"/" + c.name}, "State": state, "Status": status, "Image": "mock:latest",
			"Command": "run --token=" + m.secret, "Labels": map[string]string{"mock.token": m.secret},
			"Health": map[string]any{"Status": cmp.Or(c.health, "none"), "FailingStreak": 0},
		})
	}
	return out
}

const cores = 8

// stats의 값은 순서(n)로 정해진다: CPU (n%10+1) %, 메모리 n×10 MiB(상한 1 GiB),
// 수신 초당 n×1,000바이트, 송신은 그 절반.
func (m *mock) stats(c *container) map[string]any {
	state, up := c.current(m.now())
	if state != "running" && state != "paused" {
		return map[string]any{"id": c.id, "cpu_stats": map[string]any{}, "memory_stats": map[string]any{}} // Docker도 빈 값을 준다
	}
	seconds := up.Seconds() + 1
	n := float64(c.index)
	const cache = 5 << 20
	return map[string]any{
		"id": c.id,
		"cpu_stats": map[string]any{
			"cpu_usage":        map[string]any{"total_usage": uint64(seconds * float64(c.index%10+1) / 100 * cores * 1e9)},
			"system_cpu_usage": uint64(m.now().Sub(m.booted).Seconds() * cores * 1e9), "online_cpus": cores,
		},
		"memory_stats": map[string]any{
			"usage": uint64(n*10*(1<<20)) + cache, "limit": uint64(1 << 30), "stats": map[string]uint64{"inactive_file": cache, "anon": 1},
		},
		"networks": map[string]any{"eth0": map[string]uint64{"rx_bytes": uint64(seconds * n * 1000), "tx_bytes": uint64(seconds * n * 500)}},
	}
}

// control은 POST로 상태를 바꾼다. 이름은 name, 종료 코드는 code, 헬스체크 결과는
// status 파라미터다.
func (m *mock) control() http.Handler {
	mux := http.NewServeMux()
	change := func(path string, apply func(c *container, r *http.Request) error) {
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			m.mu.Lock()
			defer m.mu.Unlock()
			c := m.containers[r.URL.Query().Get("name")]
			if c == nil {
				http.Error(w, "no such container", http.StatusNotFound)
				return
			}
			if err := apply(c, r); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
			}
		})
	}
	mux.HandleFunc("POST /start", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		if name == "" {
			http.Error(w, "name is required", http.StatusBadRequest)
			return
		}
		m.start(name)
	})
	change("/exit", func(c *container, r *http.Request) (err error) {
		c.state, c.loop = "exited", false
		c.code, err = strconv.Atoi(cmp.Or(r.URL.Query().Get("code"), "0"))
		return err
	})
	change("/health", func(c *container, r *http.Request) error {
		c.health = r.URL.Query().Get("status")
		return nil
	})
	change("/pause", func(c *container, _ *http.Request) error { c.state = "paused"; return nil })
	change("/loop", func(c *container, _ *http.Request) error { c.loop, c.started = true, m.now(); return nil })
	change("/remove", func(c *container, _ *http.Request) error { delete(m.containers, c.name); return nil })
	mux.HandleFunc("POST /freeze", func(http.ResponseWriter, *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.frozen == nil {
			m.frozen = make(chan struct{})
		}
	})
	mux.HandleFunc("POST /thaw", func(http.ResponseWriter, *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.frozen != nil {
			close(m.frozen)
			m.frozen = nil
		}
	})
	return mux
}
