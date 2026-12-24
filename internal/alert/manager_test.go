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
	"github.com/KiHwanY/pulse/internal/hosts"
	"github.com/KiHwanY/pulse/internal/storage"
)

// fixture는 가짜 시계 안에서 10초마다 배치를 만드는 수집기 역할을 한다.
type fixture struct {
	t     *testing.T
	start time.Time
	rules []Rule
	muted []string
	saved []byte
	logs  bytes.Buffer // 실행이 끝난 뒤에만 읽는다

	mu     sync.Mutex
	in     Input
	batch  []time.Duration // 호스트별로 마지막 배치를 받은 때
	skew   time.Duration   // 벽시계의 어긋남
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
	f.addHost("web-1", true)
	for _, name := range []string{"cpu", "memory", "swap", "network", "disk", "disk:/", "disk:/data"} {
		f.in.Hosts[0].Collectors = append(f.in.Hosts[0].Collectors, collector.ProbeStatus{Name: name, State: storage.StateUp})
	}
	return f
}

func (f *fixture) addHost(name string, local bool) {
	f.in.Hosts = append(f.in.Hosts, hosts.Status{Name: name, Local: local, State: storage.StateUp, Interval: 10 * time.Second})
	f.batch = append(f.batch, 0)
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
		Rules: f.rules, Muted: f.muted, Location: time.FixedZone("KST", 9*60*60),
		Input: func() Input {
			f.mu.Lock()
			defer f.mu.Unlock()
			in := f.in
			in.Hosts = slices.Clone(in.Hosts)
			for i := range in.Hosts {
				in.Hosts[i].Collectors = slices.Clone(in.Hosts[i].Collectors)
				in.Hosts[i].BatchAge = time.Since(f.start) - f.batch[i]
			}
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
		for i, p := range in.Hosts[0].Collectors {
			if p.Name == name {
				in.Hosts[0].Collectors[i].State, in.Hosts[0].Collectors[i].Reason = state, reason
			}
		}
	})
}

