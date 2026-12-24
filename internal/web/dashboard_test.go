package web

import (
	"errors"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/KiHwanY/pulse/internal/alert"
	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/hosts"
	"github.com/KiHwanY/pulse/internal/storage"
)

const gib = 1 << 30

// dashboardNow는 KST로 14:03:22다.
func dashboardNow() time.Time { return time.Date(2026, 1, 10, 5, 3, 22, 0, time.UTC) }

func up(name string) collector.ProbeStatus {
	return collector.ProbeStatus{Name: name, State: storage.StateUp, LastSuccess: dashboardNow().Add(-2 * time.Second)}
}

// healthyStatus는 모든 항목이 정상인 상태다. 테스트마다 일부만 바꾼다.
func healthyStatus() StatusData {
	at := dashboardNow().Add(-2 * time.Second)
	data := emptyStatus()
	data.SavedAt = map[string]time.Time{"web-1": at}
	data.Storage = storage.WriterStatus{State: storage.StateUp, LastSuccess: at, Stats: storage.Stats{FileBytes: 32 << 20}}
	data.Hosts[0] = healthyHost("web-1", true)
	return data
}

// emptyStatus는 첫 수집 전의 상태다.
func emptyStatus() StatusData {
	return StatusData{Hosts: []hosts.Status{{Name: "web-1", Local: true, State: storage.StateUp, Interval: 10 * time.Second}}}
}

func healthyHost(name string, local bool) hosts.Status {
	at := dashboardNow().Add(-2 * time.Second)
	host := hosts.Status{
		Name: name, Local: local, State: storage.StateUp, Interval: 10 * time.Second, BatchAge: 2 * time.Second,
		Collectors: []collector.ProbeStatus{
			up("cpu"), up("memory"), up("swap"), up("network"), up("disk"), up("disk:/"), up("disk:/data"),
		},
		Latest: storage.Batch{Host: name, At: at, Samples: []storage.Sample{
			{Metric: collector.MetricCPUUsage, Value: 12.5},
			{Metric: collector.MetricMemPercent, Value: 41.2},
			{Metric: collector.MetricMemUsed, Value: 6.6 * gib},
			{Metric: collector.MetricMemTotal, Value: 16 * gib},
			{Metric: collector.MetricSwapPercent, Value: 3.1},
			{Metric: collector.MetricDiskPercent, Label: "/", Value: 62.1},
			{Metric: collector.MetricDiskUsed, Label: "/", Value: 58.2 * gib},
			{Metric: collector.MetricDiskTotal, Label: "/", Value: 93.7 * gib},
			{Metric: collector.MetricDiskPercent, Label: "/data", Value: 77.7},
			{Metric: collector.MetricNetReceive, Label: "eth0", Value: 1.25 * (1 << 20)},
			{Metric: collector.MetricNetTransmit, Label: "eth0", Value: 88 * 1024},
		}},
	}
	if !local {
		host.LastSeen = at
	}
	return host
}

// setAge는 마지막 배치를 받은 뒤 지난 시간을 바꾼다.
func setAge(d *StatusData, age time.Duration) {
	d.Hosts[0].Latest.At, d.Hosts[0].BatchAge = dashboardNow().Add(-age), age
}

func alertStatus() alert.Status {
	return alert.Status{
		Rules: map[string]alert.RuleStatus{"web-1": {Count: 3}},
		Active: []alert.Alert{
			{Host: "web-1", Name: "디스크 사용률", Target: "/data", Metric: collector.MetricDiskPercent, Label: "/data", Condition: "75 % 이상", Since: dashboardNow().Add(-2 * time.Minute)},
			{Host: "web-1", Name: "수집 실패", Target: "디스크 /backup", Label: "disk:/backup", Condition: "응답 없음", Since: dashboardNow().Add(-time.Minute)},
		},
		Delivery: alert.DeliveryStatus{State: alert.DeliveryUp, LastSuccess: dashboardNow().Add(-2 * time.Second)},
	}
}

