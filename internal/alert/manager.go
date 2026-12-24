package alert

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/hosts"
	"github.com/KiHwanY/pulse/internal/metric"
	"github.com/KiHwanY/pulse/internal/storage"
)

const (
	evaluateEvery = time.Second
	maxTargets    = 1100 // 호스트마다 따로 센다. 규칙 20개 × 컨테이너 50개와 나머지가 모두 들어간다
	maxOutbox     = 500

	// 수집과 저장의 실패는 규칙과 관계없이 늘 알린다. 수집이 죽으면 임계값
	// 규칙은 조용해지기 때문이다.
	failureHold     = 5 * time.Minute
	failureCooldown = 4 * time.Hour
	downHold        = 2 * time.Minute // 일반적인 재부팅은 알리지 않는다

	containerHold = 2 * time.Minute // 재배포는 알리지 않는다

	nameCollect   = "수집 실패"
	nameStorage   = "저장 실패"
	nameStall     = "수집 멈춤"
	nameDown      = "호스트 응답 없음"
	nameContainer = "컨테이너 이상"

	diskPrefix = "disk:"
)

// 발송 상태다.
const (
	DeliveryOff     = "off" // 텔레그램을 설정하지 않음
	DeliveryUnknown = "unknown"
	DeliveryUp      = "up"
	DeliveryDown    = "down"
)

// Input은 평가할 때 읽는 현재 상태다.
type Input struct {
	Hosts   []hosts.Status // 이 서버가 처음. 목록과 순서는 바뀌지 않는다
	Storage storage.WriterStatus
}

// Options는 Manager의 설정이다. Muted, Sender, Missing, Saved를 빼고 모두
// 필수다.
type Options struct {
	Rules    []Rule
	Muted    []string // 꺼지거나 이상해도 알리지 않는 컨테이너. 임계값 규칙에는 쓰지 않는다
	Location *time.Location
	Input    func() Input
	Read     func() (wall time.Time, mono time.Duration)
	Sender   Sender             // nil이면 평가만 하고 보내지 않는다
	Missing  []string           // Sender가 nil일 때 빠진 환경변수 이름
	Saved    []byte             // 지난 실행의 상태. 없으면 nil
	Save     func(state []byte) // 막히지 않아야 한다
	Logger   *slog.Logger
}

// Status는 화면에 보여줄 현재 상태다.
type Status struct {
	Active   []Alert               // 시작 시각순
	Rules    map[string]RuleStatus // 호스트 이름별
	Delivery DeliveryStatus
}

// RuleStatus는 호스트 하나에 적용되는 규칙의 상태다.
type RuleStatus struct {
	Count   int
	NoValue []string // 마지막 배치에 값이 하나도 없던 규칙의 이름
}

// Alert는 진행 중인 경고 하나다.
type Alert struct {
	Host          string
	Name, Target  string // Target은 표시용 대상 이름. 없으면 빈 문자열
	Metric, Label string // 임계값 규칙이 아니면 Metric이 비어 있다
	Condition     string // "90 % 이상" 또는 실패 원인. 호스트 응답 없음이면 비어 있다
	Since         time.Time
	Recovering    bool // 정상 값이 나와 복구를 확인하는 중
}

// DeliveryStatus는 발송 상태다.
type DeliveryStatus struct {
	State           string
	Reason          string // down이면 Reason 상수, off면 빠진 환경변수 이름
	LastSuccess     time.Time
	Queued, Dropped int
}

// key는 호스트 안의 알림 대상 하나를 가리킨다.
type key struct{ name, metric, label string }

func compareKeys(a, b key) int {
	return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.metric, b.metric), cmp.Compare(a.label, b.label))
}

// target은 정상이 아닌 대상의 상태다. 정상인 대상은 기억하지 않는다.
type target struct {
	machine
	timing      timing
	condition   string
	value       *float64
	lastSeen    time.Time // 응답 없음의 마지막 수신 시각. 모르면 zero
	started     time.Time // 처음 기준을 넘은 때
	recoveredAt time.Time // 복구 확인을 시작한 때
	notifiedAt  time.Time // 마지막 알림. 없으면 zero
}

// hostState는 호스트 하나의 대상이다. 호스트마다 표를 나눠 한 호스트의 대상이
// 많아도 다른 호스트의 경고를 막지 않게 한다.
type hostState struct {
	id        string // 저장할 때 쓰는 이름. 이 서버는 빈 문자열이라 이름을 바꿔도 이어진다
	name      string
	interval  time.Duration
	targets   map[key]*target
	full      bool      // 추적 상한 경고를 이미 남겼는지
	lastBatch time.Time // 마지막으로 평가한 배치
	noValue   []string
}

