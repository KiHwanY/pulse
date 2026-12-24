package web

import (
	"fmt"
	"html"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/KiHwanY/pulse/internal/alert"
	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/metric"
	"github.com/KiHwanY/pulse/internal/storage"
)

// dockerStatus는 컨테이너가 넷 있는 상태다. old는 예전부터 꺼져 있었다.
func dockerStatus() StatusData {
	data := healthyStatus()
	h := &data.Hosts[0]
	h.Collectors = append(h.Collectors, up(collector.ProbeDocker))
	h.Containers = metric.Containers{Stopped: 2, List: []metric.Container{
		{Name: "api", State: metric.ContainerRunning, Watched: true},
		{Name: "old", State: metric.ContainerExited, ExitCode: 1},
		{Name: "shop-db", State: metric.ContainerExited, ExitCode: 1, Watched: true},
		{Name: "web", State: metric.ContainerRunning, Health: metric.HealthHealthy, Watched: true},
	}}
	add := func(name string, cpu, used, percent float64) {
		h.Latest.Samples = append(h.Latest.Samples,
			storage.Sample{Metric: collector.MetricContainerCPU, Label: name, Value: cpu},
			storage.Sample{Metric: collector.MetricContainerMemUsed, Label: name, Value: used},
			storage.Sample{Metric: collector.MetricContainerMemPercent, Label: name, Value: percent})
	}
	add("api", 0.5, 64<<20, 12.5)
	add("web", 1.5, 128<<20, 25)
	return data
}

func fragment(t *testing.T, data StatusData) (body, text string) {
	t.Helper()
	res, body := serveRequest(t, dashboardHandler(t, data, &fakeStore{}), "GET", "/fragments/status")
	if res.Code != http.StatusOK || res.Header().Get("Content-Security-Policy") != "default-src 'self'" || strings.Contains(body, "style=") {
		t.Errorf("status %d, headers %v", res.Code, res.Header())
	}
	return body, visibleText(body)
}

func TestDashboardContainers(t *testing.T) {
	const table = "컨테이너 실행 2 · 이상 1 · 중지 3 이름 상태 CPU 호스트 전체 대비 메모리 shop-db 꺼짐(종료 코드 1) - - " +
		"api 실행 중 0.5 % 64.0 MiB / 512.0 MiB web 실행 중 1.5 % 128.0 MiB / 512.0 MiB CPU 수집"
	for name, tt := range map[string]struct {
		change  func(*StatusData)
		want    []string
		without []string
	}{
		"normal": {func(*StatusData) {}, []string{table, "Docker 수집 정상"}, []string{"상한("}},
		"docker is off": {func(d *StatusData) { *d = healthyStatus() }, []string{"Docker 수집 꺼짐", "모든 수집 항목 정상"},
			[]string{"호스트 전체 대비"}},
		"docker is down": {func(d *StatusData) {
			setProbe(d, collector.ProbeDocker, storage.StateDown, "permission")
			d.Hosts[0].Containers = metric.Containers{}
		}, []string{"Docker 수집 실패: 소켓을 읽을 권한이 없음 · 마지막 성공", "수집 실패 1건"}, []string{"호스트 전체 대비"}},
		"no containers": {func(d *StatusData) { d.Hosts[0].Containers = metric.Containers{} },
			[]string{"컨테이너 실행 0 · 이상 0 · 중지 0"}, []string{"호스트 전체 대비"}},
		"over the limit": {func(d *StatusData) { d.Hosts[0].Containers.Omitted = 10 },
			[]string{"상한(50개)을 넘어 10개는 수집하지 않습니다"}, nil},
		"stale values": {func(d *StatusData) { setAge(d, 40e9) }, []string{"api 실행 중 - -", "Docker 수집 갱신 안 됨"}, []string{"64.0 MiB"}},
		"states": {func(d *StatusData) {
			d.Hosts[0].Containers.List = []metric.Container{
				{Name: "aa", State: "running", Health: "starting"}, {Name: "bb", State: "paused"}, {Name: "cc", State: "restarting"},
				{Name: "dd", State: "running", Health: "unhealthy"}, {Name: "ee", State: "running", Looping: true},
			}
		}, []string{"실행 2 · 이상 2 · 중지 3", "dd 헬스체크 실패", "ee 재시작 반복", "aa 실행 중(헬스체크 확인 중)", "bb 일시 중지", "cc 재시작 중"}, nil},
		"threshold alert": {func(d *StatusData) {
			d.Alerts.Active = []alert.Alert{
				{Host: "web-1", Name: "컨테이너 메모리", Target: "web", Metric: collector.MetricContainerMemPercent, Label: "web", Condition: "20 % 이상", Since: dashboardNow()},
				{Host: "web-1", Name: "컨테이너 이상", Target: "shop-db", Label: "shop-db", Condition: "꺼짐(종료 코드 1)", Since: dashboardNow()},
				{Host: "other", Name: "x", Metric: collector.MetricContainerMemPercent, Label: "api", Since: dashboardNow()},
			}
		}, []string{"web 실행 중 · 경고 1.5 %", "경고: 컨테이너 메모리 web 25.0 % (기준 20 % 이상)", "경고: 컨테이너 이상 shop-db 꺼짐(종료 코드 1)", "api 실행 중 0.5 %"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			data := dockerStatus()
			tt.change(&data)
			_, text := fragment(t, data)
			for _, want := range tt.want {
				if !strings.Contains(text, want) {
					t.Errorf("missing %q in %s", want, text)
				}
			}
			for _, bad := range tt.without {
				if strings.Contains(text, bad) {
					t.Errorf("unexpected %q in %s", bad, text)
				}
			}
		})
	}
}

