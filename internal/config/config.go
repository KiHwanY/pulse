// Package config는 설정을 읽고 검증한다. 우선순위는 환경변수 > YAML > 기본값이다.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strconv"
	"time"
)

const (
	defaultPath = "pulse.yaml"

	envConfig           = "PULSE_CONFIG"
	envListen           = "PULSE_LISTEN"
	envShutdownTimeout  = "PULSE_SHUTDOWN_TIMEOUT"
	envLogLevel         = "PULSE_LOG_LEVEL"
	envLogFormat        = "PULSE_LOG_FORMAT"
	envTimezone         = "PULSE_TIMEZONE"
	envTelegramBotToken = "PULSE_TELEGRAM_BOT_TOKEN"
	envAgentToken       = "PULSE_AGENT_TOKEN" //nolint:gosec // 토큰이 아니라 환경변수 이름이다

	minShutdownTimeout = time.Second
	maxShutdownTimeout = 60 * time.Second
)

// LookupEnv는 환경변수를 읽는다. 운영에서는 os.LookupEnv를 넣는다.
type LookupEnv func(key string) (string, bool)

// Config는 검증을 마친 최종 설정이다.
type Config struct {
	Server   ServerConfig   `json:"server"`
	Log      LogConfig      `json:"log"`
	Display  DisplayConfig  `json:"display"`
	Telegram TelegramConfig `json:"telegram"`
	Agent    AgentConfig    `json:"agent"`
}

// ServerConfig는 HTTP 서버 설정이다.
type ServerConfig struct {
	Listen          string
	ShutdownTimeout time.Duration
}

// MarshalJSON은 기간을 나노초 숫자 대신 "10s"처럼 출력한다.
func (c ServerConfig) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Listen          string `json:"listen"`
		ShutdownTimeout string `json:"shutdown_timeout"`
	}{c.Listen, c.ShutdownTimeout.String()})
}

// LogConfig는 로그 설정이다.
type LogConfig struct {
	Level  string `json:"level"`  // debug, info, warn, error
	Format string `json:"format"` // text, json
}

