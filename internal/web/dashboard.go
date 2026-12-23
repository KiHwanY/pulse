package web

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/KiHwanY/pulse/internal/alert"
	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/storage"
)

const (
	noValue    = "-"
	diskPrefix = "disk:"
)

// metricView는 지표 하나의 표시 내용이다. 모든 상태는 State에 글자로 적는다.
type metricView struct {
	Name    string
	Value   string // 없으면 "-"
	Detail  string
	State   string
	Percent string // 막대 길이(0~100). 없으면 빈 문자열
}

// statusView는 자동으로 갱신되는 영역의 내용이다.
type statusView struct {
	Now, Saved string // Unix 초. app.js가 차트를 다시 읽을 때를 정한다
	Clock      string // 이 화면을 만든 시각
	Summary    string
	Age        string       // 마지막 수집 시각과 경과
	Alerts     []metricView // Name과 State만 쓴다
	Metrics    []metricView
	Disks      []metricView
	Networks   []metricView // Value는 수신, Detail은 송신
	Probes     []metricView // Name과 State만 쓴다
	Storage    string
	Rules      string // 알림 규칙
	Delivery   string // 텔레그램 발송
	Uptime     string
}

func (h *handler) statusView() statusView {
	return buildStatusView(h.Status(), h.Now(), h.startedAt, h.Location, h.Interval)
}

// statusBuilder는 상태 하나를 화면용으로 바꾸는 동안의 입력이다.
type statusBuilder struct {
	data   StatusData
	now    time.Time
	loc    *time.Location
	stale  bool
	probes map[string]collector.ProbeStatus
	values map[[2]string]float64 // 지표와 라벨별 최근 값
}

func buildStatusView(data StatusData, now, startedAt time.Time, loc *time.Location, interval time.Duration) statusView {
	b := statusBuilder{
		data: data, now: now, loc: loc,
		probes: map[string]collector.ProbeStatus{},
		values: map[[2]string]float64{},
	}
	for _, p := range data.Collectors {
		b.probes[p.Name] = p
	}
	for _, s := range data.Latest.Samples {
		b.values[[2]string{s.Metric, s.Label}] = s.Value
	}
	v := statusView{
		Now:    strconv.FormatInt(now.Unix(), 10),
		Saved:  "0",
		Clock:  b.clock(now),
		Uptime: now.Sub(startedAt).Truncate(time.Second).String(),
	}
	if at := data.Storage.LastSuccess; !at.IsZero() {
		v.Saved = strconv.FormatInt(at.Unix(), 10)
	}
	if at := data.Latest.At; !at.IsZero() {
		// 배치 시각은 주기에 맞춰 반올림하므로 조금 앞설 수 있다.
		age := now.Sub(at)
		b.stale = age > 3*interval || age < -interval
		v.Age = "마지막 수집 " + b.clock(at)
		if !b.stale {
			v.Age += fmt.Sprintf(" (%d초 전)", max(age, 0)/time.Second)
		}
	}

	v.Metrics = []metricView{
		b.percentView("CPU", "cpu", collector.MetricCPUUsage, ""),
		b.memoryView(),
		b.percentView("스왑", "swap", collector.MetricSwapPercent, ""),
	}
	v.Disks = b.diskViews()
	v.Networks = b.networkViews()
	v.Probes = []metricView{ // 경고로 바꾸기 전의 수집 상태다
		{Name: "CPU", State: v.Metrics[0].State},
		{Name: "메모리", State: v.Metrics[1].State},
		{Name: "스왑", State: v.Metrics[2].State},
		{Name: "네트워크", State: b.stateText("network", b.hasNetworkValue())},
		{Name: "디스크 목록", State: b.stateText("disk", true)},
	}
	for i, group := range []string{"cpu.", "mem.", "swap."} {
		b.markAlert(&v.Metrics[i], group, "")
	}
	for i := range v.Disks {
		b.markAlert(&v.Disks[i], "disk.", v.Disks[i].Name)
	}
	for i := range v.Networks {
		b.markAlert(&v.Networks[i], "net.", v.Networks[i].Name)
	}
	v.Alerts = b.alertViews()
	v.Rules = b.rulesText()
	v.Delivery = b.deliveryText()
	v.Storage = b.storageText()
	v.Summary = b.summary()
	return v
}