func hostID(s hosts.Status) string {
	if s.Local {
		return ""
	}
	return s.Name
}

// Manager는 규칙을 평가하는 고루틴과 메시지를 보내는 고루틴을 실행한다. 평가는
// 네트워크와 디스크를 기다리지 않는다.
type Manager struct {
	Options
	wake chan struct{} // 보낼 것이 생겼다

	mu      sync.Mutex
	hosts   []*hostState // Input의 순서
	changed bool         // 저장할 내용이 바뀌었을 수 있다
	saved   []byte

	outbox     []notice
	inflight   int // outbox 앞쪽에서 지금 보내는 중인 수
	unreported int // 버렸지만 아직 메시지로 알리지 못한 수
	delivery   DeliveryStatus
}

// New는 지난 실행의 상태를 이어받은 Manager를 만든다.
func New(o Options) (*Manager, error) {
	if o.Location == nil || o.Input == nil || o.Read == nil || o.Save == nil || o.Logger == nil {
		return nil, errors.New("alert: required options are missing")
	}
	m := &Manager{
		Options:  o,
		wake:     make(chan struct{}, 1),
		delivery: DeliveryStatus{State: DeliveryUnknown},
	}
	for _, s := range o.Input().Hosts {
		m.hosts = append(m.hosts, &hostState{id: hostID(s), name: s.Name, interval: s.Interval, targets: map[key]*target{}})
	}
	if len(m.hosts) == 0 || m.hosts[0].id != "" {
		return nil, errors.New("alert: this server must be the first host")
	}
	if o.Sender == nil {
		m.delivery = DeliveryStatus{State: DeliveryOff, Reason: strings.Join(o.Missing, ", ")}
	}
	m.restore()
	m.changed = o.Saved != nil // 이어받지 않은 것이 있으면 지운 상태를 저장한다
	if m.saved = o.Saved; m.saved == nil {
		empty, err := m.encode() // 경고가 없으면 아무것도 쓰지 않는다
		if err != nil {
			return nil, err
		}
		m.saved = empty
	}
	return m, nil
}

// Run은 ctx가 취소될 때까지 평가하고 보낸다. 보내던 요청은 끊고, 남은 것은
// 저장된 상태로 다음 실행에 넘긴다.
func (m *Manager) Run(ctx context.Context) {
	var wg sync.WaitGroup
	if m.Sender != nil {
		wg.Go(func() { m.deliver(ctx) })
	}
	wg.Go(func() {
		ticker := time.NewTicker(evaluateEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.evaluate()
			}
		}
	})
	wg.Wait()
}

// Status는 복사본을 반환한다. 동시에 불러도 된다.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := Status{Rules: map[string]RuleStatus{}, Delivery: m.delivery}
	s.Delivery.Queued = len(m.outbox)
	for _, h := range m.hosts {
		rules := RuleStatus{NoValue: slices.Clone(h.noValue)}
		for _, r := range m.Rules {
			if r.appliesTo(h.name) {
				rules.Count++
			}
		}
		s.Rules[h.name] = rules
		for _, k := range h.activeKeys() {
			t := h.targets[k]
			s.Active = append(s.Active, Alert{
				Host: h.name, Name: k.name, Target: targetName(k), Metric: k.metric, Label: k.label,
				Condition: t.condition, Since: t.started, Recovering: t.phase == recovering,
			})
		}
	}
	slices.SortStableFunc(s.Active, func(a, b Alert) int { return a.Since.Compare(b.Since) })
	return s
}

// activeKeys는 경고 중이거나 복구 확인 중인 대상이다.
func (h *hostState) activeKeys() []key {
	return slices.DeleteFunc(h.sortedKeys(), func(k key) bool { return !h.targets[k].active() })
}

func (h *hostState) sortedKeys() []key {
	return slices.SortedFunc(maps.Keys(h.targets), compareKeys)
}

func (t *target) active() bool { return t.phase == firing || t.phase == recovering }

func (m *Manager) evaluate() {
	in := m.Input()
	wall, mono := m.Read()

	m.mu.Lock()
	defer m.mu.Unlock()
	now := moment{wall, mono}
	for i, s := range in.Hosts {
		m.evaluateHost(m.hosts[i], s, now)
	}
	m.evaluateStorage(in.Storage, now)
	m.save()
	if len(m.outbox) > 0 {
		m.signal()
	}
}

