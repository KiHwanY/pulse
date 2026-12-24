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
		metric.Containers{},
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

func containerReport() Report {
	at := time.Date(2026, 12, 23, 5, 3, 20, 0, time.UTC)
	return New(instance, 10*time.Second, at,
		[]collector.ProbeStatus{{Name: "cpu", State: metric.StateUp}, {Name: collector.ProbeDocker, State: metric.StateUp, LastSuccess: at}},
		metric.Containers{List: []metric.Container{
			{Name: "shop-db-1", State: "exited", ExitCode: 137, Watched: true}, {Name: "shop-web-1", State: "running", Health: "healthy"},
		}, Stopped: 3, Omitted: 1},
		[]metric.Batch{{At: at, Samples: []metric.Sample{
			{Metric: collector.MetricCPUUsage, Value: 1}, {Metric: collector.MetricContainerCPU, Label: "shop-web-1", Value: 1.5},
		}}})
}

// 4단계 서버가 보고를 거부하지 않도록 컨테이너는 새 항목에만 담는다.
func TestReportContainers(t *testing.T) {
	want := containerReport()
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{
		`"collectors":[{"name":"cpu"`, `"docker":{"collector":{"name":"docker","state":"up"`,
		`"containers":[{"name":"shop-db-1","state":"exited","health":"","exit_code":137,"looping":false,"watched":true}`, `"stopped":3,"omitted":1}`,
		`"samples":[{"metric":"cpu.usage_percent","value":1}],"container_samples":[{"metric":"container.cpu_percent","label":"shop-web-1","value":1.5}]`,
	} {
		if !strings.Contains(string(data), part) {
			t.Errorf("report does not have %s:\n%s", part, data)
		}
	}
	got, err := Decode(strings.NewReader(string(data)))
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v\nwant %+v", got, err, want)
	}
	if probes := got.Probes(); len(got.Collectors) != 1 || len(probes) != 2 || probes[1].Name != collector.ProbeDocker {
		t.Errorf("probes = %+v", probes)
	}
	if c := got.Containers(); len(c.List) != 2 || c.Stopped != 3 || c.Omitted != 1 {
		t.Errorf("containers = %+v", c)
	}
	if b := got.Batches[0].ForHost("h"); len(b.Samples) != 2 || b.Samples[1].Label != "shop-web-1" {
		t.Errorf("batch = %+v", b)
	}

	off, err := json.Marshal(sample())
	if err != nil || strings.Contains(string(off), "docker") || strings.Contains(string(off), "container") {
		t.Errorf("a host without docker reports it: %s, %v", off, err)
	}
	empty := New(instance, 10*time.Second, time.Now(), []collector.ProbeStatus{{Name: collector.ProbeDocker, State: metric.StateDown, Reason: "refused"}}, metric.Containers{}, nil)
	if data, err = json.Marshal(empty); err != nil || !strings.Contains(string(data), `"containers":[]`) {
		t.Errorf("empty list = %s, %v", data, err)
	}
	if _, err := Decode(strings.NewReader(string(data))); err != nil {
		t.Errorf("docker is down: %v", err)
	}
}

func TestDecodeRejectsContainers(t *testing.T) {
	const secret = "SECRET INPUT"
	one := 1.0
	samples := func(n int) (out []Sample) {
		for i := range n {
			out = append(out, Sample{Metric: collector.MetricContainerCPU, Label: fmt.Sprintf("c%d", i), Value: &one})
		}
		return out
	}
	list := func(n int) (out []metric.Container) {
		for i := range n {
			out = append(out, metric.Container{Name: fmt.Sprintf("c%d", i), State: "running"})
		}
		return out
	}
	for name, change := range map[string]func(*Report){
		"51 containers":         func(r *Report) { r.Docker.List = list(51) },
		"state":                 func(r *Report) { r.Docker.List[0].State = secret },
		"created":               func(r *Report) { r.Docker.List[0].State = "created" },
		"health":                func(r *Report) { r.Docker.List[0].Health = secret },
		"name":                  func(r *Report) { r.Docker.List[0].Name = secret },
		"exit code":             func(r *Report) { r.Docker.List[0].ExitCode = -2 },
		"same name":             func(r *Report) { r.Docker.List[0] = r.Docker.List[1] },
		"stopped":               func(r *Report) { r.Docker.Stopped = -1 },
		"omitted":               func(r *Report) { r.Docker.Omitted = -1 },
		"collector name":        func(r *Report) { r.Docker.Collector.Name = "cpu" },
		"collector reason":      func(r *Report) { r.Docker.Collector.Reason = "stuck" },
		"reason on cpu":         func(r *Report) { r.Collectors[0].Reason = "refused" },
		"251 samples":           func(r *Report) { r.Batches[0].ContainerSamples = samples(251) },
		"host metric":           func(r *Report) { r.Batches[0].ContainerSamples[0] = Sample{Metric: "cpu.usage_percent", Value: &one} },
		"container in samples":  func(r *Report) { r.Batches[0].Samples = samples(1) },
		"container label":       func(r *Report) { r.Batches[0].ContainerSamples[0].Label = secret },
		"no label":              func(r *Report) { r.Batches[0].ContainerSamples[0].Label = "" },
		"no value":              func(r *Report) { r.Batches[0].ContainerSamples[0].Value = nil },
		"same container sample": func(r *Report) { r.Batches[0].ContainerSamples = append(samples(1), samples(1)...) },
	} {
		r := containerReport()
		change(&r)
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Decode(strings.NewReader(string(data))); err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: error = %v", name, err)
		}
	}
	r := containerReport()
	r.Docker.List, r.Batches[0].ContainerSamples = list(50), samples(250)
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(strings.NewReader(string(data))); err != nil {
		t.Errorf("at the limit: %v", err)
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
