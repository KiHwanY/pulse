package alert

import (
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/metric"
	"github.com/KiHwanY/pulse/internal/storage"
)

func ok(name string) metric.Container {
	return metric.Container{Name: name, State: metric.ContainerRunning, Watched: true}
}

func exit(name string, code int) metric.Container {
	return metric.Container{Name: name, State: metric.ContainerExited, ExitCode: code, Watched: true}
}

// dockerFixture는 컨테이너 수집을 켠 호스트다.
func dockerFixture(t *testing.T, rules ...Rule) *fixture {
	f := newFixture(t, rules...)
	f.in.Hosts[0].Collectors = append(f.in.Hosts[0].Collectors, collector.ProbeStatus{Name: collector.ProbeDocker, State: metric.StateUp})
	return f
}

func (f *fixture) containers(list ...metric.Container) {
	f.set(func(in *Input) { in.Hosts[0].Containers = metric.Containers{List: list} })
}

func TestManagerContainerStates(t *testing.T) {
	with := func(change func(*metric.Container)) metric.Container {
		c := ok("web")
		change(&c)
		return c
	}
	for name, tt := range map[string]struct {
		c     metric.Container
		seen  observation
		cause string
	}{
		"running":            {ok("web"), within, ""},
		"healthy":            {with(func(c *metric.Container) { c.Health = "healthy" }), within, ""},
		"starting":           {with(func(c *metric.Container) { c.Health = "starting" }), noValue, ""},
		"unhealthy":          {with(func(c *metric.Container) { c.Health = "unhealthy" }), over, "헬스체크 실패"},
		"looping":            {with(func(c *metric.Container) { c.Looping = true }), over, "재시작 반복"},
		"looping, starting":  {with(func(c *metric.Container) { c.Looping, c.Health = true, "starting" }), over, "재시작 반복"},
		"looping, off":       {with(func(c *metric.Container) { c.Looping, c.State = true, "restarting" }), over, "재시작 반복"},
		"restarting once":    {with(func(c *metric.Container) { c.State = "restarting" }), noValue, ""},
		"paused":             {with(func(c *metric.Container) { c.State = "paused" }), gone, ""},
		"dead":               {with(func(c *metric.Container) { c.State = "dead" }), gone, ""},
		"exit 1":             {exit("web", 1), over, "꺼짐(종료 코드 1)"},
		"exit 137":           {exit("web", 137), over, "꺼짐(종료 코드 137, 강제 종료 또는 메모리 부족)"},
		"unknown exit code":  {exit("web", -1), over, "꺼짐(종료 코드 알 수 없음)"},
		"exit 0":             {exit("web", 0), gone, ""},
		"exit 143":           {exit("web", 143), gone, ""},
		"stopped long ago":   {metric.Container{Name: "web", State: "exited", ExitCode: 1}, noValue, ""},
		"exit after looping": {with(func(c *metric.Container) { c.Looping, c.State = true, "exited" }), gone, ""},
	} {
		if seen, cause := observeContainer(tt.c), ContainerProblem(tt.c); seen != tt.seen || cause != tt.cause {
			t.Errorf("%s: %d %q, want %d %q", name, seen, cause, tt.seen, tt.cause)
		}
	}
}

func TestManagerContainerAlert(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := dockerFixture(t)
		stop := f.run(f)
		defer stop()
		f.containers(exit("db", 1), ok("web"))
		f.feed(110 * time.Second)
		f.expect()
		f.feed(20 * time.Second)
		f.expect("[경고] 컨테이너 이상 db")
		if !strings.Contains(f.sent[0], "원인: 꺼짐(종료 코드 1) (2분 지속)") {
			t.Errorf("message = %s", f.sent[0])
		}
		looping := ok("db")
		looping.Looping = true
		f.containers(looping, ok("web")) // 원인이 바뀌어도 새 경고가 아니다
		f.feed(10 * time.Minute)
		f.expect("[경고] 컨테이너 이상 db")
		if s := f.manager.Status(); len(s.Active) != 1 || s.Active[0].Condition != "재시작 반복" || s.Active[0].Metric != "" {
			t.Errorf("active = %+v", s.Active)
		}
		f.containers(ok("db"), ok("web"))
		f.feed(130 * time.Second)
		f.expect("[경고] 컨테이너 이상 db", "[복구] 컨테이너 이상 db")
	})
}

func TestManagerContainerRedeployAndRemoval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := dockerFixture(t)
		stop := f.run(f)
		defer stop()
		f.containers(exit("web", 137))
		f.feed(time.Minute)
		f.containers() // 다시 만들어 1분 동안 목록에 없다
		f.feed(time.Minute)
		f.containers(ok("web"))
		f.feed(5 * time.Minute)
		f.expect()

		f.containers(exit("api", 1), exit("web", 1))
		f.feed(130 * time.Second)
		f.expect("[경고] 컨테이너 이상 api", "[경고] 컨테이너 이상 web")
		f.set(func(in *Input) {
			in.Hosts[0].Containers = metric.Containers{List: []metric.Container{exit("web", 1)}, Omitted: 1}
		})
		f.feed(10 * time.Minute) // api는 상한 때문에 빠졌을 수 있다
		f.expect("[경고] 컨테이너 이상 api", "[경고] 컨테이너 이상 web")
		f.containers(exit("web", 1))
		f.feed(130 * time.Second)
		f.expect("[경고] 컨테이너 이상 api", "[경고] 컨테이너 이상 web", "[종료] 컨테이너 이상 api")
	})
}

