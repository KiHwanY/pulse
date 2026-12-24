package storage

import (
	"fmt"

	"github.com/KiHwanY/pulse/internal/metric"
)

// containerIdle은 이보다 오래 값이 없던 컨테이너의 이름만 밀어낸다는 기준이다.
const containerIdle = 3600

// containerNames는 한 호스트의 컨테이너마다 값이 있던 마지막 시각을 메모리에
// 둔다. 이름이 계속 바뀌는 컨테이너가 자리를 다 쓰면 오래된 것부터 밀어낸다.
// 시각은 모두 배치의 Unix 초다.
type containerNames struct {
	since int64            // 이 실행에서 처음 본 배치. last에 없는 이름은 이때 값이 있던 것으로 본다
	now   int64            // 가장 늦은 배치
	last  map[string]int64 // 컨테이너 이름별
}

func (c *containerNames) seen(label string) int64 {
	if at, ok := c.last[label]; ok {
		return at
	}
	return c.since
}

// touchContainers는 배치에 값이 있는 이름을 먼저 모두 표시한다. 같은 배치의
// 새 이름이 이들을 밀어내지 않게 한다. 이름표에 없는 것은 기억하지 않는다.
func (a *appender) touchContainers(batch Batch) {
	at := batch.At.Unix()
	for _, s := range batch.Samples {
		if !metric.IsContainer(s.Metric) {
			continue
		}
		c := a.containers[batch.Host]
		if c == nil {
			c = &containerNames{since: at, now: at, last: map[string]int64{}}
			a.containers[batch.Host] = c
		}
		c.now = max(c.now, at)
		if _, _, known := a.find(SeriesKey{batch.Host, s.Metric, s.Label}); known {
			c.last[s.Label] = max(c.last[s.Label], at)
		}
	}
}

// evictContainer는 가장 오래 값이 없던 컨테이너의 이름을 지워 자리를 만든다.
// 모두 최근 것이면 false다. 지운 이름의 지난 값은 더 볼 수 없고, 남은 블록은
// 보존 기간에 따라 지워진다.
func (a *appender) evictContainer(host string) (bool, error) {
	c := a.containers[host]
	oldest, at := "", c.now-containerIdle
	keys := map[string][]SeriesKey{}
	a.eachSeries(func(key SeriesKey) {
		if key.Host != host || !metric.IsContainer(key.Metric) {
			return
		}
		keys[key.Label] = append(keys[key.Label], key)
		if seen := c.seen(key.Label); seen < at || seen == at && oldest != "" && key.Label < oldest {
			oldest, at = key.Label, seen
		}
	})
	if oldest == "" {
		return false, nil
	}
	for _, key := range keys[oldest] {
		info, _, _ := a.find(key)
		if err := a.series.Delete(idBytes(info.id)); err != nil {
			return false, fmt.Errorf("delete series: %w", err)
		}
		delete(a.newSeries, key)
		delete(a.touched, key)
		if _, saved := a.names.series[key]; saved {
			a.removed[key] = true
		}
		a.count(key, -1)
	}
	delete(c.last, oldest)
	return true, nil
}

// eachSeries는 이 트랜잭션에서 살아 있는 시계열을 한 번씩 부른다.
func (a *appender) eachSeries(visit func(SeriesKey)) {
	for key := range a.names.series {
		if _, again := a.newSeries[key]; !a.removed[key] && !again {
			visit(key)
		}
	}
	for key := range a.newSeries {
		visit(key)
	}
}

// seriesGroup은 상한을 따로 세는 단위다. 컨테이너가 늘어도 새 디스크를 막지
// 못하게 한다.
type seriesGroup struct {
	host      string
	container bool
}

func groupOf(key SeriesKey) seriesGroup { return seriesGroup{key.Host, metric.IsContainer(key.Metric)} }

func (a *appender) count(key SeriesKey, n int) {
	a.total += n
	a.perGroup[groupOf(key)] += n
}

// hasRoom은 새 시계열을 만들 수 있는지 알려준다. 컨테이너면 자리를 만들어 본다.
func (a *appender) hasRoom(key SeriesKey) (bool, error) {
	if a.perGroup == nil {
		a.perGroup = map[seriesGroup]int{}
		a.eachSeries(func(key SeriesKey) { a.count(key, 1) })
	}
	full := func() bool { return a.total >= maxSeries || a.perGroup[groupOf(key)] >= maxHostSeries }
	if !full() {
		return true, nil
	}
	if !metric.IsContainer(key.Metric) {
		return false, nil
	}
	if evicted, err := a.evictContainer(key.Host); err != nil || !evicted {
		return false, err
	}
	return !full(), nil
}
