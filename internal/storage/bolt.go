package storage

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"go.etcd.io/bbolt"
	bolterrors "go.etcd.io/bbolt/errors"

	"github.com/KiHwanY/pulse/internal/metric"
)

const (
	lockTimeout = time.Second
	maxSeries   = 8192
	// 한 호스트가 라벨을 계속 바꿔도 다른 호스트의 새 시계열을 막지 못하게 한다.
	// 호스트 지표와 컨테이너 지표를 따로 센다.
	maxHostSeries = 256
)

// Bolt는 파일 하나에 저장하는 Store 구현이다.
type Bolt struct {
	db *bbolt.DB

	writeMu sync.Mutex // Append와 Maintain을 한 번에 하나로 제한하고 아래 셋을 보호한다
	stale   bool       // 커밋 결과가 불확실해 이름표를 다시 읽어야 한다
	// 이 시각 앞의 블록은 모두 요약이 있다. 저장하지 않으므로 열 때마다 처음부터
	// 확인한다. 이전 버전으로 되돌린 동안 빠진 요약도 그렇게 찾는다.
	rolledUpTo int64
	containers map[string]*containerNames // 호스트별

	mu    sync.RWMutex // names를 보호한다
	names nameTable
}

var _ Store = (*Bolt)(nil)

// nameTable은 이름에서 ID를 찾는 표다. 커밋된 내용만 담는다.
type nameTable struct {
	hosts  map[string]uint32
	series map[SeriesKey]seriesInfo
}

type seriesInfo struct {
	id      uint32
	lastDay int64
}

// seriesRef는 ID로 찾은 시계열이다.
type seriesRef struct {
	key     SeriesKey
	host    uint32
	lastDay int64
}

func (n nameTable) byID() map[uint32]seriesRef {
	out := make(map[uint32]seriesRef, len(n.series))
	for key, info := range n.series {
		out[info.id] = seriesRef{key, n.hosts[key.Host], info.lastDay}
	}
	return out
}

// OpenBolt는 데이터베이스를 연다. 파일과 상위 폴더가 없으면 만든다. 에러에는
// 경로를 담지 않는다.
func OpenBolt(path string) (*Bolt, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil { //nolint:gosec // 운영자가 직접 지정한 저장 경로다
		return nil, fmt.Errorf("create folder: %w", withoutPath(err))
	}
	db, err := bbolt.Open(path, 0o600, &bbolt.Options{Timeout: lockTimeout})
	if err != nil {
		if errors.Is(err, bolterrors.ErrTimeout) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("open database: %w", withoutPath(err))
	}
	b := &Bolt{db: db, containers: map[string]*containerNames{}}
	if err := b.initialize(); err != nil {
		return nil, errors.Join(err, withoutPath(db.Close()))
	}
	return b, nil
}

// withoutPath는 파일 에러에서 원인만 남긴다.
func withoutPath(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}

// initialize는 새 파일이면 형식을 만들고, 기존 파일이면 버전을 확인한 뒤
// 이름표를 읽는다.
func (b *Bolt) initialize() error {
	empty := false
	err := b.db.View(func(tx *bbolt.Tx) error {
		name, _ := tx.Cursor().First()
		empty = name == nil
		if empty {
			return nil
		}
		return checkFormat(tx)
	})
	if err != nil {
		return err
	}
	if empty {
		if err := b.db.Update(createFormat); err != nil {
			return fmt.Errorf("create database format: %w", err)
		}
	}
	if err := b.upgrade(time.Now()); err != nil {
		return fmt.Errorf("upgrade database: %w", err)
	}
	return b.reloadNames()
}

