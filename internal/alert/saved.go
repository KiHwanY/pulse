package alert

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"time"
)

const savedVersion = 1

// savedState는 재시작해도 이어받을 상태다. 지속 중과 복구 확인 중은 저장하지
// 않고 처음부터 다시 센다.
type savedState struct {
	Version int           `json:"version"`
	Active  []savedTarget `json:"active"`
	Outbox  []notice      `json:"outbox"`
	Dropped int           `json:"dropped,omitempty"` // 버렸지만 아직 알리지 못한 수
}

type savedTarget struct {
	Name         string    `json:"name"`
	Metric       string    `json:"metric,omitempty"`
	Label        string    `json:"label,omitempty"`
	Condition    string    `json:"condition"`
	Since        time.Time `json:"since"`
	LastNotified time.Time `json:"last_notified,omitzero"`
}

func (m *Manager) encode() ([]byte, error) {
	state := savedState{Version: savedVersion, Active: []savedTarget{}, Outbox: m.outbox, Dropped: m.unreported}
	for _, k := range m.activeKeys() {
		t := m.targets[k]
		state.Active = append(state.Active, savedTarget{
			Name: k.name, Metric: k.metric, Label: k.label, Condition: t.condition,
			Since: t.started.UTC(), LastNotified: t.notifiedAt.UTC(),
		})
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
	if err := json.Unmarshal(m.Saved, &state); err != nil || state.Version != savedVersion {
		m.Logger.Warn("saved alert state cannot be read, starting empty")
		return
	}

	for _, n := range state.Outbox {
		if _, ok := m.timingFor(n.key()); ok && n.valid() && len(m.outbox) < maxOutbox {
			m.outbox = append(m.outbox, n)
		}
	}
	wall, mono := m.Read()
	for _, s := range state.Active {
		k := key{s.Name, s.Metric, s.Label}
		tm, ok := m.timingFor(k)
		if len(m.targets) >= maxTargets {
			break
		}
		if !ok {
			m.Logger.Info("saved alert has no matching rule, removed", slog.String("name", clean(s.Name)))
			continue
		}
		t := &target{timing: tm, condition: s.Condition, started: s.Since, notifiedAt: s.LastNotified}
		if m.Sender == nil && slices.ContainsFunc(m.outbox, func(n notice) bool { return n.key() == k && n.Kind == eventFiring.kind() }) {
			t.notifiedAt = time.Time{} // 결국 보내지 못했다. 텔레그램을 설정하면 그때 알린다
		}
		// 시계가 뒤로 갔으면 방금 알린 것으로 본다. 아주 오래전이면 뺄셈이 넘치지
		// 않게 자른다.
		elapsed := min(max(wall.Sub(s.LastNotified), 0), 2*maxCooldown)
		t.machine = machine{phase: firing, lastValue: mono, notified: mono - elapsed}
		m.targets[k] = t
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

// timingFor는 대상에 맞는 규칙이 아직 있는지 찾는다.
func (m *Manager) timingFor(k key) (timing, bool) {
	if k.metric == "" {
		known := k.name == nameCollect || k.name == nameStorage || k.name == nameStall
		return m.failureTiming(), known
	}
	for _, r := range m.Rules {
		if r.Name == k.name && r.matches(k.metric, k.label) {
			return m.ruleTiming(r), true
		}
	}
	return timing{}, false
}
