package alert

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/storage"
)

// fixture는 가짜 시계 안에서 10초마다 배치를 만드는 수집기 역할을 한다.
type fixture struct {
	t     *testing.T
	start time.Time
	rules []Rule
	saved []byte
	logs  bytes.Buffer // 실행이 끝난 뒤에만 읽는다

	mu     sync.Mutex
	in     Input
	skew   time.Duration // 벽시계의 어긋남
	sent   []string
	sentAt []time.Duration
	reply  func(n int) error // n번째(0부터) 발송의 결과
	block  bool              // 발송이 ctx가 끝날 때까지 멈춘다

	manager *Manager
}

func testRule() Rule {
	return Rule{Name: "디스크 사용률", Metric: collector.MetricDiskPercent, When: Above, Threshold: 90, For: time.Minute, Cooldown: time.Hour}
}

func newFixture(t *testing.T, rules ...Rule) *fixture {
	f := &fixture{t: t, start: time.Now(), rules: rules}
	f.in.Storage.State = storage.StateUp
	for _, name := range []string{"cpu", "memory", "swap", "network", "disk", "disk:/", "disk:/data"} {
		f.in.Collectors = append(f.in.Collectors, collector.ProbeStatus{Name: name, State: storage.StateUp})
	}
	return f
}

func (f *fixture) Send(ctx context.Context, text string) error {
	f.mu.Lock()
	n := len(f.sent)
	f.sent = append(f.sent, text)
	f.sentAt = append(f.sentAt, time.Since(f.start))
	reply, block := f.reply, f.block
	f.mu.Unlock()
	if block {
		<-ctx.Done()
		return ctx.Err()
	}
	if reply != nil {
		return reply(n)
	}
	return nil
}

// run은 Manager를 띄우고 멈추는 함수를 반환한다.
func (f *fixture) run(sender Sender) (stop func()) {
	f.t.Helper()
	m, err := New(Options{
		Host: "web-1", Interval: 10 * time.Second, Rules: f.rules, Location: time.FixedZone("KST", 9*60*60),
		Input: func() Input {
			f.mu.Lock()
			defer f.mu.Unlock()
			in := f.in
			in.Collectors = slices.Clone(in.Collectors)
			return in
		},
		Read: func() (time.Time, time.Duration) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return time.Now().Add(f.skew), time.Since(f.start)
		},
		Sender: sender, Missing: []string{"CHAT_ID"}, Saved: f.saved,
		Save:   func(state []byte) { f.mu.Lock(); f.saved = state; f.mu.Unlock() },
		Logger: slog.New(slog.NewTextHandler(&f.logs, nil)),
	})
	if err != nil {
		f.t.Fatal(err)
	}
	f.manager = m
	ctx, cancel := context.WithCancel(f.t.Context())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	return func() { cancel(); <-done }
}

func (f *fixture) set(change func(in *Input)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(&f.in)
}

func (f *fixture) probe(name string, state storage.State, reason string) {
	f.set(func(in *Input) {
		for i := range in.Collectors {
			if in.Collectors[i].Name == name {
				in.Collectors[i].State, in.Collectors[i].Reason = state, reason
			}
		}
	})
}

// feed는 d 동안 주기마다 같은 값을 담은 배치를 만든다.
func (f *fixture) feed(d time.Duration, samples ...storage.Sample) {
	for range int(d / (10 * time.Second)) {
		f.set(func(in *Input) {
			in.Latest = storage.Batch{Host: "web-1", At: time.Now().Add(f.skew), Samples: samples}
		})
		time.Sleep(10 * time.Second)
	}
	synctest.Wait()
}

func disk(path string, value float64) storage.Sample {
	return storage.Sample{Metric: collector.MetricDiskPercent, Label: path, Value: value}
}

// titles는 받은 메시지에서 "[경고] 이름 대상" 꼴만 뽑는다.
func (f *fixture) titles() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, text := range f.sent {
		for part := range strings.SplitSeq(text, "\n\n") {
			lines := strings.Split(part, "\n")
			title := strings.Replace(lines[0], " web-1 ·", "", 1)
			if len(lines) > 1 && strings.HasPrefix(lines[1], "대상: ") {
				title += " " + strings.TrimPrefix(lines[1], "대상: ")
			}
			out = append(out, title)
		}
	}
	return out
}

