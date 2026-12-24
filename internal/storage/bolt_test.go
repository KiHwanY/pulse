package storage

import (
	"context"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.etcd.io/bbolt"
)

func at(hour, minute, second int) time.Time {
	return time.Date(2026, 1, 10, hour, minute, second, 0, time.UTC)
}

func openTest(t *testing.T, path string) *Bolt {
	t.Helper()
	b, err := OpenBolt(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		if err := b.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return b
}

func newTest(t *testing.T) *Bolt {
	t.Helper()
	return openTest(t, filepath.Join(t.TempDir(), "pulse.db"))
}

func cpuBatch(when time.Time, value float64) Batch {
	return Batch{Host: "h", At: when, Samples: []Sample{{Metric: "cpu", Value: value}}}
}

func mustAppend(t *testing.T, s Store, batches ...Batch) {
	t.Helper()
	if _, err := s.Append(t.Context(), batches); err != nil {
		t.Fatalf("append: %v", err)
	}
}

func mustMaintain(t *testing.T, s Store, now time.Time, retention time.Duration) {
	t.Helper()
	for range 1000 {
		more, err := s.Maintain(t.Context(), MaintainRequest{Now: now, Retention: retention})
		if err != nil {
			t.Fatalf("maintain: %v", err)
		}
		if !more {
			return
		}
	}
	t.Fatal("maintain never finished")
}

// values는 cpu 시계열의 원본을 "시:분:초=값" 목록으로 반환한다.
func values(t *testing.T, s Store, from, to time.Time) []string {
	t.Helper()
	points, err := s.Range(t.Context(), Query{Key: SeriesKey{"h", "cpu", ""}, From: from, To: to})
	if err != nil {
		t.Fatalf("range: %v", err)
	}
	out := []string{}
	for _, p := range points {
		if p.Count != 1 || p.Min != p.Avg || p.Max != p.Avg {
			t.Errorf("raw point is aggregated: %+v", p)
		}
		out = append(out, p.At.Format("15:04:05")+"="+strconv.FormatFloat(p.Avg, 'g', -1, 64))
	}
	return out
}

func wantValues(t *testing.T, s Store, want ...string) {
	t.Helper()
	if got := values(t, s, at(0, 0, 0), at(23, 59, 59)); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func bucketKeys(t *testing.T, b *Bolt, name string) int {
	t.Helper()
	n := 0
	err := b.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(name)).ForEach(func(_, _ []byte) error { n++; return nil })
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestTimelineBlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pulse.db")
	b := openTest(t, path)
	mustAppend(t, b, cpuBatch(at(0, 59, 50), 1), cpuBatch(at(1, 0, 0), 2), cpuBatch(at(1, 0, 10), 3))
	want := []string{"00:59:50=1", "01:00:00=2", "01:00:10=3"}
	wantValues(t, b, want...)

	// 블록이 끝나고 5분이 되기 1초 전에는 정리하지 않는다.
	mustMaintain(t, b, at(1, 4, 59), 0)
	if n := bucketKeys(t, b, bucketChunk); n != 0 {
		t.Errorf("compacted too early: %d chunks", n)
	}
	mustMaintain(t, b, at(1, 5, 0), 0)
	if chunks, recent := bucketKeys(t, b, bucketChunk), bucketKeys(t, b, bucketRecent); chunks != 1 || recent != 2 {
		t.Errorf("after first block: chunks=%d recent=%d, want 1 and 2", chunks, recent)
	}
	wantValues(t, b, want...)

	mustMaintain(t, b, at(3, 0, 0), 0)
	if chunks, recent := bucketKeys(t, b, bucketChunk), bucketKeys(t, b, bucketRecent); chunks != 2 || recent != 0 {
		t.Errorf("after both blocks: chunks=%d recent=%d, want 2 and 0", chunks, recent)
	}
	wantValues(t, b, want...)

	// 구간은 시작을 포함하고 끝을 뺀다.
	if got := values(t, b, at(1, 0, 0), at(1, 0, 10)); !reflect.DeepEqual(got, []string{"01:00:00=2"}) {
		t.Errorf("half-open range = %v", got)
	}

	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	wantValues(t, openTest(t, path), want...)
}

func TestTimelineClock(t *testing.T) {
	t.Run("same second is overwritten", func(t *testing.T) {
		b := newTest(t)
		mustAppend(t, b, cpuBatch(at(1, 0, 0), 1))
		mustAppend(t, b, cpuBatch(at(1, 0, 0).Add(900*time.Millisecond), 2))
		wantValues(t, b, "01:00:00=2")
	})
	t.Run("late batch merges into compacted block", func(t *testing.T) {
		b := newTest(t)
		mustAppend(t, b, cpuBatch(at(1, 0, 0), 1), cpuBatch(at(1, 0, 20), 3))
		mustMaintain(t, b, at(3, 0, 0), 0)
		mustAppend(t, b, cpuBatch(at(1, 0, 10), 2), cpuBatch(at(1, 0, 20), 30))
		want := []string{"01:00:00=1", "01:00:10=2", "01:00:20=30"}
		wantValues(t, b, want...)
		mustMaintain(t, b, at(3, 0, 0), 0)
		if n := bucketKeys(t, b, bucketRecent); n != 0 {
			t.Errorf("late batch stayed in recent: %d", n)
		}
		wantValues(t, b, want...)
	})
	t.Run("clock going backwards stays ordered", func(t *testing.T) {
		b := newTest(t)
		mustAppend(t, b, cpuBatch(at(2, 0, 0), 2))
		mustAppend(t, b, cpuBatch(at(1, 0, 0), 1))
		wantValues(t, b, "01:00:00=1", "02:00:00=2")
	})
	t.Run("invalid batches are rejected as a whole", func(t *testing.T) {
		b := newTest(t)
		for _, bad := range []Batch{cpuBatch(time.Date(2019, 12, 31, 23, 59, 59, 0, time.UTC), 1), {At: at(1, 0, 0)}} {
			if _, err := b.Append(t.Context(), []Batch{cpuBatch(at(1, 0, 0), 1), bad}); !errors.Is(err, ErrInvalidBatch) {
				t.Errorf("err = %v, want ErrInvalidBatch", err)
			}
		}
		if n := bucketKeys(t, b, bucketRecent); n != 0 {
			t.Errorf("%d batches were saved", n)
		}
	})
	t.Run("retention waits for a steady clock", func(t *testing.T) {
		var c clockCheck
		wall, mono := at(0, 0, 0), time.Duration(0)
		step := func(wallStep, monoStep time.Duration) bool {
			wall, mono = wall.Add(wallStep), mono+monoStep
			return c.trusted(wall, mono)
		}
		if step(0, 0) || step(59*time.Minute, 59*time.Minute) {
			t.Error("trusted before one hour")
		}
		if !step(time.Minute, time.Minute) {
			t.Error("not trusted after one steady hour")
		}
		if step(24*time.Hour, 10*time.Second) {
			t.Error("still trusted after a jump")
		}
		if !step(time.Hour, time.Hour) {
			t.Error("not trusted again after another steady hour")
		}
	})
}

func TestTimelineInterval(t *testing.T) {
	b := newTest(t)
	for i := range 6 { // 01:00:00부터 10초 주기, 값 0..5
		mustAppend(t, b, cpuBatch(at(1, 0, i*10), float64(i)))
	}
	for i := range 4 { // 01:01:00부터 5초 주기, 값 10..13
		mustAppend(t, b, cpuBatch(at(1, 1, i*5), float64(10+i)))
	}
	query := Query{Key: SeriesKey{"h", "cpu", ""}, From: at(1, 0, 10), To: at(1, 2, 0), Step: time.Minute}
	want := []Point{
		{At: at(1, 0, 0), Avg: 3, Min: 1, Max: 5, Count: 5}, // From 이전의 0은 빠진다
		{At: at(1, 1, 0), Avg: 11.5, Min: 10, Max: 13, Count: 4},
	}
	check := func(stage string) {
		t.Helper()
		got, err := b.Range(t.Context(), query)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, %v", stage, got, err)
		}
	}
	check("recent")
	mustMaintain(t, b, at(3, 0, 0), 0)
	check("chunk")
}

