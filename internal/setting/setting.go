// Package setting은 서버와 에이전트가 함께 쓰는 설정 타입과 검증이다. 에러에는
// 값을 담지 않는다.
package setting

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"time"
)

// 서버와 에이전트가 함께 쓰는 환경변수다.
const (
	EnvLogLevel        = "PULSE_LOG_LEVEL"
	EnvLogFormat       = "PULSE_LOG_FORMAT"
	EnvCollectInterval = "PULSE_COLLECT_INTERVAL"
	EnvHostName        = "PULSE_HOST_NAME"
	EnvDockerSocket    = "PULSE_DOCKER_SOCKET"
	EnvAgentToken      = "PULSE_AGENT_TOKEN" //nolint:gosec // 토큰이 아니라 환경변수 이름이다
)

const (
	minInterval = 5 * time.Second
	maxInterval = 60 * time.Second
)

// LookupEnv는 환경변수를 읽는다. 운영에서는 os.LookupEnv를 넣는다.
type LookupEnv func(key string) (string, bool)

// Log는 로그 설정이다.
type Log struct {
	Level  string `json:"level"`  // debug, info, warn, error
	Format string `json:"format"` // text, json
}

// Validate는 잘못된 항목을 모두 알려준다.
func (l Log) Validate() []error {
	var errs []error
	switch l.Level {
	case "debug", "info", "warn", "error":
	default:
		errs = append(errs, fmt.Errorf("log.level (%s): must be one of debug, info, warn, error", EnvLogLevel))
	}
	switch l.Format {
	case "text", "json":
	default:
		errs = append(errs, fmt.Errorf("log.format (%s): must be one of text, json", EnvLogFormat))
	}
	return errs
}

// SlogLevel은 Level을 slog.Level로 바꾼다.
func (l Log) SlogLevel() slog.Level {
	switch l.Level {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// NewLogger는 설정대로 w에 쓰는 로거를 만든다.
func (l Log) NewLogger(w io.Writer) *slog.Logger {
	opts := &slog.HandlerOptions{Level: l.SlogLevel()}
	if l.Format == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

// ValidateDockerSocket은 소켓의 경로를 검사한다. 파일이 있는지는 보지 않는다.
// Docker보다 Pulse가 먼저 뜰 수 있다. 빈 값은 끈 것이다.
func ValidateDockerSocket(path string) error {
	const longest = 103 // macOS의 유닉스 소켓 한계
	if path != "" && (!strings.HasPrefix(path, "/") || len(path) > longest || strings.ContainsRune(path, 0)) {
		return errors.New("must be an absolute path of at most 103 bytes, without unix:// or tcp://")
	}
	return nil
}

// ParseInterval은 수집 주기를 읽는다. 잘못된 값이면 에러와 함께 0을 반환한다.
func ParseInterval(text string) (time.Duration, error) {
	d, err := time.ParseDuration(text)
	if err != nil || !ValidInterval(d) {
		return 0, errors.New("must be one of 5s, 6s, 10s, 12s, 15s, 20s, 30s, 60s")
	}
	return d, nil
}

// ValidInterval은 60초의 약수만 받아 수집 시각이 분 경계와 집계 간격에 맞게
// 한다.
func ValidInterval(d time.Duration) bool {
	return d >= minInterval && d <= maxInterval && time.Minute%d == 0 && d%time.Second == 0
}

// ValidateHostName은 지표에 붙일 호스트 이름을 검사한다.
func ValidateHostName(name string) error {
	if !regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`).MatchString(name) {
		return errors.New("must be 1 to 64 letters, digits, dots, underscores or hyphens")
	}
	return nil
}

// HostName은 지표에 붙일 호스트 이름을 정한다. configured가 비어 있으면
// 운영체제의 이름을 쓴다.
func HostName(configured string) (string, error) {
	if configured != "" {
		return configured, nil
	}
	name, err := os.Hostname()
	if err == nil {
		err = ValidateHostName(name)
	}
	if err != nil {
		return "", fmt.Errorf("the system host name cannot be used, set %s: %w", EnvHostName, err)
	}
	return name, nil
}

// ValidateAgentToken은 추측할 수 없는 길이와 헤더에 넣을 수 있는 문자인지
// 확인한다.
func ValidateAgentToken(token Secret) error {
	if !regexp.MustCompile(`^[A-Za-z0-9._~+/=-]{32,256}$`).MatchString(token.Reveal()) {
		return errors.New("must be 32 to 256 letters, digits or . _ ~ + / = - (for example from: openssl rand -hex 32)")
	}
	return nil
}

// IsLoopbackURL은 이 컴퓨터를 벗어나지 않는 http://IP:포트 주소인지 알려준다.
// 이름은 다른 곳으로 해석될 수 있어 IP만 받는다.
func IsLoopbackURL(raw string) bool {
	host, ok := strings.CutPrefix(raw, "http://")
	addr, err := netip.ParseAddrPort(host)
	return ok && err == nil && addr.Addr().IsLoopback() && addr.Addr().Zone() == "" && addr.Port() != 0
}
