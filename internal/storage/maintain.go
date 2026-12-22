package storage

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"go.etcd.io/bbolt"
)

// settleDelay는 블록이 끝난 뒤 정리하기까지 늦은 배치를 기다리는 시간이다.
const settleDelay = 5 * time.Minute

type jobKind int

const (
	jobNone jobKind = iota
	jobCompact
	jobExpire
)

// Maintain은 Store를 구현한다. recent를 chunk로 옮기는 일이 삭제보다 먼저다.
// 할 일이 없으면 쓰기 트랜잭션을 열지 않아 fsync도 생기지 않는다.
func (b *Bolt) Maintain(ctx context.Context, r MaintainRequest) (bool, error) {
	kind, block, err := b.nextJob(ctx, r)
	if err != nil || kind == jobNone {
		return false, err
	}
	err = b.db.Update(func(tx *bbolt.Tx) error {
		if kind == jobCompact {
			return compactBlock(tx, block)
		}
		return expireBlock(tx, block)
	})
	if err != nil {
		return false, fmt.Errorf("maintain block: %w", err)
	}
	kind, _, err = b.nextJob(ctx, r)
	return kind != jobNone, err
}

func (b *Bolt) nextJob(ctx context.Context, r MaintainRequest) (kind jobKind, block int64, err error) {
	if err := ctx.Err(); err != nil {
		return jobNone, 0, err
	}
	err = b.db.View(func(tx *bbolt.Tx) error {
		if k, _ := tx.Bucket([]byte(bucketRecent)).Cursor().First(); k != nil {
			sec, _, err := parseTimeKey(k)
			if err != nil {
				return err
			}
			block = floorTo(sec, blockSeconds)
			if time.Unix(block+blockSeconds, 0).Add(settleDelay).Compare(r.Now) <= 0 {
				kind = jobCompact
				return nil
			}
		}
		if r.Retention <= 0 {
			return nil
		}
		if k, _ := tx.Bucket([]byte(bucketChunk)).Cursor().First(); k != nil {
			start, _, err := parseTimeKey(k)
			if err != nil {
				return err
			}
			if time.Unix(start+blockSeconds, 0).Compare(r.Now.Add(-r.Retention)) <= 0 {
				kind, block = jobExpire, start
			}
		}
		return nil
	})
	if err != nil {
		return jobNone, 0, fmt.Errorf("find maintenance work: %w", err)
	}
	return kind, block, nil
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

// expireBlock은 1시간분의 chunk를 모두 지운다.
func expireBlock(tx *bbolt.Tx, block int64) error {
	chunks := tx.Bucket([]byte(bucketChunk))
	var keys [][]byte
	err := scanTimes(chunks, block, block+1, func(_ int64, _ uint32, k, _ []byte) error {
		keys = append(keys, bytes.Clone(k))
		return nil
	})
	if err != nil {
		return err
	}
	return deleteKeys(chunks, keys)
}

func deleteKeys(bucket *bbolt.Bucket, keys [][]byte) error {
	for _, key := range keys {
		if err := bucket.Delete(key); err != nil {
			return fmt.Errorf("delete key: %w", err)
		}
	}
	return nil
}