func TestManagerContainerMuted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := dockerFixture(t)
		stop := f.run(f)
		f.containers(exit("job", 1), exit("web", 1))
		f.feed(130 * time.Second)
		stop()
		f.sent, f.muted = nil, []string{"job"}
		stop = f.run(f) // 이미 경고 중이던 것도 뺀다
		defer stop()
		f.feed(5 * time.Minute)
		f.expect()
		if s := f.manager.Status(); len(s.Active) != 1 || s.Active[0].Target != "web" {
			t.Errorf("active = %+v", s.Active)
		}
	})
}

func TestManagerContainerDockerDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rule := Rule{Name: "컨테이너 메모리", Metric: collector.MetricContainerMemPercent, When: Above, Threshold: 90, For: time.Minute, Cooldown: time.Hour}
		f := dockerFixture(t, rule)
		stop := f.run(f)
		defer stop()
		high := storage.Sample{Metric: rule.Metric, Label: "web", Value: 95}
		f.containers(exit("db", 1), ok("web"))
		f.feed(130*time.Second, high)
		f.expect("[경고] 컨테이너 메모리 web", "[경고] 컨테이너 이상 db")

		f.probe(collector.ProbeDocker, metric.StateDown, "refused")
		f.containers()
		f.feed(6 * time.Minute)
		f.expect("[경고] 컨테이너 메모리 web", "[경고] 컨테이너 이상 db", "[경고] 수집 실패 Docker")
		if last := f.sent[len(f.sent)-1]; !strings.Contains(last, "원인: Docker가 실행 중이 아님 (5분 지속)") {
			t.Errorf("message = %s", last)
		}
		// 꺼진 컨테이너는 값이 없을 뿐 사라진 것이 아니다. 삭제되면 끝낸다.
		f.sent = nil
		f.probe(collector.ProbeDocker, metric.StateUp, "")
		f.containers(exit("db", 1), exit("web", 1))
		f.feed(90 * time.Second)
		f.expect()
		f.containers(exit("db", 1))
		f.feed(2 * time.Minute)
		f.expect("[종료] 컨테이너 메모리 web")
	})
}

func TestManagerContainerCollectionTurnedOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := dockerFixture(t)
		stop := f.run(f)
		defer stop()
		f.containers(exit("db", 1))
		f.feed(130 * time.Second)
		f.set(func(in *Input) {
			probes := in.Hosts[0].Collectors
			in.Hosts[0].Collectors, in.Hosts[0].Containers = probes[:len(probes)-1], metric.Containers{}
		})
		f.feed(3 * time.Minute)
		f.expect("[경고] 컨테이너 이상 db", "[종료] 컨테이너 이상 db")
	})
}

// 규칙 20개를 모두 컨테이너 50개에 쓰는 가장 큰 구성도 버리지 않고 추적한다.
func TestManagerContainerTargetsFit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var rules []Rule
		for i := range MaxRules {
			rules = append(rules, Rule{Name: fmt.Sprint("규칙 ", i), Metric: collector.MetricContainerCPU, When: Above, Threshold: 1, For: 10 * time.Second, Cooldown: time.Hour})
		}
		f := dockerFixture(t, rules...)
		var list []metric.Container
		var samples []storage.Sample
		for i := range metric.MaxContainers {
			name := fmt.Sprintf("c%02d", i)
			c := ok(name)
			c.Health = metric.HealthUnhealthy
			list = append(list, c)
			samples = append(samples, storage.Sample{Metric: collector.MetricContainerCPU, Label: name, Value: 5})
		}
		f.containers(list...)
		f.set(func(in *Input) {
			for i := range in.Hosts[0].Collectors {
				in.Hosts[0].Collectors[i].State = storage.StateDown
			}
			for i := len(in.Hosts[0].Collectors); i < 24; i++ {
				in.Hosts[0].Collectors = append(in.Hosts[0].Collectors, collector.ProbeStatus{Name: fmt.Sprintf("disk:/%d", i), State: storage.StateDown})
			}
		})
		stop := f.run(nil)
		f.feed(6*time.Minute, samples...)
		if n := len(f.manager.Status().Active); n != MaxRules*metric.MaxContainers+24+metric.MaxContainers {
			t.Errorf("%d alerts, want 1074", n)
		}
		stop()
		if strings.Contains(f.logs.String(), "too many alert targets") {
			t.Error("some targets are ignored")
		}
	})
}

func TestSavedContainerAlertContinues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := dockerFixture(t)
		stop := f.run(f)
		f.containers(exit("db", 1))
		f.feed(130 * time.Second)
		stop()
		// 다시 시작하면 실행 중인 것을 본 적이 없는 컨테이너가 된다.
		f.containers(metric.Container{Name: "db", State: metric.ContainerExited, ExitCode: 1})
		stop = f.run(f)
		defer stop()
		f.feed(10 * time.Minute)
		f.expect("[경고] 컨테이너 이상 db")
		f.containers(ok("db"))
		f.feed(130 * time.Second)
		f.expect("[경고] 컨테이너 이상 db", "[복구] 컨테이너 이상 db")
	})
}