func (f *fixture) expect(want ...string) {
	f.t.Helper()
	if got := f.titles(); !slices.Equal(got, want) {
		f.t.Errorf("sent %q, want %q", got, want)
	}
}

func TestManagerFiresRemindsAndRecoversPerLabel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, testRule())
		stop := f.run(f)
		defer stop()
		f.feed(50*time.Second, disk("/", 10), disk("/data", 90))
		f.expect()
		f.feed(20*time.Second, disk("/", 10), disk("/data", 92.3))
		f.expect("[경고] 디스크 사용률 /data")
		if s := f.manager.Status(); len(s.Active) != 1 || s.Active[0].Condition != "90 % 이상" || s.Active[0].Target != "/data" ||
			s.Delivery.State != DeliveryUp || s.Rules != 1 || s.NoValue != nil {
			t.Errorf("status = %+v", s)
		}
		f.feed(59*time.Minute, disk("/", 95), disk("/data", 94))
		f.expect("[경고] 디스크 사용률 /data", "[경고] 디스크 사용률 /")
		f.feed(3*time.Minute, disk("/", 95), disk("/data", 94))
		f.expect("[경고] 디스크 사용률 /data", "[경고] 디스크 사용률 /", "[계속] 디스크 사용률 /data", "[계속] 디스크 사용률 /")
		f.feed(50*time.Second, disk("/", 95), disk("/data", 71))
		if s := f.manager.Status(); len(s.Active) != 2 || !s.Active[0].Recovering || s.Active[1].Recovering {
			t.Errorf("status while recovering = %+v", s)
		}
		f.feed(30*time.Second, disk("/", 95), disk("/data", 71))
		if got := f.titles(); len(got) != 5 || got[4] != "[복구] 디스크 사용률 /data" {
			t.Errorf("sent %q", got)
		}
	})
}

func TestManagerMissingValues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, testRule())
		stop := f.run(f)
		defer stop()
		f.feed(80*time.Second, disk("/data", 95))
		f.expect("[경고] 디스크 사용률 /data")

		// 수집이 실패하면 복구도 재알림도 하지 않고, 실패를 따로 알린다.
		f.probe("disk:/data", storage.StateDown, "stuck")
		f.feed(4*time.Minute + 50*time.Second)
		f.expect("[경고] 디스크 사용률 /data")
		if s := f.manager.Status(); !slices.Equal(s.NoValue, []string{"디스크 사용률"}) {
			t.Errorf("rules without a value = %q", s.NoValue)
		}
		f.feed(2 * time.Hour)
		f.expect("[경고] 디스크 사용률 /data", "[경고] 수집 실패 디스크 /data")

		// 마운트를 해제하면 둘 다 끝난다. 복구라고 하지 않는다.
		f.set(func(in *Input) { in.Collectors = in.Collectors[:6] })
		f.feed(6 * time.Minute)
		f.expect("[경고] 디스크 사용률 /data", "[경고] 수집 실패 디스크 /data", "[종료] 디스크 사용률 /data", "[종료] 수집 실패 디스크 /data")
		if s := f.manager.Status(); len(s.Active) != 0 {
			t.Errorf("status = %+v", s)
		}
	})
}

func TestManagerReportsCollectionAndStorageFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		stop := f.run(f)
		defer stop()
		f.feed(time.Minute)

		// 한꺼번에 생긴 실패는 메시지 하나로 묶는다.
		f.probe("cpu", storage.StateDown, "timeout")
		f.probe("network", storage.StateDown, "error")
		f.set(func(in *Input) { in.Storage.Queued = 4 }) // 실패를 알리지 않고 멈춤
		f.feed(4*time.Minute + 50*time.Second)
		time.Sleep(9 * time.Second)
		f.expect() // 5분이 되기 전에는 보내지 않는다
		f.feed(10 * time.Second)
		f.expect("[경고] 수집 실패 CPU", "[경고] 수집 실패 네트워크", "[경고] 저장 실패")
		if len(f.sent) != 1 || !strings.Contains(f.sent[0], "원인: 시간 초과 (5분 지속)") || !strings.Contains(f.sent[0], "원인: 저장 지연 (5분 지속)") {
			t.Errorf("messages = %q", f.sent)
		}
		f.probe("cpu", storage.StateUp, "")
		f.probe("network", storage.StateUp, "")
		f.set(func(in *Input) { in.Storage.Queued = 0 })
		f.feed(6 * time.Minute)
		if got := f.titles(); len(got) != 6 || got[5] != "[복구] 저장 실패" {
			t.Errorf("sent %q", got)
		}

		// 새 배치가 오지 않으면 3주기 뒤부터 수집 멈춤으로 본다.
		time.Sleep(5*time.Minute + 10*time.Second)
		if got := f.titles(); len(got) != 6 {
			t.Errorf("sent too early: %q", got)
		}
		time.Sleep(20 * time.Second)
		if got := f.titles(); len(got) != 7 || got[6] != "[경고] 수집 멈춤" {
			t.Errorf("sent %q", got)
		}
	})
}

func TestManagerIgnoresWallClockJumps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, testRule())
		stop := f.run(f)
		defer stop()
		f.feed(30*time.Second, disk("/", 95))
		for _, skew := range []time.Duration{24 * time.Hour, -24 * time.Hour} {
			f.mu.Lock()
			f.skew = skew
			f.mu.Unlock()
			f.feed(10*time.Second, disk("/", 95))
			f.expect()
		}
		f.feed(20*time.Second, disk("/", 95))
		f.expect("[경고] 디스크 사용률 /")
		f.mu.Lock()
		f.skew = 48 * time.Hour
		f.mu.Unlock()
		f.feed(10*time.Minute, disk("/", 95))
		f.expect("[경고] 디스크 사용률 /")
	})
}

func TestManagerRestart(t *testing.T) {
	const fired = "[경고] 디스크 사용률 /"
	tests := []struct {
		name   string
		change func(f *fixture)
		after  float64
		want   []string
	}{
		{"still over", nil, 95, []string{fired}},
		{"recovered meanwhile", nil, 10, []string{fired, "[복구] 디스크 사용률 /"}},
		{"threshold raised", func(f *fixture) { f.rules[0].Threshold = 99 }, 95, []string{fired, "[복구] 디스크 사용률 /"}},
		{"rule removed", func(f *fixture) { f.rules = nil }, 95, []string{fired}},
		{"rule renamed", func(f *fixture) { f.rules[0].Name = "다른 이름" }, 95, []string{fired, "[경고] 다른 이름 /"}},
		{"clock moved back", func(f *fixture) { f.skew = -24 * time.Hour }, 95, []string{fired}},
		{"corrupt state", func(f *fixture) { f.saved = []byte("{") }, 95, []string{fired, fired}},
		{"newer state", func(f *fixture) { f.saved = []byte(`{"version":2}`) }, 95, []string{fired, fired}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(t, testRule())
				stop := f.run(f)
				f.feed(80*time.Second, disk("/", 95))
				stop()
				time.Sleep(10 * time.Minute) // 꺼져 있는 동안
				if tt.change != nil {
					tt.change(f)
				}
				stop = f.run(f)
				defer stop()
				f.feed(3*time.Minute, disk("/", tt.after))
				f.expect(tt.want...)
			})
		})
	}
}

func TestManagerCooldownContinuesAfterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, testRule())
		stop := f.run(f)
		f.feed(80*time.Second, disk("/", 95))
		stop()
		time.Sleep(58 * time.Minute)
		stop = f.run(f)
		defer stop()
		f.feed(30*time.Second, disk("/", 95))
		f.expect("[경고] 디스크 사용률 /")
		f.feed(2*time.Minute, disk("/", 95))
		f.expect("[경고] 디스크 사용률 /", "[계속] 디스크 사용률 /")
	})
}

func TestManagerWithoutTelegram(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, testRule())
		stop := f.run(nil)
		f.feed(3*time.Minute, disk("/", 95))
		s := f.manager.Status()
		if len(s.Active) != 1 || s.Delivery != (DeliveryStatus{State: DeliveryOff, Reason: "CHAT_ID"}) {
			t.Errorf("status = %+v", s)
		}
		stop()
		stop = f.run(f) // 텔레그램을 설정하고 다시 켰다
		defer stop()
		f.feed(30*time.Second, disk("/", 95))
		f.expect("[경고] 디스크 사용률 /")
	})
}