// feed는 d 동안 주기마다 살아 있는 모든 호스트에 같은 값을 담은 배치를 만든다.
func (f *fixture) feed(d time.Duration, samples ...storage.Sample) {
	for range int(d / (10 * time.Second)) {
		f.set(func(in *Input) {
			for i := range in.Hosts {
				if h := &in.Hosts[i]; h.State == storage.StateUp {
					h.Latest = storage.Batch{Host: h.Name, At: time.Now().Add(f.skew), Samples: samples}
					h.LastSeen, f.batch[i] = time.Now(), time.Since(f.start)
				}
			}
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
			s.Delivery.State != DeliveryUp || s.Rules["web-1"].Count != 1 || s.Rules["web-1"].NoValue != nil {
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
		if s := f.manager.Status(); !slices.Equal(s.Rules["web-1"].NoValue, []string{"디스크 사용률"}) {
			t.Errorf("rules = %+v", s.Rules)
		}
		f.feed(2 * time.Hour)
		f.expect("[경고] 디스크 사용률 /data", "[경고] 수집 실패 디스크 /data")

		// 마운트를 해제하면 둘 다 끝난다. 복구라고 하지 않는다.
		f.set(func(in *Input) { in.Hosts[0].Collectors = in.Hosts[0].Collectors[:6] })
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
		f.set(func(in *Input) { in.Storage.Delayed = true }) // 실패를 알리지 않고 멈춤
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
		f.set(func(in *Input) { in.Storage.Delayed = false })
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
		{"newer state", func(f *fixture) { f.saved = []byte(`{"version":3}`) }, 95, []string{fired, fired}},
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
		f.set(func(in *Input) { in.Hosts[0].Collectors = in.Hosts[0].Collectors[:6] })
		stop = f.run(f)
		defer stop()
		f.feed(3*time.Minute, disk("/", 10))
		f.expect("[경고] 디스크 사용률 /data", "[종료] 디스크 사용률 /data")
	})
}

func disks(n int) (samples []storage.Sample) {
	for i := range n {
		samples = append(samples, disk(fmt.Sprintf("/d%03d", i), 95))
	}
	return samples
}

// 보내는 중인 알림은 목록이 넘쳐도 버리지 않고, 버린 수는 재시작해도 남는다.
func TestManagerKeepsInflightAlertsWhenFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, testRule())
		f.addHost("web-2", false)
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
		samples := append([]storage.Sample{disk("/first", 95)}, disks(265)...)
		f.feed(80*time.Second, samples...) // 2건을 보내는 중에 530건이 더 생긴다
		close(hold)
		f.feed(20*time.Second, samples...)
		stop()

		f.reply, f.sent = nil, nil
		stop = f.run(f)
		defer stop()
		f.feed(2*time.Minute, samples...)
		got := f.titles()
		if len(got) < 498 || got[0] != "[경고] 디스크 사용률 /d032" || !strings.HasSuffix(f.sent[0], "버린 알림 32건") {
			t.Errorf("%d alerts, first %q", len(got), f.sent[0])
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

// 호스트 하나의 이론상 최대인 343건이 한꺼번에 생겨도 버리지 않는다.
func TestManagerKeepsEveryAlertOfOneHost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, testRule())
		f.reply = func(int) error { return &SendError{Reason: ReasonAuth, Status: 401} }
		stop := f.run(f)
		defer stop()
		f.feed(80*time.Second, disks(343)...)
		if s := f.manager.Status(); s.Delivery.Queued != 343 || s.Delivery.Dropped != 0 {
			t.Fatalf("delivery = %+v", s.Delivery)
		}
		f.mu.Lock()
		f.reply, f.sent, f.sentAt = nil, nil, nil
		f.mu.Unlock()
		f.feed(6*time.Minute, disks(343)...)
		var fired []string
		for _, title := range f.titles() {
			if strings.HasPrefix(title, "[경고]") {
				fired = append(fired, title)
			}
		}
		if len(fired) != 343 || !slices.IsSorted(fired) || strings.Contains(strings.Join(f.sent, ""), "버린 알림") {
			t.Errorf("%d alerts arrived", len(fired))
		}
		for i := 1; i < len(f.sentAt); i++ {
			if gap := f.sentAt[i] - f.sentAt[i-1]; gap < sendInterval {
				t.Errorf("messages %d apart %s", i, gap)
			}
		}
	})
}

func TestManagerDropsRemindersFirst(t *testing.T) {
	m := &Manager{Options: Options{Logger: slog.New(slog.DiscardHandler)}}
	for i := range maxOutbox {
		kind := eventFiring
		if i == 5 || i == 300 {
			kind = eventOngoing
		}
		m.outbox = append(m.outbox, notice{Kind: kind.kind(), Label: fmt.Sprint(i)})
	}
	m.inflight = 10
	add := func(e event) bool {
		ok := m.makeRoom(e)
		if ok {
			m.outbox = append(m.outbox, notice{Kind: e.kind(), Label: "new"})
		}
		return ok
	}
	find := func(label string) bool {
		return slices.ContainsFunc(m.outbox, func(n notice) bool { return n.Label == label })
	}
	if !add(eventRecovered) || find("300") || !find("5") || !find("10") { // 보내는 중인 5번은 건드리지 않는다
		t.Error("the waiting reminder must go first")
	}
	if !add(eventFiring) || find("10") || !find("9") {
		t.Error("the oldest waiting alert must go next")
	}
	if add(eventOngoing) || !find("11") {
		t.Error("a reminder must not replace an alert")
	}
	if len(m.outbox) != maxOutbox || m.delivery.Dropped != 3 || m.unreported != 3 {
		t.Errorf("%d alerts, dropped %d", len(m.outbox), m.delivery.Dropped)
	}
}

func TestManagerLimitsTargetsPerHost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, testRule())
		f.addHost("web-2", false)
		stop := f.run(nil)
		f.feed(3*time.Minute, disks(maxTargets+50)...)
		stop()
		count := map[string]int{}
		for _, a := range f.manager.Status().Active {
			count[a.Host]++
		}
		if count["web-1"] != maxTargets || count["web-2"] != maxTargets {
			t.Errorf("alerts = %v, want %d each", count, maxTargets)
		}
		if n := strings.Count(f.logs.String(), "too many alert targets"); n != 2 {
			t.Errorf("%d warnings", n)
		}
	})
}

