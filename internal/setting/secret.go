package setting

import (
	"fmt"
	"io"
	"log/slog"
)

const (
	redactedText = "[REDACTED]"
	unsetText    = "(unset)"
)

// Secret은 토큰처럼 출력되면 안 되는 값이다. 모든 출력 경로에서 원문 대신
// 고정 문자열을 보여준다.
//
// 값을 포인터로 들고 있어, fmt가 메서드를 호출하지 못하는 비공개 필드에
// 담겨도 원문이 아닌 주소만 출력된다.
type Secret struct {
	value *string
}

// NewSecret은 value를 감싼다. 빈 문자열은 설정하지 않은 것으로 본다.
func NewSecret(value string) Secret {
	if value == "" {
		return Secret{}
	}
	return Secret{value: &value}
}

// Reveal은 원문을 반환한다. 외부 호출처럼 원문이 꼭 필요한 곳에서만 쓴다.
func (s Secret) Reveal() string {
	if s.value == nil {
		return ""
	}
	return *s.value
}

// IsSet은 값이 있는지 알려준다.
func (s Secret) IsSet() bool { return s.value != nil }

// String은 마스킹된 문자열을 반환한다.
func (s Secret) String() string {
	if s.IsSet() {
		return redactedText
	}
	return unsetText
}

// GoString은 %#v 출력을 마스킹한다.
func (s Secret) GoString() string { return s.String() }

// Format은 %d, %x를 포함한 모든 fmt 동사의 출력을 마스킹한다.
func (s Secret) Format(f fmt.State, _ rune) {
	// fmt.Formatter에는 에러를 돌려줄 방법이 없다. 쓰기 에러는 바깥의
	// Fprintf 호출이 보고한다.
	_, _ = io.WriteString(f, s.String())
}

// LogValue는 slog 출력을 마스킹한다.
func (s Secret) LogValue() slog.Value { return slog.StringValue(s.String()) }

// MarshalText는 JSON 등 텍스트 인코딩을 마스킹한다.
func (s Secret) MarshalText() ([]byte, error) { return []byte(s.String()), nil }
