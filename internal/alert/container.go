package alert

import (
	"slices"
	"strconv"

	"github.com/KiHwanY/pulse/internal/hosts"
	"github.com/KiHwanY/pulse/internal/metric"
)

// ContainerProblem은 컨테이너에 있는 이상을 적는다. 없으면 빈 문자열이다.
// Pulse가 실행 중인 것을 본 적이 없는 컨테이너는 예전부터 꺼져 있던 것이라 이상으로
// 보지 않는다.
func ContainerProblem(c metric.Container) string {
	switch {
	case c.State == metric.ContainerRunning && c.Health == metric.HealthUnhealthy:
		return "헬스체크 실패"
	case c.Looping && (c.State == metric.ContainerRunning || c.State == metric.ContainerRestarting):
		return "재시작 반복"
	case !c.Failed() || !c.Watched:
		return ""
	case c.ExitCode == 137: // docker stop이 10초를 넘겨도 137이라 구별할 수 없다
		return "꺼짐(종료 코드 137, 강제 종료 또는 메모리 부족)"
	case c.ExitCode < 0:
		return "꺼짐(종료 코드 알 수 없음)"
	default:
		return "꺼짐(종료 코드 " + strconv.Itoa(c.ExitCode) + ")"
	}
}

func observeContainer(c metric.Container) observation {
	switch {
	case ContainerProblem(c) != "":
		return over
	case c.State == metric.ContainerRunning && c.Health != metric.HealthStarting:
		return within
	case c.State == metric.ContainerRunning, c.State == metric.ContainerRestarting, c.Failed():
		return noValue // 아직 알 수 없거나, 예전부터 꺼져 있었다
	default:
		return gone // 일시 중지나 정상 종료는 의도한 것이다
	}
}

// containerAbsence는 컨테이너가 목록에 없거나 값이 없는 이유를 구별한다. 정상
// 종료한 것과 삭제된 것은 목록에서 빠진다.
func containerAbsence(s hosts.Status, name string) observation {
	docker, on := s.Docker()
	listed := slices.ContainsFunc(s.Containers.List, func(c metric.Container) bool { return c.Name == name })
	switch {
	case !on && probeUp(s.Collectors, "disk"): // 컨테이너 수집을 껐다
		return gone
	case on && docker.State == metric.StateUp && !listed && s.Containers.Omitted == 0:
		return gone
	default:
		return noValue
	}
}

// evaluateContainers는 컨테이너마다 대상 하나를 둔다. 원인이 바뀌어도 새 경고를
// 보내지 않는다. Docker를 읽지 못하면 목록이 비어 있어 모두 값 없음이 되고,
// 수집 실패 하나만 알린다.
func (m *Manager) evaluateContainers(h *hostState, s hosts.Status, now moment) {
	present := map[string]bool{}
	for _, c := range s.Containers.List {
		present[c.Name] = true
		if slices.Contains(m.Muted, c.Name) {
			continue
		}
		m.observe(now, h, key{name: nameContainer, label: c.Name},
			sighting{seen: observeContainer(c), timing: h.failureTiming(containerHold), condition: ContainerProblem(c)})
	}
	for _, k := range h.sortedKeys() {
		if k.name == nameContainer && k.metric == "" && !present[k.label] {
			m.observe(now, h, k, sighting{seen: containerAbsence(s, k.label)})
		}
	}
}