// clock은 시각을 표시한다. 오늘이 아니면 날짜를 붙인다.
func (b *statusBuilder) clock(t time.Time) string {
	t, today := t.In(b.loc), b.now.In(b.loc)
	if t.Format(time.DateOnly) == today.Format(time.DateOnly) {
		return t.Format("15:04:05 MST")
	}
	return t.Format("2006-01-02 15:04:05 MST")
}

// current는 지금 값으로 보여줘도 되는 값만 반환한다. 오래됐거나 항목이
// 정상이 아니면 지난 값이므로 숨긴다.
func (b *statusBuilder) current(probe, metric, label string) (float64, bool) {
	value, ok := b.values[[2]string{metric, label}]
	return value, ok && !b.stale && b.probes[probe].State == storage.StateUp
}

// stateText는 항목의 상태를 글자로 적는다. hasValue는 최근 배치에 값이
// 있는지다.
func (b *statusBuilder) stateText(probe string, hasValue bool) string {
	p := b.probes[probe]
	switch {
	case p.State == storage.StateDown:
		text := "실패: 읽기 오류"
		switch p.Reason {
		case "timeout":
			text = "실패: 시간 초과"
		case "stuck":
			text = "실패: 응답 없음(이전 호출이 끝나지 않음)"
		}
		if !p.LastSuccess.IsZero() {
			text += " · 마지막 성공 " + b.clock(p.LastSuccess)
		}
		return text
	case p.State != storage.StateUp && strings.HasPrefix(probe, diskPrefix):
		return "확인 불가"
	case p.State != storage.StateUp:
		return "수집 중"
	case b.stale:
		return "갱신 안 됨"
	case hasValue:
		return "정상"
	case probe == "swap" && !b.data.Latest.At.IsZero():
		return "사용 안 함"
	default:
		return "수집 중"
	}
}

func (b *statusBuilder) percentView(name, probe, metric, label string) metricView {
	_, has := b.values[[2]string{metric, label}]
	v := metricView{Name: name, Value: noValue, State: b.stateText(probe, has)}
	if percent, ok := b.current(probe, metric, label); ok {
		v.Value = collector.FormatPercent(percent)
		v.Percent = strconv.FormatFloat(min(max(percent, 0), 100), 'f', 1, 64)
	}
	return v
}

func (b *statusBuilder) usage(probe, used, total, label string) string {
	u, ok1 := b.current(probe, used, label)
	t, ok2 := b.current(probe, total, label)
	if !ok1 || !ok2 {
		return ""
	}
	return collector.FormatBytes(u) + " / " + collector.FormatBytes(t)
}

func (b *statusBuilder) memoryView() metricView {
	v := b.percentView("메모리", "memory", collector.MetricMemPercent, "")
	v.Detail = b.usage("memory", collector.MetricMemUsed, collector.MetricMemTotal, "")
	return v
}

// diskViews는 사용률이 높은 순서다. 값이 없는 디스크는 뒤에 둔다.
func (b *statusBuilder) diskViews() []metricView {
	type disk struct {
		view    metricView
		percent float64
	}
	var disks []disk
	for _, p := range b.data.Collectors {
		path, ok := strings.CutPrefix(p.Name, diskPrefix)
		if !ok {
			continue
		}
		d := disk{b.percentView(path, p.Name, collector.MetricDiskPercent, path), -1}
		d.view.Detail = b.usage(p.Name, collector.MetricDiskUsed, collector.MetricDiskTotal, path)
		if percent, ok := b.current(p.Name, collector.MetricDiskPercent, path); ok {
			d.percent = percent
		}
		disks = append(disks, d)
	}
	slices.SortStableFunc(disks, func(x, y disk) int { return cmp.Compare(y.percent, x.percent) })
	views := make([]metricView, 0, len(disks))
	for _, d := range disks {
		views = append(views, d.view)
	}
	return views
}

func (b *statusBuilder) hasNetworkValue() bool {
	return slices.ContainsFunc(b.data.Latest.Samples, func(s storage.Sample) bool { return s.Metric == collector.MetricNetReceive })
}