func (m *Manager) evaluateHost(h *hostState, s hosts.Status, now moment) {
	h.interval = s.Interval
	if !s.Local {
		seen := stateObservation(s.State)
		m.observe(now, h, key{name: nameDown}, sighting{seen: seen, timing: h.failureTiming(downHold), lastSeen: s.LastSeen})
	}
	if s.State != metric.StateUp {
		// 응답 없는 호스트의 마지막 상태를 계속 평가하면 이미 알린 다운과 함께
		// 다른 알림이 쏟아진다.
		h.noValue = nil
		h.observeMissing(m, now, func(k key) bool { return k.name != nameDown || k.metric != "" })
		return
	}
	if at := s.Latest.At; !at.IsZero() && !at.Equal(h.lastBatch) {
		h.lastBatch = at
		m.evaluateRules(h, s, moment{at, now.mono})
	} else {
		h.observeMissing(m, now, func(k key) bool { return k.metric != "" })
	}
	m.evaluateCollection(h, s, now)
	m.evaluateContainers(h, s, now)
}

// observeMissing은 고른 대상에 값이 없다고 알린다. 알림이 생기지 않으므로
// 순서는 상관없다.
func (h *hostState) observeMissing(m *Manager, now moment, pick func(key) bool) {
	for k := range h.targets {
		if pick(k) {
			m.observe(now, h, k, sighting{seen: noValue})
		}
	}
}

func (m *Manager) signal() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// moment는 평가 시각이다. 경과는 mono로만 잰다.
type moment struct {
	wall time.Time
	mono time.Duration
}

// sighting은 대상 하나에서 본 것이다. noValue와 gone이면 seen만 쓴다.
type sighting struct {
	seen      observation
	timing    timing
	condition string
	value     *float64
	lastSeen  time.Time
}

func (h *hostState) ruleTiming(r Rule) timing {
	return timing{r.For, r.Cooldown, h.interval, h.interval / 2}
}

// failureTiming의 여유가 작은 것은 배치가 아니라 매초 확인하기 때문이다.
func (h *hostState) failureTiming(hold time.Duration) timing {
	return timing{hold, failureCooldown, h.interval, evaluateEvery / 2}
}

// evaluateRules는 새 배치로 임계값 규칙을 평가한다.
func (m *Manager) evaluateRules(h *hostState, s hosts.Status, now moment) {
	h.noValue = nil
	for _, r := range m.Rules {
		if !r.appliesTo(h.name) {
			continue
		}
		present := map[string]bool{}
		for _, sample := range s.Latest.Samples {
			if !r.matches(sample.Metric, sample.Label) {
				continue
			}
			present[sample.Label] = true
			seen, value := within, sample.Value
			if r.exceeded(value) {
				seen = over
			}
			m.observe(now, h, key{r.Name, r.Metric, sample.Label}, sighting{seen: seen, timing: h.ruleTiming(r), condition: r.condition(), value: &value})
		}
		if len(present) == 0 {
			h.noValue = append(h.noValue, r.Name)
		}
		for _, k := range h.sortedKeys() {
			if k.name == r.Name && k.metric == r.Metric && !present[k.label] {
				m.observe(now, h, k, sighting{seen: absence(s, k)})
			}
		}
	}
}

// absence는 배치에 값이 없는 이유가 대상이 사라진 것인지 구별한다.
func absence(s hosts.Status, k key) observation {
	if metric.IsContainer(k.metric) {
		return containerAbsence(s, k.label)
	}
	probes, owner := s.Collectors, ""
	switch group, _, _ := strings.Cut(k.metric, "."); group {
	case "disk":
		if slices.ContainsFunc(probes, func(p collector.ProbeStatus) bool { return p.Name == diskPrefix+k.label }) {
			return noValue
		}
		owner = "disk"
	case "net":
		owner = "network"
	case "swap":
		owner = "swap"
	default:
		return noValue
	}
	if probeUp(probes, owner) {
		return gone
	}
	return noValue
}

func probeUp(probes []collector.ProbeStatus, name string) bool {
	return slices.ContainsFunc(probes, func(p collector.ProbeStatus) bool { return p.Name == name && p.State == metric.StateUp })
}

