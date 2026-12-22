package storage

import (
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
	seriesID, hostID, ok := b.lookup(q.Key)
	if !ok {
		return nil, ErrSeriesNotFound
	}

	from, to := ceilSecond(q.From), ceilSecond(q.To)
	agg := aggregator{step: int64(q.Step / time.Second)}
	err := b.db.View(func(tx *bbolt.Tx) error {
		chunks, recent := tx.Bucket([]byte(bucketChunk)), tx.Bucket([]byte(bucketRecent))

		// 데이터가 있는 범위로 좁혀 빈 블록을 헛돌지 않게 한다.
		first, last, err := dataBounds(chunks, recent)
		if err != nil {
			return err
		}
		from, to := max(from, first), min(to, last+1)

		for block := floorTo(from, blockSeconds); block < to; block += blockSeconds {
			if err := ctx.Err(); err != nil {
				return err
			}
			points, err := readBlock(chunks, recent, block, seriesID, hostID)
			if err != nil {
				return err
			}
			for _, p := range points {
				if p.sec >= from && p.sec < to {
					agg.add(p)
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
func dataBounds(chunks, recent *bbolt.Bucket) (first, last int64, err error) {
	first, last = math.MaxInt64-blockSeconds, 0
	for _, bucket := range []struct {
		*bbolt.Bucket
		width int64 // 키 하나가 담는 시간
	}{{chunks, blockSeconds}, {recent, 1}} {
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
		first, last = min(first, lo), max(last, hi+bucket.width-1)
	}
	return first, last, nil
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

// aggregator는 시각순으로 들어오는 점을 구간별로 묶는다.
type aggregator struct {
	step   int64 // 0이면 묶지 않는다
	points []Point
	sum    float64
}

func (a *aggregator) add(p rawPoint) {
	start := p.sec
	if a.step > 0 {
		start = floorTo(p.sec, a.step)
	}
	if n := len(a.points); n > 0 && a.points[n-1].At.Unix() == start {
		last := &a.points[n-1]
		a.sum += p.value
		last.Count++
		last.Avg = a.sum / float64(last.Count)
		last.Min = min(last.Min, p.value)
		last.Max = max(last.Max, p.value)
		return
	}
	a.sum = p.value
	a.points = append(a.points, Point{
		At: time.Unix(start, 0).UTC(), Avg: p.value, Min: p.value, Max: p.value, Count: 1,
	})
}

func (a *aggregator) finish() []Point { return a.points }
