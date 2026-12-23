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
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/KiHwanY/pulse/internal/alert"
)

const (
	defaultPath = "pulse.yaml"

	envConfig           = "PULSE_CONFIG"
	envListen           = "PULSE_LISTEN"
	envShutdownTimeout  = "PULSE_SHUTDOWN_TIMEOUT"
	envLogLevel         = "PULSE_LOG_LEVEL"
	envLogFormat        = "PULSE_LOG_FORMAT"
	envTimezone         = "PULSE_TIMEZONE"
	envCollectInterval  = "PULSE_COLLECT_INTERVAL"
	envHostName         = "PULSE_HOST_NAME"
	envStoragePath      = "PULSE_STORAGE_PATH"
	envStorageRetention = "PULSE_STORAGE_RETENTION"
	envTelegramBotToken = "PULSE_TELEGRAM_BOT_TOKEN"
	envTelegramChatID   = "PULSE_TELEGRAM_CHAT_ID"
	envTelegramAPIURL   = "PULSE_TELEGRAM_API_URL"
	envAgentToken       = "PULSE_AGENT_TOKEN" //nolint:gosec // 토큰이 아니라 환경변수 이름이다

	minShutdownTimeout = time.Second
	maxShutdownTimeout = 60 * time.Second
	minCollectInterval = 5 * time.Second
	maxCollectInterval = 60 * time.Second
	minRetention       = 24 * time.Hour
	maxRetention       = 336 * time.Hour

	// DefaultTelegramAPIURL은 텔레그램의 공식 주소다.
	DefaultTelegramAPIURL = "https://api.telegram.org"
)

// LookupEnv는 환경변수를 읽는다. 운영에서는 os.LookupEnv를 넣는다.
type LookupEnv func(key string) (string, bool)

// Config는 검증을 마친 최종 설정이다.
type Config struct {
	Server    ServerConfig    `json:"server"`
	Log       LogConfig       `json:"log"`
	Display   DisplayConfig   `json:"display"`
	Collector CollectorConfig `json:"collector"`
	Storage   StorageConfig   `json:"storage"`
	Alerts    AlertsConfig    `json:"alerts"`
	Telegram  TelegramConfig  `json:"telegram"`
	Agent     AgentConfig     `json:"agent"`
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

// CollectorConfig는 지표 수집 설정이다.
type CollectorConfig struct {
	Interval time.Duration
	Host     string // 비어 있으면 운영체제의 호스트 이름을 쓴다
}

// MarshalJSON은 기간을 문자열로 출력한다.
func (c CollectorConfig) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Interval string `json:"interval"`
		Host     string `json:"host"`
	}{c.Interval.String(), c.Host})
}

// StorageConfig는 저장소 설정이다.
type StorageConfig struct {
	Path      string
	Retention time.Duration
}

// MarshalJSON은 기간을 문자열로 출력한다.
func (c StorageConfig) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Path      string `json:"path"`
		Retention string `json:"retention"`
	}{c.Path, c.Retention.String()})
}

// AlertsConfig는 알림 규칙이다.
type AlertsConfig struct {
	Rules []alert.Rule `json:"rules"`
}

// TelegramConfig는 텔레그램 설정이다. 모두 환경변수로만 받는다.
type TelegramConfig struct {
	BotToken Secret `json:"bot_token"`
	ChatID   Secret `json:"chat_id"`
	APIURL   string `json:"api_url"` // 기본값이거나 이 컴퓨터의 시험 서버다
}

// Missing은 알림을 보내려면 더 설정해야 하는 환경변수의 이름이다.
func (c TelegramConfig) Missing() []string {
	var names []string
	if !c.BotToken.IsSet() {
		names = append(names, envTelegramBotToken)
	}
	if !c.ChatID.IsSet() {
		names = append(names, envTelegramChatID)
	}
	return names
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
		interval:        "10s",
		storagePath:     "data/pulse.db",
		retention:       "168h",
		telegramAPIURL:  DefaultTelegramAPIURL,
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
	interval        string
	hostName        string
	storagePath     string
	retention       string
	rules           *[]fileRule // nil이면 기본 규칙
	telegramToken   Secret
	telegramChatID  Secret
	telegramAPIURL  string
	agentToken      Secret
}

