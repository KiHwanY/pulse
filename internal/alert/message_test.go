package alert

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/KiHwanY/pulse/internal/collector"
)

func TestMessageText(t *testing.T) {
	kst := time.FixedZone("KST", 9*60*60)
	start := time.Date(2026, 12, 23, 14, 3, 20, 0, kst)
	value := func(v float64) *float64 { return &v }
	base := notice{Name: "디스크 사용률", Metric: collector.MetricDiskPercent, Label: "/data", Condition: "90 % 이상", HoldSeconds: 300, Started: start}
	with := func(change func(*notice)) notice { n := base; change(&n); return n }
	tests := []struct {
		name string
		n    notice
		want string
	}{
		{"firing", with(func(n *notice) { n.Kind, n.Value = "firing", value(92.3) }),
			"[경고] web-1 · 디스크 사용률\n대상: /data\n현재 92.3 % (기준 90 % 이상, 5분 지속)\n시작: 2026-12-23 14:03:20 KST"},
		{"ongoing", with(func(n *notice) { n.Kind, n.Value, n.At = "ongoing", value(94.1), start.Add(4*time.Hour+5*time.Minute) }),
			"[계속] web-1 · 디스크 사용률\n대상: /data\n현재 94.1 % (기준 90 % 이상)\n시작: 2026-12-23 14:03:20 KST (4시간 5분째)"},
		{"recovered", with(func(n *notice) {
			n.Kind, n.Value, n.Recovered = "recovered", value(71), start.Add(4*time.Hour+36*time.Minute+50*time.Second)
		}),
			"[복구] web-1 · 디스크 사용률\n대상: /data\n현재 71.0 % (기준 90 % 이상)\n경고: 2026-12-23 14:03:20 ~ 18:40:10 KST (4시간 36분)"},
		{"recovered next day", with(func(n *notice) { n.Kind, n.Value, n.Recovered = "recovered", value(71), start.Add(24*time.Hour) }),
			"[복구] web-1 · 디스크 사용률\n대상: /data\n현재 71.0 % (기준 90 % 이상)\n경고: 2026-12-23 14:03:20 ~ 2026-12-24 14:03:20 KST (1일)"},
		{"ended", with(func(n *notice) { n.Kind = "ended" }),
			"[종료] web-1 · 디스크 사용률\n대상: /data\n대상이 사라져 감시를 끝냅니다\n시작: 2026-12-23 14:03:20 KST"},
		{"collection", notice{Kind: "firing", Name: nameCollect, Label: "disk:/backup", Condition: "응답 없음", HoldSeconds: 300, Started: start},
			"[경고] web-1 · 수집 실패\n대상: 디스크 /backup\n원인: 응답 없음 (5분 지속)\n시작: 2026-12-23 14:03:20 KST"},
		{"host down", notice{Kind: "firing", Host: "db-1", Name: nameDown, HoldSeconds: 120, Started: start.Add(30 * time.Second), LastSeen: start},
			"[경고] db-1 · 호스트 응답 없음\n마지막 수신: 2026-12-23 14:03:20 KST (2분 지속)\n시작: 2026-12-23 14:03:50 KST"},
		{"host still down", notice{Kind: "ongoing", Host: "db-1", Name: nameDown, Started: start, At: start.Add(4 * time.Hour)},
			"[계속] db-1 · 호스트 응답 없음\n서버가 시작된 뒤 보고 없음\n시작: 2026-12-23 14:03:20 KST (4시간째)"},
		{"awkward label", with(func(n *notice) { n.Kind, n.Value, n.Label = "firing", value(92.3), "/a\n[복구] <b>_\xff" }),
			"[경고] web-1 · 디스크 사용률\n대상: /a?[복구] <b>_?\n현재 92.3 % (기준 90 % 이상, 5분 지속)\n시작: 2026-12-23 14:03:20 KST"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.n.text("web-1", kst); got != tt.want {
				t.Errorf("got\n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}

func TestMessageSplitsAtLimit(t *testing.T) {
	var all []notice
	for range maxOutbox {
		all = append(all, notice{Kind: "firing", Name: strings.Repeat("😀", maxNameLength), Metric: collector.MetricDiskPercent, Label: strings.Repeat("a", maxLabelBytes)})
	}
	for total := 0; len(all) > 0; all = all[total:] {
		text, count := compose(all, 12, "web-1", time.UTC)
		if count == 0 || units(text) > maxMessageUnits {
			t.Fatalf("%d alerts in %d units", count, units(text))
		}
		if !strings.HasSuffix(text, "버린 알림 12건") {
			t.Error("dropped count is missing")
		}
		total = count
	}
	if _, count := compose(nil, 0, "web-1", time.UTC); count != 0 {
		t.Errorf("count = %d for an empty list", count)
	}
}

func TestRuleValidate(t *testing.T) {
	tests := []struct {
		name   string
		change func(*Rule)
		want   string
	}{
		{"valid", func(*Rule) {}, ""},
		{"bytes above 100", func(r *Rule) { r.Metric, r.Threshold = collector.MetricNetReceive, 1e9 }, ""},
		{"shortest", func(r *Rule) { r.For, r.Cooldown = 10*time.Second, time.Minute }, ""},
		{"no name", func(r *Rule) { r.Name = "" }, "name"},
		{"long name", func(r *Rule) { r.Name = strings.Repeat("가", 65) }, "name"},
		{"line break in name", func(r *Rule) { r.Name = "a\nb" }, "name"},
		{"unknown metric", func(r *Rule) { r.Metric = "cpu" }, "metric"},
		{"label on cpu", func(r *Rule) { r.Metric, r.Label = collector.MetricCPUUsage, "/" }, "label"},
		{"long label", func(r *Rule) { r.Label = strings.Repeat("a", 256) }, "label"},
		{"direction", func(r *Rule) { r.When = ">" }, "when"},
		{"percent over 100", func(r *Rule) { r.Threshold = 100.1 }, "threshold"},
		{"negative", func(r *Rule) { r.Threshold = -1 }, "threshold"},
		{"nan", func(r *Rule) { r.Threshold = math.NaN() }, "threshold"},
		{"for below interval", func(r *Rule) { r.For = 9 * time.Second }, "for"},
		{"for too long", func(r *Rule) { r.For = 25 * time.Hour }, "for"},
		{"cooldown too short", func(r *Rule) { r.Cooldown = 59 * time.Second }, "cooldown"},
		{"cooldown too long", func(r *Rule) { r.Cooldown = 169 * time.Hour }, "cooldown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := testRule()
			tt.change(&r)
			errs := r.Validate(10 * time.Second)
			if tt.want == "" && len(errs) == 0 {
				return
			}
			if len(errs) != 1 || tt.want == "" || !strings.HasPrefix(errs[0].Error(), tt.want+": ") {
				t.Errorf("errors = %v, want one about %q", errs, tt.want)
			}
		})
	}
	for _, r := range DefaultRules() {
		if errs := r.Validate(time.Minute); errs != nil {
			t.Errorf("default rule %s: %v", r.Name, errs)
		}
	}
}

func TestRuleDirection(t *testing.T) {
	r := testRule()
	if !r.exceeded(90) || r.exceeded(89.9) || r.condition() != "90 % 이상" {
		t.Error("above must include the threshold")
	}
	r.When, r.Metric, r.Threshold = Below, collector.MetricNetReceive, 1536
	if !r.exceeded(1536) || r.exceeded(1537) || r.condition() != "1.5 KiB/s 이하" {
		t.Errorf("below must include the threshold: %s", r.condition())
	}
}