func (f *fixture) state(i int, state storage.State) {
	f.set(func(in *Input) { in.Hosts[i].State = state })
}

func TestManagerHostDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, testRule())
		f.addHost("web-2", false)
		f.in.Hosts[1].Collectors = []collector.ProbeStatus{{Name: "cpu", State: storage.StateDown, Reason: "error"}}
		stop := f.run(f)
		defer stop()
		f.feed(50*time.Second, disk("/", 95))
		f.set(func(in *Input) { in.Hosts[0].Latest.Samples = nil })
		f.state(1, storage.StateDown) // 지속 중이던 임계값과 수집 실패는 조용해진다
		time.Sleep(119 * time.Second)
		synctest.Wait()
		f.expect()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if len(f.sent) != 1 || !strings.HasPrefix(f.sent[0], "[경고] web-2 · 호스트 응답 없음\n마지막 수신: 2000-01-01 09:00:40 KST (2분 지속)\n시작: ") {
			t.Fatalf("messages = %q", f.sent)
		}

		f.set(func(in *Input) { in.Hosts[0].State = storage.StateDown }) // 이 서버의 수집 멈춤이 섞이지 않게 한다
		time.Sleep(4*time.Hour + 10*time.Second)
		synctest.Wait()
		f.expect("[경고] web-2 · 호스트 응답 없음", "[계속] web-2 · 호스트 응답 없음")

		f.state(1, storage.StateUp)
		f.feed(130*time.Second, disk("/", 10))
		if got := f.titles(); len(got) != 3 || got[2] != "[복구] web-2 · 호스트 응답 없음" {
			t.Errorf("sent %q", got)
		}
	})
}

// 경고 중이던 다른 알림은 다운된 동안 유지하되 다시 알리지 않고, 살아나면 이어서
// 판단한다.
func TestManagerPausesOtherAlertsWhileDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, testRule())
		f.addHost("web-2", false)
		f.rules[0].Host = "web-2"
		stop := f.run(f)
		defer stop()
		f.feed(80*time.Second, disk("/", 95))
		f.state(1, storage.StateDown)
		f.feed(3*time.Hour, disk("/", 95))
		f.expect("[경고] web-2 · 디스크 사용률 /", "[경고] web-2 · 호스트 응답 없음")
		if s := f.manager.Status(); len(s.Active) != 2 || s.Active[0].Host != "web-2" || s.Rules["web-1"].Count != 0 || s.Rules["web-2"].Count != 1 {
			t.Errorf("status = %+v", s)
		}
		f.state(1, storage.StateUp)
		f.feed(3*time.Minute, disk("/", 10))
		if got := f.titles(); len(got) != 4 || !strings.HasPrefix(got[2], "[복구]") || !strings.HasPrefix(got[3], "[복구]") {
			t.Errorf("sent %q", got)
		}
	})
}

func TestManagerManyHostsDownInOneMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, DefaultRules()...)
		for i := range hosts.MaxNames {
			f.addHost(fmt.Sprintf("host-%02d", i), false)
			f.in.Hosts[i+1].State = storage.StateUnknown
		}
		stop := f.run(f)
		defer stop()
		f.feed(5 * time.Minute)
		f.expect() // 확인 중에는 알리지 않는다
		for i := range hosts.MaxNames {
			f.state(i+1, storage.StateDown)
		}
		f.feed(3 * time.Minute)
		if len(f.sent) != 1 || strings.Count(f.sent[0], "[경고]") != hosts.MaxNames || strings.Count(f.sent[0], "서버가 시작된 뒤 보고 없음") != hosts.MaxNames {
			t.Errorf("messages = %q", f.sent)
		}
	})
}