func setProbe(d *StatusData, name string, state storage.State, reason string) {
	for i := range d.Hosts[0].Collectors {
		if d.Hosts[0].Collectors[i].Name == name {
			d.Hosts[0].Collectors[i].State, d.Hosts[0].Collectors[i].Reason = state, reason
		}
	}
}

func removeSamples(d *StatusData, metrics ...string) {
	var kept []storage.Sample
	for _, s := range d.Hosts[0].Latest.Samples {
		if !slices.Contains(metrics, s.Metric) {
			kept = append(kept, s)
		}
	}
	d.Hosts[0].Latest.Samples = kept
}

func dashboardHandler(t *testing.T, data StatusData, store *fakeStore) http.Handler {
	t.Helper()
	d := testDeps(t)
	d.Now, d.Store = dashboardNow, store
	d.Status = func() StatusData { return data }
	h, err := NewHandler(d)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// visibleText는 태그를 빼고 공백을 하나로 줄인 글자다.
func visibleText(body string) string {
	text := regexp.MustCompile(`<[^>]*>`).ReplaceAllString(body, " ")
	return strings.Join(strings.Fields(html.UnescapeString(text)), " ")
}

func TestDashboardStates(t *testing.T) {
	values := []string{"12.5 %", "41.2 %", "3.1 %", "62.1 %", "77.7 %", "6.6 GiB", "58.2 GiB", "1.2 MiB/s", "88.0 KiB/s", "<meter"}
	tests := []struct {
		name   string
		change func(*StatusData)
		want   []string
		absent []string
	}{
		{
			name:   "all up",
			change: func(*StatusData) {},
			want: []string{
				"모든 수집 항목 정상 마지막 수집 14:03:20 KST (2초 전)",
				"CPU 12.5 % 정상", "메모리 41.2 % 6.6 GiB / 16.0 GiB 정상", "스왑 3.1 % 정상",
				"/data 77.7 % 정상 / 62.1 % 58.2 GiB / 93.7 GiB 정상", // 사용률이 높은 순서
				"eth0 1.2 MiB/s 88.0 KiB/s 정상", "저장 정상 · 32.0 MiB",
			},
			absent: []string{"실패", "수집 중", "경고"},
		},
		{
			name:   "before the first batch",
			change: func(d *StatusData) { *d = emptyStatus() },
			want:   []string{"수집 중 CPU - 수집 중 메모리 - 수집 중 스왑 - 수집 중", "저장 첫 저장 대기 중"},
			absent: append([]string{"마지막 수집", "정상", "0001"}, values...),
		},
		{
			name: "rates need a second sample",
			change: func(d *StatusData) {
				removeSamples(d, collector.MetricCPUUsage, collector.MetricNetReceive, collector.MetricNetTransmit)
			},
			want:   []string{"수집 중 마지막 수집", "CPU - 수집 중", "네트워크 수집 수집 중"},
			absent: []string{"12.5 %"},
		},
		{
			name:   "no swap",
			change: func(d *StatusData) { removeSamples(d, collector.MetricSwapPercent) },
			want:   []string{"모든 수집 항목 정상", "스왑 - 사용 안 함"},
			absent: []string{"3.1 %"},
		},
		{
			name:   "read error",
			change: func(d *StatusData) { setProbe(d, "cpu", storage.StateDown, "error") },
			want:   []string{"수집 실패 1건", "CPU - 실패: 읽기 오류 · 마지막 성공 14:03:20 KST", "메모리 41.2 %"},
			absent: []string{"12.5 %"},
		},
		{
			name: "timeout without any success",
			change: func(d *StatusData) {
				setProbe(d, "memory", storage.StateDown, "timeout")
				d.Hosts[0].Collectors[1].LastSuccess = time.Time{}
			},
			want:   []string{"수집 실패 1건", "메모리 - 실패: 시간 초과 스왑"},
			absent: []string{"41.2 %", "6.6 GiB", "0001"},
		},
		{
			name: "stuck disk goes last",
			change: func(d *StatusData) {
				setProbe(d, "disk:/data", storage.StateDown, "stuck")
				setProbe(d, "network", storage.StateDown, "error")
			},
			want: []string{
				"수집 실패 2건", "/ 62.1 %", "정상 /data - 실패: 응답 없음(이전 호출이 끝나지 않음) · 마지막 성공 14:03:20 KST",
				"eth0 - - 실패: 읽기 오류",
			},
			absent: []string{"77.7 %", "1.2 MiB/s", "88.0 KiB/s"},
		},
		{
			name:   "unknown mount",
			change: func(d *StatusData) { setProbe(d, "disk:/data", storage.StateUnknown, "") },
			want:   []string{"/data - 확인 불가"},
			absent: []string{"77.7 %", "정상 마지막 수집"},
		},
		{
			name:   "exactly three intervals old",
			change: func(d *StatusData) { setAge(d, 30*time.Second) },
			want:   []string{"모든 수집 항목 정상", "(30초 전)", "12.5 %"},
		},
		{
			name:   "stale",
			change: func(d *StatusData) { setAge(d, 31*time.Second) },
			want:   []string{"수집이 멈췄습니다. 마지막 수집 14:02:51 KST", "CPU - 갱신 안 됨", "/data - 갱신 안 됨", "eth0 - - 갱신 안 됨"},
			absent: append([]string{"초 전"}, values...),
		},
		{
			name:   "stale since yesterday",
			change: func(d *StatusData) { setAge(d, 24*time.Hour) },
			want:   []string{"수집이 멈췄습니다. 마지막 수집 2026-01-09 14:03:22 KST"},
			absent: values,
		},
		{
			name:   "batch time rounded up",
			change: func(d *StatusData) { d.Hosts[0].Latest.At, d.Hosts[0].BatchAge = dashboardNow().Add(5*time.Second), 0 },
			want:   []string{"모든 수집 항목 정상", "(0초 전)", "12.5 %"},
		},
		{
			name:   "clock moved back",
			change: func(d *StatusData) { d.Hosts[0].Latest.At = dashboardNow().Add(24 * time.Hour) }, // 받은 시각으로 판단한다
			want:   []string{"모든 수집 항목 정상", "(2초 전)", "12.5 %"},
		},
		{
			name: "disk full keeps current values",
			change: func(d *StatusData) {
				d.Storage = storage.WriterStatus{State: storage.StateDown, Reason: "disk_full", Queued: 60, Dropped: 7}
				setProbe(d, "cpu", storage.StateDown, "error") // 요약에는 더 중요한 저장 실패만 나온다
			},
			want:   []string{"저장에 실패하고 있습니다", "저장 실패: 디스크 가득 참 · 대기 60건 · 버림 7건. 차트에는 저장된 값만 나옵니다", "41.2 %"},
			absent: []string{"수집 실패 1건"},
		},
		{
			name:   "three queued batches are normal",
			change: func(d *StatusData) { d.Storage.Queued = 3 },
			want:   []string{"모든 수집 항목 정상", "저장 정상"},
		},
		{
			name: "storage hangs without failing",
			change: func(d *StatusData) {
				d.Storage.Queued, d.Storage.Delayed = 4, true
				setProbe(d, "memory", storage.StateDown, "error")
			},
			want:   []string{"저장이 늦어지고 있습니다", "저장 지연: 대기 4건. 차트에는 저장된 값만 나옵니다", "12.5 %"},
			absent: []string{"저장 정상", "수집 실패 1건"},
		},
		{
			name:   "swap is up before the first batch",
			change: func(d *StatusData) { d.Hosts[0].Latest = storage.Batch{} },
			want:   []string{"스왑 - 수집 중"},
			absent: []string{"사용 안 함"},
		},
		{
			name: "stale wins over storage failure",
			change: func(d *StatusData) {
				setAge(d, time.Hour)
				d.Storage = storage.WriterStatus{State: storage.StateDown, Reason: "error"}
			},
			want:   []string{"수집이 멈췄습니다", "저장 실패: 오류"},
			absent: append([]string{"저장에 실패하고"}, values...),
		},
		{
			name: "alerts come before failures",
			change: func(d *StatusData) {
				d.Alerts = alertStatus()
				d.Storage.State = storage.StateDown
			},
			want: []string{
				"경고 2건: 디스크 사용률 /data 외 1건 마지막 수집",
				"경고: 디스크 사용률 /data 77.7 % (기준 75 % 이상) · 14:01:22 KST부터",
				"경고: 수집 실패 디스크 /backup 응답 없음 · 14:02:22 KST부터 CPU",
				"/data 77.7 % 경고", "/ 62.1 % 58.2 GiB / 93.7 GiB 정상",
				"알림 규칙 3개 · 값이 없는 규칙: 없음", "텔레그램 정상 · 마지막 발송 14:03:20 KST",
			},
			absent: []string{"저장에 실패하고 있습니다"},
		},
		{
			name: "one recovering alert",
			change: func(d *StatusData) {
				d.Alerts = alertStatus()
				d.Alerts.Active = d.Alerts.Active[:1]
				d.Alerts.Active[0].Recovering = true
				d.Alerts.Rules = map[string]alert.RuleStatus{"web-1": {NoValue: []string{"가", "나"}}}
			},
			want: []string{
				"경고 1건: 디스크 사용률 /data 마지막 수집", "경고(복구 확인 중): 디스크 사용률 /data", "/data 77.7 % 경고(복구 확인 중)",
				"값이 없는 규칙: 가, 나",
			},
			absent: []string{"외 "},
		},
		{
			name: "alert without a value keeps the collection state",
			change: func(d *StatusData) {
				d.Alerts = alertStatus()
				setProbe(d, "disk:/data", storage.StateDown, "stuck")
				removeSamples(d, collector.MetricDiskPercent)
			},
			want: []string{"현재 값 없음 (기준 75 % 이상)", "/data - 실패: 응답 없음"},
		},
		{
			name: "stale comes before alerts",
			change: func(d *StatusData) {
				d.Alerts = alertStatus()
				setAge(d, time.Hour)
			},
			want:   []string{"수집이 멈췄습니다", "현재 값 없음"},
			absent: append([]string{"경고 2건"}, values...),
		},
		{
			name: "delivery failure",
			change: func(d *StatusData) {
				d.Alerts.Delivery = alert.DeliveryStatus{State: alert.DeliveryDown, Reason: alert.ReasonAuth, Queued: 2, Dropped: 1}
			},
			want: []string{"알림을 보내지 못하고 있습니다", "발송 실패: 토큰을 확인하세요 · 대기 2건 · 버림 1건"},
		},
		{
			name: "collection failure comes before delivery failure",
			change: func(d *StatusData) {
				d.Alerts.Delivery = alert.DeliveryStatus{State: alert.DeliveryDown, Reason: alert.ReasonTimeout}
				setProbe(d, "cpu", storage.StateDown, "error")
			},
			want: []string{"수집 실패 1건", "발송 실패: 텔레그램에 연결할 수 없습니다(timeout)"},
		},
		{
			name: "telegram is not set up",
			change: func(d *StatusData) {
				d.Alerts.Delivery = alert.DeliveryStatus{State: alert.DeliveryOff, Reason: "PULSE_TELEGRAM_CHAT_ID"}
			},
			want: []string{"모든 수집 항목 정상", "꺼짐: PULSE_TELEGRAM_CHAT_ID가 없습니다"},
		},
		{
			name:   "nothing sent yet",
			change: func(d *StatusData) { d.Alerts.Delivery.State = alert.DeliveryUnknown },
			want:   []string{"모든 수집 항목 정상", "발송 대기: 아직 보낸 알림이 없습니다"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := healthyStatus()
			tt.change(&data)
			res, body := serveRequest(t, dashboardHandler(t, data, &fakeStore{}), "GET", "/fragments/status")
			if res.Code != 200 {
				t.Fatalf("status %d", res.Code)
			}
			text := visibleText(body)
			for _, want := range tt.want {
				if !strings.Contains(text, want) {
					t.Errorf("%q is missing in %s", want, text)
				}
			}
			for _, absent := range tt.absent {
				if strings.Contains(text, absent) || strings.HasPrefix(absent, "<") && strings.Contains(body, absent) {
					t.Errorf("%q must not appear in %s", absent, body)
				}
			}
		})
	}
}

// pageStore에는 두 디스크와 두 인터페이스가 저장되어 있다.
func pageStore() *fakeStore {
	key := func(metric, label string) storage.SeriesKey {
		return storage.SeriesKey{Host: "web-1", Metric: metric, Label: label}
	}
	return &fakeStore{series: []storage.SeriesKey{
		key(collector.MetricDiskPercent, "/"), key(collector.MetricDiskPercent, "/data"), key(collector.MetricDiskUsed, "/hidden"),
		key(collector.MetricNetReceive, "eth0"), key(collector.MetricNetReceive, "wlan0"),
		key(collector.MetricSwapPercent, ""),
	}}
}

func TestDashboardSelection(t *testing.T) {
	busy := healthyStatus()
	busy.Hosts[0].Latest.Samples = append(busy.Hosts[0].Latest.Samples,
		storage.Sample{Metric: collector.MetricNetReceive, Label: "wlan0", Value: 1},
		storage.Sample{Metric: collector.MetricNetTransmit, Label: "wlan0", Value: 5 << 20}) // 송신까지 더하면 가장 많다
	tests := []struct {
		name, path string
		data       StatusData
		current    string
		selected   []string
		seconds    string
	}{
		{"defaults", "/", busy, "1시간", []string{"/", "wlan0"}, "3600"},
		{"no batch yet", "/", emptyStatus(), "1시간", []string{"/", "eth0"}, "3600"},
		{"everything chosen", "/?range=7d&disk=%2Fdata&net=eth0", busy, "7일", []string{"/data", "eth0"}, "604800"},
		{"90 days", "/?range=90d", busy, "90일", []string{"/", "wlan0"}, "7776000"},
		{"unknown choices", "/?range=24h&disk=/none&net=none", busy, "24시간", []string{"/", "wlan0"}, "86400"},
		{"not a percentage series", "/?disk=/hidden", busy, "1시간", []string{"/", "wlan0"}, "3600"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, body := serveRequest(t, dashboardHandler(t, tt.data, pageStore()), "GET", tt.path)
			if res.Code != 200 {
				t.Fatalf("status %d", res.Code)
			}
			if m := regexp.MustCompile(`aria-current="page">([^<]*)<`).FindAllStringSubmatch(body, -1); len(m) != 1 || m[0][1] != tt.current {
				t.Errorf("current range = %q, want %q", m, tt.current)
			}
			var selected []string
			for _, m := range regexp.MustCompile(`<option value="([^"]*)" selected>`).FindAllStringSubmatch(body, -1) {
				selected = append(selected, m[1])
			}
			if strings.Join(selected, " ") != strings.Join(tt.selected, " ") {
				t.Errorf("selected = %q, want %q", selected, tt.selected)
			}
			q := url.Values{"disk": {tt.selected[0]}, "net": {tt.selected[1]}, "range": {"24h"}}
			for _, want := range []string{
				`data-seconds="` + tt.seconds + `"`, `href="/?` + html.EscapeString(q.Encode()) + `"`,
				"디스크 " + tt.selected[0] + "</figcaption>", "네트워크 " + tt.selected[1] + "</figcaption>",
			} {
				if !strings.Contains(body, want) {
					t.Errorf("page does not contain %s", want)
				}
			}
			if n := strings.Count(body, "<figure"); n != 4 {
				t.Errorf("%d charts, want 4", n)
			}
		})
	}
}

