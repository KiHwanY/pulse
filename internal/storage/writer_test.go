package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// fakeStore는 저장된 배치를 기억하고, fail이 설정되면 그 에러를 반환한다.
type fakeStore struct {
	Store // 쓰지 않는 메서드를 부르면 panic으로 드러난다

	mu         sync.Mutex
	fail       error
	block      chan struct{} // nil이 아니면 닫힐 때까지 Append가 멈춘다
	saved      []Batch
	attempts   []time.Time
	retentions []time.Duration
	alerts     []string
	alertFail  error
}

func (f *fakeStore) Append(_ context.Context, batches []Batch) (AppendResult, error) {
	f.mu.Lock()
	block := f.block
	f.attempts = append(f.attempts, time.Now())
	f.mu.Unlock()
	if block != nil {
		<-block
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return AppendResult{}, f.fail
	}
	f.saved = append(f.saved, batches...)
	return AppendResult{}, nil
}

func (f *fakeStore) Maintain(_ context.Context, r MaintainRequest) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retentions = append(f.retentions, r.Retention)
	return false, errors.New("maintenance failures must not stop writing")
}

func (f *fakeStore) Stats(context.Context) (Stats, error) { return Stats{Series: 3}, nil }

func (f *fakeStore) set(fail error, block chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail, f.block = fail, block
}

func (f *fakeStore) savedValues() []float64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []float64{}
	for _, b := range f.saved {
		out = append(out, b.Samples[0].Value)
	}
	return out
}

func startWriter(t *testing.T, s Store) (w *Writer, stop func() error) {
	t.Helper()
	start := time.Now()
	w = NewWriter(s, WriterOptions{
		Retention: 24 * time.Hour,
		Read:      func() (time.Time, time.Duration) { return at(0, 0, 0).Add(time.Since(start)), time.Since(start) },
		Logger:    slog.New(slog.DiscardHandler),
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	return w, func() error {
		cancel()
		return <-done
	}
}

func numbered(from, to int) []float64 {
	out := []float64{}
	for i := from; i <= to; i++ {
		out = append(out, float64(i))
	}
	return out
}

func TestWriterSavesInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &fakeStore{}
		w, stop := startWriter(t, store)
		if s := w.Status(); s.State != StateUnknown {
			t.Errorf("initial state = %s", s.State)
		}
		for i := 1; i <= 3; i++ {
			w.Enqueue(cpuBatch(at(0, 0, i), float64(i)))
			synctest.Wait()
		}
		w.Enqueue(cpuBatch(time.Unix(0, 0), 99)) // 잘못된 시각은 대기열에 넣지 않는다
		w.Enqueue(Batch{At: at(0, 0, 0)})
		synctest.Wait()
		if got := store.savedValues(); !slices.Equal(got, numbered(1, 3)) {
			t.Errorf("saved %v", got)
		}
		s := w.Status()
		if s.State != StateUp || s.Queued != 0 || s.LastSuccess.IsZero() || s.Stats.Series != 3 {
			t.Errorf("status = %+v", s)
		}
		if err := stop(); err != nil {
			t.Errorf("Run: %v", err)
		}
	})
}

func TestWriterRecoversFromFullDisk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &fakeStore{}
		store.set(fmt.Errorf("write: %w", syscall.ENOSPC), nil)
		w, stop := startWriter(t, store)

		for i := 1; i <= 70; i++ {
			w.Enqueue(cpuBatch(at(0, 0, 0).Add(time.Duration(i)*10*time.Second), float64(i)))
			synctest.Wait()
			if s := w.Status(); s.Queued > queueCapacity {
				t.Fatalf("queue grew to %d", s.Queued)
			}
			time.Sleep(10 * time.Second)
		}
		s := w.Status()
		if s.State != StateDown || s.Reason != "disk_full" || s.Dropped != 10 || s.Queued != queueCapacity {
			t.Errorf("status while full = %+v", s)
		}

		// 재시도 간격은 1초에서 60초까지 두 배씩 늘어난다.
		var gaps []time.Duration
		for i := 1; i < 9; i++ {
			gaps = append(gaps, store.attempts[i].Sub(store.attempts[i-1])/time.Second)
		}
		if want := []time.Duration{1, 2, 4, 8, 16, 32, 60, 60}; !slices.Equal(gaps, want) {
			t.Errorf("retry gaps = %v, want %v", gaps, want)
		}

		store.set(nil, nil)
		time.Sleep(maxRetryDelay)
		synctest.Wait()
		if got := store.savedValues(); !slices.Equal(got, numbered(11, 70)) {
			t.Errorf("saved %v", got)
		}
		if s := w.Status(); s.State != StateUp || s.ConsecutiveFailures != 0 || s.Queued != 0 {
			t.Errorf("status after recovery = %+v", s)
		}
		if err := stop(); err != nil {
			t.Errorf("Run: %v", err)
		}
	})
}

