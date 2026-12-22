package collector

import (
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/KiHwanY/pulse/internal/storage"
)

const interval = 10 * time.Second

// reading은 시작 후 wall, mono만큼 지난 시각이다.
func reading(wall, mono time.Duration) Reading {
	return Reading{time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC).Add(wall), mono}
}

func TestRateCPU(t *testing.T) {
	tests := []struct {
		name string
		at   Reading
		next CPUTimes
		want float64
		ok   bool
	}{
		{"normal", reading(interval, interval), CPUTimes{Total: 200, Idle: 125}, 75, true},
		{"after two missed cycles", reading(3*interval, 3*interval), CPUTimes{Total: 200, Idle: 150}, 50, true},
		{"iowait decreased", reading(interval, interval), CPUTimes{Total: 110, Idle: 99}, 100, true},
		{"idle grew faster than total", reading(interval, interval), CPUTimes{Total: 110, Idle: 120}, 0, true},
		{"total did not grow", reading(interval, interval), CPUTimes{Total: 100, Idle: 100}, 0, false},
		{"counter reset", reading(interval, interval), CPUTimes{Total: 5, Idle: 4}, 0, false},
		{"gap too long", reading(31*time.Second, 31*time.Second), CPUTimes{Total: 200, Idle: 125}, 0, false},
		{"suspended", reading(25*time.Second, interval), CPUTimes{Total: 200, Idle: 125}, 0, false},
		{"wall clock went backwards", reading(-time.Second, interval), CPUTimes{Total: 200, Idle: 125}, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var r cpuRate
			if _, ok := r.next(reading(0, 0), CPUTimes{Total: 100, Idle: 100}, interval); ok {
				t.Error("first cycle produced a value")
			}
			got, ok := r.next(tt.at, tt.next, interval)
			if ok != tt.ok || math.Abs(got-tt.want) > 1e-9 {
				t.Errorf("got %v, %v; want %v, %v", got, ok, tt.want, tt.ok)
			}
			// 버린 값도 다음 계산의 기준이 된다.
			after := Reading{tt.at.Wall.Add(interval), tt.at.Mono + interval}
			got, ok = r.next(after, CPUTimes{Total: tt.next.Total + 10, Idle: tt.next.Idle + 5}, interval)
			if !ok || math.Abs(got-50) > 1e-9 {
				t.Errorf("following cycle = %v, %v; want 50", got, ok)
			}
		})
	}
}

func TestRateNetwork(t *testing.T) {
	start := []NetCounter{{"eth0", 1000, 500}, {"eth1", 1000, 500}}
	rx := func(name string, v float64) storage.Sample {
		return storage.Sample{Metric: MetricNetReceive, Label: name, Value: v}
	}
	tx := func(name string, v float64) storage.Sample {
		return storage.Sample{Metric: MetricNetTransmit, Label: name, Value: v}
	}
	tests := []struct {
		name string
		at   Reading
		next []NetCounter
		want []storage.Sample
	}{
		{"normal", reading(interval, interval), []NetCounter{{"eth0", 2000, 600}, {"eth1", 1000, 500}},
			[]storage.Sample{rx("eth0", 100), tx("eth0", 10), rx("eth1", 0), tx("eth1", 0)}},
		{"uses monotonic time", reading(12*time.Second, interval), []NetCounter{{"eth0", 2000, 600}},
			[]storage.Sample{rx("eth0", 100), tx("eth0", 10)}},
		{"one counter reset drops both", reading(interval, interval), []NetCounter{{"eth0", 5, 600}, {"eth1", 1100, 500}},
			[]storage.Sample{rx("eth1", 10), tx("eth1", 0)}},
		{"new interface", reading(interval, interval), []NetCounter{{"eth0", 1000, 500}, {"wlan0", 1 << 40, 1 << 40}},
			[]storage.Sample{rx("eth0", 0), tx("eth0", 0)}},
		{"suspended", reading(25*time.Second, interval), []NetCounter{{"eth0", 1 << 40, 600}}, nil},
		{"wall clock went backwards", reading(-time.Second, interval), []NetCounter{{"eth0", 2000, 600}}, nil},
		{"gap too long", reading(31*time.Second, 31*time.Second), []NetCounter{{"eth0", 2000, 600}}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var r netRate
			if got := r.next(reading(0, 0), start, interval); got != nil {
				t.Errorf("first cycle produced %v", got)
			}
			if got := r.next(tt.at, tt.next, interval); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}