func (b *statusBuilder) networkViews() []metricView {
	var views []metricView
	for _, s := range b.data.Latest.Samples {
		if s.Metric != collector.MetricNetReceive {
			continue
		}
		v := metricView{Name: s.Label, Value: noValue, Detail: noValue, State: b.stateText("network", true)}
		if rx, ok := b.current("network", collector.MetricNetReceive, s.Label); ok {
			v.Value = collector.FormatBytes(rx) + "/s"
		}
		if tx, ok := b.current("network", collector.MetricNetTransmit, s.Label); ok {
			v.Detail = collector.FormatBytes(tx) + "/s"
		}
		views = append(views, v)
	}
	return views
}

// markAlert는 값이 정상으로 수집되는 칸에 경고를 표시한다. 수집이 실패한 칸은
// 그 이유를 그대로 둔다.
func (b *statusBuilder) markAlert(v *metricView, metricPrefix, label string) {
	for _, a := range b.data.Alerts.Active {
		if !strings.HasPrefix(a.Metric, metricPrefix) || a.Label != label {
			continue
		}
		switch {
		case v.State == "정상" && a.Recovering:
			v.State = "경고(복구 확인 중)"
		case v.State == "정상", v.State == "경고(복구 확인 중)" && !a.Recovering:
			v.State = "경고"
		}
	}
}

func alertName(a alert.Alert) string {
	if a.Target == "" {
		return a.Name
	}
	return a.Name + " " + a.Target
}

// alertViews는 진행 중인 경고다. 값은 화면의 다른 곳과 같은 배치에서 읽는다.
func (b *statusBuilder) alertViews() []metricView {
	views := make([]metricView, 0, len(b.data.Alerts.Active))
	for _, a := range b.data.Alerts.Active {
		parts := []string{a.Condition}
		if a.Metric != "" {
			current := "현재 값 없음"
			if value, ok := b.values[[2]string{a.Metric, a.Label}]; ok && !b.stale {
				current = collector.FormatValue(a.Metric, value)
			}
			parts[0] = current + " (기준 " + a.Condition + ")"
		}
		parts = append(parts, b.clock(a.Since)+"부터")
		title := "경고: "
		if a.Recovering {
			title = "경고(복구 확인 중): "
		}
		views = append(views, metricView{Name: title + alertName(a), State: strings.Join(parts, " · ")})
	}
	return views
}

func (b *statusBuilder) rulesText() string {
	names := "없음"
	if len(b.data.Alerts.NoValue) > 0 {
		names = strings.Join(b.data.Alerts.NoValue, ", ")
	}
	return fmt.Sprintf("%d개 · 값이 없는 규칙: %s", b.data.Alerts.Rules, names)
}

func (b *statusBuilder) deliveryText() string {
	d := b.data.Alerts.Delivery
	switch d.State {
	case alert.DeliveryUp:
		return "정상 · 마지막 발송 " + b.clock(d.LastSuccess)
	case alert.DeliveryDown:
		return fmt.Sprintf("발송 실패: %s · 대기 %d건 · 버림 %d건", deliveryReason(d.Reason), d.Queued, d.Dropped)
	case alert.DeliveryUnknown:
		return "발송 대기: 아직 보낸 알림이 없습니다"
	default:
		return "꺼짐: " + d.Reason + "가 없습니다"
	}
}

func deliveryReason(reason string) string {
	switch reason {
	case alert.ReasonAuth:
		return "토큰을 확인하세요"
	case alert.ReasonChat:
		return "대화 ID와 봇의 권한을 확인하세요"
	case alert.ReasonChatMoved:
		return "그룹의 ID가 바뀌었습니다. 다시 확인해 설정하세요"
	case alert.ReasonRateLimited:
		return "전송 제한. 잠시 뒤 다시 보냅니다"
	case alert.ReasonServer:
		return "텔레그램 서버 오류"
	case alert.ReasonBadResponse:
		return "예상하지 못한 응답"
	default:
		return "텔레그램에 연결할 수 없습니다(" + reason + ")"
	}
}

