package storage

import (
	"math"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"go.etcd.io/bbolt"
)

const day = 24 * time.Hour

func maintainAll(t *testing.T, b *Bolt, r MaintainRequest) {
	t.Helper()
	for range 2000 {
		more, err := b.Maintain(t.Context(), r)
		if err != nil {
			t.Fatalf("maintain: %v", err)
		}
		if !more {
			return
		}
	}
	t.Fatal("maintain never finished")
}

// rollupOf는 저장된 요약을 읽는다. 없으면 count가 0이다.
func rollupOf(t *testing.T, b *Bolt, key SeriesKey, block time.Time) summary {
	t.Helper()
	series, host, ok := b.lookup(key)
	if !ok {
		t.Fatalf("no series %v", key)
	}
	var out summary
	err := b.db.View(func(tx *bbolt.Tx) (err error) {
		out, err = findRollup(tx.Bucket([]byte(bucketRollup)).Get(timeKey(block.Unix(), host)), series)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// dropRollups는 이전 버전이 만든 파일처럼 요약과 last_day를 없앤다. blocks가
// 비어 있으면 버킷까지 지운다.
func dropRollups(t *testing.T, b *Bolt, blocks ...time.Time) {
	t.Helper()
	err := b.db.Update(func(tx *bbolt.Tx) error {
		for _, block := range blocks {
			if err := deleteTimes(tx.Bucket([]byte(bucketRollup)), block.Unix(), block.Unix()+1); err != nil {
				return err
			}
		}
		if len(blocks) > 0 {
			return nil
		}
		series := tx.Bucket([]byte(bucketSeries))
		records := map[uint32]seriesRecord{}
		err := series.ForEach(func(k, v []byte) error {
			id, rec, err := parseSeries(k, v)
			records[id] = rec
			return err
		})
		if err != nil {
			return err
		}
		for id, rec := range records {
			rec.LastDay = 0
			if err := putSeries(series, id, rec); err != nil {
				return err
			}
		}
		return tx.DeleteBucket([]byte(bucketRollup))
	})
	if err != nil {
		t.Fatal(err)
	}
}

// checkRollups는 저장된 요약이 모두 chunk에서 다시 계산한 값과 같은지 본다.
// 요약이 없는 블록의 수를 반환한다.
func checkRollups(t *testing.T, b *Bolt) (missing int) {
	t.Helper()
	series := b.names.byID()
	err := b.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(bucketChunk)).ForEach(func(k, v []byte) error {
			block, id, err := parseTimeKey(k)
			if err != nil {
				return err
			}
			points, err := decodeChunk(block, v)
			if err != nil {
				return err
			}
			got, err := findRollup(tx.Bucket([]byte(bucketRollup)).Get(timeKey(block, series[id].host)), id)
			if err != nil {
				return err
			}
			if got.count == 0 {
				missing++
			} else if want := summarize(points); got != want {
				t.Errorf("block %d series %d: rollup %+v, want %+v", block, id, got, want)
			}
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	return missing
}

func TestRollupFormat(t *testing.T) {
	entries := []rollupEntry{
		{1, summary{1, -1.5, -1.5, -1.5}},
		{7, summary{3600, 1e18, math.SmallestNonzeroFloat64, 1e18}},
		{math.MaxUint32, summary{2, 3, 1, 2}},
	}
	value := encodeRollup(entries)
	if len(value) != len(entries)*rollupEntrySize {
		t.Fatalf("length = %d", len(value))
	}
	got, err := decodeRollup(value)
	if err != nil || !reflect.DeepEqual(got, entries) {
		t.Errorf("round trip = %+v, %v", got, err)
	}
	for _, e := range entries {
		if s, err := findRollup(value, e.series); err != nil || s != e.summary {
			t.Errorf("find %d = %+v, %v", e.series, s, err)
		}
	}
	for _, id := range []uint32{0, 2, 8} {
		if s, err := findRollup(value, id); err != nil || s.count != 0 {
			t.Errorf("find missing %d = %+v, %v", id, s, err)
		}
	}
	if s, err := findRollup(nil, 1); err != nil || s.count != 0 {
		t.Errorf("find in empty = %+v, %v", s, err)
	}
	if _, err := findRollup(value[1:], 1); err == nil {
		t.Error("a broken value is accepted")
	}
}

func TestRollupMatchesRaw(t *testing.T) {
	b := newTest(t)
	key := SeriesKey{"h", "cpu", ""}
	mustAppend(t, b, cpuBatch(at(1, 0, 0), 5), cpuBatch(at(1, 0, 10), -1), cpuBatch(at(1, 59, 59), 2), cpuBatch(at(2, 0, 0), 9),
		Batch{Host: "other", At: at(1, 0, 0), Samples: []Sample{{Metric: "cpu", Value: 100}}})

	maintainAll(t, b, MaintainRequest{Now: at(2, 4, 59)})
	if s := rollupOf(t, b, key, at(1, 0, 0)); s.count != 0 {
		t.Errorf("rolled up too early: %+v", s)
	}
	maintainAll(t, b, MaintainRequest{Now: at(2, 5, 0)})
	want := summary{count: 3, sum: 6, min: -1, max: 5}
	if s := rollupOf(t, b, key, at(1, 0, 0)); s != want {
		t.Errorf("rollup = %+v, want %+v", s, want)
	}
	if s := rollupOf(t, b, SeriesKey{"other", "cpu", ""}, at(1, 0, 0)); s != single(100) {
		t.Errorf("other host = %+v", s)
	}

	// 늦게 온 점은 더해지고, 다시 보낸 점은 두 번 세지 않는다.
	mustAppend(t, b, cpuBatch(at(1, 0, 20), 10), cpuBatch(at(1, 0, 0), 5), cpuBatch(at(1, 0, 10), -2))
	maintainAll(t, b, MaintainRequest{Now: at(2, 5, 10)})
	want = summary{count: 4, sum: 15, min: -2, max: 10}
	if s := rollupOf(t, b, key, at(1, 0, 0)); s != want {
		t.Errorf("after late batches = %+v, want %+v", s, want)
	}

	// 개수가 같아도 다시 보낸 값이 이긴다. 정리하기 전의 조회에도 반영된다.
	mustAppend(t, b, cpuBatch(at(1, 0, 20), 20))
	points, err := b.Range(t.Context(), Query{Key: key, From: at(1, 0, 0), To: at(2, 0, 0), Step: time.Hour})
	if err != nil || len(points) != 1 || points[0].Max != 20 || points[0].Count != 4 {
		t.Errorf("late value is not visible before compaction: %+v, %v", points, err)
	}
	maintainAll(t, b, MaintainRequest{Now: at(2, 5, 15)})
	want = summary{count: 4, sum: 25, min: -2, max: 20}
	if s := rollupOf(t, b, key, at(1, 0, 0)); s != want {
		t.Errorf("after a changed value = %+v, want %+v", s, want)
	}

	// 다른 호스트나 시계열만 늦게 와도 기존 요약은 그대로다.
	mustAppend(t, b, Batch{Host: "h", At: at(1, 0, 30), Samples: []Sample{{Metric: "mem", Value: 1}}})
	maintainAll(t, b, MaintainRequest{Now: at(2, 5, 20)})
	if s := rollupOf(t, b, key, at(1, 0, 0)); s != want {
		t.Errorf("after another series = %+v, want %+v", s, want)
	}
	if n := checkRollups(t, b); n != 0 {
		t.Errorf("%d blocks have no rollup", n)
	}

	// 같은 블록을 다시 요약해도 같다.
	err = b.db.Update(func(tx *bbolt.Tx) error {
		_, err := rollUp(tx, at(1, 0, 0).Unix(), b.names.byID())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if s := rollupOf(t, b, key, at(1, 0, 0)); s != want {
		t.Errorf("rolled up twice = %+v, want %+v", s, want)
	}
}

// 시계가 뒤로 가서 원본이 지워진 시간에 값이 와도 요약을 덮어쓰지 않는다.
func TestRollupSurvivesExpiredRaw(t *testing.T) {
	b := newTest(t)
	key := SeriesKey{"h", "cpu", ""}
	for i := range 10 {
		mustAppend(t, b, cpuBatch(at(1, i, 0), float64(i)))
	}
	maintainAll(t, b, MaintainRequest{Now: at(3, 0, 0).Add(day), Retention: day, RollupRetention: 90 * day})
	if n := bucketKeys(t, b, bucketChunk); n != 0 {
		t.Fatalf("%d chunks remain", n)
	}
	want := summary{count: 10, sum: 45, min: 0, max: 9}
	query := Query{Key: key, From: at(1, 0, 0), To: at(2, 0, 0), Step: time.Hour}
	check := func(when string) {
		t.Helper()
		if s := rollupOf(t, b, key, at(1, 0, 0)); s != want {
			t.Errorf("%s: rollup = %+v, want %+v", when, s, want)
		}
		points, err := b.Range(t.Context(), query)
		if err != nil || len(points) != 1 || points[0].Count != 10 || points[0].Avg != 4.5 {
			t.Errorf("%s: range = %+v, %v", when, points, err)
		}
	}
	for i := range 2 {
		mustAppend(t, b, cpuBatch(at(1, 30, i), 1000))
		check("in recent")
		maintainAll(t, b, MaintainRequest{Now: at(3, 0, 0)})
		check("compacted")
	}
}

func TestRollupRetention(t *testing.T) {
	b := newTest(t)
	key := SeriesKey{"h", "cpu", ""}
	mustAppend(t, b, cpuBatch(at(1, 0, 0), 1), cpuBatch(at(2, 0, 0), 2), cpuBatch(at(3, 0, 0).Add(3*day), 3))
	end := at(2, 0, 0) // 1시 블록의 끝
	for _, tt := range []struct {
		now             time.Time
		chunks, rollups int
	}{
		{end.Add(day - time.Second), 2, 2},
		{end.Add(day), 1, 2},
		{end.Add(2*day - time.Second), 0, 2},
		{end.Add(2 * day), 0, 1},
		{end.Add(2*day + time.Hour - time.Second), 0, 1},
		{end.Add(2*day + time.Hour), 0, 0},
	} {
		maintainAll(t, b, MaintainRequest{Now: tt.now, Retention: day, RollupRetention: 2 * day})
		if c, r := bucketKeys(t, b, bucketChunk), bucketKeys(t, b, bucketRollup); c != tt.chunks || r != tt.rollups {
			t.Errorf("at %s: chunks=%d rollups=%d, want %d and %d", tt.now, c, r, tt.chunks, tt.rollups)
		}
	}
	if _, _, ok := b.lookup(key); !ok {
		t.Error("the name of live data is gone")
	}
}

func TestRollupExpiresManyBlocks(t *testing.T) {
	b := newTest(t)
	for i := range 60 {
		mustAppend(t, b, cpuBatch(at(0, 0, 0).Add(time.Duration(i)*time.Hour), 1))
	}
	maintainAll(t, b, MaintainRequest{Now: at(0, 0, 0).Add(61 * time.Hour)})
	// 50번째 블록까지 끝났다. 한 번에 하루치씩 지운다.
	maintainAll(t, b, MaintainRequest{Now: at(0, 0, 0).Add(50*time.Hour + day), Retention: day, RollupRetention: day})
	if c, r := bucketKeys(t, b, bucketChunk), bucketKeys(t, b, bucketRollup); c != 10 || r != 10 {
		t.Errorf("chunks=%d rollups=%d, want 10 and 10", c, r)
	}
}

func TestRollupBackfill(t *testing.T) {
	fill := func(t *testing.T, b *Bolt) {
		t.Helper()
		for i := range 48 {
			when := at(0, 0, 0).Add(time.Duration(i) * time.Hour)
			mustAppend(t, b, cpuBatch(when, float64(i)), cpuBatch(when.Add(time.Minute), 1), hostBatch("other", when, 5))
		}
		maintainAll(t, b, MaintainRequest{Now: at(0, 0, 0).Add(50 * time.Hour)})
	}
	request := MaintainRequest{Now: at(0, 0, 0).Add(3 * day), Retention: day, RollupRetention: 90 * day}

	t.Run("old file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "pulse.db")
		b := openTest(t, path)
		fill(t, b)
		dropRollups(t, b)
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
		b = openTest(t, path)
		before := bucketKeys(t, b, bucketChunk)
		// 48시간을 채우는 동안에는 보존 기간이 지난 원본도 지우지 않는다.
		for i := range 48 {
			more, err := b.Maintain(t.Context(), request)
			if err != nil || !more {
				t.Fatalf("step %d: more=%v, %v", i, more, err)
			}
			if n := bucketKeys(t, b, bucketChunk); n != before {
				t.Fatalf("step %d: %d chunks, want %d", i, n, before)
			}
			if i == 20 { // 중간에 다시 열어도 이어서 채운다
				if err := b.Close(); err != nil {
					t.Fatal(err)
				}
				b = openTest(t, path)
			}
		}
		if n := checkRollups(t, b); n != 0 {
			t.Errorf("%d series blocks are missing", n)
		}
		maintainAll(t, b, request)
		if c, r := bucketKeys(t, b, bucketChunk), bucketKeys(t, b, bucketRollup); c != 0 || r != 96 {
			t.Errorf("chunks=%d rollups=%d, want 0 and 96", c, r)
		}
	})
	t.Run("gap in the middle", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "pulse.db")
		b := openTest(t, path)
		fill(t, b)
		dropRollups(t, b, at(5, 0, 0), at(6, 0, 0), at(20, 0, 0))
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
		b = openTest(t, path)
		if n := checkRollups(t, b); n != 6 {
			t.Fatalf("%d series blocks are missing, want 6", n)
		}
		maintainAll(t, b, MaintainRequest{Now: request.Now})
		if n := checkRollups(t, b); n != 0 {
			t.Errorf("%d series blocks are still missing", n)
		}
	})
}

// 요약을 읽어도 원본을 읽은 것과 같은 결과가 나와야 한다.
func TestRangeSourcesAgree(t *testing.T) {
	b := newTest(t)
	random := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // 되풀이할 수 있는 시험 값이다
	key := SeriesKey{"h", "cpu", ""}
	start := at(0, 0, 0)
	sums, counts := map[int64]float64{}, map[int64]int{} // 2시간 구간의 원본 합
	for hour := range 30 {
		if hour == 7 || hour == 8 {
			continue
		}
		for range 1 + random.IntN(40) { // 시간마다 개수가 다르다
			when := start.Add(time.Duration(hour)*time.Hour + time.Duration(random.IntN(3600))*time.Second)
			value := random.Float64()*100 - 20
			points, err := b.Range(t.Context(), Query{Key: key, From: when, To: when.Add(time.Second)})
			if err == nil && len(points) > 0 {
				continue // 같은 초는 덮어쓰므로 한 번만 넣는다
			}
			mustAppend(t, b, cpuBatch(when, value))
			slot := floorTo(when.Unix(), 7200)
			sums[slot] += value
			counts[slot]++
		}
	}
	queries := []Query{
		{Key: key, From: start, To: start.Add(30 * time.Hour), Step: time.Hour},
		{Key: key, From: start, To: start.Add(30 * time.Hour), Step: 2 * time.Hour},
		{Key: key, From: start.Add(90 * time.Minute), To: start.Add(20*time.Hour + time.Second), Step: time.Hour},
		{Key: key, From: start.Add(3 * time.Hour), To: start.Add(25 * time.Hour), Step: 24 * time.Hour},
	}
	read := func() [][]Point {
		var out [][]Point
		for _, q := range queries {
			points, err := b.Range(t.Context(), q)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, points)
		}
		return out
	}
	want := read()
	for _, p := range want[1] {
		mean := sums[p.At.Unix()] / float64(counts[p.At.Unix()])
		if p.Count != counts[p.At.Unix()] || math.Abs(p.Avg-mean) > 1e-9*math.Abs(mean)+1e-12 {
			t.Errorf("%s: %+v, want mean %v of %d", p.At, p, mean, counts[p.At.Unix()])
		}
	}
	if first := want[2][0].At; !first.Equal(start.Add(time.Hour)) {
		t.Errorf("from is not rounded down: %s", first)
	}
	if last := want[2][len(want[2])-1].At; !last.Equal(start.Add(20 * time.Hour)) {
		t.Errorf("to is not rounded up: %s", last)
	}

	check := func(stage string) {
		t.Helper()
		got := read()
		for i := range want {
			if len(got[i]) != len(want[i]) {
				t.Fatalf("%s: query %d has %d points, want %d", stage, i, len(got[i]), len(want[i]))
			}
			for j, w := range want[i] {
				g := got[i][j]
				if !g.At.Equal(w.At) || g.Count != w.Count || g.Min != w.Min || g.Max != w.Max || math.Abs(g.Avg-w.Avg) > 1e-9*math.Abs(w.Avg)+1e-12 {
					t.Errorf("%s: query %d point %d = %+v, want %+v", stage, i, j, g, w)
				}
			}
		}
	}
	maintainAll(t, b, MaintainRequest{Now: start.Add(12 * time.Hour)})
	check("half compacted")
	maintainAll(t, b, MaintainRequest{Now: start.Add(40 * time.Hour)})
	check("compacted")
	maintainAll(t, b, MaintainRequest{Now: start.Add(100 * day), Retention: day, RollupRetention: 366 * day})
	if n := bucketKeys(t, b, bucketChunk); n != 0 {
		t.Fatalf("%d chunks remain", n)
	}
	check("raw expired")

	// 1시간보다 잘게 나누면 원본만 읽는다.
	points, err := b.Range(t.Context(), Query{Key: key, From: start, To: start.Add(30 * time.Hour), Step: time.Minute})
	if err != nil || len(points) != 0 {
		t.Errorf("fine step = %d points, %v; want none", len(points), err)
	}
	if _, err := b.Range(t.Context(), Query{Key: key, From: start, To: start.Add(day), Step: 90 * time.Minute}); err == nil {
		t.Error("a step of 90m is accepted")
	}
}

func TestSeriesForgetsUnusedNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pulse.db")
	b := openTest(t, path)
	mustAppend(t, b, manySeries("h", at(1, 0, 0), maxHostSeries), hostBatch("other", at(1, 0, 0), 1))
	keep := Batch{Host: "h", At: at(1, 0, 0).Add(5 * day), Samples: []Sample{{Metric: "m", Label: "3", Value: 1}}}
	mustAppend(t, b, keep)
	fresh := Batch{Host: "h", At: keep.At, Samples: []Sample{{Metric: "new", Value: 1}}}
	if r, err := b.Append(t.Context(), []Batch{fresh}); err != nil || r.Dropped["h"] != 1 {
		t.Fatalf("the host is not full: %+v, %v", r, err)
	}

	count := func(b *Bolt) int {
		keys, err := b.Series(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		return len(keys)
	}
	gone := at(0, 0, 0).Add(day + 30*day) // 마지막 날이 끝나고 30일이 지났다
	request := MaintainRequest{Now: gone, Retention: day}
	maintainAll(t, b, request) // 시계를 믿기 전에는 RollupRetention이 0이다
	if n := count(b); n != maxHostSeries+1 {
		t.Errorf("names were removed without a trusted clock: %d", n)
	}
	request.RollupRetention = 30 * day
	request.Now = gone.Add(-time.Second)
	maintainAll(t, b, request)
	if n := count(b); n != maxHostSeries+1 {
		t.Errorf("names were removed a second early: %d", n)
	}
	request.Now = gone
	maintainAll(t, b, request)
	check := func(b *Bolt) {
		t.Helper()
		keys, err := b.Series(t.Context(), "")
		if err != nil || !reflect.DeepEqual(keys, []SeriesKey{{"h", "m", "3"}}) {
			t.Errorf("names = %v, %v", keys, err)
		}
	}
	check(b)
	if n := bucketKeys(t, b, bucketRollup); n != 1 {
		t.Errorf("%d rollups remain, want the one of the live series", n)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	b = openTest(t, path)
	check(b)

	// 자리가 생겼고, 지운 ID를 다시 쓰지 않는다.
	if r, err := b.Append(t.Context(), []Batch{fresh}); err != nil || len(r.Dropped) != 0 {
		t.Errorf("append after cleanup = %+v, %v", r, err)
	}
	if id, _, _ := b.lookup(SeriesKey{"h", "new", ""}); id != maxHostSeries+2 {
		t.Errorf("new id = %d, want %d", id, maxHostSeries+2)
	}
}

func TestSeriesLastDay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pulse.db")
	b := openTest(t, path)
	key := SeriesKey{"h", "cpu", ""}
	today := at(0, 0, 0).Unix() / daySeconds
	saved := func() int64 {
		t.Helper()
		id, _, _ := b.lookup(key)
		var out int64
		err := b.db.View(func(tx *bbolt.Tx) error {
			_, rec, err := parseSeries(idBytes(id), tx.Bucket([]byte(bucketSeries)).Get(idBytes(id)))
			out = rec.LastDay
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if out != b.names.series[key].lastDay {
			t.Errorf("file has day %d, memory has %d", out, b.names.series[key].lastDay)
		}
		return out
	}
	for i, tt := range []struct {
		batches []Batch
		want    int64
	}{
		{[]Batch{cpuBatch(at(1, 0, 0), 1), cpuBatch(at(1, 0, 0).Add(day), 1)}, today + 1}, // 새 이름이 한 묶음에서 날을 넘긴다
		{[]Batch{cpuBatch(at(1, 0, 0), 1)}, today + 1},                                    // 뒤로 가지 않는다
		{[]Batch{cpuBatch(at(1, 0, 0).Add(2*day), 1), cpuBatch(at(1, 0, 0).Add(3*day), 1)}, today + 3},
	} {
		mustAppend(t, b, tt.batches...)
		if got := saved(); got != tt.want {
			t.Errorf("step %s: last day %d, want %d", strconv.Itoa(i), got, tt.want)
		}
	}

	// 이전 버전이 만든 기록은 오늘로 본다.
	dropRollups(t, b)
	now := time.Now().Unix() / daySeconds
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	b = openTest(t, path)
	if got := saved(); got < now {
		t.Errorf("last day after upgrade = %d, want at least %d", got, now)
	}
}

// setLastDay는 last_day를 모르는 이전 버전이 값을 저장한 것처럼 옛 날짜로 되돌린다.
func setLastDay(t *testing.T, b *Bolt, day int64, keys ...SeriesKey) {
	t.Helper()
	err := b.db.Update(func(tx *bbolt.Tx) error {
		for _, key := range keys {
			id, host, _ := b.lookup(key)
			if err := putSeries(tx.Bucket([]byte(bucketSeries)), id, seriesRecord{HostID: host, Metric: key.Metric, Label: key.Label, LastDay: day}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// 이전 버전으로 오래 되돌렸다가 다시 올려도 데이터가 남은 이름을 지우지 않는다.
func TestSeriesSurvivesOldVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pulse.db")
	b := openTest(t, path)
	compacted, recent, empty := SeriesKey{"a", "cpu", ""}, SeriesKey{"b", "cpu", ""}, SeriesKey{"c", "cpu", ""}
	mustAppend(t, b, hostBatch("a", at(1, 0, 0), 1), hostBatch("b", at(1, 0, 0), 1), hostBatch("c", at(1, 0, 0), 1))
	maintainAll(t, b, MaintainRequest{Now: at(5, 0, 0)})

	later := at(1, 0, 0).Add(100 * day)
	mustAppend(t, b, hostBatch("a", later, 2))
	maintainAll(t, b, MaintainRequest{Now: later.Add(2 * time.Hour), Retention: 7 * day})
	dropRollups(t, b, later)
	mustAppend(t, b, hostBatch("b", later.Add(2*time.Hour), 3))
	setLastDay(t, b, at(0, 0, 0).Unix()/daySeconds, compacted, recent, empty)
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}

	b = openTest(t, path)
	now := later.Add(2*time.Hour + time.Minute) // b의 값은 아직 정리되지 않았다
	maintainAll(t, b, MaintainRequest{Now: now, Retention: 7 * day, RollupRetention: 90 * day})
	keys, err := b.Series(t.Context(), "")
	if err != nil || !reflect.DeepEqual(keys, []SeriesKey{compacted, recent}) {
		t.Fatalf("names = %v, %v; want a and b", keys, err)
	}
	for _, key := range keys {
		points, err := b.Range(t.Context(), Query{Key: key, From: later, To: now, Step: time.Hour})
		if err != nil || len(points) != 1 {
			t.Errorf("%v = %+v, %v", key, points, err)
		}
		if got, want := b.names.series[key].lastDay, later.Unix()/daySeconds; got != want {
			t.Errorf("%v: last day %d, want %d", key, got, want)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	b = openTest(t, path)
	if got, want := b.names.series[compacted].lastDay, later.Unix()/daySeconds; got != want {
		t.Errorf("raised last day is not saved: %d, want %d", got, want)
	}
}

func TestSeriesUpgradeWithClockInThePast(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pulse.db")
	b := openTest(t, path)
	future := time.Now().Add(400 * day).UTC().Truncate(time.Hour)
	mustAppend(t, b, hostBatch("a", future, 1), hostBatch("b", future.Add(-50*day), 1))
	maintainAll(t, b, MaintainRequest{Now: future.Add(2 * time.Hour)})
	dropRollups(t, b)
	if err := b.upgrade(time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := b.reloadNames(); err != nil {
		t.Fatal(err)
	}
	for key, info := range b.names.series {
		if info.lastDay != future.Unix()/daySeconds {
			t.Errorf("%v: last day %d, want the day of the newest data %d", key, info.lastDay, future.Unix()/daySeconds)
		}
	}
}

func TestRollupBackfillSkipsUnusableBlocks(t *testing.T) {
	setup := func(t *testing.T) *Bolt {
		t.Helper()
		b := newTest(t)
		for hour := range 3 {
			mustAppend(t, b, cpuBatch(at(hour, 0, 0), 1))
		}
		maintainAll(t, b, MaintainRequest{Now: at(5, 0, 0)})
		dropRollups(t, b, at(0, 0, 0), at(1, 0, 0), at(2, 0, 0))
		b.rolledUpTo = 0
		return b
	}
	expire := MaintainRequest{Now: at(5, 0, 0).Add(2 * day), Retention: day, RollupRetention: 90 * day}

	t.Run("corrupt", func(t *testing.T) {
		b := setup(t)
		id, _, _ := b.lookup(SeriesKey{"h", "cpu", ""})
		err := b.db.Update(func(tx *bbolt.Tx) error {
			return tx.Bucket([]byte(bucketChunk)).Put(timeKey(at(1, 0, 0).Unix(), id), []byte("broken"))
		})
		if err != nil {
			t.Fatal(err)
		}
		failures := 0
		for range 20 {
			if _, err := b.Maintain(t.Context(), expire); err != nil {
				failures++
			}
		}
		if c, r := bucketKeys(t, b, bucketChunk), bucketKeys(t, b, bucketRollup); failures != 1 || c != 0 || r != 2 {
			t.Errorf("failures=%d chunks=%d rollups=%d, want 1, 0 and 2", failures, c, r)
		}
	})
	t.Run("nameless", func(t *testing.T) {
		b := setup(t)
		if err := b.db.Update(func(tx *bbolt.Tx) error { return b.forget(tx, []SeriesKey{{"h", "cpu", ""}}) }); err != nil {
			t.Fatal(err)
		}
		if err := b.reloadNames(); err != nil {
			t.Fatal(err)
		}
		maintainAll(t, b, expire)
		if c, r := bucketKeys(t, b, bucketChunk), bucketKeys(t, b, bucketRollup); c != 0 || r != 0 {
			t.Errorf("chunks=%d rollups=%d, want none", c, r)
		}
	})
}
