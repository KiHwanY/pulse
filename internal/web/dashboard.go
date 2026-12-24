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
	"github.com/KiHwanY/pulse/internal/hosts"
	"github.com/KiHwanY/pulse/internal/metric"
	"github.com/KiHwanY/pulse/internal/storage"
)

const (
	noValue    = "-"
	diskPrefix = "disk:"

	maxAlertsShown = 50
	skewShown      = 10 * time.Second // 시계가 이보다 다르면 표시한다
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
	Interval   string // 보고 있는 호스트의 수집 주기(초). 첫 보고 뒤에 바뀔 수 있다
	Clock      string // 이 화면을 만든 시각
	Summary    string
	Age        string       // 마지막 수집 시각과 경과
	Alerts     []metricView // Name과 State만 쓴다
	MoreAlerts int          // 상한을 넘어 줄인 경고 수
	Hosts      []hostView   // 다른 호스트를 받지 않으면 비어 있다
	Metrics    []metricView
	Disks      []metricView
	Networks   []metricView // Value는 수신, Detail은 송신
	Containers containersView
	Probes     []metricView // Name과 State만 쓴다
	Storage    string
	Rules      string // 알림 규칙
	Delivery   string // 텔레그램 발송
	Uptime     string
}

// hostView는 호스트 표의 한 줄이다.
type hostView struct{ Name, State, CPU, Memory, Disk string }

func (h *handler) statusView(data StatusData, name string) statusView {
	return buildStatusView(data, name, h.Now(), h.startedAt, h.Location)
}

// statusBuilder는 호스트 하나의 상태를 화면용으로 바꾸는 동안의 입력이다.
type statusBuilder struct {
	data   StatusData
	host   hosts.Status
	now    time.Time
	loc    *time.Location
	stale  bool
	probes map[string]collector.ProbeStatus
	values map[[2]string]float64 // 지표와 라벨별 최근 값
}

func newStatusBuilder(data StatusData, host hosts.Status, now time.Time, loc *time.Location) *statusBuilder {
	b := &statusBuilder{
		data: data, host: host, now: now, loc: loc,
		// 받은 시각으로 판단하므로 호스트의 시계가 달라도 오래된 값이 되지 않는다.
		stale:  !host.Latest.At.IsZero() && host.BatchAge > 3*host.Interval,
		probes: map[string]collector.ProbeStatus{},
		values: map[[2]string]float64{},
	}
	for _, p := range host.Collectors {
		b.probes[p.Name] = p
	}
	for _, s := range host.Latest.Samples {
		b.values[[2]string{s.Metric, s.Label}] = s.Value
	}
	return b
}