func TestDashboardHidesRangesBeyondRetention(t *testing.T) {
	for _, tt := range []struct {
		days int
		want []string
	}{
		{1, []string{"1h", "24h", "7d"}},
		{29, []string{"1h", "24h", "7d"}},
		{30, []string{"1h", "24h", "7d", "30d"}},
		{90, []string{"1h", "24h", "7d", "30d", "90d"}},
	} {
		d := testDeps(t)
		d.RollupRetention = time.Duration(tt.days) * 24 * time.Hour
		h, err := NewHandler(d)
		if err != nil {
			t.Fatal(err)
		}
		_, body := serveRequest(t, h, "GET", "/")
		var got []string
		for _, m := range regexp.MustCompile(`href="/\?range=([^"]*)"`).FindAllStringSubmatch(body, -1) {
			got = append(got, m[1])
		}
		if strings.Join(got, " ") != strings.Join(tt.want, " ") {
			t.Errorf("%d days: ranges = %v, want %v", tt.days, got, tt.want)
		}
	}
}

func TestDashboardChartsOnlyStoredSeries(t *testing.T) {
	_, body := serveRequest(t, dashboardHandler(t, healthyStatus(), &fakeStore{}), "GET", "/")
	if n := strings.Count(body, "<figure"); n != 2 {
		t.Errorf("%d charts without stored disks and networks, want 2", n)
	}
	if strings.Contains(body, collector.MetricSwapPercent) || strings.Contains(body, "<select") {
		t.Error("page offers series that were never stored")
	}
	_, body = serveRequest(t, dashboardHandler(t, healthyStatus(), pageStore()), "GET", "/")
	if !strings.Contains(body, collector.MetricSwapPercent) {
		t.Error("stored swap series is missing")
	}
}

