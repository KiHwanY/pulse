package alert

import "time"

// phase는 알림 대상 하나의 단계다.
type phase uint8

const (
	normal     phase = iota
	pending          // 기준을 넘었지만 아직 지속 시간이 지나지 않음
	firing           // 경고
	recovering       // 경고 중 정상 값이 나와 복구를 확인하는 중
)

// observation은 한 번의 평가에서 본 것이다.
type observation uint8

const (
	noValue observation = iota // 새 배치가 없거나 값이 없음
	over
	within
	gone // 대상이 사라짐
)

// event는 전이로 생긴 알림의 종류다.
type event uint8

const (
	noEvent event = iota
	eventFiring
	eventOngoing
	eventRecovered
	eventEnded
)

// timing은 전이에 쓰는 기간이다.
type timing struct {
	hold     time.Duration // 경고와 복구에 필요한 지속 시간
	cooldown time.Duration
	interval time.Duration // 수집 주기
	slack    time.Duration // 확인 간격의 오차만큼 일찍 끝내도 되는 시간
}

func (t timing) stale() time.Duration { return 3 * t.interval }

// passed는 since부터 d만큼 지났는지 본다. 간격의 오차 때문에 한 번을 더
// 기다리지 않도록 여유를 둔다.
func (t timing) passed(now, since, d time.Duration) bool {
	return now-since >= d-t.slack
}

// machine은 대상 하나의 상태다. 모든 시각은 단조 시계다.
type machine struct {
	phase     phase
	since     time.Duration // 지속 중과 복구 확인 중 단계가 시작된 때
	lastValue time.Duration // 마지막으로 값이 있던 때
	notified  time.Duration // 마지막 알림
	missing   bool          // 값이 나온 뒤로 사라진 것을 본 적이 있다
	goneAt    time.Duration // missing이 된 때
}

// step은 관측 하나를 반영하고, 보낼 알림이 생기면 그 종류를 반환한다.
func (m *machine) step(now time.Duration, seen observation, t timing) event {
	silent := now-m.lastValue > t.stale()
	switch seen {
	case over, within:
		m.lastValue, m.missing = now, false
	case gone:
		if !m.missing {
			m.missing, m.goneAt = true, now
		}
		if (m.phase == firing || m.phase == recovering) && t.passed(now, m.goneAt, max(t.hold, t.stale())) {
			m.phase = normal
			return eventEnded
		}
	case noValue:
	}

	switch m.phase {
	case normal:
		if seen == over {
			m.phase, m.since = pending, now
		}
	case pending:
		switch {
		case seen == over && t.passed(now, m.since, t.hold):
			m.phase, m.notified = firing, now
			return eventFiring
		case seen == within, seen != over && silent:
			m.phase = normal
		}
	case firing:
		if seen == within {
			m.phase, m.since = recovering, now
			return noEvent
		}
		return m.remind(now, seen, t)
	case recovering:
		switch {
		case seen == over:
			m.phase = firing
			return m.remind(now, seen, t)
		case seen == within && t.passed(now, m.since, t.hold):
			m.phase = normal
			return eventRecovered
		case seen == noValue && silent:
			m.phase = firing
		}
	}
	return noEvent
}

// remind는 기준을 넘은 값을 확인했을 때만 다시 알린다.
func (m *machine) remind(now time.Duration, seen observation, t timing) event {
	if seen != over || !t.passed(now, m.notified, t.cooldown) {
		return noEvent
	}
	m.notified = now
	return eventOngoing
}