func TestTimelineRetention(t *testing.T) {
	b := newTest(t)
	mustAppend(t, b, cpuBatch(at(1, 0, 0), 1), cpuBatch(at(1, 59, 59), 2), cpuBatch(at(2, 0, 0), 3))
	const day = 24 * time.Hour

	// 1시 블록은 2시에 끝난다. 정확히 하루가 지나야 지운다.
	mustMaintain(t, b, at(2, 0, 0).Add(day-time.Second), day)
	wantValues(t, b, "01:00:00=1", "01:59:59=2", "02:00:00=3")
	mustMaintain(t, b, at(2, 0, 0).Add(day), day)
	wantValues(t, b, "02:00:00=3")

	mustMaintain(t, b, at(2, 0, 0).Add(365*day), 0)
	wantValues(t, b, "02:00:00=3")
}

func TestSeriesAreSortedAndPersisted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "pulse.db")
	b := openTest(t, path)
	result, err := b.Append(t.Context(), []Batch{
		{Host: "b", At: at(1, 0, 0), Samples: []Sample{{Metric: "disk", Label: "/z", Value: 1}, {Metric: "disk", Label: "/", Value: 1}, {Metric: "cpu", Label: "", Value: 1}}},
		{Host: "a", At: at(1, 0, 0), Samples: []Sample{{Metric: "cpu", Label: "", Value: math.NaN()}, {Metric: "mem", Label: "", Value: math.Inf(1)}, {Metric: "cpu", Label: "", Value: 7}}},
	})
	if err != nil || len(result.Dropped) != 1 || result.Dropped["a"] != 2 {
		t.Fatalf("append = %+v, %v; want 2 dropped", result, err)
	}
	all := []SeriesKey{{"a", "cpu", ""}, {"b", "cpu", ""}, {"b", "disk", "/"}, {"b", "disk", "/z"}}
	check := func(b *Bolt) {
		t.Helper()
		for host, want := range map[string][]SeriesKey{"": all, "a": all[:1], "b": all[1:], "none": {}} {
			got, err := b.Series(t.Context(), host)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("Series(%q) = %v, %v; want %v", host, got, err, want)
			}
		}
	}
	check(b)
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	b = openTest(t, path)
	check(b)

	// 다시 연 뒤에도 ID가 겹치지 않는다.
	mustAppend(t, b, Batch{Host: "c", At: at(1, 0, 10), Samples: []Sample{{Metric: "cpu", Label: "", Value: 9}}})
	got, err := b.Range(t.Context(), Query{Key: SeriesKey{"a", "cpu", ""}, From: at(0, 0, 0), To: at(2, 0, 0)})
	if err != nil || len(got) != 1 || got[0].Avg != 7 {
		t.Errorf("series a changed: %v, %v", got, err)
	}
}

