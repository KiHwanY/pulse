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
	"github.com/KiHwanY/pulse/internal/storage"
)

const (
	evaluateEvery = time.Second
	maxTargets    = 400
	maxOutbox     = 100

	// 수집과 저장의 실패는 규칙과 관계없이 늘 알린다. 수집이 죽으면 임계값
	// 규칙은 조용해지기 때문이다.
	failureHold     = 5 * time.Minute
	failureCooldown = 4 * time.Hour

	nameCollect = "수집 실패"
	nameStorage = "저장 실패"
	nameStall   = "수집 멈춤"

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
	Collectors []collector.ProbeStatus
	Storage    storage.WriterStatus
	Latest     storage.Batch
}

// Options는 Manager의 설정이다. Sender와 Missing, Saved를 빼고 모두 필수다.
type Options struct {
	Host     string
	Interval time.Duration
	Rules    []Rule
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
	Active   []Alert // 시작 시각순
	Rules    int
	NoValue  []string // 마지막 배치에 값이 하나도 없던 규칙의 이름
	Delivery DeliveryStatus
}

// Alert는 진행 중인 경고 하나다.
type Alert struct {
	Name, Target  string // Target은 표시용 대상 이름. 없으면 빈 문자열
	Metric, Label string // 임계값 규칙이 아니면 Metric이 비어 있다
	Condition     string // "90 % 이상" 또는 실패 원인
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

// key는 알림 대상 하나를 가리킨다.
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
	started     time.Time // 처음 기준을 넘은 때
	recoveredAt time.Time // 복구 확인을 시작한 때
	notifiedAt  time.Time // 마지막 알림. 없으면 zero
}

// Manager는 규칙을 평가하는 고루틴과 메시지를 보내는 고루틴을 실행한다. 평가는
// 네트워크와 디스크를 기다리지 않는다.
type Manager struct {
	Options
	wake chan struct{} // 보낼 것이 생겼다

	mu        sync.Mutex
	targets   map[key]*target
	full      bool          // 추적 상한 경고를 이미 남겼는지
	lastBatch time.Time     // 마지막으로 평가한 배치
	batchSeen time.Duration // 그 배치를 처음 본 때
	noValue   []string
	saved     []byte

	outbox     []notice
	inflight   int // outbox 앞쪽에서 지금 보내는 중인 수
	unreported int // 버렸지만 아직 메시지로 알리지 못한 수
	delivery   DeliveryStatus
}

// New는 지난 실행의 상태를 이어받은 Manager를 만든다.
func New(o Options) (*Manager, error) {
	if o.Host == "" || o.Interval <= 0 || o.Location == nil || o.Input == nil || o.Read == nil || o.Save == nil || o.Logger == nil {
		return nil, errors.New("alert: required options are missing")
	}
	_, mono := o.Read()
	m := &Manager{
		Options:   o,
		wake:      make(chan struct{}, 1),
		targets:   map[key]*target{},
		batchSeen: mono,
		delivery:  DeliveryStatus{State: DeliveryUnknown},
	}
	if o.Sender == nil {
		m.delivery = DeliveryStatus{State: DeliveryOff, Reason: strings.Join(o.Missing, ", ")}
	}
	m.restore()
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
	s := Status{Rules: len(m.Rules), NoValue: slices.Clone(m.noValue), Delivery: m.delivery}
	s.Delivery.Queued = len(m.outbox)
	for _, k := range m.activeKeys() {
		t := m.targets[k]
		s.Active = append(s.Active, Alert{
			Name: k.name, Target: targetName(k), Metric: k.metric, Label: k.label,
			Condition: t.condition, Since: t.started, Recovering: t.phase == recovering,
		})
	}
	slices.SortStableFunc(s.Active, func(a, b Alert) int { return a.Since.Compare(b.Since) })
	return s
}

// activeKeys는 경고 중이거나 복구 확인 중인 대상이다.
func (m *Manager) activeKeys() []key {
	return slices.DeleteFunc(slices.SortedFunc(maps.Keys(m.targets), compareKeys), func(k key) bool {
		p := m.targets[k].phase
		return p != firing && p != recovering
	})
}