// upgrade는 이전 버전이 만든 파일에 rollup 버킷과 last_day를 더한다. 이전
// 버전은 last_day를 고치지 않으므로, 되돌렸다가 다시 올린 파일에서는 정리되지
// 않은 값의 날짜로 올린다. 정리된 값의 날짜는 요약을 채울 때 올린다(rollUp).
// 할 일이 없으면 쓰기 트랜잭션을 열지 않는다.
func (b *Bolt) upgrade(now time.Time) error {
	old := map[uint32]seriesRecord{}
	ready := false
	day := floorTo(now.Unix(), daySeconds) / daySeconds
	err := b.db.View(func(tx *bbolt.Tx) error {
		ready = tx.Bucket([]byte(bucketRollup)) != nil
		// 시계가 뒤로 간 채로 열어도 데이터가 있는 이름을 오래된 것으로 보지 않는다.
		first, last, err := dataBounds(tx.Bucket([]byte(bucketChunk)), tx.Bucket([]byte(bucketRecent)))
		if err != nil {
			return err
		}
		if first <= last {
			day = max(day, last/daySeconds)
		}
		recentDays := map[uint32]int64{}
		err = scanTimes(tx.Bucket([]byte(bucketRecent)), 0, math.MaxInt64, func(sec int64, _ uint32, _, v []byte) error {
			entries, err := decodeRecent(v)
			if err != nil {
				return nil //nolint:nilerr // 읽을 수 없는 값 하나 때문에 열기를 막지 않는다. 정리할 때 드러난다
			}
			for _, e := range entries {
				recentDays[e.series] = sec / daySeconds // 시각순이라 마지막 것이 남는다
			}
			return nil
		})
		if err != nil {
			return err
		}
		return tx.Bucket([]byte(bucketSeries)).ForEach(func(k, v []byte) error {
			id, rec, err := parseSeries(k, v)
			if err != nil {
				return err
			}
			last := rec.LastDay
			if last == 0 {
				last = day
			}
			if last = max(last, recentDays[id]); last != rec.LastDay {
				rec.LastDay = last
				old[id] = rec
			}
			return nil
		})
	})
	if err != nil || ready && len(old) == 0 {
		return err
	}
	return b.db.Update(func(tx *bbolt.Tx) error {
		if _, err := tx.CreateBucketIfNotExists([]byte(bucketRollup)); err != nil {
			return fmt.Errorf("create bucket %s: %w", bucketRollup, err)
		}
		for _, id := range slices.Sorted(maps.Keys(old)) {
			if err := putSeries(tx.Bucket([]byte(bucketSeries)), id, old[id]); err != nil {
				return err
			}
		}
		return nil
	})
}

func parseSeries(k, v []byte) (uint32, seriesRecord, error) {
	var rec seriesRecord
	id, err := parseID(k)
	if err != nil {
		return 0, rec, err
	}
	if err := json.Unmarshal(v, &rec); err != nil {
		return 0, rec, fmt.Errorf("%w: series %d: %w", errCorrupt, id, err)
	}
	return id, rec, nil
}

func putSeries(bucket *bbolt.Bucket, id uint32, rec seriesRecord) error {
	value, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode series: %w", err)
	}
	if err := bucket.Put(idBytes(id), value); err != nil {
		return fmt.Errorf("put series: %w", err)
	}
	return nil
}

func createFormat(tx *bbolt.Tx) error {
	for _, name := range []string{bucketMeta, bucketHost, bucketSeries, bucketRecent, bucketChunk, bucketRollup} {
		if _, err := tx.CreateBucket([]byte(name)); err != nil {
			return fmt.Errorf("create bucket %s: %w", name, err)
		}
	}
	return tx.Bucket([]byte(bucketMeta)).Put([]byte(keyVersion), idBytes(formatVersion))
}

func checkFormat(tx *bbolt.Tx) error {
	for _, name := range []string{bucketMeta, bucketHost, bucketSeries, bucketRecent, bucketChunk} {
		if tx.Bucket([]byte(name)) == nil {
			return ErrUnsupportedFormat
		}
	}
	version := tx.Bucket([]byte(bucketMeta)).Get([]byte(keyVersion))
	if len(version) != 4 || binary.BigEndian.Uint32(version) != formatVersion {
		return ErrUnsupportedFormat
	}
	return nil
}