func TestDashboardContainersOnSilentHost(t *testing.T) {
	data := hostsStatus()
	h := &data.Hosts[1]
	h.State = storage.StateDown
	h.Collectors = append(h.Collectors, up(collector.ProbeDocker))
	h.Containers = dockerStatus().Hosts[0].Containers
	_, body := serveRequest(t, dashboardHandler(t, data, &fakeStore{}), "GET", "/fragments/status?host="+h.Name)
	if text := visibleText(body); strings.Contains(text, "shop-db") || !strings.Contains(text, "Docker 수집 응답 없음") {
		t.Errorf("old containers of a silent host are shown: %s", text)
	}
}

func TestDashboardContainerFragmentSize(t *testing.T) {
	data := dockerStatus()
	h := &data.Hosts[0]
	h.Containers.List = nil
	for i := range metric.MaxContainers {
		name := fmt.Sprintf("project-name-service-name-%02d", i)
		h.Containers.List = append(h.Containers.List, metric.Container{Name: name, State: metric.ContainerRunning, Watched: true})
		for _, m := range []string{collector.MetricContainerCPU, collector.MetricContainerMemUsed, collector.MetricContainerMemPercent} {
			h.Latest.Samples = append(h.Latest.Samples, storage.Sample{Metric: m, Label: name, Value: 12.5})
		}
	}
	body, _ := fragment(t, data)
	t.Logf("fragment with 50 containers is %d bytes", len(body))
	if len(body) > 25<<10 {
		t.Errorf("fragment is %d bytes", len(body))
	}
}

func containerStore() *fakeStore {
	s := pageStore()
	for _, k := range [][2]string{
		{collector.MetricContainerCPU, "api"}, {collector.MetricContainerMemUsed, "api"}, {collector.MetricContainerNetReceive, "api"},
		{collector.MetricContainerCPU, "web"}, {collector.MetricContainerMemUsed, "web"}, // 호스트 네트워크를 쓴다
		{collector.MetricContainerMemUsed, "gone"}, {collector.MetricContainerCPU, "no-memory"},
	} {
		s.series = append(s.series, storage.SeriesKey{Host: "web-1", Metric: k[0], Label: k[1]})
	}
	return s
}

