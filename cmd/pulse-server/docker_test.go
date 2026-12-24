package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KiHwanY/pulse/internal/agent"
)

// dockerSocket은 컨테이너 하나가 있는 가짜 Docker를 띄운다. hang이 닫히기 전에는
// stats에 답하지 않는다.
func dockerSocket(t *testing.T, name string, hang <-chan struct{}) (socket string, methods func() string) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "pulse.") //nolint:usetesting // 유닉스 소켓의 경로는 103바이트까지다
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	socket = filepath.Join(dir, "d.sock")
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	seen := map[string]bool{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.Method] = true
		mu.Unlock()
		var answer any = map[string]string{"ApiVersion": "1.50"}
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			answer = []map[string]any{{
				"Id": strings.Repeat("ab", 32), "Names": []string{"/" + name}, "State": "running", "Status": "Up 1 minute (healthy)",
				"Labels": map[string]string{"note": "docker-label-secret"}, "Command": "run docker-label-secret",
			}}
		case strings.HasSuffix(r.URL.Path, "/stats"):
			select {
			case <-hang:
			case <-r.Context().Done():
				return
			}
			answer = map[string]any{"memory_stats": map[string]any{"usage": 100, "limit": 400}}
		}
		if err := json.NewEncoder(w).Encode(answer); err != nil {
			return // 종료하면서 끊었다
		}
	}))
	_ = srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return socket, func() string {
		mu.Lock()
		defer mu.Unlock()
		var out []string
		for m := range seen {
			out = append(out, m)
		}
		return strings.Join(out, ",")
	}
}

func TestCollectsContainers(t *testing.T) {
	ready := make(chan struct{})
	close(ready)
	local, localMethods := dockerSocket(t, "local-app", ready)
	remote, remoteMethods := dockerSocket(t, "remote-app", ready)
	config := filepath.Join(t.TempDir(), "pulse.yaml")
	if err := os.WriteFile(config, []byte("ingest: {hosts: [web-1]}\nalerts: {mute_containers: [other]}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	addr, ingestAddr, stop := startServers(t, map[string]string{
		"PULSE_CONFIG": config, "PULSE_LISTEN": "127.0.0.1:0", "PULSE_INGEST_LISTEN": "127.0.0.1:0", "PULSE_AGENT_TOKEN": agentToken,
		"PULSE_STORAGE_PATH": filepath.Join(t.TempDir(), "pulse.db"), "PULSE_HOST_NAME": "main", "PULSE_COLLECT_INTERVAL": "5s",
		"PULSE_DOCKER_SOCKET": local,
	})
	cfg, err := agent.LoadConfig(envFrom(map[string]string{
		"PULSE_SERVER_URL": "http://" + ingestAddr, "PULSE_AGENT_TOKEN": agentToken, "PULSE_HOST_NAME": "web-1", "PULSE_COLLECT_INTERVAL": "5s",
		"PULSE_DOCKER_SOCKET": remote,
	}))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stopAgent := context.WithCancel(t.Context())
	defer stopAgent()
	agentDone := make(chan error, 1)
	go func() { agentDone <- agent.Run(ctx, cfg, slog.New(slog.DiscardHandler)) }()

	for host, name := range map[string]string{"main": "local-app", "web-1": "remote-app"} {
		// 호스트 지표와 컨테이너 지표가 같은 시각의 배치에 있어야 한다.
		values := func(query string) (at map[int64]float64) {
			var p struct {
				T   []int64
				Avg []*float64
			}
			getJSON(t, "http://"+addr+"/api/v1/query?host="+host+"&"+query, &p)
			at = map[int64]float64{}
			for i, v := range p.Avg {
				if v != nil {
					at[p.T[i]] = *v
				}
			}
			return at
		}
		listed := func() bool {
			var got struct{ Series []struct{ Metric string } }
			getJSON(t, "http://"+addr+"/api/v1/series?host="+host, &got)
			for _, s := range got.Series {
				if s.Metric == "container.mem_percent" {
					return true
				}
			}
			return false
		}
		for deadline := time.Now().Add(25 * time.Second); !listed(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("no container value of %s was saved", host)
			}
		}
		memory := values("metric=mem.used_percent")
		for at, v := range values("metric=container.mem_percent&label=" + name) {
			if _, both := memory[at]; v != 25 || !both {
				t.Errorf("%s: value at %d = %v, host value %v", host, at, v, both)
			}
		}
		var got struct {
			Enabled    bool
			Containers []struct{ Name, State, Health string }
		}
		getJSON(t, "http://"+addr+"/api/v1/containers?host="+host, &got)
		if !got.Enabled || len(got.Containers) != 1 || got.Containers[0].Name != name || got.Containers[0].Health != "healthy" {
			t.Errorf("%s: containers = %+v", host, got)
		}
	}
	stopAgent()
	if err := <-agentDone; err != nil {
		t.Error(err)
	}
	logs := stop()
	if !strings.Contains(logs, "docker monitoring is on") || strings.Contains(logs, "docker-label-secret") || strings.Contains(logs, local) {
		t.Errorf("logs = %s", logs)
	}
	if m := localMethods() + remoteMethods(); m != "GETGET" {
		t.Errorf("methods = %s", m)
	}
}

// Docker가 답하지 않아도 종료가 늦어지지 않는다.
func TestShutdownWhileDockerHangs(t *testing.T) {
	socket, _ := dockerSocket(t, "app", make(chan struct{}))
	_, stop := startServer(t, map[string]string{
		"PULSE_LISTEN": "127.0.0.1:0", "PULSE_STORAGE_PATH": filepath.Join(t.TempDir(), "pulse.db"), "PULSE_COLLECT_INTERVAL": "5s",
		"PULSE_DOCKER_SOCKET": socket,
	})
	now := time.Now()
	time.Sleep(time.Until(now.Truncate(5 * time.Second).Add(7500*time.Millisecond + 500*time.Millisecond))) // 요청이 진행 중인 때
	began := time.Now()
	if logs := stop(); !strings.Contains(logs, "shutdown complete") || time.Since(began) > time.Second {
		t.Errorf("shutdown took %s: %s", time.Since(began), logs)
	}
}