func (b *statusBuilder) storageText() string {
	s := b.data.Storage
	if b.data.Storage.Delayed() {
		return fmt.Sprintf("저장 지연: 대기 %d건. 차트에는 저장된 값만 나옵니다", s.Queued)
	}
	switch s.State {
	case storage.StateDown:
		reason := "오류"
		if s.Reason == "disk_full" {
			reason = "디스크 가득 참"
		}
		return fmt.Sprintf("저장 실패: %s · 대기 %d건 · 버림 %d건. 차트에는 저장된 값만 나옵니다", reason, s.Queued, s.Dropped)
	case storage.StateUp:
		return "정상 · " + collector.FormatBytes(float64(s.Stats.FileBytes))
	default:
		return "첫 저장 대기 중"
	}
}

// summary는 가장 중요한 상태 하나만 적는다. 경과 시간처럼 계속 바뀌는 값은
// 넣지 않는다. 화면 낭독기가 바뀔 때마다 읽기 때문이다.
func (b *statusBuilder) summary() string {
	failed, collecting := 0, b.data.Storage.State == storage.StateUnknown || len(b.data.Collectors) == 0
	for _, p := range b.data.Collectors {
		switch p.State {
		case storage.StateDown:
			failed++
		case storage.StateUp:
		default:
			collecting = true
		}
	}
	_, hasCPU := b.values[[2]string{collector.MetricCPUUsage, ""}]
	switch {
	case b.stale:
		return "수집이 멈췄습니다. 마지막 수집 " + b.clock(b.data.Latest.At)
	case len(b.data.Alerts.Active) > 0:
		first := b.data.Alerts.Active[0]
		text := fmt.Sprintf("경고 %d건: %s", len(b.data.Alerts.Active), alertName(first))
		if more := len(b.data.Alerts.Active) - 1; more > 0 {
			text += fmt.Sprintf(" 외 %d건", more)
		}
		return text
	case b.data.Storage.State == storage.StateDown:
		return "저장에 실패하고 있습니다"
	case b.data.Storage.Delayed():
		return "저장이 늦어지고 있습니다"
	case failed > 0:
		return fmt.Sprintf("수집 실패 %d건", failed)
	case b.data.Alerts.Delivery.State == alert.DeliveryDown:
		return "알림을 보내지 못하고 있습니다"
	case collecting || !hasCPU || !b.hasNetworkValue():
		return "수집 중"
	default:
		return "모든 수집 항목 정상"
	}
}

// pageView는 화면 전체의 내용이다.
type pageView struct {
	Host, Timezone    string
	Interval, Seconds string // 수집 주기와 차트 기간(초)
	Range             string
	Ranges            []rangeLink
	Disks, Networks   []choice
	Charts            []chartView
	Status            statusView
}

type rangeLink struct {
	Label, URL string
	Current    bool
}

type choice struct {
	Value    string
	Selected bool
}

type chartView struct {
	Title  string
	Unit   string
	Series string // chartSeries의 JSON
}

// chartSeries는 app.js가 조회해 그릴 선 하나다.
type chartSeries struct {
	Name   string `json:"name"`
	Metric string `json:"metric"`
	Label  string `json:"label"`
	Dash   bool   `json:"dash"`
	Peak   bool   `json:"peak"` // 긴 구간에서는 최대값도 그린다
}

type pageParams struct{ span, disk, net string }

func rangeSeconds(name string) (int64, bool) {
	switch name {
	case "1h":
		return 3600, true
	case "24h":
		return 24 * 3600, true
	case "7d":
		return 7 * 24 * 3600, true
	default:
		return 0, false
	}
}

func parsePage(rawQuery string) (pageParams, error) {
	params, err := parseParams(rawQuery, "range", "disk", "net")
	if err != nil {
		return pageParams{}, err
	}
	p := pageParams{span: "1h", disk: params["disk"], net: params["net"]}
	if span, given := params["range"]; given {
		p.span = span
	}
	if _, ok := rangeSeconds(p.span); !ok {
		return pageParams{}, paramError{"range", "must be 1h, 24h or 7d"}
	}
	return p, nil
}