func TestDashboardContainerCharts(t *testing.T) {
	for _, tt := range []struct {
		query, selected string
		charts          []string
	}{
		{"", "web", []string{"CPU", "메모리"}}, // 메모리를 가장 많이 쓴다
		{"?container=none", "web", []string{"CPU", "메모리"}},
		{"?container=api&range=7d", "api", []string{"CPU", "메모리", "네트워크"}},
		{"?container=gone", "gone", []string{"메모리"}},
		{"?container=no-memory", "no-memory", []string{"CPU"}},
	} {
		_, body := serveRequest(t, dashboardHandler(t, dockerStatus(), containerStore()), "GET", "/"+tt.query)
		if !strings.Contains(body, `<option value="`+tt.selected+`" selected>`) {
			t.Errorf("%q: %s is not selected", tt.query, tt.selected)
		}
		var charts []string
		for _, m := range regexp.MustCompile(`<figcaption>컨테이너 (\S+) ([^<(]*)`).FindAllStringSubmatch(body, -1) {
			if m[1] != tt.selected {
				t.Errorf("%q: chart of %s", tt.query, m[1])
			}
			charts = append(charts, strings.TrimSpace(m[2]))
		}
		if strings.Join(charts, ",") != strings.Join(tt.charts, ",") {
			t.Errorf("%q: charts = %q, want %q", tt.query, charts, tt.charts)
		}
		if strings.Contains(strings.Join(tt.charts, ","), "메모리") != strings.Contains(body, `data-unit="size"`) {
			t.Error("memory chart has no byte unit")
		}
		if want := html.EscapeString("/?container=" + tt.selected + "&disk=%2F&net=eth0&range=24h"); !strings.Contains(body, `href="`+want+`"`) {
			t.Errorf("%q: range links do not keep the container", tt.query)
		}
	}
	_, body := serveRequest(t, dashboardHandler(t, healthyStatus(), pageStore()), "GET", "/")
	if strings.Contains(body, `name="container"`) {
		t.Error("a host without containers offers the choice")
	}
}

// 다른 호스트로 갈 때는 고른 컨테이너를 비운다.
func TestDashboardHostLinksDropContainer(t *testing.T) {
	_, body := serveRequest(t, dashboardHandler(t, hostsStatus(), containerStore()), "GET", "/?container=api")
	nav := body[strings.Index(body, `<nav class="hosts"`):]
	if nav = nav[:strings.Index(nav, "</nav>")]; strings.Contains(nav, "container") || !strings.Contains(nav, "range=1h") {
		t.Errorf("host links = %s", nav)
	}
}

func TestAPIContainers(t *testing.T) {
	h := dashboardHandler(t, dockerStatus(), &fakeStore{})
	_, body := serveRequest(t, h, "GET", "/api/v1/containers")
	for _, want := range []string{
		`{"host":"web-1","enabled":true,"collector":{"name":"docker","state":"up"`,
		`"containers":[{"name":"api","state":"running","health":"","exit_code":0,"looping":false,"watched":true},`, `"stopped":2,"omitted":0}`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s in %s", want, body)
		}
	}
	if _, body := serveRequest(t, dashboardHandler(t, healthyStatus(), &fakeStore{}), "GET", "/api/v1/containers?host=web-1"); body != `{"host":"web-1","enabled":false}` {
		t.Errorf("docker is off: %s", body)
	}
	if res, body := serveRequest(t, h, "GET", "/api/v1/containers?host=SECRET"); res.Code != http.StatusNotFound || strings.Contains(body, "SECRET") {
		t.Errorf("unknown host: %d %s", res.Code, body)
	}
	if res, _ := serveRequest(t, h, "GET", "/api/v1/containers?x=1"); res.Code != http.StatusBadRequest {
		t.Errorf("unknown parameter: %d", res.Code)
	}
	if res, _ := serveRequest(t, h, "POST", "/api/v1/containers"); res.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", res.Code)
	}
}
