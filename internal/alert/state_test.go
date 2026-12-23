package alert

import (
	"testing"
	"time"
)

// 10초 주기, 1분 지속, 1시간 쿨다운이다.
func testTiming() timing {
	return timing{hold: time.Minute, cooldown: time.Hour, interval: 10 * time.Second, slack: 5 * time.Second}
}

func TestTransitionTable(t *testing.T) {
	const now = 10 * time.Hour
	fresh := now - 10*time.Second
	tests := []struct {
		name  string
		from  machine
		seen  observation
		phase phase
		event event
	}{
		{"normal over", machine{phase: normal}, over, pending, noEvent},
		{"normal within", machine{phase: normal}, within, normal, noEvent},
		{"normal no value", machine{phase: normal}, noValue, normal, noEvent},
		{"normal gone", machine{phase: normal}, gone, normal, noEvent},

		{"pending over early", machine{phase: pending, since: now - 54*time.Second, lastValue: fresh}, over, pending, noEvent},
		{"pending over long enough", machine{phase: pending, since: now - 55*time.Second, lastValue: fresh}, over, firing, eventFiring},
		{"pending within", machine{phase: pending, since: now - time.Hour, lastValue: fresh}, within, normal, noEvent},
		{"pending no value", machine{phase: pending, since: now - time.Hour, lastValue: now - 30*time.Second}, noValue, pending, noEvent},
		{"pending silent", machine{phase: pending, since: now - time.Hour, lastValue: now - 31*time.Second}, noValue, normal, noEvent},
		{"pending gone", machine{phase: pending, since: now - time.Hour, lastValue: now - 30*time.Second}, gone, pending, noEvent},
		{"pending gone and silent", machine{phase: pending, since: now - time.Hour, lastValue: now - 31*time.Second}, gone, normal, noEvent},

		{"firing over", machine{phase: firing, notified: now - 59*time.Minute, lastValue: fresh}, over, firing, noEvent},
		{"firing over after cooldown", machine{phase: firing, notified: now - time.Hour, lastValue: fresh}, over, firing, eventOngoing},
		{"firing within", machine{phase: firing, notified: now - 2*time.Hour, lastValue: fresh}, within, recovering, noEvent},
		{"firing no value", machine{phase: firing, notified: now - 2*time.Hour, lastValue: 0}, noValue, firing, noEvent},
		{"firing just gone", machine{phase: firing, notified: now - 2*time.Hour, lastValue: 0}, gone, firing, noEvent},
		{"firing gone for long", machine{phase: firing, missing: true, goneAt: now - time.Minute}, gone, normal, eventEnded},
		{"firing gone almost long enough", machine{phase: firing, missing: true, goneAt: now - 54*time.Second}, gone, firing, noEvent},

		{"recovering over", machine{phase: recovering, notified: now - time.Minute, lastValue: fresh}, over, firing, noEvent},
		{"recovering over after cooldown", machine{phase: recovering, notified: now - time.Hour, lastValue: fresh}, over, firing, eventOngoing},
		{"recovering within early", machine{phase: recovering, since: now - 54*time.Second, lastValue: fresh}, within, recovering, noEvent},
		{"recovering within long enough", machine{phase: recovering, since: now - 55*time.Second, lastValue: fresh}, within, normal, eventRecovered},
		{"recovering no value", machine{phase: recovering, since: now - time.Hour, lastValue: now - 30*time.Second}, noValue, recovering, noEvent},
		{"recovering silent", machine{phase: recovering, since: now - time.Hour, lastValue: now - 31*time.Second}, noValue, firing, noEvent},
		{"recovering gone for long", machine{phase: recovering, missing: true, goneAt: now - time.Minute}, gone, normal, eventEnded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := tt.from
			if got := m.step(now, tt.seen, testTiming()); got != tt.event || m.phase != tt.phase {
				t.Errorf("phase %d event %d, want phase %d event %d", m.phase, got, tt.phase, tt.event)
			}
		})
	}
}

// 기준 근처에서 오르내리면 경고 전에는 경고가 되지 않고, 경고 뒤에는 복구되지
// 않는다.
func TestTransitionFlapping(t *testing.T) {
	for _, start := range []phase{normal, firing} {
		m := machine{phase: start}
		for i := range 100 {
			seen := over
			if i%2 == 1 {
				seen = within
			}
			if e := m.step(time.Duration(i)*10*time.Second, seen, testTiming()); e != noEvent {
				t.Fatalf("from phase %d: event %d at step %d", start, e, i)
			}
		}
	}
}

func TestTransitionGoneResetsWhenValueReturns(t *testing.T) {
	m := machine{phase: firing}
	step := func(at time.Duration, seen observation) event { return m.step(at, seen, testTiming()) }
	step(0, gone)
	step(50*time.Second, over)
	if e := step(time.Minute, gone); e != noEvent {
		t.Errorf("event %d right after the value disappeared again", e)
	}
	if e := step(2*time.Minute, gone); e != eventEnded {
		t.Errorf("event %d after a full minute, want ended", e)
	}
}