// evaluateCollection은 수집이 제대로 되는지 본다.
func (m *Manager) evaluateCollection(h *hostState, s hosts.Status, now moment) {
	listed := map[string]bool{}
	for _, p := range s.Collectors {
		listed[p.Name] = true
		m.observe(now, h, key{name: nameCollect, label: p.Name},
			sighting{seen: stateObservation(p.State), timing: h.failureTiming(failureHold), condition: ProbeCause(p.Reason)})
	}
	for _, k := range h.sortedKeys() {
		if k.name == nameCollect && k.metric == "" && !listed[k.label] {
			seen := noValue
			if probeUp(s.Collectors, "disk") {
				seen = gone
			}
			m.observe(now, h, k, sighting{seen: seen})
		}
	}

	seen, cause := within, "새 값이 들어오지 않음"
	if s.BatchAge > 3*s.Interval {
		seen = over
	}
	if s.Rejecting() {
		cause = "시계가 어긋남"
	}
	m.observe(now, h, key{name: nameStall}, sighting{seen: seen, timing: h.failureTiming(failureHold), condition: cause})
}

// evaluateStorage는 저장이 제대로 되는지 본다. 이 서버의 대상으로 한 번만 센다.
func (m *Manager) evaluateStorage(s storage.WriterStatus, now moment) {
	seen, cause := stateObservation(s.State), "오류"
	switch {
	case s.Delayed:
		seen, cause = over, "저장 지연"
	case s.Reason == "disk_full":
		cause = "디스크 가득 참"
	}
	h := m.hosts[0]
	m.observe(now, h, key{name: nameStorage}, sighting{seen: seen, timing: h.failureTiming(failureHold), condition: cause})
}

func stateObservation(s metric.State) observation {
	switch s {
	case metric.StateDown:
		return over
	case metric.StateUp:
		return within
	default:
		return noValue
	}
}

// ProbeCause는 수집이 실패한 원인을 사람이 읽는 말로 바꾼다.
func ProbeCause(reason string) string {
	switch reason {
	case "timeout":
		return "시간 초과"
	case "stuck":
		return "응답 없음"
	case "not_found":
		return "소켓이 없음"
	case "permission":
		return "소켓을 읽을 권한이 없음"
	case "refused":
		return "Docker가 실행 중이 아님"
	case "unsupported":
		return "지원하지 않는 버전"
	default:
		return "읽기 오류"
	}
}

// observe는 관측 하나를 상태에 반영하고 필요하면 알림을 만든다.
func (m *Manager) observe(now moment, h *hostState, k key, s sighting) {
	t := h.targets[k]
	if t == nil {
		if s.seen != over {
			return
		}
		if len(h.targets) >= maxTargets {
			if !h.full {
				h.full = true
				m.Logger.Warn("too many alert targets, ignoring new ones", slog.String("host", h.name), slog.Int("limit", maxTargets))
			}
			return
		}
		t = &target{}
		h.targets[k] = t
	}
	wasActive, oldCondition, oldNotified := t.active(), t.condition, t.notifiedAt
	if s.seen == over || s.seen == within {
		t.timing, t.value = s.timing, s.value
		if s.seen == over || k.metric != "" { // 복구된 뒤에도 실패 원인은 남겨 둔다
			t.condition, t.lastSeen = s.condition, s.lastSeen
		}
	} else {
		t.value = nil
	}

	before := t.phase
	happened := t.step(now.mono, s.seen, t.timing)
	switch {
	case before == normal && t.phase == pending:
		t.started = now.wall
	case before == firing && t.phase == recovering:
		t.recoveredAt = now.wall
	case t.phase == firing && s.seen == over && t.notifiedAt.IsZero():
		happened = eventFiring // 텔레그램을 설정하기 전에 시작된 경고다
		t.notified = now.mono
	}
	m.enqueue(now, h, k, t, happened)
	if t.active() != wasActive || t.active() && (t.condition != oldCondition || !t.notifiedAt.Equal(oldNotified)) {
		m.changed = true
	}
	if t.phase == normal {
		delete(h.targets, k)
	}
}

// enqueue는 알림을 보낼 목록에 넣는다.
func (m *Manager) enqueue(now moment, h *hostState, k key, t *target, happened event) {
	if m.Sender == nil || happened == noEvent {
		return
	}
	switch happened {
	case eventFiring:
		t.notifiedAt = now.wall
	case eventOngoing:
		// 앞의 알림도 아직 보내지 못했으면 같은 내용을 쌓지 않는다.
		if slices.ContainsFunc(m.outbox, func(n notice) bool { return n.Host == h.id && n.key() == k && n.reminder() }) {
			return
		}
		t.notifiedAt = now.wall
	case eventRecovered, eventEnded:
		if t.notifiedAt.IsZero() {
			return // 알린 적 없는 경고다
		}
	case noEvent:
	}

	m.changed = true
	if len(m.outbox) >= maxOutbox && !m.makeRoom(happened) {
		return
	}
	m.outbox = append(m.outbox, notice{
		Kind: happened.kind(), Host: h.id, Name: k.name, Metric: k.metric, Label: k.label,
		Value: t.value, Condition: t.condition, HoldSeconds: int64(t.timing.hold / time.Second),
		At: now.wall.UTC(), Started: t.started.UTC(), Recovered: t.recoveredAt.UTC(),
		LastSeen: t.lastSeen.UTC(),
	})
}

