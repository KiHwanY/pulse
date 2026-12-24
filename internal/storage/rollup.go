package storage

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"fmt"
	"maps"
	"math"
	"slices"

	"go.etcd.io/bbolt"
)

// summary는 여러 점의 요약이다. 평균 대신 합과 개수를 두어, 여러 구간을 다시
// 묶어도 원본으로 계산한 평균과 같다.
type summary struct {
	count         int
	sum, min, max float64
}

func (s *summary) add(o summary) {
	if s.count == 0 {
		*s = o
		return
	}
	s.count += o.count
	s.sum += o.sum
	s.min = min(s.min, o.min)
	s.max = max(s.max, o.max)
}

func single(value float64) summary { return summary{count: 1, sum: value, min: value, max: value} }

func summarize(points []rawPoint) summary {
	var s summary
	for _, p := range points {
		s.add(single(p.value))
	}
	return s
}

// rollupEntry는 rollup 값 안에서 시계열 하나의 1시간 요약이다.
type rollupEntry struct {
	series uint32
	summary
}

func encodeRollup(entries []rollupEntry) []byte {
	out := make([]byte, 0, len(entries)*rollupEntrySize)
	for _, e := range entries {
		out = binary.BigEndian.AppendUint32(out, e.series)
		out = binary.BigEndian.AppendUint16(out, uint16(e.count)) //nolint:gosec // 한 블록은 3,600점을 넘지 않는다
		for _, v := range []float64{e.sum, e.min, e.max} {
			out = binary.BigEndian.AppendUint64(out, math.Float64bits(v))
		}
	}
	return out
}

func decodeRollupEntry(b []byte) rollupEntry {
	float := func(at int) float64 { return math.Float64frombits(binary.BigEndian.Uint64(b[at:])) }
	return rollupEntry{
		series:  binary.BigEndian.Uint32(b),
		summary: summary{count: int(binary.BigEndian.Uint16(b[4:])), sum: float(6), min: float(14), max: float(22)},
	}
}

func checkRollup(value []byte) error {
	if len(value)%rollupEntrySize != 0 {
		return fmt.Errorf("%w: rollup length %d", errCorrupt, len(value))
	}
	return nil
}

func decodeRollup(value []byte) ([]rollupEntry, error) {
	if err := checkRollup(value); err != nil {
		return nil, err
	}
	out := make([]rollupEntry, 0, len(value)/rollupEntrySize)
	for b := range slices.Chunk(value, rollupEntrySize) {
		out = append(out, decodeRollupEntry(b))
	}
	return out, nil
}

// findRollup은 시계열 하나의 요약을 이진 탐색으로 찾는다. 없으면 count가 0이다.
func findRollup(value []byte, series uint32) (summary, error) {
	if err := checkRollup(value); err != nil {
		return summary{}, err
	}
	lo, hi := 0, len(value)/rollupEntrySize
	for lo < hi {
		mid := (lo + hi) / 2
		e := decodeRollupEntry(value[mid*rollupEntrySize:])
		switch {
		case e.series == series:
			return e.summary, nil
		case e.series < series:
			lo = mid + 1
		default:
			hi = mid
		}
	}
	return summary{}, nil
}

// mergeRollup은 시계열 순으로 정렬된 두 목록을 합친다. 같은 시계열은 newer가
// 이기지만, 개수가 줄면 원본이 이미 지워진 것이므로 older를 남긴다. 원본이
// 있는 동안에는 점이 더해지기만 해서 개수가 줄지 않는다.
func mergeRollup(older, newer []rollupEntry) []rollupEntry {
	bySeries := make(map[uint32]rollupEntry, len(older)+len(newer))
	for _, e := range older {
		bySeries[e.series] = e
	}
	for _, e := range newer {
		if e.count >= bySeries[e.series].count {
			bySeries[e.series] = e
		}
	}
	return slices.SortedFunc(maps.Values(bySeries), func(x, y rollupEntry) int { return cmp.Compare(x.series, y.series) })
}

// rollUp은 블록의 chunk 전부를 다시 요약한다. 더하지 않고 다시 계산하므로 몇
// 번을 불러도 결과가 같다. 이름이 지워진 시계열은 요약하지 않는다.
//
// 요약한 날이 last_day보다 늦으면 올리고, 바꾼 시계열을 반환한다. 그래야
// last_day를 모르는 이전 버전이 저장한 값의 이름을 일찍 지우지 않는다.
func rollUp(tx *bbolt.Tx, block int64, series map[uint32]seriesRef) (map[SeriesKey]seriesInfo, error) {
	byHost := map[uint32][]rollupEntry{}
	raised := map[SeriesKey]seriesInfo{}
	day := block / daySeconds
	err := scanTimes(tx.Bucket([]byte(bucketChunk)), block, block+1, func(_ int64, id uint32, _, v []byte) error {
		ref, known := series[id]
		if !known {
			return nil
		}
		points, err := decodeChunk(block, v)
		if err != nil {
			return err
		}
		if len(points) == 0 {
			return nil
		}
		byHost[ref.host] = append(byHost[ref.host], rollupEntry{id, summarize(points)})
		if day > ref.lastDay {
			raised[ref.key] = seriesInfo{id, day}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	rollups := tx.Bucket([]byte(bucketRollup))
	rollups.FillPercent = 1.0
	for _, host := range slices.Sorted(maps.Keys(byHost)) {
		key := timeKey(block, host)
		older, err := decodeRollup(rollups.Get(key))
		if err != nil {
			return nil, err
		}
		if err := rollups.Put(key, encodeRollup(mergeRollup(older, byHost[host]))); err != nil {
			return nil, fmt.Errorf("put rollup: %w", err)
		}
	}
	for key, info := range raised {
		record := seriesRecord{HostID: series[info.id].host, Metric: key.Metric, Label: key.Label, LastDay: info.lastDay}
		if err := putSeries(tx.Bucket([]byte(bucketSeries)), info.id, record); err != nil {
			return nil, err
		}
	}
	return raised, nil
}

// missingRollup은 from 이후에서 chunk만 있고 rollup이 하나도 없는 가장 오래된
// 블록을 찾는다.
func missingRollup(tx *bbolt.Tx, from int64, series map[uint32]seriesRef) (block int64, found bool, err error) {
	chunks, rollups := tx.Bucket([]byte(bucketChunk)).Cursor(), tx.Bucket([]byte(bucketRollup)).Cursor()
	for k, _ := chunks.Seek(timeKey(from, 0)); k != nil; {
		block, id, err := parseTimeKey(k)
		if err != nil {
			return 0, false, err
		}
		if _, known := series[id]; !known {
			// 이름이 지워진 시계열만 남은 블록을 끝없이 다시 고르지 않게 한다.
			k, _ = chunks.Next()
			continue
		}
		if key, _ := rollups.Seek(timeKey(block, 0)); key == nil || !bytes.HasPrefix(key, timeKey(block, 0)[:8]) {
			return block, true, nil
		}
		k, _ = chunks.Seek(timeKey(block+blockSeconds, 0))
	}
	return 0, false, nil
}
