// Package report는 에이전트가 서버로 보내는 보고의 형식과 검증이다.
//
// 보고는 POST /ingest/v1/hosts/{host}/report 의 JSON 본문이다. v1에는 선택
// 항목만 더하고, 의미가 바뀌면 새 버전의 경로를 만든다.
package report

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/metric"
	"github.com/KiHwanY/pulse/internal/setting"
)

// 보고 하나의 상한이다.
const (
	MaxBody    = 512 << 10
	MaxBatches = 30

	maxSamples    = 100
	maxCollectors = 32
	maxLabel      = 255
	instanceBytes = 16
	// 이보다 큰 값은 더하다가 무한대가 되어 조회를 망가뜨릴 수 있다.
	maxValue = 1e18

	diskPrefix = "disk:"
)

// 배치를 버린 이유다.
const (
	ReasonClockSkew  = "clock_skew"   // 에이전트의 시계가 크게 다르다
	ReasonOutOfRange = "out_of_range" // 배치 시각이 받을 수 있는 범위를 벗어났다
)

// Path는 호스트의 보고를 받는 경로다. 호스트 이름은 이스케이프가 필요 없는
// 문자로 제한되어 있다.
func Path(host string) string { return "/ingest/v1/hosts/" + host + "/report" }

// Report는 보고 하나다.
type Report struct {
	Instance        string      `json:"instance"` // 에이전트가 시작할 때 만든 임의의 값
	IntervalSeconds int         `json:"interval_seconds"`
	SentAt          time.Time   `json:"sent_at"`
	Collectors      []Collector `json:"collectors"` // 보내는 시점의 상태
	Docker          *Docker     `json:"docker,omitempty"`
	Batches         []Batch     `json:"batches"` // 아직 보내지 못한 배치. 비어 있을 수 있다
}

// Docker는 컨테이너의 상태다. Docker를 켜지 않은 호스트는 보내지 않는다.
// Collectors에 넣으면 4단계 서버가 모르는 이름이라며 보고 전체를 거부한다.
type Docker struct {
	Collector Collector `json:"collector"`
	metric.Containers
}

// Collector는 수집 항목 하나의 상태다.
type Collector struct {
	Name                string       `json:"name"`
	State               metric.State `json:"state"`
	LastAttempt         time.Time    `json:"last_attempt,omitzero"`
	LastSuccess         time.Time    `json:"last_success,omitzero"`
	ConsecutiveFailures int          `json:"consecutive_failures"`
	Reason              string       `json:"reason"`
}

// Batch는 한 수집 주기의 값이다.
type Batch struct {
	At      int64    `json:"at"` // Unix 초
	Samples []Sample `json:"samples"`
	// 컨테이너 지표만 담는다. Samples에 넣으면 4단계 서버가 개수 때문에 보고
	// 전체를 거부한다.
	ContainerSamples []Sample `json:"container_samples,omitempty"`
}

// Sample은 값 하나다.
type Sample struct {
	Metric string   `json:"metric"`
	Label  string   `json:"label,omitempty"`
	Value  *float64 `json:"value"` // 빠진 값과 0을 구별한다
}

// Result는 받은 결과다.
type Result struct {
	Accepted int    `json:"accepted"`
	Rejected int    `json:"rejected"`
	Reason   string `json:"reason"`
}

// New는 수집기의 상태와 배치로 보고를 만든다. probes에 docker가 있을 때만
// containers를 보낸다.
func New(instance string, interval time.Duration, sentAt time.Time, probes []collector.ProbeStatus, containers metric.Containers, batches []metric.Batch) Report {
	r := Report{
		Instance: instance, IntervalSeconds: int(interval / time.Second), SentAt: sentAt.UTC(),
		Collectors: make([]Collector, 0, len(probes)), Batches: make([]Batch, 0, len(batches)),
	}
	for _, p := range probes {
		if p.Name == collector.ProbeDocker {
			containers.List = append([]metric.Container{}, containers.List...) // null 대신 []로 보낸다
			r.Docker = &Docker{Collector(p), containers}
			continue
		}
		r.Collectors = append(r.Collectors, Collector(p))
	}
	for _, b := range batches {
		out := Batch{At: b.At.Unix(), Samples: make([]Sample, 0, len(b.Samples))}
		for i := range b.Samples {
			s := &b.Samples[i]
			sample := Sample{Metric: s.Metric, Label: s.Label, Value: &s.Value}
			if metric.IsContainer(s.Metric) {
				out.ContainerSamples = append(out.ContainerSamples, sample)
			} else {
				out.Samples = append(out.Samples, sample)
			}
		}
		r.Batches = append(r.Batches, out)
	}
	return r
}

// Interval은 에이전트의 수집 주기다.
func (r Report) Interval() time.Duration { return time.Duration(r.IntervalSeconds) * time.Second }

// Probes는 수집 상태를 수집기의 타입으로 바꾼다. Docker를 켠 호스트면 docker가
// 마지막에 있다.
func (r Report) Probes() []collector.ProbeStatus {
	out := make([]collector.ProbeStatus, 0, len(r.Collectors)+1)
	for _, c := range r.Collectors {
		out = append(out, collector.ProbeStatus(c))
	}
	if r.Docker != nil {
		out = append(out, collector.ProbeStatus(r.Docker.Collector))
	}
	return out
}

// Containers는 컨테이너의 상태다. Docker를 켜지 않은 호스트면 비어 있다.
func (r Report) Containers() metric.Containers {
	if r.Docker == nil {
		return metric.Containers{}
	}
	return r.Docker.Containers
}