func TestDashboardRejectsBadParameters(t *testing.T) {
	h := dashboardHandler(t, healthyStatus(), pageStore())
	for _, query := range []string{"range=2h-SECRET", "range=", "range=1h&range=7d", "SECRET=1", "disk=%zzSECRET", "disk=/&disk=/data"} {
		res, body := serveRequest(t, h, "GET", "/?"+query)
		if res.Code != 400 || !strings.HasPrefix(res.Header().Get("Content-Type"), "text/plain") || strings.Contains(body, "SECRET") {
			t.Errorf("%s: status %d, body %q", query, res.Code, body)
		}
	}
}

func TestDashboardWorksWithoutSeriesList(t *testing.T) {
	res, body := serveRequest(t, dashboardHandler(t, healthyStatus(), &fakeStore{err: errors.New("broken")}), "GET", "/")
	if res.Code != 200 || !strings.Contains(body, "12.5 %") {
		t.Errorf("status %d: %s", res.Code, body)
	}
}

// awkwardPath는 HTML과 SSE 양쪽에서 문제가 될 수 있는 마운트 경로다.
const awkwardPath = "/a\"'<script>alert(1)</script>\nb\rc&d"

func TestDashboardEscapesAndHasNoInlineCode(t *testing.T) {
	data := healthyStatus()
	data.Hosts[0].Collectors = append(data.Hosts[0].Collectors, up("disk:"+awkwardPath))
	data.Hosts[0].Latest.Samples = append(data.Hosts[0].Latest.Samples, storage.Sample{Metric: collector.MetricDiskPercent, Label: awkwardPath, Value: 99.9})
	store := pageStore()
	store.series = append(store.series, storage.SeriesKey{Host: "web-1", Metric: collector.MetricDiskPercent, Label: awkwardPath})
	h := dashboardHandler(t, data, store)

	inline := regexp.MustCompile(`(?i)<style|<[^>]*\s(style|on[a-z]+|hx-on[^=]*)=|<script(?:\s[^>]*)?>[^<]|<script>`)
	for _, path := range []string{"/", "/?disk=" + url.QueryEscape(awkwardPath), "/fragments/status"} {
		_, body := serveRequest(t, h, "GET", path)
		if m := inline.FindString(body); m != "" {
			t.Errorf("%s contains inline code %q", path, m)
		}
		if !strings.Contains(body, html.EscapeString(awkwardPath)) {
			t.Errorf("%s does not show the escaped path", path)
		}
	}
}

