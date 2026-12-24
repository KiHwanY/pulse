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
	Batches         []Batch     `json:"batches"`    // 아직 보내지 못한 배치. 비어 있을 수 있다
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

// New는 수집기의 상태와 배치로 보고를 만든다.
func New(instance string, interval time.Duration, sentAt time.Time, probes []collector.ProbeStatus, batches []metric.Batch) Report {
	r := Report{
		Instance: instance, IntervalSeconds: int(interval / time.Second), SentAt: sentAt.UTC(),
		Collectors: make([]Collector, 0, len(probes)), Batches: make([]Batch, 0, len(batches)),
	}
	for _, p := range probes {
		r.Collectors = append(r.Collectors, Collector(p))
	}
	for _, b := range batches {
		samples := make([]Sample, 0, len(b.Samples))
		for i := range b.Samples {
			s := &b.Samples[i]
			samples = append(samples, Sample{Metric: s.Metric, Label: s.Label, Value: &s.Value})
		}
		r.Batches = append(r.Batches, Batch{At: b.At.Unix(), Samples: samples})
	}
	return r
}

// Interval은 에이전트의 수집 주기다.
func (r Report) Interval() time.Duration { return time.Duration(r.IntervalSeconds) * time.Second }

// Probes는 수집 상태를 수집기의 타입으로 바꾼다.
func (r Report) Probes() []collector.ProbeStatus {
	out := make([]collector.ProbeStatus, 0, len(r.Collectors))
	for _, c := range r.Collectors {
		out = append(out, collector.ProbeStatus(c))
	}
	return out
}

// ForHost는 배치를 host의 것으로 바꾼다. 모르는 지표는 뺀다.
func (b Batch) ForHost(host string) metric.Batch {
	out := metric.Batch{Host: host, At: time.Unix(b.At, 0).UTC(), Samples: make([]metric.Sample, 0, len(b.Samples))}
	for _, s := range b.Samples {
		if _, known := collector.Unit(s.Metric); known {
			out.Samples = append(out.Samples, metric.Sample{Metric: s.Metric, Label: s.Label, Value: *s.Value})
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
		if names[c.Name] || !c.valid() {
			return errors.New("collectors: invalid or duplicate entry")
		}
		names[c.Name] = true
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
	switch c.State {
	case metric.StateUnknown, metric.StateUp, metric.StateDown:
	default:
		return false
	}
	switch c.Reason {
	case "", "timeout", "stuck", "error":
	default:
		return false
	}
	return c.ConsecutiveFailures >= 0 && printableTime(c.LastAttempt) && printableTime(c.LastSuccess)
}

// printableTime은 UTC로 바꿔도 JSON으로 쓸 수 있는 시각인지 알려준다. zero는
// 아직 없다는 뜻이다.
func printableTime(t time.Time) bool {
	year := t.UTC().Year()
	return year >= 1 && year <= 9999
}

func (b Batch) validate() error {
	if len(b.Samples) > maxSamples {
		return errors.New("batches: too many samples")
	}
	type key struct{ metric, label string }
	seen := make(map[key]bool, len(b.Samples))
	for _, s := range b.Samples {
		k := key{s.Metric, s.Label}
		switch {
		case s.Value == nil || math.IsNaN(*s.Value) || *s.Value < 0 || *s.Value > maxValue:
			return errors.New("batches: sample value is missing or out of range")
		case seen[k]:
			return errors.New("batches: duplicate sample")
		case len(s.Label) > maxLabel || !utf8.ValidString(s.Label):
			return errors.New("batches: invalid label")
		}
		if _, known := collector.Unit(s.Metric); known && collector.HasLabel(s.Metric) != (s.Label != "") {
			return errors.New("batches: label does not match the metric")
		}
		seen[k] = true
	}
	return nil
}