// 발송이 실패하는 동안 재시작했을 때 남아 있던 [경고]의 처리다.
func TestManagerRestartWithUnsentAlert(t *testing.T) {
	tests := []struct {
		name    string
		between func(f *fixture)
		want    []string
	}{
		{"telegram removed and added", func(f *fixture) {
			stop := f.run(nil)
			f.feed(30*time.Second, disk("/", 95))
			stop()
		}, []string{"[경고] 디스크 사용률 /"}},
		{"rule removed", func(f *fixture) { f.rules = nil }, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(t, testRule())
				f.block = true
				stop := f.run(f)
				f.feed(80*time.Second, disk("/", 95))
				stop()
				tt.between(f)
				f.block, f.sent = false, nil
				stop = f.run(f)
				defer stop()
				f.feed(3*time.Minute, disk("/", 95))
				f.expect(tt.want...)
			})
		})
	}
}

func TestManagerEndsAlertsGoneWhileStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, testRule())
		stop := f.run(f)
		f.feed(80*time.Second, disk("/data", 95))
		stop()
		f.set(func(in *Input) { in.Collectors = in.Collectors[:6] })
		stop = f.run(f)
		defer stop()
		f.feed(3*time.Minute, disk("/", 10))
		f.expect("[경고] 디스크 사용률 /data", "[종료] 디스크 사용률 /data")
	})
}

// 보내는 중인 알림은 목록이 넘쳐도 버리지 않고, 버린 수는 재시작해도 남는다.
func TestManagerKeepsInflightAlertsWhenFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, testRule())
		hold := make(chan struct{})
		f.reply = func(n int) error {
			if n == 0 {
				<-hold
				return nil
			}
			return &SendError{Reason: ReasonNetwork}
		}
		stop := f.run(f)
		f.feed(80*time.Second, disk("/first", 95))
		samples := []storage.Sample{disk("/first", 95)}
		for i := range 130 {
			samples = append(samples, disk(fmt.Sprintf("/d%03d", i), 95))
		}
		f.feed(80*time.Second, samples...)
		close(hold)
		f.feed(20*time.Second, samples...)
		stop()

		f.reply, f.sent = nil, nil
		stop = f.run(f)
		defer stop()
		f.feed(time.Minute, samples...)
		got := f.titles()
		if len(got) < 99 || got[0] != "[경고] 디스크 사용률 /d031" || !strings.HasSuffix(f.sent[0], "버린 알림 31건") {
			t.Errorf("%d alerts: %q", len(got), f.sent)
		}
	})
}

func TestManagerRetriesWithoutLosingAlerts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, testRule())
		replies := []error{
			&SendError{Reason: ReasonNetwork}, &SendError{Reason: ReasonServer, Status: 500}, errors.New("unexpected"),
			&SendError{Reason: ReasonRateLimited, Status: 429, RetryAfter: 7 * time.Second},
			&SendError{Reason: ReasonAuth, Status: 401}, &SendError{Reason: ReasonTimeout},
		}
		f.reply = func(n int) error {
			if n < len(replies) {
				return replies[n]
			}
			return nil
		}
		stop := f.run(f)
		f.feed(80*time.Second, disk("/", 95))
		if s := f.manager.Status(); s.Delivery.State != DeliveryDown || s.Delivery.Queued != 1 {
			t.Errorf("status while failing = %+v", s.Delivery)
		}
		f.feed(10*time.Minute, disk("/", 95))
		stop()

		var gaps []time.Duration
		for i := 1; i < len(f.sentAt); i++ {
			gaps = append(gaps, (f.sentAt[i]-f.sentAt[i-1])/time.Second)
			if f.sent[i] != f.sent[0] {
				t.Errorf("retry %d sent a different message: %q", i, f.sent[i])
			}
		}
		if want := []time.Duration{1, 2, 4, 7, 300, 32}; !slices.Equal(gaps, want) {
			t.Errorf("gaps = %v, want %v", gaps, want)
		}
		if s := f.manager.Status(); s.Delivery.State != DeliveryUp || s.Delivery.Queued != 0 || s.Delivery.LastSuccess.IsZero() {
			t.Errorf("status = %+v", s.Delivery)
		}
		if n := strings.Count(f.logs.String(), "telegram delivery"); n != 3 || !strings.Contains(f.logs.String(), "reason=auth") {
			t.Errorf("%d delivery logs, want the first failure, auth and the recovery: %s", n, f.logs.String())
		}
	})
}