// SlogLevel은 Level을 slog.Level로 바꾼다.
func (c LogConfig) SlogLevel() slog.Level {
	switch c.Level {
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

// DisplayConfig는 화면 표시 설정이다.
type DisplayConfig struct {
	Timezone string         `json:"timezone"`
	Location *time.Location `json:"-"`
}

// TelegramConfig는 텔레그램 설정이다. 토큰은 환경변수로만 받는다.
type TelegramConfig struct {
	BotToken Secret `json:"bot_token"`
}

// AgentConfig는 에이전트 통신 설정이다. 토큰은 환경변수로만 받는다.
type AgentConfig struct {
	Token Secret `json:"token"`
}

// ResolvePath는 읽을 설정 파일을 정한다. 우선순위는 플래그 > PULSE_CONFIG >
// 현재 폴더의 pulse.yaml이다. 기본 위치에 파일이 없으면 빈 문자열을 반환한다.
func ResolvePath(flagPath string, lookup LookupEnv) (string, error) {
	if flagPath != "" {
		return flagPath, nil
	}
	if path, ok := lookup(envConfig); ok && path != "" {
		return path, nil
	}
	if _, err := os.Stat(defaultPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("check default config file: %w", err)
	}
	return defaultPath, nil
}

// Load는 기본값, YAML, 환경변수 순으로 합치고 검증한다. path가 비어 있으면
// YAML을 건너뛴다. 검증 에러는 모아서 한 번에 반환한다.
//
// 에러에는 키 이름만 담고 값은 담지 않는다. 토큰을 엉뚱한 항목에 적어도
// 로그로 새지 않게 하기 위해서다.
func Load(path string, lookup LookupEnv) (Config, error) {
	raw := rawConfig{
		listen:          "127.0.0.1:8080",
		shutdownTimeout: "10s",
		logLevel:        "info",
		logFormat:       "text",
		timezone:        "Asia/Seoul",
	}
	if path != "" {
		file, err := readFile(path)
		if err != nil {
			return Config{}, err
		}
		raw.applyFile(file)
	}
	raw.applyEnv(lookup)
	return raw.validate()
}

// rawConfig는 검증 전의 문자열 값이다.
type rawConfig struct {
	listen          string
	shutdownTimeout string
	logLevel        string
	logFormat       string
	timezone        string
	telegramToken   Secret
	agentToken      Secret
}

func (r *rawConfig) applyFile(f fileConfig) {
	override(&r.listen, f.Server.Listen)
	override(&r.shutdownTimeout, f.Server.ShutdownTimeout)
	override(&r.logLevel, f.Log.Level)
	override(&r.logFormat, f.Log.Format)
	override(&r.timezone, f.Display.Timezone)
}

func override(dst, src *string) {
	if src != nil {
		*dst = *src
	}
}

func (r *rawConfig) applyEnv(lookup LookupEnv) {
	for key, dst := range map[string]*string{
		envListen:          &r.listen,
		envShutdownTimeout: &r.shutdownTimeout,
		envLogLevel:        &r.logLevel,
		envLogFormat:       &r.logFormat,
		envTimezone:        &r.timezone,
	} {
		if value, ok := lookup(key); ok && value != "" {
			*dst = value
		}
	}
	if value, ok := lookup(envTelegramBotToken); ok {
		r.telegramToken = NewSecret(value)
	}
	if value, ok := lookup(envAgentToken); ok {
		r.agentToken = NewSecret(value)
	}
}

func (r *rawConfig) validate() (Config, error) {
	var errs []error

	if err := validateListen(r.listen); err != nil {
		errs = append(errs, fmt.Errorf("server.listen (%s): %w", envListen, err))
	}

	timeout, err := time.ParseDuration(r.shutdownTimeout)
	if err != nil || timeout < minShutdownTimeout || timeout > maxShutdownTimeout {
		errs = append(errs, fmt.Errorf("server.shutdown_timeout (%s): must be a duration between %s and %s",
			envShutdownTimeout, minShutdownTimeout, maxShutdownTimeout))
	}

	switch r.logLevel {
	case "debug", "info", "warn", "error":
	default:
		errs = append(errs, fmt.Errorf("log.level (%s): must be one of debug, info, warn, error", envLogLevel))
	}

	switch r.logFormat {
	case "text", "json":
	default:
		errs = append(errs, fmt.Errorf("log.format (%s): must be one of text, json", envLogFormat))
	}

	// LoadLocation은 빈 문자열을 UTC로 받아들이므로 따로 거른다.
	location, err := time.LoadLocation(r.timezone)
	if err != nil || r.timezone == "" {
		errs = append(errs, fmt.Errorf("display.timezone (%s): must be a valid IANA time zone such as Asia/Seoul", envTimezone))
	}

	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	return Config{
		Server:   ServerConfig{Listen: r.listen, ShutdownTimeout: timeout},
		Log:      LogConfig{Level: r.logLevel, Format: r.logFormat},
		Display:  DisplayConfig{Timezone: r.timezone, Location: location},
		Telegram: TelegramConfig{BotToken: r.telegramToken},
		Agent:    AgentConfig{Token: r.agentToken},
	}, nil
}

// validateListen은 루프백 주소만 허용한다. 대시보드 인증이 생기는 6단계까지
// 외부에 노출되지 않게 하기 위해서다.
func validateListen(listen string) error {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return errors.New("must be in host:port form")
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return errors.New("port must be a number between 0 and 65535")
	}
	if host == "localhost" {
		return nil
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || !addr.Unmap().IsLoopback() {
		return errors.New("must be a loopback address such as 127.0.0.1 (the dashboard has no authentication yet)")
	}
	return nil
}