// ForHost는 배치를 host의 것으로 바꾼다. 모르는 지표는 뺀다.
func (b Batch) ForHost(host string) metric.Batch {
	out := metric.Batch{Host: host, At: time.Unix(b.At, 0).UTC(), Samples: make([]metric.Sample, 0, len(b.Samples)+len(b.ContainerSamples))}
	for _, list := range [][]Sample{b.Samples, b.ContainerSamples} {
		for _, s := range list {
			if _, known := collector.Unit(s.Metric); known {
				out.Samples = append(out.Samples, metric.Sample{Metric: s.Metric, Label: s.Label, Value: *s.Value})
			}
		}
	}
	return out
}

// Decode는 본문을 읽고 검증한다. 검증 에러에는 받은 값을 담지 않는다. 읽기
// 에러는 그대로 감싸므로 부르는 쪽이 크기 초과를 구별할 수 있다.
func Decode(body io.Reader) (Report, error) {
	data, err := io.ReadAll(body)
	if err != nil {
		return Report{}, err
	}
	var r Report
	if err := json.Unmarshal(data, &r); err != nil {
		return Report{}, errors.New("body must be one valid json object")
	}
	return r, r.validate()
}

func (r Report) validate() error {
	if raw, err := hex.DecodeString(r.Instance); err != nil || len(raw) != instanceBytes {
		return errors.New("instance: must be 32 hex digits")
	}
	if r.IntervalSeconds < 0 || r.IntervalSeconds > 60 || !setting.ValidInterval(r.Interval()) {
		return errors.New("interval_seconds: must be a supported interval")
	}
	if len(r.Collectors) > maxCollectors {
		return errors.New("collectors: too many")
	}
	names := map[string]bool{}
	for _, c := range r.Collectors {
		if names[c.Name] || !c.valid() || !c.validReason("timeout", "stuck", "error") {
			return errors.New("collectors: invalid or duplicate entry")
		}
		names[c.Name] = true
	}
	if r.Docker != nil {
		if err := r.Docker.validate(); err != nil {
			return err
		}
	}
	if len(r.Batches) > MaxBatches {
		return errors.New("batches: too many")
	}
	for _, b := range r.Batches {
		if err := b.validate(); err != nil {
			return err
		}
	}
	return nil
}

func (c Collector) valid() bool {
	switch c.Name {
	case "cpu", "memory", "swap", "network", "disk":
	default:
		path, ok := strings.CutPrefix(c.Name, diskPrefix)
		if !ok || path == "" || len(path) > maxLabel || !utf8.ValidString(path) {
			return false
		}
	}
	return c.validStatus()
}

func (c Collector) validReason(allowed ...string) bool {
	return c.Reason == "" || slices.Contains(allowed, c.Reason)
}

func (c Collector) validStatus() bool {
	switch c.State {
	case metric.StateUnknown, metric.StateUp, metric.StateDown:
	default:
		return false
	}
	return c.ConsecutiveFailures >= 0 && printableTime(c.LastAttempt) && printableTime(c.LastSuccess)
}

func (d Docker) validate() error {
	c := d.Collector
	if c.Name != collector.ProbeDocker || !c.validStatus() || !c.validReason("not_found", "permission", "refused", "timeout", "unsupported", "error") {
		return errors.New("docker.collector: invalid entry")
	}
	if len(d.List) > metric.MaxContainers || d.Stopped < 0 || d.Omitted < 0 {
		return errors.New("docker: too many containers or invalid count")
	}
	names := map[string]bool{}
	for _, v := range d.List {
		if names[v.Name] || !v.Valid() {
			return errors.New("docker.containers: invalid or duplicate entry")
		}
		names[v.Name] = true
	}
	return nil
}

// printableTime은 UTC로 바꿔도 JSON으로 쓸 수 있는 시각인지 알려준다. zero는
// 아직 없다는 뜻이다.
func printableTime(t time.Time) bool {
	year := t.UTC().Year()
	return year >= 1 && year <= 9999
}

func (b Batch) validate() error {
	if len(b.Samples) > maxSamples || len(b.ContainerSamples) > metric.MaxContainerSamples {
		return errors.New("batches: too many samples")
	}
	if err := validateSamples(b.Samples, false); err != nil {
		return err
	}
	return validateSamples(b.ContainerSamples, true)
}

// validateSamples의 container는 컨테이너 지표만 담는 목록인지다.
func validateSamples(samples []Sample, container bool) error {
	type key struct{ metric, label string }
	seen := make(map[key]bool, len(samples))
	for _, s := range samples {
		k := key{s.Metric, s.Label}
		switch {
		case s.Value == nil || math.IsNaN(*s.Value) || *s.Value < 0 || *s.Value > maxValue:
			return errors.New("batches: sample value is missing or out of range")
		case seen[k]:
			return errors.New("batches: duplicate sample")
		case len(s.Label) > maxLabel || !utf8.ValidString(s.Label):
			return errors.New("batches: invalid label")
		case metric.IsContainer(s.Metric) != container || container && !metric.ValidContainerName(s.Label):
			return errors.New("batches: container metrics and names must match the list")
		}
		if _, known := collector.Unit(s.Metric); known && collector.HasLabel(s.Metric) != (s.Label != "") {
			return errors.New("batches: label does not match the metric")
		}
		seen[k] = true
	}
	return nil
}
