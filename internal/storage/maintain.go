package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"go.etcd.io/bbolt"

	"github.com/KiHwanY/pulse/internal/metric"
)

// settleDelay는 블록이 끝난 뒤 정리하기까지 늦은 배치를 기다리는 시간이다.
const settleDelay = 5 * time.Minute

type jobKind int

// 앞의 것부터 한다. 요약을 다 채우기 전에는 원본을 지우지 않는다. 이름은 그
// 데이터가 모두 지워진 뒤에만 지운다.
const (
	jobNone jobKind = iota
	jobCompact
	jobRollUp
	jobExpire
	jobExpireRollup
	jobForget
)

// maxRollupExpiry는 한 번에 지우는 요약의 시간 범위다.
const maxRollupExpiry = daySeconds

type job struct {
	kind   jobKind
	block  int64
	to     int64       // jobExpireRollup: 이 시각 앞의 블록을 지운다
	series []SeriesKey // jobForget
}

// Maintain은 Store를 구현한다. 할 일이 없으면 쓰기 트랜잭션을 열지 않아 fsync도
// 생기지 않는다.
func (b *Bolt) Maintain(ctx context.Context, r MaintainRequest) (bool, error) {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	if err := b.refreshNames(); err != nil {
		return false, err
	}
	next, err := b.nextJob(ctx, r)
	if err != nil || next.kind == jobNone {
		return false, err
	}
	var raised map[SeriesKey]seriesInfo
	err = b.db.Update(func(tx *bbolt.Tx) (err error) {
		switch next.kind {
		case jobCompact:
			if err := compactBlock(tx, next.block); err != nil {
				return err
			}
			raised, err = rollUp(tx, next.block, b.names.byID())
			return err
		case jobRollUp:
			raised, err = rollUp(tx, next.block, b.names.byID())
			return err
		case jobExpire:
			return deleteTimes(tx.Bucket([]byte(bucketChunk)), next.block, next.block+1)
		case jobExpireRollup:
			return deleteTimes(tx.Bucket([]byte(bucketRollup)), next.block, next.to)
		case jobForget:
			return b.forget(tx, next.series)
		default:
			return fmt.Errorf("unknown maintenance job %d", next.kind)
		}
	})
	if err != nil {
		b.stale = true // 커밋됐는지 알 수 없다
		if next.kind == jobRollUp && errors.Is(err, errCorrupt) {
			// 읽을 수 없는 블록 하나가 이후의 채우기와 삭제를 모두 막지 않게 한다.
			b.rolledUpTo = next.block + blockSeconds
		}
		return false, fmt.Errorf("maintain storage: %w", err)
	}
	b.mu.Lock()
	maps.Copy(b.names.series, raised)
	for _, key := range next.series {
		delete(b.names.series, key)
		if c := b.containers[key.Host]; c != nil && metric.IsContainer(key.Metric) {
			delete(c.last, key.Label)
		}
	}
	b.mu.Unlock()
	next, err = b.nextJob(ctx, r)
	return next.kind != jobNone, err
}

