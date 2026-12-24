package storage

import (
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

// containerBatch는 이름마다 지표 5개를 담는다.
func containerBatch(host string, when time.Time, names ...string) Batch {
	b := Batch{Host: host, At: when}
	for _, name := range names {
		for m := range 5 {
			b.Samples = append(b.Samples, Sample{Metric: "container.m" + strconv.Itoa(m), Label: name, Value: 1})
		}
	}
	return b
}

func containerNumbers(from, to int) []string {
	var out []string
	for i := from; i < to; i++ {
		out = append(out, fmt.Sprintf("c%04d", i))
	}
	return out
}

func labelsOf(t *testing.T, b *Bolt, host string) (labels []string, total int) {
	t.Helper()
	keys, err := b.Series(t.Context(), host)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if k.Metric == "container.m0" {
			labels = append(labels, k.Label)
		}
	}
	return labels, len(keys)
}

func TestContainerSeriesSeparateLimits(t *testing.T) {
	b := newTest(t)
	mustAppend(t, b, containerBatch("h", at(1, 0, 0), containerNumbers(0, 51)...))
	// 모두 최근 것이라 새 이름을 거부한다. 남은 자리는 하나뿐이다.
	r, err := b.Append(t.Context(), []Batch{containerBatch("h", at(1, 0, 10), "new")})
	if err != nil || r.Dropped["h"] != 4 {
		t.Errorf("append = %+v, %v; want 4 dropped", r, err)
	}
	// 호스트 지표와 다른 호스트의 자리는 그대로다.
	r, err = b.Append(t.Context(), []Batch{manySeries("h", at(1, 0, 20), maxHostSeries), containerBatch("other", at(1, 0, 20), containerNumbers(0, 51)...)})
	if err != nil || len(r.Dropped) != 0 {
		t.Errorf("append = %+v, %v; want none dropped", r, err)
	}
}

func TestContainerSeriesEviction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pulse.db")
	b := openTest(t, path)
	all := containerNumbers(0, 51)
	mustAppend(t, b, containerBatch("h", at(1, 0, 0), all...))
	mustAppend(t, b, containerBatch("h", at(1, 0, 10), all[1:]...))
	mustAppend(t, b, containerBatch("h", at(1, 30, 0), all[2:]...))

	drop := func(b *Bolt, when time.Time, want int, names ...string) {
		t.Helper()
		r, err := b.Append(t.Context(), []Batch{containerBatch("h", when, names...)})
		if err != nil || r.Dropped["h"] != want {
			t.Fatalf("append at %s = %+v, %v; want %d dropped", when, r, err, want)
		}
	}
	drop(b, at(2, 0, 0), 4, "new") // 정확히 1시간은 아직 최근이다
	drop(b, at(2, 0, 1), 0, "new")
	labels, total := labelsOf(t, b, "h")
	if slices.Contains(labels, "c0000") || !slices.Contains(labels, "c0001") || !slices.Contains(labels, "new") || total > maxHostSeries {
		t.Errorf("labels = %v (%d series), want c0000 replaced by new", labels, total)
	}
	if _, err := b.Range(t.Context(), Query{Key: SeriesKey{"h", "container.m0", "c0000"}, From: at(1, 0, 0), To: at(2, 0, 0)}); err == nil {
		t.Error("the evicted name is still there")
	}

	// 지운 이름의 값이 남아 있어도 정리와 요약이 된다.
	maintainAll(t, b, MaintainRequest{Now: at(4, 0, 0)})
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}

	// 다시 연 뒤 1시간은 밀어내지 않는다. 언제 값이 있었는지 모르기 때문이다.
	b = openTest(t, path)
	if after, _ := labelsOf(t, b, "h"); !slices.Equal(after, labels) {
		t.Errorf("labels after reopening = %v, want %v", after, labels)
	}
	drop(b, at(9, 0, 0), 0, "new")
	drop(b, at(10, 0, 0), 4, "late")
	drop(b, at(10, 0, 1), 0, "late")
}

// 한 호스트의 새 이름이 다른 호스트의 오래된 이름을 밀어내지 않는다.
func TestContainerSeriesEvictsOwnHostOnly(t *testing.T) {
	b := newTest(t)
	mustAppend(t, b, containerBatch("a", at(1, 0, 0), containerNumbers(0, 51)...))
	mustAppend(t, b, containerBatch("h", at(2, 0, 0), containerNumbers(100, 151)...))
	mustAppend(t, b, containerBatch("h", at(9, 0, 0), "new"))
	if labels, _ := labelsOf(t, b, "a"); !slices.Equal(labels, containerNumbers(0, 51)) {
		t.Errorf("labels of the other host = %v", labels)
	}
	if labels, _ := labelsOf(t, b, "h"); !slices.Contains(labels, "new") || slices.Contains(labels, "c0100") {
		t.Errorf("labels = %v, want c0100 replaced by new", labels)
	}
}

// 같은 배치에 이미 있는 이름은 오래 비어 있었어도 밀려나지 않는다.
func TestContainerSeriesKeepsNamesInBatch(t *testing.T) {
	b := newTest(t)
	mustAppend(t, b, containerBatch("h", at(1, 0, 0), containerNumbers(0, 51)...))
	id, _, _ := b.lookup(SeriesKey{"h", "container.m0", "c0000"})
	mustAppend(t, b, containerBatch("h", at(5, 0, 0), "new", "c0000"))
	if after, _, ok := b.lookup(SeriesKey{"h", "container.m0", "c0000"}); !ok || after != id {
		t.Errorf("id = %d (%v), want %d", after, ok, id)
	}
	if _, _, ok := b.lookup(SeriesKey{"h", "container.m0", "c0001"}); ok {
		t.Error("the next oldest name was not evicted")
	}
}

func TestContainerSeriesChurn(t *testing.T) {
	b := newTest(t)
	when := at(1, 0, 0)
	// 이름이 5분마다 바뀌어도 새 이름과 새 호스트 지표가 계속 저장된다.
	var batches []Batch
	for i := range 1000 {
		batch := containerBatch("h", when.Add(time.Duration(i)*5*time.Minute), fmt.Sprintf("job-%04d", i))
		batch.Samples = append(batch.Samples, Sample{Metric: "m", Label: strconv.Itoa(i / 10), Value: 1})
		batches = append(batches, batch)
		if len(batches) == 50 {
			r, err := b.Append(t.Context(), batches)
			if err != nil || len(r.Dropped) != 0 {
				t.Fatalf("append %d = %+v, %v", i, r, err)
			}
			batches = nil
		}
	}
	labels, total := labelsOf(t, b, "h")
	if len(labels) != 51 || total != 51*5+100 || labels[50] != "job-0999" {
		t.Errorf("%d containers, %d series, last %v", len(labels), total, labels[len(labels)-1])
	}
	if n := len(b.containers["h"].last); n != 51 {
		t.Errorf("%d names are remembered, want 51", n)
	}
}