// buildStatusView의 name은 목록에 있는 이름이어야 한다.
func buildStatusView(data StatusData, name string, now, startedAt time.Time, loc *time.Location) statusView {
	builders := make(map[string]*statusBuilder, len(data.Hosts))
	for _, h := range data.Hosts {
		builders[h.Name] = newStatusBuilder(data, h, now, loc)
	}
	b := builders[name]
	v := statusView{
		Now:      strconv.FormatInt(now.Unix(), 10),
		Saved:    "0",
		Interval: strconv.FormatInt(int64(b.host.Interval/time.Second), 10),
		Clock:    b.clock(now),
		Uptime:   now.Sub(startedAt).Truncate(time.Second).String(),
	}
	if at := data.SavedAt[name]; !at.IsZero() {
		v.Saved = strconv.FormatInt(at.Unix(), 10)
	}
	if at := b.host.Latest.At; !at.IsZero() {
		v.Age = "마지막 수집 " + b.clock(at)
		if !b.stale && b.online() {
			v.Age += fmt.Sprintf(" (%d초 전)", b.host.BatchAge/time.Second)
		}
	}
	if b.multiple() {
		for _, h := range data.Hosts {
			v.Hosts = append(v.Hosts, builders[h.Name].hostView())
		}
	}

	v.Metrics = []metricView{
		b.percentView("CPU", "cpu", collector.MetricCPUUsage, ""),
		b.memoryView(),
		b.percentView("스왑", "swap", collector.MetricSwapPercent, ""),
	}
	v.Disks = b.diskViews()
	v.Networks = b.networkViews()
	v.Containers = b.containersView()
	v.Probes = []metricView{ // 경고로 바꾸기 전의 수집 상태다
		{Name: "CPU", State: v.Metrics[0].State},
		{Name: "메모리", State: v.Metrics[1].State},
		{Name: "스왑", State: v.Metrics[2].State},
		{Name: "네트워크", State: b.stateText("network", b.hasNetworkValue())},
		{Name: "디스크 목록", State: b.stateText("disk", true)},
		{Name: "Docker", State: b.dockerText()},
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
	v.Alerts, v.MoreAlerts = alertViews(data, builders)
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

// multiple은 다른 호스트를 받는지 알려준다.
func (b *statusBuilder) multiple() bool { return len(b.data.Hosts) > 1 }

func (b *statusBuilder) online() bool { return b.host.State == storage.StateUp }

func (b *statusBuilder) hostView() hostView {
	disk := noValue
	if disks := b.diskViews(); len(disks) > 0 {
		disk = disks[0].Value // 사용률이 높은 순서다
	}
	return hostView{
		Name:   b.host.Name,
		State:  b.hostState(),
		CPU:    b.percentView("", "cpu", collector.MetricCPUUsage, "").Value,
		Memory: b.percentView("", "memory", collector.MetricMemPercent, "").Value,
		Disk:   disk,
	}
}

func (b *statusBuilder) hostState() string {
	var parts []string
	failed, _ := b.countProbes()
	switch {
	case b.host.State == storage.StateDown && b.host.LastSeen.IsZero():
		parts = []string{"응답 없음", "보고를 받은 적 없음"}
	case b.host.State == storage.StateDown:
		parts = []string{"응답 없음", "마지막 " + b.clock(b.host.LastSeen)}
	case !b.online():
		parts = []string{"보고를 기다리는 중"}
	case b.stale:
		parts = []string{"수집 멈춤"}
	case failed > 0:
		parts = []string{fmt.Sprintf("수집 실패 %d건", failed)}
	default:
		parts = []string{"정상"}
	}
	if skew := b.host.Skew; b.online() && skew.Abs() > skewShown {
		parts = append(parts, skewText(skew, b.host.Rejecting()))
	}
	if b.host.Conflict {
		parts = append(parts, "다른 에이전트가 같은 이름을 씁니다")
	}
	return strings.Join(parts, " · ")
}

func skewText(skew time.Duration, rejecting bool) string {
	direction := "빠름"
	if skew < 0 {
		direction = "느림"
	}
	if rejecting {
		return fmt.Sprintf("시계가 %d분 %s. 값을 저장하지 않습니다", skew.Abs().Round(time.Minute)/time.Minute, direction)
	}
	return fmt.Sprintf("시계가 %d초 %s", skew.Abs().Round(time.Second)/time.Second, direction)
}

// countProbes는 실패한 수집 항목 수와, 아직 확인하지 못한 항목이 있는지
// 알려준다.
func (b *statusBuilder) countProbes() (failed int, waiting bool) {
	for _, p := range b.host.Collectors {
		switch p.State {
		case storage.StateDown:
			failed++
		case storage.StateUp:
		default:
			waiting = true
		}
	}
	return failed, waiting || len(b.host.Collectors) == 0
}

// current는 지금 값으로 보여줘도 되는 값만 반환한다. 오래됐거나 항목이
// 정상이 아니면 지난 값이므로 숨긴다.
func (b *statusBuilder) current(probe, metric, label string) (float64, bool) {
	value, ok := b.values[[2]string{metric, label}]
	return value, ok && !b.stale && b.online() && b.probes[probe].State == storage.StateUp
}

// stateText는 항목의 상태를 글자로 적는다. hasValue는 최근 배치에 값이
// 있는지다.
func (b *statusBuilder) stateText(probe string, hasValue bool) string {
	p := b.probes[probe]
	switch {
	case b.host.State == storage.StateDown:
		return "응답 없음"
	case !b.online():
		return "확인 중"
	case p.State == storage.StateDown:
		text := "실패: " + alert.ProbeCause(p.Reason)
		if p.Reason == "stuck" {
			text += "(이전 호출이 끝나지 않음)"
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
	case probe == "swap" && !b.host.Latest.At.IsZero():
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
	for _, p := range b.host.Collectors {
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
	return slices.ContainsFunc(b.host.Latest.Samples, func(s storage.Sample) bool { return s.Metric == collector.MetricNetReceive })
}

func (b *statusBuilder) networkViews() []metricView {
	var views []metricView
	for _, s := range b.host.Latest.Samples {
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
		if a.Host != b.host.Name || !strings.HasPrefix(a.Metric, metricPrefix) || a.Label != label {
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

// alertName은 다른 호스트를 받을 때만 호스트 이름을 붙인다.
func alertName(a alert.Alert, multiple bool) string {
	name := a.Name
	if multiple {
		name = a.Host + " " + name
	}
	if a.Target != "" {
		name += " " + a.Target
	}
	return name
}

// alertViews는 모든 호스트의 진행 중인 경고다. 값은 화면의 다른 곳과 같은
// 배치에서 읽는다. more는 상한을 넘어 줄인 수다.
func alertViews(data StatusData, builders map[string]*statusBuilder) (views []metricView, more int) {
	active := data.Alerts.Active
	if len(active) > maxAlertsShown {
		active, more = active[:maxAlertsShown], len(active)-maxAlertsShown
	}
	for _, a := range active {
		b := builders[a.Host]
		if b == nil {
			continue
		}
		var parts []string
		switch {
		case a.Metric != "":
			current := "현재 값 없음"
			if value, ok := b.values[[2]string{a.Metric, a.Label}]; ok && !b.stale && b.online() {
				current = collector.FormatValue(a.Metric, value)
			}
			parts = append(parts, current+" (기준 "+a.Condition+")")
		case a.Condition != "":
			parts = append(parts, a.Condition)
		}
		parts = append(parts, b.clock(a.Since)+"부터")
		title := "경고: "
		if a.Recovering {
			title = "경고(복구 확인 중): "
		}
		views = append(views, metricView{Name: title + alertName(a, b.multiple()), State: strings.Join(parts, " · ")})
	}
	return views, more
}

func (b *statusBuilder) rulesText() string {
	rules, names := b.data.Alerts.Rules[b.host.Name], "없음"
	if len(rules.NoValue) > 0 {
		names = strings.Join(rules.NoValue, ", ")
	}
	return fmt.Sprintf("%d개 · 값이 없는 규칙: %s", rules.Count, names)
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
	if b.data.Storage.Delayed {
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
	failed, waiting := b.countProbes()
	collecting := waiting || b.data.Storage.State == storage.StateUnknown
	var silent []string
	for _, h := range b.data.Hosts {
		if h.State == storage.StateDown {
			silent = append(silent, h.Name)
		}
	}
	_, hasCPU := b.values[[2]string{collector.MetricCPUUsage, ""}]
	switch {
	case b.host.State == storage.StateDown && b.host.LastSeen.IsZero():
		return "응답 없음. 보고를 받은 적 없음"
	case b.host.State == storage.StateDown:
		return "응답 없음. 마지막 수신 " + b.clock(b.host.LastSeen)
	case !b.online():
		return "보고를 기다리는 중"
	case b.stale:
		return "수집이 멈췄습니다. 마지막 수집 " + b.clock(b.host.Latest.At)
	case len(silent) > 0:
		return fmt.Sprintf("응답 없는 호스트 %d대: %s", len(silent), strings.Join(silent, ", "))
	case len(b.data.Alerts.Active) > 0:
		first := b.data.Alerts.Active[0]
		text := fmt.Sprintf("경고 %d건: %s", len(b.data.Alerts.Active), alertName(first, b.multiple()))
		if more := len(b.data.Alerts.Active) - 1; more > 0 {
			text += fmt.Sprintf(" 외 %d건", more)
		}
		return text
	case b.data.Storage.State == storage.StateDown:
		return "저장에 실패하고 있습니다"
	case b.data.Storage.Delayed:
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
	Host, Timezone  string
	HostParam       string // 이 서버면 비어 있다. 폼과 링크가 유지할 값
	StatusURL       string
	EventsURL       string
	Hosts           []rangeLink // 다른 호스트를 받지 않으면 비어 있다
	Seconds         string      // 차트 기간(초)
	Range           string
	Ranges          []rangeLink
	Disks, Networks []choice
	Containers      []choice
	Charts          []chartView
	Status          statusView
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

type pageParams struct{ span, disk, net, container, host string }

// chart는 차트 하나다. unit은 percent, bytes(초당), size(바이트)다.
type chart struct {
	title, unit string
	series      []chartSeries
}

type pageRange struct {
	name, label string
	period      time.Duration
}

func pageRanges() []pageRange {
	const day = 24 * time.Hour
	return []pageRange{
		{"1h", "1시간", time.Hour}, {"24h", "24시간", day}, {"7d", "7일", 7 * day}, {"30d", "30일", 30 * day}, {"90d", "90일", 90 * day},
	}
}

func rangeSeconds(name string) (int64, bool) {
	for _, r := range pageRanges() {
		if r.name == name {
			return int64(r.period / time.Second), true
		}
	}
	return 0, false
}

func parsePage(rawQuery string) (pageParams, error) {
	params, err := parseParams(rawQuery, "range", "disk", "net", "container", "host")
	if err != nil {
		return pageParams{}, err
	}
	p := pageParams{span: "1h", disk: params["disk"], net: params["net"], container: params["container"], host: params["host"]}
	if span, given := params["range"]; given {
		p.span = span
	}
	if _, ok := rangeSeconds(p.span); !ok {
		return pageParams{}, paramError{"range", "must be 1h, 24h, 7d, 30d or 90d"}
	}
	return p, nil
}

func (h *handler) index(w http.ResponseWriter, r *http.Request) {
	params, err := parsePage(r.URL.RawQuery)
	if err != nil {
		failPage(w, err)
		return
	}
	data := h.Status()
	host, err := data.host(params.host)
	if err != nil {
		failPage(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), queryTimeout)
	defer cancel()
	keys, err := h.Store.Series(ctx, host.Name)
	if err != nil { // 선택지가 없어도 현재 값은 볼 수 있어야 한다
		h.Logger.ErrorContext(r.Context(), "list series for the page", slog.Any("error", err))
	}
	page, err := h.pageView(params, data, host, keys)
	if err != nil {
		h.Logger.ErrorContext(r.Context(), "build page", slog.Any("error", err))
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	h.render(w, r, indexPage(page)) //nolint:contextcheck // templ 컴포넌트는 ctx를 Render에서 받는다
}

func (h *handler) pageView(params pageParams, data StatusData, host hosts.Status, keys []storage.SeriesKey) (pageView, error) {
	var disks, nets, containers []string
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
		if metric.IsContainer(k.Metric) {
			containers = append(containers, k.Label)
		}
	}
	slices.Sort(containers)
	containers = slices.Compact(containers)
	disk := pick(disks, params.disk, "/")
	net := pick(nets, params.net, busiestInterface(host.Latest))
	container := pick(containers, params.container, largestContainer(host.Latest))

	seconds, _ := rangeSeconds(params.span)
	page := pageView{
		Host:       host.Name,
		Containers: choices(containers, container),
		Timezone:   h.Location.String(),
		Seconds:    strconv.FormatInt(seconds, 10),
		Range:      params.span,
		Disks:      choices(disks, disk),
		Networks:   choices(nets, net),
		Status:     h.statusView(data, host.Name),
	}
	if !host.Local {
		page.HostParam = host.Name
	}
	page.StatusURL = withQuery("/fragments/status", "host", page.HostParam)
	page.EventsURL = withQuery("/events", "host", page.HostParam)
	if len(data.Hosts) > 1 {
		for _, other := range data.Hosts {
			link := rangeLink{Label: other.Name, Current: other.Name == host.Name}
			if other.Local {
				link.Label += "(이 서버)"
				link.URL = withQuery("/", "range", params.span)
			} else {
				link.URL = withQuery("/", "host", other.Name, "range", params.span)
			}
			page.Hosts = append(page.Hosts, link)
		}
	}
	for _, r := range pageRanges() {
		// 7일은 보존 기간이 더 짧아도 늘 보여 왔다.
		if r.period > 7*24*time.Hour && r.period > h.RollupRetention {
			continue
		}
		page.Ranges = append(page.Ranges, rangeLink{
			r.label, withQuery("/", "range", r.name, "disk", disk, "net", net, "container", container, "host", page.HostParam), r.name == params.span,
		})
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
	charts = append(charts, containerCharts(container, keys)...)
	for _, c := range charts {
		series, err := json.Marshal(c.series)
		if err != nil {
			return pageView{}, fmt.Errorf("encode chart series: %w", err)
		}
		page.Charts = append(page.Charts, chartView{c.title, c.unit, string(series)})
	}
	return page, nil
}

// withQuery는 이름과 값의 쌍을 붙인다. 빈 값은 뺀다.
func withQuery(path string, pairs ...string) string {
	q := url.Values{}
	for pair := range slices.Chunk(pairs, 2) {
		if pair[1] != "" {
			q.Set(pair[0], pair[1])
		}
	}
	if len(q) == 0 {
		return path
	}
	return path + "?" + q.Encode()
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