func (b *Bolt) reloadNames() error {
	names := nameTable{hosts: map[string]uint32{}, series: map[SeriesKey]seriesInfo{}}
	err := b.db.View(func(tx *bbolt.Tx) error {
		hostNames := map[uint32]string{}
		err := tx.Bucket([]byte(bucketHost)).ForEach(func(k, v []byte) error {
			id, err := parseID(k)
			if err != nil {
				return err
			}
			hostNames[id] = string(v)
			names.hosts[string(v)] = id
			return nil
		})
		if err != nil {
			return err
		}
		return tx.Bucket([]byte(bucketSeries)).ForEach(func(k, v []byte) error {
			id, rec, err := parseSeries(k, v)
			if err != nil {
				return err
			}
			host, ok := hostNames[rec.HostID]
			if !ok {
				return fmt.Errorf("%w: series %d refers to unknown host", errCorrupt, id)
			}
			names.series[SeriesKey{host, rec.Metric, rec.Label}] = seriesInfo{id, rec.LastDay}
			return nil
		})
	})
	if err != nil {
		return fmt.Errorf("read series names: %w", err)
	}
	b.mu.Lock()
	b.names = names
	b.mu.Unlock()
	return nil
}

// refreshNames는 writeMu를 잡고 부른다. 커밋 결과가 불확실했으면 파일을
// 기준으로 이름표를 다시 읽는다.
func (b *Bolt) refreshNames() error {
	if !b.stale {
		return nil
	}
	if err := b.reloadNames(); err != nil {
		return err
	}
	b.stale = false
	return nil
}

func validBatch(b Batch) bool {
	return b.Host != "" && utf8.ValidString(b.Host) && metric.ValidTime(b.At)
}