// hostsStatus에는 다른 호스트가 셋 있다. web-2는 정상, web-3은 응답이 없고,
// web-4는 아직 보고하지 않았다.
func hostsStatus() StatusData {
	data := healthyStatus()
	down := healthyHost("web-3", false)
	down.State, down.BatchAge = storage.StateDown, 40*time.Second
	data.Hosts = append(data.Hosts, healthyHost("web-2", false), down,
		hosts.Status{Name: "web-4", State: storage.StateUnknown, Interval: 10 * time.Second})
	data.Hosts[1].Interval = time.Minute
	data.Hosts[1].Latest.Samples[0].Value = 98.7
	data.SavedAt["web-2"] = dashboardNow().Add(-20 * time.Second)
	return data
}

func TestDashboardHosts(t *testing.T) {
	values := []string{"41.2 %", "62.1 %", "<meter"}
	tests := []struct {
		name, host string
		change     func(*StatusData)
		want       []string
		absent     []string
	}{
		{
			name: "table", change: func(*StatusData) {},
			want: []string{
				"응답 없는 호스트 1대: web-3 마지막 수집", "호스트 이름 상태 CPU 메모리 디스크(최대) web-1 정상 12.5 % 41.2 % 77.7 %",
				"web-2 정상 98.7 % 41.2 % 77.7 %", "web-3 응답 없음 · 마지막 14:03:20 KST - - -", "web-4 보고를 기다리는 중 - - -", "CPU 12.5 % 정상",
			},
		},
		{
			name: "selected", host: "web-2", change: func(*StatusData) {},
			want: []string{"응답 없는 호스트 1대: web-3", "CPU 98.7 % 정상", "(2초 전)"},
		},
		{
			name: "selected is down", host: "web-3", change: func(d *StatusData) { d.Hosts = d.Hosts[2:3] },
			want:   []string{"응답 없음. 마지막 수신 14:03:20 KST 마지막 수집 14:03:20 KST CPU - 응답 없음", "/data - 응답 없음", "eth0 - - 응답 없음", "CPU 수집 응답 없음"},
			absent: append([]string{"초 전"}, values...),
		},
		{
			name: "never reported", host: "web-4", change: func(d *StatusData) { d.Hosts[3].State = storage.StateDown },
			want: []string{"응답 없음. 보고를 받은 적 없음 호스트", "web-4 응답 없음 · 보고를 받은 적 없음"},
		},
		{
			name: "waiting", host: "web-4", change: func(*StatusData) {},
			want: []string{"보고를 기다리는 중 호스트", "CPU - 확인 중"},
		},
		{
			name: "clock is a little off", change: func(d *StatusData) { d.Hosts[1].Skew = -25 * time.Second },
			want: []string{"web-2 정상 · 시계가 25초 느림 98.7 %"},
		},
		{
			name: "clock is close enough", change: func(d *StatusData) { d.Hosts[1].Skew = 10 * time.Second },
			want: []string{"web-2 정상 98.7 %"},
		},
		{
			name: "clock is far off", change: func(d *StatusData) { d.Hosts[1].Skew = 170 * time.Second },
			want: []string{"web-2 정상 · 시계가 3분 빠름. 값을 저장하지 않습니다"},
		},
		{
			name: "name conflict", change: func(d *StatusData) { d.Hosts[1].Conflict = true },
			want: []string{"web-2 정상 · 다른 에이전트가 같은 이름을 씁니다"},
		},
		{
			name: "stale and failing hosts", change: func(d *StatusData) {
				d.Hosts[1].BatchAge = 181 * time.Second
				d.Hosts[2] = healthyHost("web-3", false)
				d.Hosts[2].Collectors[0].State = storage.StateDown
			},
			want: []string{"모든 수집 항목 정상", "web-2 수집 멈춤 - - -", "web-3 수집 실패 1건 - 41.2 %"},
		},
		{
			name: "own interval decides", host: "web-2", change: func(d *StatusData) { d.Hosts[1].BatchAge = 180 * time.Second },
			want: []string{"CPU 98.7 % 정상"},
		},
		{
			name: "alerts of every host", host: "web-2", change: func(d *StatusData) {
				d.Hosts[2] = healthyHost("web-3", false)
				d.Alerts = alertStatus()
				d.Alerts.Active = append(d.Alerts.Active, alert.Alert{Host: "web-3", Name: "호스트 응답 없음", Since: dashboardNow(), Recovering: true})
			},
			want: []string{
				"경고 3건: web-1 디스크 사용률 /data 외 2건", "경고: web-1 디스크 사용률 /data 77.7 % (기준 75 % 이상)",
				"경고(복구 확인 중): web-3 호스트 응답 없음 14:03:22 KST부터", "/data 77.7 % 정상",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := hostsStatus()
			tt.change(&data)
			res, body := serveRequest(t, dashboardHandler(t, data, &fakeStore{}), "GET", "/fragments/status?host="+tt.host)
			text := visibleText(body)
			for _, want := range tt.want {
				if !strings.Contains(text, want) {
					t.Errorf("status %d, %q is missing in %s", res.Code, want, text)
				}
			}
			for _, absent := range tt.absent {
				if strings.Contains(body, absent) {
					t.Errorf("%q must not appear in %s", absent, body)
				}
			}
		})
	}
}