func (m *Manager) evaluate() {
	in := m.Input()
	wall, mono := m.Read()

	m.mu.Lock()
	defer m.mu.Unlock()
	now := moment{wall, mono}
	if at := in.Latest.At; !at.IsZero() && !at.Equal(m.lastBatch) {
		m.lastBatch, m.batchSeen = at, mono
		m.evaluateRules(in, moment{at, mono})
	} else {
		for _, k := range slices.SortedFunc(maps.Keys(m.targets), compareKeys) {
			if k.metric != "" {
				m.observe(now, k, sighting{seen: noValue})
			}
		}
	}
	m.evaluateFailures(in, now)
	m.save()
	if len(m.outbox) > 0 {
		m.signal()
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
}

func (m *Manager) ruleTiming(r Rule) timing {
	return timing{r.For, r.Cooldown, m.Interval, m.Interval / 2}
}

// failureTiming의 여유가 작은 것은 배치가 아니라 매초 확인하기 때문이다.
func (m *Manager) failureTiming() timing {
	return timing{failureHold, failureCooldown, m.Interval, evaluateEvery / 2}
}

// evaluateRules는 새 배치로 임계값 규칙을 평가한다.
func (m *Manager) evaluateRules(in Input, now moment) {
	m.noValue = nil
	for _, r := range m.Rules {
		present := map[string]bool{}
		for _, s := range in.Latest.Samples {
			if !r.matches(s.Metric, s.Label) {
				continue
			}
			present[s.Label] = true
			seen, value := within, s.Value
			if r.exceeded(value) {
				seen = over
			}
			m.observe(now, key{r.Name, r.Metric, s.Label}, sighting{seen, m.ruleTiming(r), r.condition(), &value})
		}
		if len(present) == 0 {
			m.noValue = append(m.noValue, r.Name)
		}
		for _, k := range slices.SortedFunc(maps.Keys(m.targets), compareKeys) {
			if k.name == r.Name && k.metric == r.Metric && !present[k.label] {
				m.observe(now, k, sighting{seen: absence(in.Collectors, k)})
			}
		}
	}
}

// absence는 배치에 값이 없는 이유가 대상이 사라진 것인지 구별한다.
func absence(probes []collector.ProbeStatus, k key) observation {
	owner := ""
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
	return slices.ContainsFunc(probes, func(p collector.ProbeStatus) bool { return p.Name == name && p.State == storage.StateUp })
}

// evaluateFailures는 수집과 저장이 제대로 되는지 본다.
func (m *Manager) evaluateFailures(in Input, now moment) {
	check := func(k key, seen observation, cause string) {
		m.observe(now, k, sighting{seen, m.failureTiming(), cause, nil})
	}
	listed := map[string]bool{}
	for _, p := range in.Collectors {
		listed[p.Name] = true
		check(key{name: nameCollect, label: p.Name}, stateObservation(p.State), probeCause(p.Reason))
	}
	for _, k := range slices.SortedFunc(maps.Keys(m.targets), compareKeys) {
		if k.name == nameCollect && k.metric == "" && !listed[k.label] {
			seen := noValue
			if probeUp(in.Collectors, "disk") {
				seen = gone
			}
			m.observe(now, k, sighting{seen: seen})
		}
	}

	seen, cause := stateObservation(in.Storage.State), "오류"
	switch {
	case in.Storage.Delayed():
		seen, cause = over, "저장 지연"
	case in.Storage.Reason == "disk_full":
		cause = "디스크 가득 참"
	}
	check(key{name: nameStorage}, seen, cause)

	seen = within
	if now.mono-m.batchSeen > 3*m.Interval {
		seen = over
	}
	check(key{name: nameStall}, seen, "새 값이 들어오지 않음")
}

func stateObservation(s storage.State) observation {
	switch s {
	case storage.StateDown:
		return over
	case storage.StateUp:
		return within
	default:
		return noValue
	}
}

func probeCause(reason string) string {
	switch reason {
	case "timeout":
		return "시간 초과"
	case "stuck":
		return "응답 없음"
	default:
		return "읽기 오류"
	}
}

// observe는 관측 하나를 상태에 반영하고 필요하면 알림을 만든다.
func (m *Manager) observe(now moment, k key, s sighting) {
	t := m.targets[k]
	if t == nil {
		if s.seen != over {
			return
		}
		if len(m.targets) >= maxTargets {
			if !m.full {
				m.full = true
				m.Logger.Warn("too many alert targets, ignoring new ones", slog.Int("limit", maxTargets))
			}
			return
		}
		t = &target{}
		m.targets[k] = t
	}
	if s.seen == over || s.seen == within {
		t.timing, t.value = s.timing, s.value
		if s.seen == over || k.metric != "" { // 복구된 뒤에도 실패 원인은 남겨 둔다
			t.condition = s.condition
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
	m.enqueue(now, k, t, happened)
	if t.phase == normal {
		delete(m.targets, k)
	}
}

// enqueue는 알림을 보낼 목록에 넣는다.
func (m *Manager) enqueue(now moment, k key, t *target, happened event) {
	if m.Sender == nil || happened == noEvent {
		return
	}
	switch happened {
	case eventFiring:
		t.notifiedAt = now.wall
	case eventOngoing:
		// 앞의 알림도 아직 보내지 못했으면 같은 내용을 쌓지 않는다.
		if slices.ContainsFunc(m.outbox, func(n notice) bool { return n.key() == k && n.reminder() }) {
			return
		}
		t.notifiedAt = now.wall
	case eventRecovered, eventEnded:
		if t.notifiedAt.IsZero() {
			return // 알린 적 없는 경고다
		}
	case noEvent:
	}

	if len(m.outbox) >= maxOutbox {
		// 보내는 중인 것 다음으로 오래된 것을 버린다. 보내는 중인 것은 한
		// 메시지에 들어가는 만큼이라 상한보다 적다.
		m.outbox = slices.Delete(m.outbox, m.inflight, m.inflight+1)
		if m.delivery.Dropped == 0 {
			m.Logger.Warn("alert outbox is full, dropping oldest alerts", slog.Int("capacity", maxOutbox))
		}
		m.delivery.Dropped++
		m.unreported++
	}
	m.outbox = append(m.outbox, notice{
		Kind: happened.kind(), Name: k.name, Metric: k.metric, Label: k.label,
		Value: t.value, Condition: t.condition, HoldSeconds: int64(t.timing.hold / time.Second),
		At: now.wall.UTC(), Started: t.started.UTC(), Recovered: t.recoveredAt.UTC(),
	})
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
	text, count = compose(m.outbox, m.unreported, m.Host, m.Location)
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
		if t := m.targets[n.key()]; t != nil && n.reminder() && t.phase != pending {
			t.notified, t.notifiedAt = mono, wall
		}
	}
	m.outbox = slices.Delete(m.outbox, 0, count)
	m.unreported -= dropped
	m.delivery.State, m.delivery.Reason, m.delivery.LastSuccess = DeliveryUp, "", wall
	if before == DeliveryDown {
		m.Logger.Info("telegram delivery recovered")
	}
	m.save()
	return sendInterval, 0
}

// save는 저장할 내용이 바뀌었을 때만 넘긴다.
func (m *Manager) save() {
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
