package web

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"

	"github.com/KiHwanY/pulse/internal/alert"
	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/metric"
	"github.com/KiHwanY/pulse/internal/storage"
)

// containersView는 컨테이너 표다. 값은 자주 바뀌므로 사용량순으로 정렬하지
// 않는다.
type containersView struct {
	Shown   bool // Docker를 읽고 있을 때만 그린다
	Summary string
	Rows    []containerView
	Omitted string // 상한 때문에 뺐으면 그 설명
}

type containerView struct{ Name, State, CPU, Memory, Limit string }

func (b *statusBuilder) containersView() containersView {
	docker, on := b.host.Docker()
	if !on || docker.State != storage.StateUp || !b.online() {
		return containersView{}
	}
	list := b.host.Containers
	v := containersView{Shown: true}
	running, problems, stopped := 0, 0, list.Stopped
	var normal []containerView
	for _, c := range list.List {
		problem := alert.ContainerProblem(c)
		row := containerView{Name: c.Name, State: cmp.Or(problem, containerState(c)) + b.containerAlert(c.Name), CPU: noValue, Memory: noValue}
		if cpu, ok := b.current(collector.ProbeDocker, collector.MetricContainerCPU, c.Name); ok {
			row.CPU = collector.FormatPercent(cpu)
		}
		if used, ok := b.current(collector.ProbeDocker, collector.MetricContainerMemUsed, c.Name); ok {
			row.Memory = collector.FormatBytes(used)
			if percent, ok := b.current(collector.ProbeDocker, collector.MetricContainerMemPercent, c.Name); ok && percent > 0 {
				row.Limit = " / " + collector.FormatBytes(used/percent*100)
			}
		}
		switch {
		case problem != "":
			problems++
			v.Rows = append(v.Rows, row)
		case c.State == metric.ContainerExited: // 예전부터 꺼져 있던 것은 수만 센다
			stopped++
		case c.State == metric.ContainerPaused, c.State == metric.ContainerDead:
			stopped++
			normal = append(normal, row)
		default:
			running++
			normal = append(normal, row)
		}
	}
	v.Rows = append(v.Rows, normal...)
	v.Summary = fmt.Sprintf("실행 %d · 이상 %d · 중지 %d", running, problems, stopped)
	if list.Omitted > 0 {
		v.Omitted = fmt.Sprintf("상한(%d개)을 넘어 %d개는 수집하지 않습니다", metric.MaxContainers, list.Omitted)
	}
	return v
}

func containerState(c metric.Container) string {
	switch {
	case c.State == metric.ContainerRestarting:
		return "재시작 중"
	case c.State == metric.ContainerPaused:
		return "일시 중지"
	case c.State == metric.ContainerRunning && c.Health == metric.HealthStarting:
		return "실행 중(헬스체크 확인 중)"
	case c.State == metric.ContainerRunning:
		return "실행 중"
	default:
		return "중지"
	}
}

// containerAlert는 임계값 규칙의 경고를 상태 뒤에 붙인다. 컨테이너 이상은 상태에
// 이미 원인이 있다.
func (b *statusBuilder) containerAlert(name string) string {
	text := ""
	for _, a := range b.data.Alerts.Active {
		if a.Host != b.host.Name || a.Label != name || !metric.IsContainer(a.Metric) {
			continue
		}
		if !a.Recovering {
			return " · 경고"
		}
		text = " · 경고(복구 확인 중)"
	}
	return text
}

func (b *statusBuilder) dockerText() string {
	if _, on := b.host.Docker(); !on && b.online() {
		return "꺼짐"
	}
	return b.stateText(collector.ProbeDocker, true)
}

// containerCharts는 고른 컨테이너의 차트다. 저장된 적이 없는 지표는 뺀다. 호스트
// 네트워크를 쓰거나 cgroup의 일부를 읽을 수 없는 컨테이너가 있다.
func containerCharts(name string, keys []storage.SeriesKey) []chart {
	if name == "" {
		return nil
	}
	saved := func(metricName string) bool {
		return slices.ContainsFunc(keys, func(k storage.SeriesKey) bool { return k.Metric == metricName && k.Label == name })
	}
	var out []chart
	if saved(collector.MetricContainerCPU) {
		out = append(out, chart{"컨테이너 " + name + " CPU(호스트 전체 대비)", "percent", []chartSeries{{Name: "사용률", Metric: collector.MetricContainerCPU, Label: name, Peak: true}}})
	}
	if saved(collector.MetricContainerMemUsed) {
		out = append(out, chart{"컨테이너 " + name + " 메모리", "size", []chartSeries{{Name: "사용량", Metric: collector.MetricContainerMemUsed, Label: name}}})
	}
	if saved(collector.MetricContainerNetReceive) {
		out = append(out, chart{"컨테이너 " + name + " 네트워크", "bytes", []chartSeries{
			{Name: "수신", Metric: collector.MetricContainerNetReceive, Label: name},
			{Name: "송신", Metric: collector.MetricContainerNetTransmit, Label: name, Dash: true},
		}})
	}
	return out
}

// largestContainer는 최근에 메모리를 가장 많이 쓴 컨테이너다.
func largestContainer(b storage.Batch) string {
	best, most := "", 0.0
	for _, s := range b.Samples {
		if s.Metric == collector.MetricContainerMemUsed && (s.Value > most || s.Value == most && s.Label < best) {
			best, most = s.Label, s.Value
		}
	}
	return best
}

type containersResponse struct {
	Host      string         `json:"host"`
	Enabled   bool           `json:"enabled"`
	Collector *collectorItem `json:"collector,omitempty"`
	*metric.Containers
}

func (h *handler) apiContainers(w http.ResponseWriter, r *http.Request) {
	data := h.Status()
	name, err := parseHost(r.URL.RawQuery, data)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	host, err := data.host(name)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := containersResponse{Host: host.Name}
	if docker, on := host.Docker(); on {
		item, list := newCollectorItem(docker), host.Containers
		list.List = append([]metric.Container{}, list.List...) // null 대신 []로 보낸다
		out.Enabled, out.Collector, out.Containers = true, &item, &list
	}
	h.writeJSON(w, r, http.StatusOK, out)
}