// makeRoom은 목록이 가득 찼을 때 하나를 버린다. 새 경고와 복구가 더 중요하므로
// [계속]을 먼저 버리고, 없으면 오래된 것을 버린다. 보내는 중인 것은 한 메시지에
// 들어가는 만큼이라 상한보다 적고, 버리지 않는다. false면 새 알림을 버렸다.
func (m *Manager) makeRoom(happened event) bool {
	if m.delivery.Dropped == 0 {
		m.Logger.Warn("alert outbox is full, dropping alerts", slog.Int("capacity", maxOutbox))
	}
	m.delivery.Dropped++
	m.unreported++
	i := slices.IndexFunc(m.outbox[m.inflight:], func(n notice) bool { return n.Kind == eventOngoing.kind() })
	if i < 0 && happened == eventOngoing {
		return false
	}
	i = m.inflight + max(i, 0)
	m.outbox = slices.Delete(m.outbox, i, i+1)
	return true
}

func (m *Manager) hostByID(id string) *hostState {
	i := slices.IndexFunc(m.hosts, func(h *hostState) bool { return h.id == id })
	if i < 0 {
		return nil
	}
	return m.hosts[i]
}

// deliver는 목록의 앞에서부터 하나씩 보낸다. 앞의 것이 성공해야 다음으로
// 넘어간다.
func (m *Manager) deliver(ctx context.Context) {
	timer := time.NewTimer(0)
	timer.Stop()
	defer timer.Stop()
	var backoff time.Duration
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
		}
		text, count, dropped := m.nextMessage()
		if count == 0 {
			continue
		}
		err := m.Sender.Send(ctx, text)
		if err != nil && ctx.Err() != nil {
			return
		}
		var wait time.Duration
		wait, backoff = m.finish(count, dropped, err, backoff)
		timer.Reset(wait)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			m.signal()
		}
	}
}

// nextMessage는 한 메시지에 들어가는 만큼 목록 앞에서부터 담는다.
func (m *Manager) nextMessage() (text string, count, dropped int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	text, count = compose(m.outbox, m.unreported, m.hosts[0].name, m.Location)
	m.inflight = count
	return text, count, m.unreported
}

func (m *Manager) finish(count, dropped int, err error, last time.Duration) (wait, backoff time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inflight = 0
	before := m.delivery.State
	if err != nil {
		failure := &SendError{Reason: ReasonNetwork}
		errors.As(err, &failure)
		// 실패 중에 원인이 바뀌면 사람이 고쳐야 하는 것만 다시 남긴다.
		if before != DeliveryDown || failure.needsFix() && failure.Reason != m.delivery.Reason {
			m.Logger.Warn("telegram delivery is failing", slog.String("reason", failure.Reason), slog.Int("http_status", failure.Status))
		}
		m.delivery.State, m.delivery.Reason = DeliveryDown, failure.Reason
		return failure.retryDelay(last)
	}

	wall, mono := m.Read()
	for _, n := range m.outbox[:count] {
		// 쿨다운은 도착한 때부터 다시 센다. 늦게 도착한 경고 바로 뒤에 재알림이
		// 붙지 않게 한다.
		if t := m.hostByID(n.Host).targets[n.key()]; t != nil && n.reminder() && t.phase != pending {
			t.notified, t.notifiedAt = mono, wall
		}
	}
	m.outbox = slices.Delete(m.outbox, 0, count)
	m.unreported -= dropped
	m.changed = true
	m.delivery.State, m.delivery.Reason, m.delivery.LastSuccess = DeliveryUp, "", wall
	if before == DeliveryDown {
		m.Logger.Info("telegram delivery recovered")
	}
	m.save()
	return sendInterval, 0
}

// save는 저장할 내용이 바뀌었을 때만 넘긴다.
func (m *Manager) save() {
	if !m.changed {
		return
	}
	m.changed = false
	state, err := m.encode()
	if err != nil {
		m.Logger.Error("encode alert state", slog.Any("error", err))
		return
	}
	if !bytes.Equal(state, m.saved) {
		m.saved = state
		m.Save(state)
	}
}