func TestWriterEnqueueDoesNotBlockDuringSlowSave(t *testing.T) {
	for _, fail := range []error{nil, errors.New("boom")} {
		synctest.Test(t, func(t *testing.T) {
			store := &fakeStore{}
			release := make(chan struct{})
			store.set(nil, release)
			w, stop := startWriter(t, store)
			w.Enqueue(cpuBatch(at(0, 0, 1), 1))
			synctest.Wait() // 배치 1이 저장 도중 멈춘다
			for i := 2; i <= queueCapacity+1; i++ {
				w.Enqueue(cpuBatch(at(0, 0, 0).Add(time.Duration(i)*time.Second), float64(i)))
			}
			store.set(fail, nil)
			close(release)
			synctest.Wait()
			store.set(nil, nil)
			time.Sleep(minRetryDelay)
			synctest.Wait()

			// 배치 1은 저장 중에 밀려났다. 저장에 성공했으면 버린 것이 아니다.
			wantFirst, wantDropped := 1, 0
			if fail != nil {
				wantFirst, wantDropped = 2, 1
			}
			if got := store.savedValues(); !slices.Equal(got, numbered(wantFirst, queueCapacity+1)) {
				t.Errorf("fail=%v: saved %v", fail, got)
			}
			if s := w.Status(); s.Dropped != wantDropped {
				t.Errorf("fail=%v: dropped = %d, want %d", fail, s.Dropped, wantDropped)
			}
			if err := stop(); err != nil {
				t.Errorf("Run: %v", err)
			}
		})
	}
}

func TestWriterFlushesOnShutdown(t *testing.T) {
	for _, stillFailing := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			store := &fakeStore{}
			store.set(errors.New("boom"), nil)
			w, stop := startWriter(t, store)
			w.Enqueue(cpuBatch(at(0, 0, 1), 1))
			synctest.Wait() // 실패하고 재시도를 기다린다
			if !stillFailing {
				store.set(nil, nil)
			}
			err := stop()
			if (err != nil) != stillFailing {
				t.Errorf("stillFailing=%v: Run = %v", stillFailing, err)
			}
			if saved := len(store.savedValues()); (saved == 1) == stillFailing {
				t.Errorf("stillFailing=%v: saved %d", stillFailing, saved)
			}
		})
	}
}

func (f *fakeStore) PutAlertState(_ context.Context, state []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.alertFail != nil {
		return f.alertFail
	}
	f.alerts = append(f.alerts, string(state))
	return nil
}

func TestWriterSavesAlertsWithoutAffectingMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &fakeStore{alertFail: errors.New("boom")}
		w, stop := startWriter(t, store)
		w.Enqueue(cpuBatch(at(0, 0, 1), 1))
		w.SaveAlerts([]byte("old"))
		synctest.Wait()
		if s := w.Status(); s.State != StateUp || !slices.Equal(store.savedValues(), numbered(1, 1)) {
			t.Errorf("status = %+v, saved %v", s, store.savedValues())
		}

		store.mu.Lock()
		store.alertFail = nil
		store.mu.Unlock()
		w.Enqueue(cpuBatch(at(0, 0, 2), 2)) // 다음 저장 때 다시 시도한다
		synctest.Wait()

		store.set(errors.New("boom"), nil)
		w.Enqueue(cpuBatch(at(0, 0, 3), 3))
		synctest.Wait()
		w.SaveAlerts([]byte("skipped"))
		w.SaveAlerts([]byte("last"))
		if err := stop(); err == nil { // 지표를 저장하지 못해도 상태는 저장한다
			t.Error("Run succeeded although metrics were not saved")
		}
		if !slices.Equal(store.alerts, []string{"old", "last"}) {
			t.Errorf("alert states = %q", store.alerts)
		}
	})
}

func TestWriterStatusDelayed(t *testing.T) {
	for _, tt := range []struct {
		s    WriterStatus
		want bool
	}{
		{WriterStatus{State: StateUp, Queued: 3}, false},
		{WriterStatus{State: StateUp, Queued: 4}, true},
		{WriterStatus{State: StateUnknown, Queued: 4}, true},
		{WriterStatus{State: StateDown, Queued: 60}, false},
	} {
		if got := tt.s.Delayed(); got != tt.want {
			t.Errorf("%+v: %v", tt.s, got)
		}
	}
}

func TestWriterDelaysRetentionUntilClockIsTrusted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &fakeStore{}
		w, stop := startWriter(t, store)
		for i := range 61 {
			w.Enqueue(cpuBatch(at(0, i, 0), 1))
			synctest.Wait()
			time.Sleep(time.Minute)
		}
		if first, last := store.retentions[0], store.retentions[60]; first != 0 || last != 24*time.Hour {
			t.Errorf("retention went from %v to %v", first, last)
		}
		if store.retentions[59] != 0 {
			t.Error("retention started before one hour")
		}
		if err := stop(); err != nil {
			t.Errorf("Run: %v", err)
		}
	})
}

func TestWriterRemembersLatestBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &fakeStore{}
		store.set(errors.New("broken"), nil)
		w, stop := startWriter(t, store)
		if b, ok := w.Latest(); ok || !b.At.IsZero() {
			t.Errorf("latest before the first batch = %+v, %v", b, ok)
		}
		for i := 1; i <= 2; i++ { // 저장이 실패해도 갱신된다
			w.Enqueue(cpuBatch(at(0, 0, i), float64(i)))
			synctest.Wait()
			if b, ok := w.Latest(); !ok || !b.At.Equal(at(0, 0, i)) || b.Samples[0].Value != float64(i) {
				t.Errorf("latest = %+v, %v", b, ok)
			}
		}
		w.Enqueue(Batch{At: at(0, 0, 9)}) // 받아들이지 않은 배치는 남기지 않는다
		if b, _ := w.Latest(); !b.At.Equal(at(0, 0, 2)) {
			t.Errorf("latest = %+v after a rejected batch", b)
		}
		store.set(nil, nil)
		if err := stop(); err != nil {
			t.Errorf("Run: %v", err)
		}
	})
}
