package alert

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"time"
)

// 버전 2에는 호스트가 있다. 호스트가 없는 버전 1은 모두 이 서버의 것으로 읽는다.
// 버전을 올린 것은 이전 바이너리가 다른 호스트의 경고를 자기 것으로 읽어 잘못된
// 복구를 보내지 않게 하기 위해서다.
const savedVersion = 2

// savedState는 재시작해도 이어받을 상태다. 지속 중과 복구 확인 중은 저장하지
// 않고 처음부터 다시 센다.
type savedState struct {
	Version int           `json:"version"`
	Active  []savedTarget `json:"active"`
	Outbox  []notice      `json:"outbox"`
	Dropped int           `json:"dropped,omitempty"` // 버렸지만 아직 알리지 못한 수
}

type savedTarget struct {
	Host         string    `json:"host,omitempty"` // 비어 있으면 이 서버
	Name         string    `json:"name"`
	Metric       string    `json:"metric,omitempty"`
	Label        string    `json:"label,omitempty"`
	Condition    string    `json:"condition"`
	Since        time.Time `json:"since"`
	LastNotified time.Time `json:"last_notified,omitzero"`
}

func (m *Manager) encode() ([]byte, error) {
	state := savedState{Version: savedVersion, Active: []savedTarget{}, Outbox: m.outbox, Dropped: m.unreported}
	for _, h := range m.hosts {
		for _, k := range h.activeKeys() {
			t := h.targets[k]
			state.Active = append(state.Active, savedTarget{
				Host: h.id, Name: k.name, Metric: k.metric, Label: k.label, Condition: t.condition,
				Since: t.started.UTC(), LastNotified: t.notifiedAt.UTC(),
			})
		}
	}
	out, err := json.Marshal(state)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}
	return out, nil
}

// restore는 지난 실행의 상태를 읽는다. 알림 상태 때문에 서버가 멈추지 않도록,
// 읽을 수 없으면 빈 상태로 시작한다.
func (m *Manager) restore() {
	if m.Saved == nil {
		return
	}
	var state savedState
	if err := json.Unmarshal(m.Saved, &state); err != nil || state.Version < 1 || state.Version > savedVersion {
		m.Logger.Warn("saved alert state cannot be read, starting empty")
		return
	}

	for _, n := range state.Outbox {
		_, ok := m.timingFor(m.hostByID(n.Host), n.key())
		switch {
		case !ok:
			m.Logger.Info("unsent alert has no matching rule or host, removed", slog.String("host", clean(n.Host)), slog.String("name", clean(n.Name)))
		case n.valid() && len(m.outbox) < maxOutbox:
			m.outbox = append(m.outbox, n)
		}
	}
	wall, mono := m.Read()
	for _, s := range state.Active {
		k := key{s.Name, s.Metric, s.Label}
		h := m.hostByID(s.Host)
		tm, ok := m.timingFor(h, k)
		if !ok {
			m.Logger.Info("saved alert has no matching rule or host, removed", slog.String("host", clean(s.Host)), slog.String("name", clean(s.Name)))
			continue
		}
		if len(h.targets) >= maxTargets {
			continue
		}
		t := &target{timing: tm, condition: s.Condition, started: s.Since, notifiedAt: s.LastNotified}
		if m.Sender == nil && slices.ContainsFunc(m.outbox, func(n notice) bool { return n.Host == s.Host && n.key() == k && n.Kind == eventFiring.kind() }) {
			t.notifiedAt = time.Time{} // 결국 보내지 못했다. 텔레그램을 설정하면 그때 알린다
		}
		// 시계가 뒤로 갔으면 방금 알린 것으로 본다. 아주 오래전이면 뺄셈이 넘치지
		// 않게 자른다.
		elapsed := min(max(wall.Sub(s.LastNotified), 0), 2*maxCooldown)
		t.machine = machine{phase: firing, lastValue: mono, notified: mono - elapsed}
		h.targets[k] = t
	}
	if m.Sender == nil {
		m.outbox = nil
	} else {
		m.unreported = max(state.Dropped, 0)
		m.delivery.Dropped = m.unreported
	}
	if len(m.outbox) > 0 {
		m.signal()
	}
}

// timingFor는 대상에 맞는 호스트와 규칙이 아직 있는지 찾는다.
func (m *Manager) timingFor(h *hostState, k key) (timing, bool) {
	if h == nil {
		return timing{}, false
	}
	if k.metric == "" {
		switch local := h.id == ""; k.name {
		case nameCollect, nameStall:
			return h.failureTiming(failureHold), true
		case nameStorage:
			return h.failureTiming(failureHold), local
		case nameDown:
			return h.failureTiming(downHold), !local
		case nameContainer:
			return h.failureTiming(containerHold), !slices.Contains(m.Muted, k.label)
		}
		return timing{}, false
	}
	for _, r := range m.Rules {
		if r.Name == k.name && r.appliesTo(h.name) && r.matches(k.metric, k.label) {
			return h.ruleTiming(r), true
		}
	}
	return timing{}, false
}