func TestDashboardKeepsHost(t *testing.T) {
	store := pageStore()
	h := dashboardHandler(t, hostsStatus(), store)
	_, body := serveRequest(t, h, "GET", "/?host=web-2&range=24h")
	for _, want := range []string{
		`data-host="web-2"`, `data-interval="60"`, `data-saved="1768021382"`, `sse-connect="/events?host=web-2"`, `hx-get="/fragments/status?host=web-2"`,
		`<input type="hidden" name="host" value="web-2">`, `href="/?disk=%2F&amp;host=web-2&amp;net=eth0&amp;range=7d"`,
		`<a href="/?range=24h">web-1(이 서버)</a>`, `<a href="/?host=web-2&amp;range=24h" aria-current="page">web-2</a>`, `<a href="/?host=web-3&amp;range=24h">`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page does not contain %s", want)
		}
	}
	if store.host != "web-2" {
		t.Errorf("listed the series of %q", store.host)
	}
	_, body = serveRequest(t, h, "GET", "/")
	if !strings.Contains(body, `sse-connect="/events"`) || strings.Contains(body, `name="host"`) || !strings.Contains(body, `data-host="web-1"`) {
		t.Error("the page of this server carries a host parameter")
	}
	for path, want := range map[string]int{"/": 404, "/fragments/status": 404, "/events": 404} {
		if res, body := serveRequest(t, h, "GET", path+"?host=SECRET"); res.Code != want || strings.Contains(body, "SECRET") {
			t.Errorf("%s: status %d, body %s", path, res.Code, body)
		}
	}
	if res, _ := serveRequest(t, h, "GET", "/events?x=1"); res.Code != 400 {
		t.Errorf("unknown parameter: status %d", res.Code)
	}
}

func TestDashboardSingleHostHasNoTable(t *testing.T) {
	_, body := serveRequest(t, dashboardHandler(t, healthyStatus(), pageStore()), "GET", "/")
	if strings.Contains(body, `class="hosts"`) || strings.Contains(body, "이 서버") {
		t.Error("the host table is shown without other hosts")
	}
}

func TestDashboardLimitsAlerts(t *testing.T) {
	data := healthyStatus()
	for i := range 343 {
		data.Alerts.Active = append(data.Alerts.Active, alert.Alert{Host: "web-1", Name: "시험", Target: strconv.Itoa(i), Condition: "오류"})
	}
	_, body := serveRequest(t, dashboardHandler(t, data, &fakeStore{}), "GET", "/fragments/status")
	if n := strings.Count(body, "<li><strong>경고: 시험"); n != 50 || !strings.Contains(visibleText(body), "외 293건 CPU") || !strings.Contains(body, "외 342건") {
		t.Errorf("%d alerts shown: %s", n, visibleText(body))
	}
}
