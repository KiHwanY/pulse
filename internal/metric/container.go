package metric

import "strings"

// 한 호스트에서 다루는 컨테이너의 한도다.
const (
	MaxContainers       = 50
	MaxContainerSamples = 5 * MaxContainers // 컨테이너마다 지표 5개

	containerPrefix  = "container."
	maxContainerName = 255
)

// 컨테이너의 상태다. 만들기만 한 것과 삭제 중인 것은 목록에 넣지 않는다.
const (
	ContainerRunning    = "running"
	ContainerPaused     = "paused"
	ContainerRestarting = "restarting"
	ContainerExited     = "exited"
	ContainerDead       = "dead"
)

// 헬스체크의 결과다. 헬스체크가 없으면 빈 문자열이다.
const (
	HealthStarting  = "starting"
	HealthHealthy   = "healthy"
	HealthUnhealthy = "unhealthy"
)

// Container는 컨테이너 하나의 상태다.
type Container struct {
	Name     string `json:"name"`
	State    string `json:"state"`
	Health   string `json:"health"`
	ExitCode int    `json:"exit_code"` // exited일 때만 쓴다. 모르면 -1
	Looping  bool   `json:"looping"`   // 최근에 재시작을 반복했다
	Watched  bool   `json:"watched"`   // Pulse가 실행 중인 것을 본 적이 있다
}

// Containers는 호스트 하나의 컨테이너다. List는 함께 쓰므로 고치면 안 된다.
type Containers struct {
	List    []Container `json:"containers"` // 이름순. 최대 MaxContainers개
	Stopped int         `json:"stopped"`    // 목록에 넣지 않은 중지된 컨테이너 수
	Omitted int         `json:"omitted"`    // 상한 때문에 뺀 수
}

// IsContainer는 컨테이너 지표인지 알려준다. 라벨은 컨테이너 이름이다.
func IsContainer(name string) bool { return strings.HasPrefix(name, containerPrefix) }

// ValidContainerName은 Docker의 이름 형식([a-zA-Z0-9][a-zA-Z0-9_.-]+)인지
// 확인한다.
func ValidContainerName(name string) bool {
	if len(name) < 2 || len(name) > maxContainerName {
		return false
	}
	for i := range len(name) {
		c := name[i]
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if !letter && (i == 0 || c != '_' && c != '.' && c != '-') {
			return false
		}
	}
	return true
}

// Valid는 다른 컴퓨터가 보낸 상태를 믿어도 되는지 확인한다.
func (c Container) Valid() bool {
	switch c.State {
	case ContainerRunning, ContainerPaused, ContainerRestarting, ContainerExited, ContainerDead:
	default:
		return false
	}
	switch c.Health {
	case "", HealthStarting, HealthHealthy, HealthUnhealthy:
	default:
		return false
	}
	return ValidContainerName(c.Name) && c.ExitCode >= -1 && c.ExitCode <= 1<<31-1
}

// Failed는 스스로 꺼졌는지 알려준다. 0(정상 종료)과 143(SIGTERM)은 의도한
// 중지로 본다.
func (c Container) Failed() bool {
	return c.State == ContainerExited && c.ExitCode != 0 && c.ExitCode != 143
}