func (h *handler) index(w http.ResponseWriter, r *http.Request) {
	params, err := parsePage(r.URL.RawQuery)
	if err != nil {
		http.Error(w, "invalid parameter: "+err.Error(), http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), queryTimeout)
	defer cancel()
	keys, err := h.Store.Series(ctx, h.Host)
	if err != nil { // 선택지가 없어도 현재 값은 볼 수 있어야 한다
		h.Logger.ErrorContext(r.Context(), "list series for the page", slog.Any("error", err))
	}
	page, err := h.pageView(params, keys)
	if err != nil {
		h.Logger.ErrorContext(r.Context(), "build page", slog.Any("error", err))
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	h.render(w, r, indexPage(page)) //nolint:contextcheck // templ 컴포넌트는 ctx를 Render에서 받는다
}

func (h *handler) pageView(params pageParams, keys []storage.SeriesKey) (pageView, error) {
	var disks, nets []string
	memory := []chartSeries{{Name: "메모리", Metric: collector.MetricMemPercent}}
	for _, k := range keys {
		switch k.Metric {
		case collector.MetricSwapPercent: // 스왑이 없는 서버에서 없는 지표를 계속 조회하지 않는다
			memory = append(memory, chartSeries{Name: "스왑", Metric: k.Metric, Dash: true})
		case collector.MetricDiskPercent:
			disks = append(disks, k.Label)
		case collector.MetricNetReceive:
			nets = append(nets, k.Label)
		}
	}
	disk := pick(disks, params.disk, "/")
	net := pick(nets, params.net, busiestInterface(h.Status().Latest))

	seconds, _ := rangeSeconds(params.span)
	page := pageView{
		Host:     h.Host,
		Timezone: h.Location.String(),
		Interval: strconv.FormatInt(int64(h.Interval/time.Second), 10),
		Seconds:  strconv.FormatInt(seconds, 10),
		Range:    params.span,
		Disks:    choices(disks, disk),
		Networks: choices(nets, net),
		Status:   h.statusView(),
	}
	for _, l := range []rangeLink{{Label: "1시간", URL: "1h"}, {Label: "24시간", URL: "24h"}, {Label: "7일", URL: "7d"}} {
		q := url.Values{"range": {l.URL}}
		if disk != "" {
			q.Set("disk", disk)
		}
		if net != "" {
			q.Set("net", net)
		}
		page.Ranges = append(page.Ranges, rangeLink{l.Label, "/?" + q.Encode(), l.URL == params.span})
	}

	type chart struct {
		title, unit string
		series      []chartSeries
	}
	charts := []chart{
		{"CPU", "percent", []chartSeries{{Name: "사용률", Metric: collector.MetricCPUUsage, Peak: true}}},
		{"메모리·스왑", "percent", memory},
	}
	if disk != "" {
		charts = append(charts, chart{"디스크 " + disk, "percent", []chartSeries{{Name: "사용률", Metric: collector.MetricDiskPercent, Label: disk}}})
	}
	if net != "" {
		charts = append(charts, chart{"네트워크 " + net, "bytes", []chartSeries{
			{Name: "수신", Metric: collector.MetricNetReceive, Label: net},
			{Name: "송신", Metric: collector.MetricNetTransmit, Label: net, Dash: true},
		}})
	}
	for _, c := range charts {
		series, err := json.Marshal(c.series)
		if err != nil {
			return pageView{}, fmt.Errorf("encode chart series: %w", err)
		}
		page.Charts = append(page.Charts, chartView{c.title, c.unit, string(series)})
	}
	return page, nil
}

// pick은 요청한 값, 기본값, 첫 번째 순서로 목록에 있는 것을 고른다.
func pick(list []string, wanted, fallback string) string {
	switch {
	case slices.Contains(list, wanted):
		return wanted
	case slices.Contains(list, fallback):
		return fallback
	case len(list) > 0:
		return list[0]
	default:
		return ""
	}
}

func choices(list []string, selected string) []choice {
	out := make([]choice, 0, len(list))
	for _, value := range list {
		out = append(out, choice{value, value == selected})
	}
	return out
}

// busiestInterface는 최근 송수신량이 가장 많은 인터페이스다.
func busiestInterface(b storage.Batch) string {
	total := map[string]float64{}
	best := ""
	for _, s := range b.Samples {
		if s.Metric != collector.MetricNetReceive && s.Metric != collector.MetricNetTransmit {
			continue
		}
		total[s.Label] += s.Value
	}
	for name, value := range total {
		if best == "" || value > total[best] || value == total[best] && name < best {
			best = name
		}
	}
	return best
}
