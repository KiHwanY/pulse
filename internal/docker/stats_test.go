package docker

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/metric"
)

func TestListStatusText(t *testing.T) {
	for _, tt := range []struct {
		state, status, health string
		code                  int
	}{
		{"running", "Up 3 minutes", "", 0},
		{"running", "Up 3 minutes (healthy)", "healthy", 0},
		{"running", "Up 3 minutes (unhealthy)", "unhealthy", 0},
		{"running", "Up 3 minutes (health: starting)", "starting", 0},
		{"paused", "Up 3 minutes (Paused)", "", 0},
		{"exited", "Exited (0) 2 days ago", "", 0},
		{"exited", "Exited (137) 5 minutes ago", "", 137},
		{"exited", "Exited 5 minutes ago", "", -1},
		{"exited", "Exited (99999999999) now", "", -1},
		{"exited", "", "", -1},
	} {
		got := newParser().container(summary{Names: []string{"/web"}, State: tt.state, Status: tt.status})
		if got.Health != tt.health || got.ExitCode != tt.code {
			t.Errorf("%q = health %q, code %d; want %q, %d", tt.status, got.Health, got.ExitCode, tt.health, tt.code)
		}
	}
}

func parseStats(t *testing.T, text string) stats {
	t.Helper()
	var s stats
	if err := json.Unmarshal([]byte(text), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestStatsMemory(t *testing.T) {
	for name, tt := range map[string]struct {
		json          string
		used, percent float64 // 음수면 값 없음
	}{
		"cgroup v2":          {`{"usage":1000,"limit":2000,"stats":{"inactive_file":200,"file":900}}`, 800, 40},
		"cgroup v1":          {`{"usage":1000,"limit":2000,"stats":{"total_inactive_file":500,"inactive_file":1,"cache":900}}`, 500, 25},
		"cache above usage":  {`{"usage":1000,"limit":2000,"stats":{"inactive_file":3000}}`, 1000, 50},
		"no limit field":     {`{"usage":1000,"stats":{}}`, 1000, -1},
		"v1 unlimited value": {`{"usage":1000,"limit":2000,"stats":{"hierarchical_memory_limit":18446744073709551615}}`, 1000, 50},
		"empty":              {`{}`, -1, -1},
	} {
		s := parseStats(t, `{"memory_stats":`+tt.json+`}`)
		values := byMetric(samples("web", s, counters{}, s.counters(collector.Reading{}), true))
		check := func(metricName string, want float64) {
			if got, ok := values[metricName]; ok != (want >= 0) || ok && got != want {
				t.Errorf("%s: %s = %v (%v), want %v", name, metricName, got, ok, want)
			}
		}
		check(collector.MetricContainerMemUsed, tt.used)
		check(collector.MetricContainerMemPercent, tt.percent)
	}
}

func byMetric(list []metric.Sample) map[string]float64 {
	out := map[string]float64{}
	for _, s := range list {
		out[s.Metric] = s.Value
	}
	return out
}

func TestStatsRates(t *testing.T) {
	base := counters{ready: true, cpu: 1000, system: 100000, network: true, received: 100, sent: 100}
	cur := func(change func(*counters)) counters {
		c := counters{ready: true, at: collector.Reading{Mono: 10 * time.Second}, cpu: 3000, system: 180000, network: true, received: 1100, sent: 600}
		change(&c)
		return c
	}
	for name, tt := range map[string]struct {
		prev, cur counters
		steady    bool
		cpu, rx   float64 // 음수면 값 없음
	}{
		"normal":              {base, cur(func(*counters) {}), true, 2.5, 100},
		"first":               {counters{}, cur(func(*counters) {}), true, -1, -1},
		"long gap":            {base, cur(func(*counters) {}), false, -1, -1},
		"restarted":           {base, cur(func(c *counters) { c.cpu = 5 }), true, -1, -1},
		"no cpu fields":       {base, cur(func(c *counters) { c.cpu, c.system = 0, 0 }), true, -1, 100},
		"system stands still": {base, cur(func(c *counters) { c.system = base.system }), true, -1, 100},
		"idle":                {base, cur(func(c *counters) { c.cpu = base.cpu }), true, 0, 100},
		"counter reset":       {base, cur(func(c *counters) { c.received = 1 }), true, 2.5, -1},
		"host network":        {base, cur(func(c *counters) { c.network = false }), true, 2.5, -1},
		"network attached":    {counters{ready: true, cpu: 1000, system: 100000}, cur(func(*counters) {}), true, 2.5, -1},
	} {
		values := byMetric(samples("web", stats{}, tt.prev, tt.cur, tt.steady))
		check := func(metricName string, want float64) {
			if got, ok := values[metricName]; ok != (want >= 0) || ok && math.Abs(got-want) > 1e-9 {
				t.Errorf("%s: %s = %v (%v), want %v", name, metricName, got, ok, want)
			}
		}
		check(collector.MetricContainerCPU, tt.cpu)
		check(collector.MetricContainerNetReceive, tt.rx)
	}
}
