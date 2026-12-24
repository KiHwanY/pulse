// Package metric은 수집, 전송, 저장이 함께 쓰는 지표 타입이다. 에이전트가
// 저장소 코드 없이 쓸 수 있도록 표준 라이브러리에만 의존한다.
package metric

import "time"

// Sample은 한 시계열의 값 하나다.
type Sample struct {
	Metric, Label string
	Value         float64
}

// Batch는 한 호스트의 한 수집 주기다. At은 초 단위로 저장된다.
type Batch struct {
	Host    string
	At      time.Time
	Samples []Sample
}

// State는 수집, 저장, 호스트의 현재 상태다.
type State string

// 가능한 상태다.
const (
	StateUnknown State = "unknown" // 아직 시도하지 않음
	StateUp      State = "up"
	StateDown    State = "down"
)

// ValidTime은 저장할 수 있는 시각인지 알려준다. 2020년 이전은 시계가 아직
// 맞지 않은 것으로 본다.
func ValidTime(t time.Time) bool {
	const year2020 = 1577836800
	return t.Unix() >= year2020
}
