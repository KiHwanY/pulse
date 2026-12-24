package docker

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/metric"
)

// summary는 목록의 한 항목에서 쓰는 것만 담는다. 라벨, 명령, 마운트에는 다른
// 서비스의 비밀값이 있을 수 있어 읽지 않는다.
type summary struct {
	ID     string `json:"Id"`
	Names  []string
	State  string
	Status string                   // "Up 2 hours (healthy)", "Exited (137) 5 minutes ago"
	Health *struct{ Status string } // API 1.52부터
}

// name은 쓸 수 있는 이름을 고른다. 없으면 빈 문자열이다. "/다른컨테이너/별명"은
// 링크로 생긴 이름이다.
func (s summary) name() string {
	for _, raw := range s.Names {
		if name := strings.TrimPrefix(raw, "/"); metric.ValidContainerName(name) {
			return name
		}
	}
	return ""
}

// parser는 Status의 문구를 읽는다.
type parser struct{ exit *regexp.Regexp }

func newParser() parser { return parser{regexp.MustCompile(`^Exited \((\d{1,9})\)`)} }

// container는 목록의 항목을 상태로 바꾼다.
func (p parser) container(s summary) metric.Container {
	c := metric.Container{Name: s.name(), State: s.State, Health: health(s)}
	if s.State == metric.ContainerExited {
		c.ExitCode = -1
		if m := p.exit.FindStringSubmatch(s.Status); m != nil {
			c.ExitCode, _ = strconv.Atoi(m[1]) // 숫자 9자리까지라 실패하지 않는다
		}
	}
	return c
}

func health(s summary) string {
	if s.State != metric.ContainerRunning {
		return "" // 꺼진 컨테이너의 마지막 결과는 뜻이 없다
	}
	if s.Health != nil {
		switch s.Health.Status {
		case metric.HealthStarting, metric.HealthHealthy, metric.HealthUnhealthy:
			return s.Health.Status
		}
		return ""
	}
	switch {
	case strings.HasSuffix(s.Status, "(healthy)"):
		return metric.HealthHealthy
	case strings.HasSuffix(s.Status, "(unhealthy)"):
		return metric.HealthUnhealthy
	case strings.HasSuffix(s.Status, "(health: starting)"):
		return metric.HealthStarting
	default:
		return ""
	}
}

// stats는 한 컨테이너의 누적값이다. 위임되지 않은 cgroup처럼 빠진 항목은 0이다.
type stats struct {
	CPU struct {
		Usage struct {
			Total uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		System uint64 `json:"system_cpu_usage"` // 호스트의 모든 코어를 합한 시간
	} `json:"cpu_stats"`
	Memory struct {
		Usage  uint64            `json:"usage"`
		Limit  uint64            `json:"limit"` // 상한이 없으면 호스트의 메모리
		Detail map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
	Networks map[string]struct {
		Received uint64 `json:"rx_bytes"`
		Sent     uint64 `json:"tx_bytes"`
	} `json:"networks"`
}

// memory는 docker stats처럼 파일 캐시를 뺀 사용량이다. 캐시는 필요하면 비워지므로
// 넣으면 늘 가득 찬 것처럼 보인다.
func (s stats) memory() uint64 {
	cache, v1 := s.Memory.Detail["total_inactive_file"]
	if !v1 {
		cache = s.Memory.Detail["inactive_file"]
	}
	if cache < s.Memory.Usage {
		return s.Memory.Usage - cache
	}
	return s.Memory.Usage
}

// counters는 차이를 계산할 누적값이다.
type counters struct {
	ready          bool
	at             collector.Reading
	cpu, system    uint64
	network        bool // 호스트 네트워크를 쓰면 인터페이스가 없다
	received, sent uint64
}

func (s stats) counters(at collector.Reading) counters {
	c := counters{ready: true, at: at, cpu: s.CPU.Usage.Total, system: s.CPU.System, network: len(s.Networks) > 0}
	for _, n := range s.Networks {
		c.received += n.Received
		c.sent += n.Sent
	}
	return c
}

// restarted는 같은 컨테이너의 CPU 누적값이 줄었는지 알려준다. 확인하는 사이에 꺼졌다
// 켜진 것이다.
func (c counters) restarted(prev counters) bool {
	return prev.ready && c.cpu > 0 && c.cpu < prev.cpu
}

// samples는 지표를 계산한다. 값이 없는 항목은 0으로 적지 않고 뺀다.
func samples(name string, s stats, prev, cur counters, steady bool) []metric.Sample {
	var out []metric.Sample
	add := func(metricName string, v float64) {
		out = append(out, metric.Sample{Metric: metricName, Label: name, Value: v})
	}
	steady = steady && prev.ready && !cur.restarted(prev)
	if steady && prev.cpu > 0 && cur.cpu >= prev.cpu && prev.system > 0 && cur.system > prev.system {
		add(collector.MetricContainerCPU, min(float64(cur.cpu-prev.cpu)/float64(cur.system-prev.system)*100, 100))
	}
	if used := s.memory(); used > 0 {
		add(collector.MetricContainerMemUsed, float64(used))
		if s.Memory.Limit > 0 {
			add(collector.MetricContainerMemPercent, min(float64(used)/float64(s.Memory.Limit)*100, 100))
		}
	}
	if steady && prev.network && cur.network && cur.received >= prev.received && cur.sent >= prev.sent {
		seconds := (cur.at.Mono - prev.at.Mono).Seconds()
		add(collector.MetricContainerNetReceive, float64(cur.received-prev.received)/seconds)
		add(collector.MetricContainerNetTransmit, float64(cur.sent-prev.sent)/seconds)
	}
	return out
}