func manySeries(host string, when time.Time, n int) Batch {
	batch := Batch{Host: host, At: when}
	for i := range n {
		batch.Samples = append(batch.Samples, Sample{Metric: "m", Label: strconv.Itoa(i), Value: 1})
	}
	return batch
}

func TestSeriesLimitPerHost(t *testing.T) {
	b := newTest(t)
	for _, tt := range []struct {
		batch   Batch
		dropped int
	}{
		{manySeries("h", at(1, 0, 0), maxHostSeries+5), 5},
		{manySeries("h", at(1, 0, 10), maxHostSeries), 0}, // 이미 있는 시계열은 계속 쓴다
		{cpuBatch(at(1, 0, 20), 1), 1},
		{manySeries("other", at(1, 0, 0), 10), 0},
	} {
		result, err := b.Append(t.Context(), []Batch{tt.batch})
		if err != nil || result.Dropped[tt.batch.Host] != tt.dropped {
			t.Errorf("append %s = %+v, %v; want %d dropped", tt.batch.Host, result, err, tt.dropped)
		}
	}
}

func TestSeriesLimitTotal(t *testing.T) {
	b := newTest(t)
	var batches []Batch
	for i := range maxSeries / maxHostSeries {
		batches = append(batches, manySeries(strconv.Itoa(i), at(1, 0, 0), maxHostSeries))
	}
	if result, err := b.Append(t.Context(), batches); err != nil || len(result.Dropped) != 0 {
		t.Fatalf("append = %+v, %v", result, err)
	}
	if result, err := b.Append(t.Context(), []Batch{cpuBatch(at(1, 0, 0), 1)}); err != nil || len(result.Dropped) != 1 {
		t.Errorf("append = %+v, %v; want 1 dropped", result, err)
	}
}

// 응답을 잃은 에이전트가 같은 배치를 다시 보내도 점이 늘지 않는다.
func TestIdempotentAppend(t *testing.T) {
	b := newTest(t)
	batches := []Batch{hostBatch("a", at(1, 0, 0), 1), hostBatch("a", at(1, 0, 10), 2), hostBatch("b", at(1, 0, 0), 9)}
	check := func(when string) {
		t.Helper()
		for host, want := range map[string]int{"a": 2, "b": 1} {
			points, err := b.Range(t.Context(), Query{Key: SeriesKey{Host: host, Metric: "cpu"}, From: at(1, 0, 0), To: at(2, 0, 0)})
			if err != nil || len(points) != want || points[0].Count != 1 {
				t.Errorf("%s: %s has %+v, %v", when, host, points, err)
			}
		}
	}
	mustAppend(t, b, batches...)
	mustAppend(t, b, batches...)
	check("sent twice")
	mustMaintain(t, b, at(5, 0, 0), 0)
	if n := bucketKeys(t, b, bucketRecent); n != 0 {
		t.Fatalf("%d batches are not compacted", n)
	}
	mustAppend(t, b, batches[0]) // 정리된 블록에 다시 온다
	check("sent again after compaction")
	mustMaintain(t, b, at(5, 0, 0), 0)
	check("compacted again")
}

