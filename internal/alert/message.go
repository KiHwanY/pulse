package alert

import (
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/KiHwanY/pulse/internal/collector"
)

// 텔레그램의 한도는 4,096자다. 세는 단위가 문서에 없어 가장 엄격한 UTF-16
// 단위로 여유를 두고 자른다.
const maxMessageUnits = 4000

// notice는 보낼 알림 하나다. 상태와 함께 저장한다.
type notice struct {
	Kind        string    `json:"kind"`           // firing, ongoing, recovered, ended
	Host        string    `json:"host,omitempty"` // 비어 있으면 이 서버
	Name        string    `json:"name"`
	Metric      string    `json:"metric,omitempty"`
	Label       string    `json:"label,omitempty"`
	Value       *float64  `json:"value,omitempty"`
	Condition   string    `json:"condition"`
	HoldSeconds int64     `json:"hold_seconds"`
	At          time.Time `json:"at"`
	Started     time.Time `json:"started"`
	Recovered   time.Time `json:"recovered,omitzero"`
	LastSeen    time.Time `json:"last_seen,omitzero"` // 응답 없음의 마지막 수신
}

func (e event) kind() string {
	switch e {
	case eventFiring:
		return "firing"
	case eventOngoing:
		return "ongoing"
	case eventRecovered:
		return "recovered"
	case eventEnded:
		return "ended"
	default:
		return ""
	}
}

func (n notice) key() key { return key{n.Name, n.Metric, n.Label} }

// reminder는 도착하면 쿨다운을 다시 세는 알림인지 알려준다.
func (n notice) reminder() bool {
	return n.Kind == eventFiring.kind() || n.Kind == eventOngoing.kind()
}

func (n notice) valid() bool {
	return n.reminder() || n.Kind == eventRecovered.kind() || n.Kind == eventEnded.kind()
}

// compose는 앞에서부터 한 메시지에 들어가는 만큼 합친다. local은 이 서버의
// 이름이다.
func compose(notices []notice, dropped int, local string, loc *time.Location) (text string, count int) {
	suffix := ""
	if dropped > 0 {
		suffix = fmt.Sprintf("\n\n보내지 못하고 버린 알림 %d건", dropped)
	}
	var b strings.Builder
	left := maxMessageUnits - units(suffix)
	for _, n := range notices {
		part := n.text(local, loc)
		if count > 0 {
			part = "\n\n" + part
		}
		size := units(part)
		if count > 0 && size > left {
			break
		}
		b.WriteString(part)
		left -= size
		count++
	}
	return b.String() + suffix, count
}

func units(s string) int { return len(utf16.Encode([]rune(s))) }

func (n notice) text(local string, loc *time.Location) string {
	const full = "2006-01-02 15:04:05"
	host := n.Host
	if host == "" {
		host = local
	}
	title := map[string]string{"firing": "경고", "ongoing": "계속", "recovered": "복구", "ended": "종료"}[n.Kind]
	lines := []string{fmt.Sprintf("[%s] %s · %s", title, host, clean(n.Name))}
	if name := targetName(n.key()); name != "" {
		lines = append(lines, "대상: "+name)
	}

	hold := ""
	if n.Kind == eventFiring.kind() {
		hold = formatDuration(time.Duration(n.HoldSeconds)*time.Second) + " 지속"
	}
	switch {
	case n.Kind == eventEnded.kind():
		lines = append(lines, "대상이 사라져 감시를 끝냅니다")
	case n.Metric != "":
		value := "없음"
		if n.Value != nil {
			value = collector.FormatValue(n.Metric, *n.Value)
		}
		if hold != "" {
			hold = ", " + hold
		}
		lines = append(lines, fmt.Sprintf("현재 %s (기준 %s%s)", value, n.Condition, hold))
	case n.Name == nameDown && n.reminder() && n.LastSeen.IsZero():
		lines = append(lines, "서버가 시작된 뒤 보고 없음")
	case n.Name == nameDown && n.reminder():
		if hold != "" {
			hold = " (" + hold + ")"
		}
		lines = append(lines, "마지막 수신: "+n.LastSeen.In(loc).Format(full+" MST")+hold)
	case n.reminder():
		if hold != "" {
			hold = " (" + hold + ")"
		}
		lines = append(lines, "원인: "+n.Condition+hold)
	}

	started := n.Started.In(loc)
	switch n.Kind {
	case eventOngoing.kind():
		lines = append(lines, fmt.Sprintf("시작: %s (%s째)", started.Format(full+" MST"), formatDuration(n.At.Sub(n.Started))))
	case eventRecovered.kind():
		ended, layout := n.Recovered.In(loc), full
		if started.Format(time.DateOnly) == ended.Format(time.DateOnly) {
			layout = time.TimeOnly
		}
		lines = append(lines, fmt.Sprintf("경고: %s ~ %s (%s)", started.Format(full), ended.Format(layout+" MST"), formatDuration(n.Recovered.Sub(n.Started))))
	default:
		lines = append(lines, "시작: "+started.Format(full+" MST"))
	}
	return strings.Join(lines, "\n")
}

// targetName은 대상을 사람이 읽는 이름으로 바꾼다.
func targetName(k key) string {
	if k.metric != "" || k.name != nameCollect {
		return clean(k.label)
	}
	switch k.label {
	case "cpu":
		return "CPU"
	case "memory":
		return "메모리"
	case "swap":
		return "스왑"
	case "network":
		return "네트워크"
	case "disk":
		return "디스크 목록"
	case collector.ProbeDocker:
		return "Docker"
	default:
		return "디스크 " + clean(strings.TrimPrefix(k.label, diskPrefix))
	}
}

// clean은 메시지의 줄 구조를 깨는 문자를 바꾼다.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r == unicode.ReplacementChar || !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, s)
}

// formatDuration은 큰 단위 두 개까지 적는다. 시계가 뒤로 갔으면 0초다.
func formatDuration(d time.Duration) string {
	d = max(d, 0)
	days, hours := int(d/(24*time.Hour)), int(d/time.Hour)%24
	minutes, seconds := int(d/time.Minute)%60, int(d/time.Second)%60
	pair := func(a int, unitA string, b int, unitB string) string {
		if b == 0 {
			return fmt.Sprintf("%d%s", a, unitA)
		}
		return fmt.Sprintf("%d%s %d%s", a, unitA, b, unitB)
	}
	switch {
	case days > 0:
		return pair(days, "일", hours, "시간")
	case hours > 0:
		return pair(hours, "시간", minutes, "분")
	case minutes > 0:
		return pair(minutes, "분", seconds, "초")
	default:
		return fmt.Sprintf("%d초", seconds)
	}
}
