package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"go.etcd.io/bbolt"
)

// Range는 Store를 구현한다. 읽기 트랜잭션 하나에서 chunk와 recent를 함께 읽어
// 블록 정리와 겹쳐도 점이 빠지거나 두 번 나오지 않는다.
func (b *Bolt) Range(ctx context.Context, q Query) ([]Point, error) {
	if !q.From.Before(q.To) {
		return nil, errors.New("query range is empty")
	}
	if q.Step < 0 || q.Step%time.Second != 0 {
		return nil, errors.New("query step must be whole seconds")
	}
	step := int64(q.Step / time.Second)
	hourly := step >= blockSeconds
	if hourly && step%blockSeconds != 0 {
		return nil, errors.New("query step above one hour must be whole hours")
	}
	seriesID, hostID, ok := b.lookup(q.Key)
	if !ok {
		return nil, ErrSeriesNotFound
	}

	from, to := ceilSecond(q.From), ceilSecond(q.To)
	if hourly {
		// 요약은 1시간보다 잘게 나눌 수 없다. 원본도 같은 경계로 읽어야 원본이
		// 지워지기 전과 후의 값이 같다.
		from, to = floorTo(from, blockSeconds), floorTo(to+blockSeconds-1, blockSeconds)
	}
	agg := aggregator{step: step}
	err := b.db.View(func(tx *bbolt.Tx) error {
		chunks, recent := tx.Bucket([]byte(bucketChunk)), tx.Bucket([]byte(bucketRecent))

		// 데이터가 있는 범위로 좁혀 빈 블록을 헛돌지 않게 한다.
		sources := []*bbolt.Bucket{chunks, recent}
		rollups := tx.Bucket([]byte(bucketRollup))
		if hourly {
			sources = append(sources, rollups)
		}
		first, last, err := dataBounds(sources...)
		if err != nil {
			return err
		}
		from, to := max(from, first), min(to, last+1)

		for block := floorTo(from, blockSeconds); block < to; block += blockSeconds {
			if err := ctx.Err(); err != nil {
				return err
			}
			if hourly {
				s, err := readHour(tx, block, seriesID, hostID)
				if err != nil {
					return err
				}
				if s.count > 0 {
					agg.add(block, s)
				}
				continue
			}
			points, err := readBlock(chunks, recent, block, seriesID, hostID)
			if err != nil {
				return err
			}
			for _, p := range points {
				if p.sec >= from && p.sec < to {
					agg.add(p.sec, single(p.value))
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("query range: %w", err)
	}
	return agg.finish(), nil
}

func ceilSecond(t time.Time) int64 {
	if t.Nanosecond() > 0 {
		return t.Unix() + 1
	}
	return t.Unix()
}

// dataBounds는 저장된 데이터의 첫 시각과 마지막 시각을 넉넉하게 반환한다.
// 비어 있으면 first > last다.
func dataBounds(buckets ...*bbolt.Bucket) (first, last int64, err error) {
	first, last = math.MaxInt64-blockSeconds, 0
	for _, bucket := range buckets {
		cursor := bucket.Cursor()
		k, _ := cursor.First()
		if k == nil {
			continue
		}
		lo, _, err := parseTimeKey(k)
		if err != nil {
			return 0, 0, err
		}
		k, _ = cursor.Last()
		hi, _, err := parseTimeKey(k)
		if err != nil {
			return 0, 0, err
		}
		first, last = min(first, lo), max(last, floorTo(hi, blockSeconds)+blockSeconds-1)
	}
	return first, last, nil
}

// readHour는 시계열 하나의 1시간 요약을 읽는다. 아직 정리하지 않은 값이 있거나
// 요약이 없으면 원본으로 계산한다. 원본이 지워진 시간에 뒤늦게 온 몇 점이
// 요약을 가리지 않도록 개수가 많은 쪽을 쓴다.
func readHour(tx *bbolt.Tx, block int64, seriesID, hostID uint32) (summary, error) {
	rolled, err := findRollup(tx.Bucket([]byte(bucketRollup)).Get(timeKey(block, hostID)), seriesID)
	if err != nil {
		return summary{}, err
	}
	recent := tx.Bucket([]byte(bucketRecent))
	if rolled.count > 0 {
		k, _ := recent.Cursor().Seek(timeKey(block, 0))
		if k == nil || bytes.Compare(k, timeKey(block+blockSeconds, 0)) >= 0 {
			return rolled, nil
		}
	}
	points, err := readBlock(tx.Bucket([]byte(bucketChunk)), recent, block, seriesID, hostID)
	if err != nil {
		return summary{}, err
	}
	if raw := summarize(points); raw.count >= rolled.count {
		return raw, nil
	}
	return rolled, nil
}

// readBlock은 시계열 하나의 1시간분을 읽는다. 같은 초는 recent가 이긴다.
func readBlock(chunks, recent *bbolt.Bucket, block int64, seriesID, hostID uint32) ([]rawPoint, error) {
	older, err := decodeChunk(block, chunks.Get(timeKey(block, seriesID)))
	if err != nil {
		return nil, err
	}
	var newer []rawPoint
	err = scanTimes(recent, block, block+blockSeconds, func(sec int64, id uint32, _, v []byte) error {
		if id != hostID {
			return nil
		}
		entries, err := decodeRecent(v)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.series == seriesID {
				newer = append(newer, rawPoint{sec, e.value})
				break
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return mergePoints(older, newer), nil
}

// aggregator는 시각순으로 들어오는 요약을 구간별로 묶는다.
type aggregator struct {
	step   int64 // 0이면 묶지 않는다
	points []Point
	last   summary
}

func (a *aggregator) add(sec int64, s summary) {
	start := sec
	if a.step > 0 {
		start = floorTo(sec, a.step)
	}
	if n := len(a.points); n == 0 || a.points[n-1].At.Unix() != start {
		a.last = summary{}
		a.points = append(a.points, Point{At: time.Unix(start, 0).UTC()})
	}
	a.last.add(s)
	p := &a.points[len(a.points)-1]
	p.Avg, p.Min, p.Max, p.Count = a.last.sum/float64(a.last.count), a.last.min, a.last.max, a.last.count
}

func (a *aggregator) finish() []Point { return a.points }
