package alert

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/KiHwanY/pulse/internal/collector"
)

// 규칙의 한도와 기본값이다.
const (
	MaxRules        = 20
	DefaultFor      = 5 * time.Minute
	DefaultCooldown = 4 * time.Hour

	maxNameLength  = 64
	maxLabelBytes  = 255
	maxFor         = 24 * time.Hour
	minCooldown    = time.Minute
	maxCooldown    = 168 * time.Hour
	percentMaximum = 100
)

// Direction은 기준을 넘는 방향이다. 경곗값을 포함한다.
type Direction string

// 가능한 방향이다.
const (
	Above Direction = "above" // 이상
	Below Direction = "below" // 이하
)

// Rule은 지표 하나의 알림 조건이다.
type Rule struct {
	Name          string
	Host          string // 비우면 모든 호스트에 적용한다
	Metric        string
	Label         string // 비우면 모든 라벨에 적용하고 라벨마다 상태를 따로 갖는다
	When          Direction
	Threshold     float64
	For, Cooldown time.Duration
}

// MarshalJSON은 기간을 문자열로 출력한다.
func (r Rule) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Name      string    `json:"name"`
		Host      string    `json:"host,omitempty"`
		Metric    string    `json:"metric"`
		Label     string    `json:"label"`
		When      Direction `json:"when"`
		Threshold float64   `json:"threshold"`
		For       string    `json:"for"`
		Cooldown  string    `json:"cooldown"`
	}{r.Name, r.Host, r.Metric, r.Label, r.When, r.Threshold, r.For.String(), r.Cooldown.String()})
}

// DefaultRules는 규칙을 설정하지 않았을 때 쓰는 규칙이다.
func DefaultRules() []Rule {
	return []Rule{
		{Name: "CPU 사용률", Metric: collector.MetricCPUUsage, When: Above, Threshold: 90, For: 10 * time.Minute, Cooldown: DefaultCooldown},
		{Name: "메모리 사용률", Metric: collector.MetricMemPercent, When: Above, Threshold: 90, For: 10 * time.Minute, Cooldown: DefaultCooldown},
		{Name: "디스크 사용률", Metric: collector.MetricDiskPercent, When: Above, Threshold: 90, For: 5 * time.Minute, Cooldown: DefaultCooldown},
	}
}

// Validate는 잘못된 항목을 모두 알려준다. 에러는 항목 이름으로 시작하고 값은
// 담지 않는다.
func (r Rule) Validate(interval time.Duration) []error {
	var errs []error
	if !validName(r.Name) {
		errs = append(errs, fmt.Errorf("name: must be 1 to %d printable characters", maxNameLength))
	}
	unit, known := collector.Unit(r.Metric)
	if !known {
		errs = append(errs, errors.New("metric: must be a metric name such as cpu.usage_percent"))
	}
	switch {
	case len(r.Label) > maxLabelBytes || !utf8.ValidString(r.Label):
		errs = append(errs, fmt.Errorf("label: must be at most %d bytes of UTF-8", maxLabelBytes))
	case known && r.Label != "" && !collector.HasLabel(r.Metric):
		errs = append(errs, errors.New("label: this metric has no label"))
	}
	if r.When != Above && r.When != Below {
		errs = append(errs, errors.New("when: must be above or below"))
	}
	if math.IsNaN(r.Threshold) || math.IsInf(r.Threshold, 0) || r.Threshold < 0 || unit == "percent" && r.Threshold > percentMaximum {
		errs = append(errs, errors.New("threshold: must be a number of 0 or more (at most 100 for percentages)"))
	}
	if r.For < interval || r.For > maxFor {
		errs = append(errs, fmt.Errorf("for: must be between the collection interval and %s", maxFor))
	}
	if r.Cooldown < minCooldown || r.Cooldown > maxCooldown {
		errs = append(errs, fmt.Errorf("cooldown: must be between %s and %s", minCooldown, maxCooldown))
	}
	return errs
}

func validName(name string) bool {
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > maxNameLength {
		return false
	}
	for _, r := range name {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

func (r Rule) exceeded(value float64) bool {
	if r.When == Below {
		return value <= r.Threshold
	}
	return value >= r.Threshold
}

func (r Rule) appliesTo(host string) bool { return r.Host == "" || r.Host == host }

func (r Rule) matches(metric, label string) bool {
	return r.Metric == metric && (r.Label == "" || r.Label == label)
}

// condition은 "90 % 이상"처럼 기준을 적는다.
func (r Rule) condition() string {
	text := collector.FormatValue(r.Metric, r.Threshold)
	if unit, _ := collector.Unit(r.Metric); unit == "percent" {
		text = strconv.FormatFloat(r.Threshold, 'f', -1, 64) + " %" // 90.0이 아니라 90
	}
	if r.When == Below {
		return text + " 이하"
	}
	return text + " 이상"
}
