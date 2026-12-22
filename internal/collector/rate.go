package collector

import (
	"time"

	"github.com/KiHwanY/pulse/internal/storage"
)

// Reading은 값을 읽은 시각이다.
type Reading struct {
	Wall time.Time     // UTC
	Mono time.Duration // 프로세스 시작 기준 단조 시계
}

// steady는 두 시각 사이의 차이로 속도를 계산해도 되는지 알려준다. 절전이나
// 시계 변경, 긴 수집 공백 뒤에는 false다.
func steady(prev, cur Reading, interval time.Duration) bool {
	wall, mono := cur.Wall.Sub(prev.Wall), cur.Mono-prev.Mono
	return wall > 0 && mono > 0 && wall <= 3*interval && (wall-mono).Abs() <= interval/2
}

// cpuRate는 누적 CPU 시간의 차이로 사용률을 계산한다. 제로값으로 시작한다.
type cpuRate struct {
	ready bool
	at    Reading
	times CPUTimes
}

func (r *cpuRate) next(at Reading, times CPUTimes, interval time.Duration) (percent float64, ok bool) {
	prev := *r
	*r = cpuRate{true, at, times}
	total := times.Total - prev.times.Total
	if !prev.ready || !steady(prev.at, at, interval) || total <= 0 {
		return 0, false
	}
	// iowait는 줄어들 수 있어 결과가 범위를 벗어날 수 있다.
	busy := total - (times.Idle - prev.times.Idle)
	return min(max(busy/total*100, 0), 100), true
}

// netRate는 누적 바이트의 차이로 초당 전송량을 계산한다. 제로값으로 시작한다.
type netRate struct {
	at       Reading
	counters map[string]NetCounter
}

func (r *netRate) next(at Reading, counters []NetCounter, interval time.Duration) []storage.Sample {
	prev := *r
	*r = netRate{at, make(map[string]NetCounter, len(counters))}
	for _, c := range counters {
		r.counters[c.Name] = c
	}
	if prev.counters == nil || !steady(prev.at, at, interval) {
		return nil
	}

	seconds := (at.Mono - prev.at.Mono).Seconds()
	var samples []storage.Sample
	for _, c := range counters {
		before, seen := prev.counters[c.Name]
		// 새 인터페이스이거나 카운터가 초기화됐으면 이번 값은 기준으로만 쓴다.
		if !seen || c.Received < before.Received || c.Transmit < before.Transmit {
			continue
		}
		samples = append(samples,
			storage.Sample{Metric: MetricNetReceive, Label: c.Name, Value: float64(c.Received-before.Received) / seconds},
			storage.Sample{Metric: MetricNetTransmit, Label: c.Name, Value: float64(c.Transmit-before.Transmit) / seconds},
		)
	}
	return samples
}