func (b *Bolt) nextJob(ctx context.Context, r MaintainRequest) (next job, err error) {
	if err := ctx.Err(); err != nil {
		return job{}, err
	}
	err = b.db.View(func(tx *bbolt.Tx) error {
		start, ok, err := firstTime(tx.Bucket([]byte(bucketRecent)))
		if err != nil {
			return err
		}
		if block := floorTo(start, blockSeconds); ok && time.Unix(block+blockSeconds, 0).Add(settleDelay).Compare(r.Now) <= 0 {
			next = job{kind: jobCompact, block: block}
			return nil
		}

		if b.rolledUpTo < math.MaxInt64 {
			block, found, err := missingRollup(tx, b.rolledUpTo, b.names.byID())
			if err != nil {
				return err
			}
			if found {
				b.rolledUpTo = block
				next = job{kind: jobRollUp, block: block}
				return nil
			}
			b.rolledUpTo = math.MaxInt64 // 이제부터 생기는 블록은 정리할 때 요약한다
		}

		if r.Retention > 0 {
			start, ok, err := firstTime(tx.Bucket([]byte(bucketChunk)))
			if err != nil {
				return err
			}
			if ok && start+blockSeconds <= expiry(r.Now, r.Retention) {
				next = job{kind: jobExpire, block: start}
				return nil
			}
		}
		if r.RollupRetention <= 0 {
			return nil
		}
		limit := expiry(r.Now, r.RollupRetention)
		start, ok, err = firstTime(tx.Bucket([]byte(bucketRollup)))
		if err != nil {
			return err
		}
		if ok && start+blockSeconds <= limit {
			// 블록의 끝이 limit을 넘지 않는 것까지다.
			next = job{kind: jobExpireRollup, block: start, to: min(start+maxRollupExpiry, limit-blockSeconds+1)}
			return nil
		}
		for key, info := range b.names.series {
			if (info.lastDay+1)*daySeconds <= limit {
				next.kind = jobForget
				next.series = append(next.series, key)
			}
		}
		return nil
	})
	if err != nil {
		return job{}, fmt.Errorf("find maintenance work: %w", err)
	}
	return next, nil
}

// expiry는 이 시각까지 끝난 블록을 지운다는 기준이다.
func expiry(now time.Time, retention time.Duration) int64 { return now.Add(-retention).Unix() }

func firstTime(bucket *bbolt.Bucket) (sec int64, ok bool, err error) {
	k, _ := bucket.Cursor().First()
	if k == nil {
		return 0, false, nil
	}
	sec, _, err = parseTimeKey(k)
	return sec, err == nil, err
}

// forget은 시계열의 이름을 지운다. ID는 다시 쓰지 않는다.
func (b *Bolt) forget(tx *bbolt.Tx, keys []SeriesKey) error {
	ids := make([][]byte, 0, len(keys))
	for _, key := range keys {
		ids = append(ids, idBytes(b.names.series[key].id))
	}
	return deleteKeys(tx.Bucket([]byte(bucketSeries)), ids)
}

// compactBlock은 1시간분의 recent를 시계열별 chunk로 옮긴다. 이미 chunk가
// 있으면 합친다.
func compactBlock(tx *bbolt.Tx, block int64) error {
	recent, chunks := tx.Bucket([]byte(bucketRecent)), tx.Bucket([]byte(bucketChunk))
	chunks.FillPercent = 1.0

	bySeries := map[uint32][]rawPoint{}
	var keys [][]byte
	err := scanTimes(recent, block, block+blockSeconds, func(sec int64, _ uint32, k, v []byte) error {
		entries, err := decodeRecent(v)
		if err != nil {
			return err
		}
		for _, e := range entries {
			bySeries[e.series] = append(bySeries[e.series], rawPoint{sec, e.value})
		}
		keys = append(keys, bytes.Clone(k))
		return nil
	})
	if err != nil {
		return err
	}

	for _, id := range slices.Sorted(maps.Keys(bySeries)) {
		key := timeKey(block, id)
		older, err := decodeChunk(block, chunks.Get(key))
		if err != nil {
			return err
		}
		value, err := encodeChunk(block, mergePoints(older, bySeries[id]))
		if err != nil {
			return err
		}
		if err := chunks.Put(key, value); err != nil {
			return fmt.Errorf("put chunk: %w", err)
		}
	}
	return deleteKeys(recent, keys)
}

// deleteTimes는 [from, to) 시각의 키를 모두 지운다.
func deleteTimes(bucket *bbolt.Bucket, from, to int64) error {
	var keys [][]byte
	err := scanTimes(bucket, from, to, func(_ int64, _ uint32, k, _ []byte) error {
		keys = append(keys, bytes.Clone(k))
		return nil
	})
	if err != nil {
		return err
	}
	return deleteKeys(bucket, keys)
}

func deleteKeys(bucket *bbolt.Bucket, keys [][]byte) error {
	for _, key := range keys {
		if err := bucket.Delete(key); err != nil {
			return fmt.Errorf("delete key: %w", err)
		}
	}
	return nil
}