func TestFailedAppendDoesNotLeaveNames(t *testing.T) {
	b := newTest(t)
	mustAppend(t, b, cpuBatch(at(1, 0, 0), 1))
	setSequence := func(n uint64) {
		t.Helper()
		if err := b.db.Update(func(tx *bbolt.Tx) error { return tx.Bucket([]byte(bucketSeries)).SetSequence(n) }); err != nil {
			t.Fatal(err)
		}
	}

	setSequence(math.MaxUint32) // 새 시계열 ID를 만들 수 없어 트랜잭션이 취소된다
	added := Batch{Host: "new", At: at(1, 0, 10), Samples: []Sample{{Metric: "cpu", Label: "", Value: 2}}}
	if _, err := b.Append(t.Context(), []Batch{cpuBatch(at(1, 0, 10), 2), added}); err == nil {
		t.Fatal("append succeeded without a free id")
	}
	if !b.stale {
		t.Error("names are not marked for reloading")
	}
	wantValues(t, b, "01:00:00=1")

	setSequence(1)
	mustAppend(t, b, added)
	if b.stale {
		t.Error("names were not reloaded")
	}
	if keys, err := b.Series(t.Context(), "new"); err != nil || len(keys) != 1 {
		t.Errorf("series = %v, %v", keys, err)
	}
}

func TestInvalidUTF8NamesAreNotSaved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pulse.db")
	for range 2 { // 다시 열어도 시계열이 늘지 않는다
		b := openTest(t, path)
		result, err := b.Append(t.Context(), []Batch{{Host: "h", At: at(1, 0, 0), Samples: []Sample{
			{Metric: "disk", Label: "/mnt/\xff\xfe", Value: 1}, {Metric: "\xff", Label: "", Value: 1}, {Metric: "disk", Label: "/한글", Value: 1},
		}}})
		if err != nil || result.Dropped["h"] != 2 {
			t.Errorf("append = %+v, %v; want 2 dropped", result, err)
		}
		if keys, err := b.Series(t.Context(), ""); err != nil || len(keys) != 1 || keys[0].Label != "/한글" {
			t.Errorf("series = %v, %v", keys, err)
		}
		if _, err := b.Append(t.Context(), []Batch{{Host: "\xff", At: at(1, 0, 0)}}); !errors.Is(err, ErrInvalidBatch) {
			t.Errorf("invalid host: %v", err)
		}
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRangeErrors(t *testing.T) {
	b := newTest(t)
	mustAppend(t, b, cpuBatch(at(1, 0, 0), 1))
	key := SeriesKey{"h", "cpu", ""}

	if _, err := b.Range(t.Context(), Query{Key: SeriesKey{"h", "none", ""}, From: at(0, 0, 0), To: at(1, 0, 0)}); !errors.Is(err, ErrSeriesNotFound) {
		t.Errorf("unknown series: %v", err)
	}
	for name, q := range map[string]Query{
		"empty range":     {Key: key, From: at(1, 0, 0), To: at(1, 0, 0)},
		"negative step":   {Key: key, From: at(1, 0, 0), To: at(2, 0, 0), Step: -time.Second},
		"fractional step": {Key: key, From: at(1, 0, 0), To: at(2, 0, 0), Step: 1500 * time.Millisecond},
	} {
		if _, err := b.Range(t.Context(), q); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := b.Range(ctx, Query{Key: key, From: at(0, 0, 0), To: at(2, 0, 0)}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled query: %v", err)
	}
	// 데이터가 없는 구간은 에러가 아니다.
	if got, err := b.Range(t.Context(), Query{Key: key, From: at(5, 0, 0), To: at(6, 0, 0)}); err != nil || len(got) != 0 {
		t.Errorf("empty period = %v, %v", got, err)
	}
}

func TestOpenBolt(t *testing.T) {
	t.Run("permissions", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "new", "pulse.db")
		openTest(t, path)
		for target, want := range map[string]fs.FileMode{path: 0o600, filepath.Dir(path): 0o700} {
			info, err := os.Stat(target)
			if err != nil || info.Mode().Perm() != want {
				t.Errorf("mode = %v, %v; want %v", info.Mode().Perm(), err, want)
			}
		}
	})
	t.Run("locked", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "pulse.db")
		openTest(t, path)
		if _, err := OpenBolt(path); !errors.Is(err, ErrLocked) {
			t.Errorf("err = %v, want ErrLocked", err)
		}
	})
	t.Run("unknown version and foreign file", func(t *testing.T) {
		for name, prepare := range map[string]func(*bbolt.Tx) error{
			"version": func(tx *bbolt.Tx) error {
				if err := createFormat(tx); err != nil {
					return err
				}
				return tx.Bucket([]byte(bucketMeta)).Put([]byte(keyVersion), idBytes(2))
			},
			"foreign": func(tx *bbolt.Tx) error {
				_, err := tx.CreateBucket([]byte("other"))
				return err
			},
		} {
			path := filepath.Join(t.TempDir(), "pulse.db")
			db, err := bbolt.Open(path, 0o600, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(db.Update(prepare), db.Close()); err != nil {
				t.Fatal(err)
			}
			if _, err := OpenBolt(path); !errors.Is(err, ErrUnsupportedFormat) {
				t.Errorf("%s: err = %v, want ErrUnsupportedFormat", name, err)
			}
		}
	})
	t.Run("error hides the path", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "secret-folder")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := OpenBolt(filepath.Join(path, "pulse.db"))
		if err == nil || strings.Contains(err.Error(), "secret-folder") {
			t.Errorf("err = %v, want an error without the path", err)
		}
	})
}