func TestManagerKeepsEvaluatingWhileSenderHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, testRule())
		f.block = true
		stop := f.run(f)
		f.feed(80*time.Second, disk("/", 95))
		f.feed(5*time.Hour, disk("/", 95), disk("/data", 95))
		// 재알림 시각이 여러 번 지났지만 대상마다 하나만 기다린다.
		if s := f.manager.Status(); len(s.Active) != 2 || s.Delivery.Queued != 2 {
			t.Errorf("status = %+v", s)
		}
		stop() // 멈춘 요청도 ctx로 끝난다

		f.block, f.sent = false, nil
		stop = f.run(f)
		defer stop()
		f.feed(30*time.Second, disk("/", 95), disk("/data", 95))
		f.expect("[경고] 디스크 사용률 /", "[경고] 디스크 사용률 /data")
	})
}

func TestManagerLimitsOutbox(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rule := testRule()
		f := newFixture(t, rule)
		f.reply = func(int) error { return &SendError{Reason: ReasonAuth, Status: 401} }
		stop := f.run(f)
		defer stop()
		var samples []storage.Sample
		for i := range 130 {
			samples = append(samples, disk(fmt.Sprintf("/d%03d", i), 95))
		}
		f.feed(80*time.Second, samples...)
		if s := f.manager.Status(); s.Delivery.Queued != 100 || s.Delivery.Dropped != 30 {
			t.Fatalf("delivery = %+v", s.Delivery)
		}
		f.mu.Lock()
		f.reply, f.sent = nil, nil
		f.mu.Unlock()
		f.feed(6*time.Minute, samples...)
		if len(f.sent) < 2 || !strings.HasSuffix(f.sent[0], "보내지 못하고 버린 알림 30건") || strings.Contains(f.sent[1], "버린 알림") {
			t.Errorf("messages = %q", f.sent)
		}
		next := 30 // 가장 오래된 것부터 버렸고 순서는 그대로다
		for _, title := range f.titles() {
			if strings.HasPrefix(title, "[경고]") {
				if want := fmt.Sprintf("[경고] 디스크 사용률 /d%03d", next); title != want {
					t.Fatalf("got %q, want %q", title, want)
				}
				next++
			}
		}
		if next != 130 {
			t.Errorf("last alert is %d", next-1)
		}
		for i := 1; i < len(f.sentAt); i++ {
			if gap := f.sentAt[i] - f.sentAt[i-1]; gap < sendInterval {
				t.Errorf("messages %d apart %s", i, gap)
			}
		}
	})
}

func TestManagerLimitsTargets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, testRule())
		stop := f.run(nil)
		var samples []storage.Sample
		for i := range maxTargets + 50 {
			samples = append(samples, disk(fmt.Sprintf("/d%03d", i), 95))
		}
		f.feed(3*time.Minute, samples...)
		stop()
		if n := len(f.manager.Status().Active); n != maxTargets {
			t.Errorf("%d alerts, want %d", n, maxTargets)
		}
		if n := strings.Count(f.logs.String(), "too many alert targets"); n != 1 {
			t.Errorf("%d warnings", n)
		}
	})
}

func TestManagerSavesOnlyChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, testRule())
		stop := f.run(f)
		defer stop()
		f.feed(10*time.Minute, disk("/", 10))
		if f.saved != nil {
			t.Errorf("saved %s although nothing happened", f.saved)
		}
		f.feed(80*time.Second, disk("/", 95))
		before := &f.saved[0]
		f.feed(10*time.Minute, disk("/", 96))
		if before != &f.saved[0] {
			t.Error("saved again although the alert did not change")
		}
	})
}

func TestManagerRequiresOptions(t *testing.T) {
	if _, err := New(Options{Host: "h"}); err == nil {
		t.Error("New succeeded without required options")
	}
}