func (r *rawConfig) applyFile(f fileConfig) {
	override(&r.listen, f.Server.Listen)
	override(&r.shutdownTimeout, f.Server.ShutdownTimeout)
	override(&r.logLevel, f.Log.Level)
	override(&r.logFormat, f.Log.Format)
	override(&r.timezone, f.Display.Timezone)
	override(&r.interval, f.Collector.Interval)
	override(&r.hostName, f.Collector.Host)
	override(&r.storagePath, f.Storage.Path)
	override(&r.retention, f.Storage.Retention)
	r.rules = f.Alerts.Rules
}

func override(dst, src *string) {
	if src != nil {
		*dst = *src
	}
}

func (r *rawConfig) applyEnv(lookup LookupEnv) {
	for key, dst := range map[string]*string{
		envListen:           &r.listen,
		envShutdownTimeout:  &r.shutdownTimeout,
		envLogLevel:         &r.logLevel,
		envLogFormat:        &r.logFormat,
		envTimezone:         &r.timezone,
		envCollectInterval:  &r.interval,
		envHostName:         &r.hostName,
		envStoragePath:      &r.storagePath,
		envStorageRetention: &r.retention,
		envTelegramAPIURL:   &r.telegramAPIURL,
	} {
		if value, ok := lookup(key); ok && value != "" {
			*dst = value
		}
	}
	if value, ok := lookup(envTelegramBotToken); ok {
		r.telegramToken = NewSecret(value)
	}
	if value, ok := lookup(envTelegramChatID); ok {
		r.telegramChatID = NewSecret(value)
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

	// LoadLocation은 빈 문자열과 Local도 받아들이지만, 브라우저의 차트는 IANA
	// 이름만 이해하므로 따로 거른다.
	location, err := time.LoadLocation(r.timezone)
	if err != nil || r.timezone == "" || r.timezone == "Local" {
		errs = append(errs, fmt.Errorf("display.timezone (%s): must be a valid IANA time zone such as Asia/Seoul", envTimezone))
	}

	// 60초의 약수만 받아 수집 시각이 분 경계와 집계 간격에 맞게 한다.
	interval, err := time.ParseDuration(r.interval)
	if err != nil || interval < minCollectInterval || interval > maxCollectInterval || time.Minute%interval != 0 || interval%time.Second != 0 {
		errs = append(errs, fmt.Errorf("collector.interval (%s): must be one of 5s, 6s, 10s, 12s, 15s, 20s, 30s, 60s", envCollectInterval))
	}

	if r.hostName != "" {
		if err := ValidateHostName(r.hostName); err != nil {
			errs = append(errs, fmt.Errorf("collector.host (%s): %w", envHostName, err))
		}
	}

	if r.storagePath == "" || strings.ContainsRune(r.storagePath, 0) || strings.HasSuffix(r.storagePath, "/") {
		errs = append(errs, fmt.Errorf("storage.path (%s): must be a file path", envStoragePath))
	}

	retention, err := time.ParseDuration(r.retention)
	if err != nil || retention < minRetention || retention > maxRetention || retention%time.Hour != 0 {
		errs = append(errs, fmt.Errorf("storage.retention (%s): must be whole hours between 24h and 336h", envStorageRetention))
	}

	rules, ruleErrs := parseRules(r.rules, interval)
	errs = append(errs, ruleErrs...)
	errs = append(errs, r.validateTelegram()...)

	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	return Config{
		Server:    ServerConfig{Listen: r.listen, ShutdownTimeout: timeout},
		Log:       LogConfig{Level: r.logLevel, Format: r.logFormat},
		Display:   DisplayConfig{Timezone: r.timezone, Location: location},
		Collector: CollectorConfig{Interval: interval, Host: r.hostName},
		Storage:   StorageConfig{Path: r.storagePath, Retention: retention},
		Alerts:    AlertsConfig{Rules: rules},
		Telegram:  TelegramConfig{BotToken: r.telegramToken, ChatID: r.telegramChatID, APIURL: r.telegramAPIURL},
		Agent:     AgentConfig{Token: r.agentToken},
	}, nil
}

// parseRules는 규칙을 읽고 검사한다. interval이 잘못됐으면
// 지속 시간의 오류가 함께 나올 수 있다.
func parseRules(raw *[]fileRule, interval time.Duration) ([]alert.Rule, []error) {
	if raw == nil {
		return alert.DefaultRules(), nil
	}
	if len(*raw) > alert.MaxRules {
		return nil, []error{fmt.Errorf("alerts.rules: must have at most %d rules", alert.MaxRules)}
	}
	var errs []error
	rules := make([]alert.Rule, 0, len(*raw))
	names := map[string]bool{}
	for i, f := range *raw {
		rule := alert.Rule{
			Name: f.Name, Metric: f.Metric, Label: f.Label, When: alert.Above,
			For:      durationOr(f.For, alert.DefaultFor),
			Cooldown: durationOr(f.Cooldown, alert.DefaultCooldown),
		}
		if f.When != nil {
			rule.When = alert.Direction(*f.When)
		}
		// 읽지 못한 값은 범위를 벗어난 값으로 두어 Validate가 함께 알려주게 한다.
		var err error
		if rule.Threshold, err = strconv.ParseFloat(f.Threshold, 64); err != nil {
			rule.Threshold = -1
		}

		found := rule.Validate(interval)
		if names[rule.Name] {
			found = append(found, errors.New("name: is used by another rule"))
		}
		names[rule.Name] = true
		for _, err := range found {
			errs = append(errs, fmt.Errorf("alerts.rules[%d].%w", i, err))
		}
		rules = append(rules, rule)
	}
	return rules, errs
}

// durationOr는 적지 않았으면 fallback을, 읽을 수 없으면 -1을 반환한다.
func durationOr(text *string, fallback time.Duration) time.Duration {
	if text == nil {
		return fallback
	}
	d, err := time.ParseDuration(*text)
	if err != nil {
		return -1
	}
	return d
}

func (r *rawConfig) validateTelegram() []error {
	var errs []error
	// 토큰은 요청 주소에 들어간다.
	if r.telegramToken.IsSet() && !regexp.MustCompile(`^[A-Za-z0-9:_-]+$`).MatchString(r.telegramToken.Reveal()) {
		errs = append(errs, fmt.Errorf("telegram.bot_token (%s): must contain only letters, digits, colons, underscores and hyphens", envTelegramBotToken))
	}
	if r.telegramChatID.IsSet() && !validChatID(r.telegramChatID.Reveal()) {
		errs = append(errs, fmt.Errorf("telegram.chat_id (%s): must be a chat number or @name", envTelegramChatID))
	}
	if r.telegramAPIURL != DefaultTelegramAPIURL && !isLoopbackURL(r.telegramAPIURL) {
		errs = append(errs, fmt.Errorf("telegram.api_url (%s): must be unset, or http://127.0.0.1:port for tests", envTelegramAPIURL))
	}
	return errs
}

func validChatID(id string) bool {
	if regexp.MustCompile(`^@[A-Za-z0-9_]+$`).MatchString(id) {
		return true
	}
	n, err := strconv.ParseInt(id, 10, 64)
	return err == nil && n != 0
}

// isLoopbackURL은 토큰이 이 컴퓨터를 벗어나지 않는 주소만 허용한다. 이름은
// 다른 곳으로 해석될 수 있어 IP만 받는다.
func isLoopbackURL(raw string) bool {
	host, ok := strings.CutPrefix(raw, "http://")
	addr, err := netip.ParseAddrPort(host)
	return ok && err == nil && addr.Addr().IsLoopback() && addr.Addr().Zone() == "" && addr.Port() != 0
}

// ValidateHostName은 지표에 붙일 호스트 이름을 검사한다.
func ValidateHostName(name string) error {
	if !regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`).MatchString(name) {
		return errors.New("must be 1 to 64 letters, digits, dots, underscores or hyphens")
	}
	return nil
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