func TestAlertState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pulse.db")
	b := openTest(t, path)
	if state, err := b.AlertState(t.Context()); state != nil || err != nil {
		t.Errorf("new database: %q, %v", state, err)
	}
	mustAppend(t, b, cpuBatch(at(0, 0, 0), 1))
	for _, want := range []string{"first", "second"} {
		if err := b.PutAlertState(t.Context(), []byte(want)); err != nil {
			t.Fatal(err)
		}
		if state, err := b.AlertState(t.Context()); string(state) != want || err != nil {
			t.Errorf("got %q, %v; want %q", state, err, want)
		}
	}
	wantValues(t, b, values(t, b, at(0, 0, 0), at(1, 0, 0))...)
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	// 버킷이 하나 늘어도 형식 버전은 그대로라 다시 열 수 있다.
	b = openTest(t, path)
	if state, err := b.AlertState(t.Context()); string(state) != "second" || err != nil {
		t.Errorf("after reopen: %q, %v", state, err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := b.AlertState(cancelled); err == nil {
		t.Error("AlertState ignored a cancelled context")
	}
	if err := b.PutAlertState(cancelled, nil); err == nil {
		t.Error("PutAlertState ignored a cancelled context")
	}
}

func TestDecodeRejectsCorruptValues(t *testing.T) {
	if _, err := decodeRecent(make([]byte, 13)); !errors.Is(err, errCorrupt) {
		t.Errorf("recent: %v", err)
	}
	if _, err := decodeChunk(0, make([]byte, 11)); !errors.Is(err, errCorrupt) {
		t.Errorf("chunk: %v", err)
	}
	if _, _, err := parseTimeKey(make([]byte, 11)); !errors.Is(err, errCorrupt) {
		t.Errorf("key: %v", err)
	}
	if _, err := encodeChunk(0, []rawPoint{{sec: 3600}}); err == nil {
		t.Error("point outside the block was encoded")
	}
}

func BenchmarkRange7Days(b *testing.B) {
	s, err := OpenBolt(filepath.Join(b.TempDir(), "pulse.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			b.Error(err)
		}
	}()
	start := at(0, 0, 0)
	end := start.Add(7 * 24 * time.Hour)
	for hour := start; hour.Before(end); hour = hour.Add(time.Hour) {
		batches := make([]Batch, 0, 360)
		for i := range 360 {
			batches = append(batches, cpuBatch(hour.Add(time.Duration(i)*10*time.Second), float64(i)))
		}
		if _, err := s.Append(b.Context(), batches); err != nil {
			b.Fatal(err)
		}
		if _, err := s.Maintain(b.Context(), MaintainRequest{Now: end.Add(time.Hour)}); err != nil {
			b.Fatal(err)
		}
	}
	query := Query{Key: SeriesKey{"h", "cpu", ""}, From: start, To: end, Step: 10 * time.Minute}
	for b.Loop() {
		points, err := s.Range(b.Context(), query)
		if err != nil || len(points) != 1008 {
			b.Fatalf("%d points, %v", len(points), err)
		}
	}
}
