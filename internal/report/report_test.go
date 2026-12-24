package report

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/metric"
)

const instance = "5f0c9a2e7b1d4c38a6e0f1b2c3d4e5f6"

func sample() Report {
	at := time.Date(2026, 12, 23, 5, 3, 20, 0, time.UTC)
	return New(instance, 10*time.Second, at.Add(time.Second),
		[]collector.ProbeStatus{
			{Name: "cpu", State: metric.StateUp, LastAttempt: at, LastSuccess: at},
			{Name: "disk:/데이터", State: metric.StateDown, LastAttempt: at, ConsecutiveFailures: 3, Reason: "stuck"},
		},
		[]metric.Batch{{At: at, Samples: []metric.Sample{
			{Metric: collector.MetricCPUUsage, Value: 0},
			{Metric: collector.MetricDiskPercent, Label: "/데이터", Value: 62.1},
		}}})
}

func TestReportRoundTrip(t *testing.T) {
	want := sample()
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(strings.NewReader(string(data)))
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v\nwant %+v", got, err, want)
	}
	if probes := got.Probes(); got.Interval() != 10*time.Second || len(probes) != 2 || probes[1].Reason != "stuck" || !probes[1].LastSuccess.IsZero() {
		t.Errorf("probes = %+v", probes)
	}
	if b := got.Batches[0].ForHost("web-1"); b.Host != "web-1" || b.At.Unix() != 1798002200 || len(b.Samples) != 2 || b.Samples[1].Value != 62.1 {
		t.Errorf("batch = %+v", b)
	}
}

func TestDecodeAcceptsNewerAgents(t *testing.T) {
	r := sample()
	value := 1.0
	r.Batches[0].Samples = append(r.Batches[0].Samples, Sample{Metric: "gpu.usage_percent", Label: "0", Value: &value})
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(strings.NewReader(`{"new_field": {"a": 1}, ` + string(data[1:])))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(got.Batches[0].ForHost("h").Samples); n != 2 {
		t.Errorf("%d samples, want the unknown one dropped", n)
	}
	if _, err := Decode(strings.NewReader(fmt.Sprintf(`{"instance":%q,"interval_seconds":60}`, instance))); err != nil {
		t.Errorf("report without batches: %v", err)
	}
}

func TestDecodeRejects(t *testing.T) {
	value := func(v float64) *float64 { return &v }
	const secret = "SECRET-INPUT"
	many := func(n int, f func(i int) Sample) (out []Sample) {
		for i := range n {
			out = append(out, f(i))
		}
		return out
	}
	tests := map[string]func(*Report){
		"instance":           func(r *Report) { r.Instance = secret },
		"short instance":     func(r *Report) { r.Instance = "ab" },
		"interval":           func(r *Report) { r.IntervalSeconds = 7 },
		"zero interval":      func(r *Report) { r.IntervalSeconds = 0 },
		"huge interval":      func(r *Report) { r.IntervalSeconds = 1 << 62 },
		"collector name":     func(r *Report) { r.Collectors[0].Name = secret },
		"empty disk":         func(r *Report) { r.Collectors[0].Name = "disk:" },
		"long disk":          func(r *Report) { r.Collectors[0].Name = "disk:" + strings.Repeat("a", 256) },
		"collector state":    func(r *Report) { r.Collectors[0].State = secret },
		"collector reason":   func(r *Report) { r.Collectors[0].Reason = secret },
		"collector failures": func(r *Report) { r.Collectors[0].ConsecutiveFailures = -1 },
		"collector time": func(r *Report) {
			r.Collectors[0].LastAttempt = time.Date(9999, 12, 31, 23, 59, 59, 0, time.FixedZone("", -23*3600))
		},
		"same collector":      func(r *Report) { r.Collectors[1] = r.Collectors[0] },
		"too many collectors": func(r *Report) { r.Collectors = make([]Collector, 33) },
		"too many batches":    func(r *Report) { r.Batches = make([]Batch, 31) },
		"too many samples": func(r *Report) {
			r.Batches[0].Samples = many(101, func(i int) Sample { return Sample{Metric: "x", Label: fmt.Sprint(i), Value: value(1)} })
		},
		"same sample":          func(r *Report) { r.Batches[0].Samples[1] = r.Batches[0].Samples[0] },
		"missing value":        func(r *Report) { r.Batches[0].Samples[0].Value = nil },
		"negative value":       func(r *Report) { r.Batches[0].Samples[0].Value = value(-1) },
		"huge value":           func(r *Report) { r.Batches[0].Samples[0].Value = value(1.1e18) },
		"label on cpu":         func(r *Report) { r.Batches[0].Samples[0].Label = secret },
		"disk without a label": func(r *Report) { r.Batches[0].Samples[1].Label = "" },
		"label is too long":    func(r *Report) { r.Batches[0].Samples[1].Label = strings.Repeat("a", 256) },
	}
	for name, change := range tests {
		r := sample()
		change(&r)
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Decode(strings.NewReader(string(data))); err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: error = %v", name, err)
		}
	}
	for _, body := range []string{"", "null", "[]", "{", secret, `{} {}`, `{"value":1e999}`} {
		if _, err := Decode(strings.NewReader(body)); err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("%q: error = %v", body, err)
		}
	}
	if _, err := Decode(io.MultiReader(strings.NewReader("{"), failingReader{})); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("read error = %v", err)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