// 호스트마다 자기 주기로 값이 오래됐는지 판단한다.
func TestManagerUsesEachHostsInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		f.addHost("web-2", false)
		f.in.Hosts[1].Interval = time.Minute
		stop := f.run(f)
		defer stop()
		f.feed(10 * time.Second)
		time.Sleep(5*time.Minute + 45*time.Second)
		synctest.Wait()
		f.expect("[경고] 수집 멈춤") // 3 × 10초 + 5분
		f.set(func(in *Input) { in.Hosts[1].Skew = time.Hour })
		time.Sleep(2*time.Minute + 30*time.Second)
		synctest.Wait()
		f.expect("[경고] 수집 멈춤", "[경고] web-2 · 수집 멈춤") // 3 × 60초 + 5분
		if !strings.Contains(f.sent[1], "원인: 시계가 어긋남") {
			t.Errorf("message = %q", f.sent[1])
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
	if _, err := New(Options{}); err == nil {
		t.Error("New succeeded without required options")
	}
}

// 3단계의 상태에는 호스트가 없다. 모두 이 서버의 것으로 이어받는다.
func TestSavedVersion1(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, testRule())
		f.addHost("web-2", false)
		f.saved = fmt.Appendf(nil, `{"version":1,"active":[{"name":"디스크 사용률","metric":"disk.used_percent","label":"/","condition":"90 %% 이상",
			"since":%[1]q,"last_notified":%[1]q}],"outbox":[{"kind":"firing","name":"저장 실패","condition":"오류","hold_seconds":300,"at":%[1]q,"started":%[1]q}]}`,
			time.Now().UTC().Format(time.RFC3339))
		stop := f.run(f)
		defer stop()
		f.set(func(in *Input) { in.Hosts[1].State = storage.StateUnknown })
		f.feed(3*time.Minute, disk("/", 95))
		f.expect("[경고] 저장 실패")
		f.feed(2*time.Minute, disk("/", 10))
		f.expect("[경고] 저장 실패", "[복구] 디스크 사용률 /")
		if !strings.Contains(string(f.saved), `"version":2`) {
			t.Errorf("saved %s", f.saved)
		}
	})
}

func TestSavedHosts(t *testing.T) {
	const fired, firedRemote = "[경고] 디스크 사용률 /", "[경고] web-2 · 디스크 사용률 /"
	for _, tt := range []struct {
		name   string
		change func(f *fixture)
		want   []string
	}{
		{"same", func(*fixture) {}, []string{fired, firedRemote}},
		{"this server renamed", func(f *fixture) { f.in.Hosts[0].Name = "new-name" }, []string{fired, firedRemote}},
		{"host removed", func(f *fixture) { f.in.Hosts, f.batch = f.in.Hosts[:1], f.batch[:1] }, []string{fired, firedRemote}},
		{"host renamed", func(f *fixture) { f.in.Hosts[1].Name = "web-3" }, []string{fired, firedRemote, "[경고] web-3 · 디스크 사용률 /"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(t, testRule())
				f.addHost("web-2", false)
				stop := f.run(f)
				f.feed(80*time.Second, disk("/", 95))
				stop()
				tt.change(f)
				stop = f.run(f)
				f.feed(3*time.Minute, disk("/", 95))
				stop()
				f.expect(tt.want...)
				if removed := len(f.in.Hosts) == 1; removed && strings.Contains(string(f.saved), "web-2") {
					t.Errorf("saved %s", f.saved)
				}
			})
		})
	}
}

// 응답 없음 경고는 서버를 다시 시작해도 다시 보내지 않는다.
func TestSavedHostDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		f.addHost("web-2", false)
		f.in.Hosts[1].State = storage.StateDown
		stop := f.run(f)
		f.feed(3 * time.Minute)
		stop()
		f.in.Hosts[1].State = storage.StateUnknown
		stop = f.run(f)
		defer stop()
		f.feed(90 * time.Second)
		f.state(1, storage.StateDown)
		f.feed(10 * time.Minute)
		f.expect("[경고] web-2 · 호스트 응답 없음")
		f.state(1, storage.StateUp)
		f.feed(150 * time.Second)
		f.expect("[경고] web-2 · 호스트 응답 없음", "[복구] web-2 · 호스트 응답 없음")
	})
}