// Append는 Store를 구현한다.
func (b *Bolt) Append(ctx context.Context, batches []Batch) (AppendResult, error) {
	if err := ctx.Err(); err != nil {
		return AppendResult{}, err
	}
	for _, batch := range batches {
		if !validBatch(batch) {
			return AppendResult{}, ErrInvalidBatch
		}
	}

	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	if err := b.refreshNames(); err != nil {
		return AppendResult{}, err
	}

	var a *appender
	err := b.db.Update(func(tx *bbolt.Tx) error {
		a = b.newAppender(tx)
		for _, batch := range batches {
			if err := a.add(batch); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		// 메타 페이지 동기화가 실패하면 커밋됐는지 알 수 없다. 다음 저장 전에
		// 파일을 기준으로 이름표를 다시 읽는다.
		b.stale = true
		return AppendResult{}, fmt.Errorf("append batches: %w", err)
	}

	b.mu.Lock()
	for key := range a.removed {
		delete(b.names.series, key)
	}
	maps.Copy(b.names.hosts, a.newHosts)
	maps.Copy(b.names.series, a.newSeries)
	maps.Copy(b.names.series, a.touched)
	b.mu.Unlock()
	return AppendResult{Dropped: a.dropped}, nil
}

// appender는 트랜잭션 하나 동안의 저장 상태다. 새 ID는 커밋이 성공한 뒤에만
// 이름표에 반영한다. writeMu를 잡고 있어 names는 잠금 없이 읽는다.
type appender struct {
	names                 nameTable
	hosts, series, recent *bbolt.Bucket
	newHosts              map[string]uint32
	newSeries             map[SeriesKey]seriesInfo
	touched               map[SeriesKey]seriesInfo // last_day를 바꾼 기존 시계열
	removed               map[SeriesKey]bool       // 밀어낸 기존 시계열
	containers            map[string]*containerNames
	total                 int                 // 아래와 함께 새 시계열이 생길 때만 센다
	perGroup              map[seriesGroup]int // nil이면 아직 세지 않았다
	dropped               map[string]int      // 호스트별
}

func (b *Bolt) newAppender(tx *bbolt.Tx) *appender {
	a := &appender{
		names:      b.names,
		hosts:      tx.Bucket([]byte(bucketHost)),
		series:     tx.Bucket([]byte(bucketSeries)),
		recent:     tx.Bucket([]byte(bucketRecent)),
		newHosts:   map[string]uint32{},
		newSeries:  map[SeriesKey]seriesInfo{},
		touched:    map[SeriesKey]seriesInfo{},
		removed:    map[SeriesKey]bool{},
		containers: b.containers,
		dropped:    map[string]int{},
	}
	// 키가 늘어나는 순서로만 들어오므로 페이지를 꽉 채운다.
	a.recent.FillPercent = 1.0
	return a
}

func (a *appender) add(batch Batch) error {
	values := make(map[uint32]float64, len(batch.Samples))
	day := batch.At.Unix() / daySeconds
	a.touchContainers(batch)
	for _, s := range batch.Samples {
		// UTF-8이 아닌 이름은 JSON으로 저장하면 바뀌어 다시 찾을 수 없다.
		if math.IsNaN(s.Value) || math.IsInf(s.Value, 0) || !utf8.ValidString(s.Metric) || !utf8.ValidString(s.Label) {
			a.dropped[batch.Host]++
			continue
		}
		id, ok, err := a.seriesID(SeriesKey{batch.Host, s.Metric, s.Label}, day)
		if err != nil {
			return err
		}
		if !ok {
			a.dropped[batch.Host]++
			continue
		}
		values[id] = s.Value
	}
	if len(values) == 0 {
		return nil
	}

	entries := make([]entry, 0, len(values))
	for id, value := range values {
		entries = append(entries, entry{id, value})
	}
	slices.SortFunc(entries, func(x, y entry) int { return cmp.Compare(x.series, y.series) })

	hostID, err := a.hostID(batch.Host)
	if err != nil {
		return err
	}
	if err := a.recent.Put(timeKey(batch.At.Unix(), hostID), encodeRecent(entries)); err != nil {
		return fmt.Errorf("put recent batch: %w", err)
	}
	return nil
}

func (a *appender) hostID(name string) (uint32, error) {
	if id, ok := a.names.hosts[name]; ok {
		return id, nil
	}
	if id, ok := a.newHosts[name]; ok {
		return id, nil
	}
	id, err := nextID(a.hosts)
	if err != nil {
		return 0, err
	}
	if err := a.hosts.Put(idBytes(id), []byte(name)); err != nil {
		return 0, fmt.Errorf("put host: %w", err)
	}
	a.newHosts[name] = id
	return id, nil
}

// find는 이 트랜잭션에서 바꾼 것을 먼저 본다. changed는 그 시계열의 바뀐 값을
// 담을 표다.
func (a *appender) find(key SeriesKey) (info seriesInfo, changed map[SeriesKey]seriesInfo, ok bool) {
	if info, ok := a.newSeries[key]; ok {
		return info, a.newSeries, true
	}
	if info, ok := a.touched[key]; ok {
		return info, a.touched, true
	}
	info, ok = a.names.series[key]
	return info, a.touched, ok && !a.removed[key]
}

// seriesID는 시계열의 ID를 찾거나 만들고, 날이 바뀌었으면 마지막 날을 적는다.
// ok는 시계열 상한 때문에 새로 만들 수 없으면 false다.
func (a *appender) seriesID(key SeriesKey, day int64) (id uint32, ok bool, err error) {
	if info, changed, ok := a.find(key); ok {
		if day > info.lastDay {
			info.lastDay = day
			hostID, err := a.hostID(key.Host)
			if err != nil {
				return 0, false, err
			}
			if err := putSeries(a.series, info.id, seriesRecord{HostID: hostID, Metric: key.Metric, Label: key.Label, LastDay: day}); err != nil {
				return 0, false, err
			}
			changed[key] = info
		}
		return info.id, true, nil
	}
	if ok, err := a.hasRoom(key); err != nil || !ok {
		return 0, false, err
	}
	hostID, err := a.hostID(key.Host)
	if err != nil {
		return 0, false, err
	}
	id, err = nextID(a.series)
	if err != nil {
		return 0, false, err
	}
	if err := putSeries(a.series, id, seriesRecord{HostID: hostID, Metric: key.Metric, Label: key.Label, LastDay: day}); err != nil {
		return 0, false, err
	}
	a.newSeries[key] = seriesInfo{id, day}
	a.count(key, 1)
	if c := a.containers[key.Host]; c != nil && metric.IsContainer(key.Metric) {
		c.last[key.Label] = max(c.last[key.Label], c.now)
	}
	return id, true, nil
}

func nextID(bucket *bbolt.Bucket) (uint32, error) {
	seq, err := bucket.NextSequence()
	if err != nil {
		return 0, fmt.Errorf("allocate id: %w", err)
	}
	if seq > math.MaxUint32 {
		return 0, errors.New("allocate id: ids are exhausted")
	}
	return uint32(seq), nil
}

// Series는 Store를 구현한다.
func (b *Bolt) Series(ctx context.Context, host string) ([]SeriesKey, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.RLock()
	keys := make([]SeriesKey, 0, len(b.names.series))
	for key := range b.names.series {
		if host == "" || key.Host == host {
			keys = append(keys, key)
		}
	}
	b.mu.RUnlock()

	slices.SortFunc(keys, func(x, y SeriesKey) int {
		return cmp.Or(cmp.Compare(x.Host, y.Host), cmp.Compare(x.Metric, y.Metric), cmp.Compare(x.Label, y.Label))
	})
	return keys, nil
}

// lookup은 시계열과 호스트의 ID를 찾는다.
func (b *Bolt) lookup(key SeriesKey) (series, host uint32, ok bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	info, ok := b.names.series[key]
	return info.id, b.names.hosts[key.Host], ok
}

// Stats는 Store를 구현한다.
func (b *Bolt) Stats(ctx context.Context) (Stats, error) {
	if err := ctx.Err(); err != nil {
		return Stats{}, err
	}
	info, err := os.Stat(b.db.Path())
	if err != nil {
		return Stats{}, fmt.Errorf("stat database: %w", withoutPath(err))
	}
	dbStats := b.db.Stats()
	b.mu.RLock()
	series := len(b.names.series)
	b.mu.RUnlock()
	return Stats{
		FileBytes: info.Size(),
		FreeBytes: int64(dbStats.FreePageN+dbStats.PendingPageN) * int64(b.db.Info().PageSize),
		Series:    series,
	}, nil
}

// PutAlertState는 Store를 구현한다.
func (b *Bolt) PutAlertState(ctx context.Context, state []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := b.db.Update(func(tx *bbolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(bucketAlert))
		if err != nil {
			return fmt.Errorf("create bucket %s: %w", bucketAlert, err)
		}
		return bucket.Put([]byte(keyState), state)
	})
	if err != nil {
		return fmt.Errorf("save alert state: %w", err)
	}
	return nil
}

// AlertState는 마지막으로 저장한 알림 상태를 읽는다. 없으면 nil이다.
func (b *Bolt) AlertState(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var state []byte
	err := b.db.View(func(tx *bbolt.Tx) error {
		if bucket := tx.Bucket([]byte(bucketAlert)); bucket != nil {
			state = bytes.Clone(bucket.Get([]byte(keyState)))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read alert state: %w", err)
	}
	return state, nil
}

// Close는 진행 중인 트랜잭션이 끝나기를 기다린 뒤 파일을 닫는다.
func (b *Bolt) Close() error {
	if err := b.db.Close(); err != nil {
		return fmt.Errorf("close database: %w", withoutPath(err))
	}
	return nil
}

// scanTimes는 [from, to) 시각의 키를 순서대로 돌며 fn을 부른다. k와 v는 fn
// 안에서만 유효하다.
func scanTimes(bucket *bbolt.Bucket, from, to int64, fn func(sec int64, id uint32, k, v []byte) error) error {
	cursor := bucket.Cursor()
	end := timeKey(to, 0)
	for k, v := cursor.Seek(timeKey(from, 0)); k != nil && bytes.Compare(k, end) < 0; k, v = cursor.Next() {
		sec, id, err := parseTimeKey(k)
		if err != nil {
			return err
		}
		if err := fn(sec, id, k, v); err != nil {
			return err
		}
	}
	return nil
}
