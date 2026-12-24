// Package config는 설정을 읽고 검증한다. 우선순위는 환경변수 > YAML > 기본값이다.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/KiHwanY/pulse/internal/alert"
	"github.com/KiHwanY/pulse/internal/hosts"
	"github.com/KiHwanY/pulse/internal/metric"
	"github.com/KiHwanY/pulse/internal/setting"
)

const (
	defaultPath = "pulse.yaml"

	envConfig           = "PULSE_CONFIG"
	envListen           = "PULSE_LISTEN"
	envShutdownTimeout  = "PULSE_SHUTDOWN_TIMEOUT"
	envTimezone         = "PULSE_TIMEZONE"
	envStoragePath      = "PULSE_STORAGE_PATH"
	envStorageRetention = "PULSE_STORAGE_RETENTION"
	envRollupRetention  = "PULSE_STORAGE_ROLLUP_RETENTION"
	envTelegramBotToken = "PULSE_TELEGRAM_BOT_TOKEN"
	envTelegramChatID   = "PULSE_TELEGRAM_CHAT_ID"
	envTelegramAPIURL   = "PULSE_TELEGRAM_API_URL"
	envIngestListen     = "PULSE_INGEST_LISTEN"
	envIngestTLSCert    = "PULSE_INGEST_TLS_CERT"
	envIngestTLSKey     = "PULSE_INGEST_TLS_KEY"
	envTLSCert          = "PULSE_TLS_CERT"
	envTLSKey           = "PULSE_TLS_KEY"
	envWebPassword      = "PULSE_WEB_PASSWORD" //nolint:gosec // 비밀번호가 아니라 환경변수 이름이다

	minShutdownTimeout = time.Second
	maxShutdownTimeout = 60 * time.Second
	minRetention       = 24 * time.Hour
	maxRetention       = 336 * time.Hour
	maxRollupRetention = 366 * 24 * time.Hour
	maxAllowedHosts    = 10

	// DefaultTelegramAPIURL은 텔레그램의 공식 주소다.
	DefaultTelegramAPIURL = "https://api.telegram.org"
)

// Config는 검증을 마친 최종 설정이다.
type Config struct {
	Server    ServerConfig    `json:"server"`
	Log       setting.Log     `json:"log"`
	Display   DisplayConfig   `json:"display"`
	Collector CollectorConfig `json:"collector"`
	Storage   StorageConfig   `json:"storage"`
	Ingest    IngestConfig    `json:"ingest"`
	Docker    DockerConfig    `json:"docker"`
	Alerts    AlertsConfig    `json:"alerts"`
	Telegram  TelegramConfig  `json:"telegram"`
	Agent     AgentConfig     `json:"agent"`
}

// ServerConfig는 대시보드 서버의 설정이다.
type ServerConfig struct {
	Listen          string
	ShutdownTimeout time.Duration
	AllowedHosts    []string // 루프백 외에 받을 Host 이름
	TLSCert, TLSKey string
	Password        setting.Secret // 환경변수로만 받는다. 없으면 루프백에서만 연다
}

// MarshalJSON은 기간을 나노초 숫자 대신 "10s"처럼 출력한다.
func (c ServerConfig) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Listen          string         `json:"listen"`
		ShutdownTimeout string         `json:"shutdown_timeout"`
		AllowedHosts    []string       `json:"allowed_hosts"`
		TLSCert         string         `json:"tls_cert"`
		TLSKey          string         `json:"tls_key"`
		Password        setting.Secret `json:"password"`
	}{c.Listen, c.ShutdownTimeout.String(), c.AllowedHosts, c.TLSCert, c.TLSKey, c.Password})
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
	Path            string
	Retention       time.Duration // 원본
	RollupRetention time.Duration // 1시간 요약
}

// MarshalJSON은 기간을 문자열로 출력한다.
func (c StorageConfig) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Path            string `json:"path"`
		Retention       string `json:"retention"`
		RollupRetention string `json:"rollup_retention"`
	}{c.Path, c.Retention.String(), c.RollupRetention.String()})
}

// IngestConfig는 에이전트의 보고를 받는 서버의 설정이다. Listen이 비어 있으면
// 받지 않는다.
type IngestConfig struct {
	Listen  string   `json:"listen"`
	Hosts   []string `json:"hosts"`
	TLSCert string   `json:"tls_cert"`
	TLSKey  string   `json:"tls_key"`
}

// DockerConfig는 이 서버의 컨테이너 수집 설정이다.
type DockerConfig struct {
	Socket string `json:"socket"` // 비어 있으면 수집하지 않는다
}

// AlertsConfig는 알림 규칙이다.
type AlertsConfig struct {
	Rules          []alert.Rule `json:"rules"`
	MuteContainers []string     `json:"mute_containers"` // 꺼져도 알리지 않는 컨테이너. 모든 호스트에 적용한다
}

// TelegramConfig는 텔레그램 설정이다. 모두 환경변수로만 받는다.
type TelegramConfig struct {
	BotToken setting.Secret `json:"bot_token"`
	ChatID   setting.Secret `json:"chat_id"`
	APIURL   string         `json:"api_url"` // 기본값이거나 이 컴퓨터의 시험 서버다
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
	Token setting.Secret `json:"token"`
}

// ResolvePath는 읽을 설정 파일을 정한다. 우선순위는 플래그 > PULSE_CONFIG >
// 현재 폴더의 pulse.yaml이다. 기본 위치에 파일이 없으면 빈 문자열을 반환한다.
func ResolvePath(flagPath string, lookup setting.LookupEnv) (string, error) {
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
func Load(path string, lookup setting.LookupEnv) (Config, error) {
	raw := rawConfig{
		listen:          "127.0.0.1:8080",
		shutdownTimeout: "10s",
		logLevel:        "info",
		logFormat:       "text",
		timezone:        "Asia/Seoul",
		interval:        "10s",
		storagePath:     "data/pulse.db",
		retention:       "168h",
		rollupRetention: "2160h",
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
	allowedHosts    []string
	tlsCert, tlsKey string
	password        setting.Secret
	shutdownTimeout string
	logLevel        string
	logFormat       string
	timezone        string
	interval        string
	hostName        string
	storagePath     string
	retention       string
	rollupRetention string
	ingest          IngestConfig
	dockerSocket    string
	rules           *[]fileRule // nil이면 기본 규칙
	muted           []string
	telegramToken   setting.Secret
	telegramChatID  setting.Secret
	telegramAPIURL  string
	agentToken      setting.Secret
}

func (r *rawConfig) applyFile(f fileConfig) {
	override(&r.listen, f.Server.Listen)
	r.allowedHosts = f.Server.AllowedHosts
	override(&r.tlsCert, f.Server.TLSCert)
	override(&r.tlsKey, f.Server.TLSKey)
	override(&r.shutdownTimeout, f.Server.ShutdownTimeout)
	override(&r.logLevel, f.Log.Level)
	override(&r.logFormat, f.Log.Format)
	override(&r.timezone, f.Display.Timezone)
	override(&r.interval, f.Collector.Interval)
	override(&r.hostName, f.Collector.Host)
	override(&r.storagePath, f.Storage.Path)
	override(&r.retention, f.Storage.Retention)
	override(&r.rollupRetention, f.Storage.RollupRetention)
	override(&r.ingest.Listen, f.Ingest.Listen)
	override(&r.ingest.TLSCert, f.Ingest.TLSCert)
	override(&r.ingest.TLSKey, f.Ingest.TLSKey)
	r.ingest.Hosts = f.Ingest.Hosts
	override(&r.dockerSocket, f.Docker.Socket)
	r.rules, r.muted = f.Alerts.Rules, f.Alerts.MuteContainers
}

func override(dst, src *string) {
	if src != nil {
		*dst = *src
	}
}

func (r *rawConfig) applyEnv(lookup setting.LookupEnv) {
	for key, dst := range map[string]*string{
		envListen:                  &r.listen,
		envTLSCert:                 &r.tlsCert,
		envTLSKey:                  &r.tlsKey,
		envShutdownTimeout:         &r.shutdownTimeout,
		setting.EnvLogLevel:        &r.logLevel,
		setting.EnvLogFormat:       &r.logFormat,
		envTimezone:                &r.timezone,
		setting.EnvCollectInterval: &r.interval,
		setting.EnvHostName:        &r.hostName,
		envStoragePath:             &r.storagePath,
		envStorageRetention:        &r.retention,
		envRollupRetention:         &r.rollupRetention,
		setting.EnvDockerSocket:    &r.dockerSocket,
		envTelegramAPIURL:          &r.telegramAPIURL,
		envIngestListen:            &r.ingest.Listen,
		envIngestTLSCert:           &r.ingest.TLSCert,
		envIngestTLSKey:            &r.ingest.TLSKey,
	} {
		if value, ok := lookup(key); ok && value != "" {
			*dst = value
		}
	}
	if value, ok := lookup(envTelegramBotToken); ok {
		r.telegramToken = setting.NewSecret(value)
	}
	if value, ok := lookup(envTelegramChatID); ok {
		r.telegramChatID = setting.NewSecret(value)
	}
	if value, ok := lookup(envWebPassword); ok {
		r.password = setting.NewSecret(value)
	}
	if value, ok := lookup(setting.EnvAgentToken); ok {
		r.agentToken = setting.NewSecret(value)
	}
}

func (r *rawConfig) validate() (Config, error) {
	errs := r.validateServer()

	timeout, err := time.ParseDuration(r.shutdownTimeout)
	if err != nil || timeout < minShutdownTimeout || timeout > maxShutdownTimeout {
		errs = append(errs, fmt.Errorf("server.shutdown_timeout (%s): must be a duration between %s and %s",
			envShutdownTimeout, minShutdownTimeout, maxShutdownTimeout))
	}

	log := setting.Log{Level: r.logLevel, Format: r.logFormat}
	errs = append(errs, log.Validate()...)

	// LoadLocation은 빈 문자열과 Local도 받아들이지만, 브라우저의 차트는 IANA
	// 이름만 이해하므로 따로 거른다.
	location, err := time.LoadLocation(r.timezone)
	if err != nil || r.timezone == "" || r.timezone == "Local" {
		errs = append(errs, fmt.Errorf("display.timezone (%s): must be a valid IANA time zone such as Asia/Seoul", envTimezone))
	}

	interval, err := setting.ParseInterval(r.interval)
	if err != nil {
		errs = append(errs, fmt.Errorf("collector.interval (%s): %w", setting.EnvCollectInterval, err))
	}

	if r.hostName != "" {
		if err := setting.ValidateHostName(r.hostName); err != nil {
			errs = append(errs, fmt.Errorf("collector.host (%s): %w", setting.EnvHostName, err))
		}
	}

	if r.storagePath == "" || strings.ContainsRune(r.storagePath, 0) || strings.HasSuffix(r.storagePath, "/") {
		errs = append(errs, fmt.Errorf("storage.path (%s): must be a file path", envStoragePath))
	}

	retention, err := time.ParseDuration(r.retention)
	if err != nil || retention < minRetention || retention > maxRetention || retention%time.Hour != 0 {
		errs = append(errs, fmt.Errorf("storage.retention (%s): must be whole hours between 24h and 336h", envStorageRetention))
		retention = minRetention // 아래 비교에서 같은 잘못을 두 번 알리지 않는다
	}
	// 요약이 원본보다 먼저 지워지면 그 사이의 시간은 다시 만들 수 없다.
	rollupRetention, err := time.ParseDuration(r.rollupRetention)
	if err != nil || rollupRetention < retention || rollupRetention > maxRollupRetention || rollupRetention%time.Hour != 0 {
		errs = append(errs, fmt.Errorf("storage.rollup_retention (%s): must be whole hours between storage.retention and 8784h", envRollupRetention))
	}

	if err := setting.ValidateDockerSocket(r.dockerSocket); err != nil {
		errs = append(errs, fmt.Errorf("docker.socket (%s): %w", setting.EnvDockerSocket, err))
	}
	errs = append(errs, validateMuted(r.muted)...)
	rules, ruleErrs := parseRules(r.rules, interval)
	errs = append(errs, ruleErrs...)
	errs = append(errs, r.validateTelegram()...)
	errs = append(errs, r.validateIngest()...)

	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	return Config{
		Server: ServerConfig{
			Listen: r.listen, ShutdownTimeout: timeout, AllowedHosts: append([]string{}, r.allowedHosts...),
			TLSCert: r.tlsCert, TLSKey: r.tlsKey, Password: r.password,
		},
		Log:       log,
		Display:   DisplayConfig{Timezone: r.timezone, Location: location},
		Collector: CollectorConfig{Interval: interval, Host: r.hostName},
		Storage:   StorageConfig{Path: r.storagePath, Retention: retention, RollupRetention: rollupRetention},
		Ingest: IngestConfig{
			Listen: r.ingest.Listen, Hosts: append([]string{}, r.ingest.Hosts...),
			TLSCert: r.ingest.TLSCert, TLSKey: r.ingest.TLSKey,
		},
		Docker:   DockerConfig{Socket: r.dockerSocket},
		Alerts:   AlertsConfig{Rules: rules, MuteContainers: append([]string{}, r.muted...)},
		Telegram: TelegramConfig{BotToken: r.telegramToken, ChatID: r.telegramChatID, APIURL: r.telegramAPIURL},
		Agent:    AgentConfig{Token: r.agentToken},
	}, nil
}

func validateMuted(names []string) []error {
	const limit = 100
	if len(names) > limit {
		return []error{fmt.Errorf("alerts.mute_containers: must have at most %d names", limit)}
	}
	var errs []error
	seen := map[string]bool{}
	for i, name := range names {
		if !metric.ValidContainerName(name) {
			errs = append(errs, fmt.Errorf("alerts.mute_containers[%d]: must be a container name", i))
		} else if seen[name] {
			errs = append(errs, fmt.Errorf("alerts.mute_containers[%d]: is already in the list", i))
		}
		seen[name] = true
	}
	return errs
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
			Name: f.Name, Host: f.Host, Metric: f.Metric, Label: f.Label, When: alert.Above,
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
	if r.telegramAPIURL != DefaultTelegramAPIURL && !setting.IsLoopbackURL(r.telegramAPIURL) {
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

// validateIngest는 이 서버의 이름을 알아야 하는 검사(목록에 자기 이름이 있는지,
// 규칙의 host가 있는 이름인지)를 하지 않는다. 그것은 ValidateHosts가 한다.
func (r *rawConfig) validateIngest() []error {
	c := r.ingest
	var errs []error
	if (c.TLSCert == "") != (c.TLSKey == "") {
		errs = append(errs, fmt.Errorf("ingest.tls_cert (%s), ingest.tls_key (%s): must be set together", envIngestTLSCert, envIngestTLSKey))
	}
	if c.Listen == "" {
		if len(c.Hosts) > 0 {
			errs = append(errs, fmt.Errorf("ingest.hosts: needs ingest.listen (%s)", envIngestListen))
		}
		return errs
	}

	addr, err := netip.ParseAddrPort(c.Listen)
	switch {
	case err != nil:
		errs = append(errs, fmt.Errorf("ingest.listen (%s): must be in IP:port form", envIngestListen))
	case !addr.Addr().Unmap().IsLoopback() && c.TLSCert == "":
		errs = append(errs, fmt.Errorf("ingest.listen (%s): needs ingest.tls_cert and ingest.tls_key unless it is a loopback address", envIngestListen))
	}
	if _, port, splitErr := net.SplitHostPort(r.listen); err == nil && splitErr == nil && addr.Port() != 0 && port == strconv.Itoa(int(addr.Port())) {
		errs = append(errs, fmt.Errorf("ingest.listen (%s): must not use the port of server.listen", envIngestListen))
	}

	if len(c.Hosts) == 0 || len(c.Hosts) > hosts.MaxNames {
		errs = append(errs, fmt.Errorf("ingest.hosts: must have 1 to %d names", hosts.MaxNames))
	}
	seen := map[string]bool{}
	for i, name := range c.Hosts {
		if err := setting.ValidateHostName(name); err != nil {
			errs = append(errs, fmt.Errorf("ingest.hosts[%d]: %w", i, err))
		} else if seen[name] {
			errs = append(errs, fmt.Errorf("ingest.hosts[%d]: is already in the list", i))
		}
		seen[name] = true
	}

	if err := setting.ValidateAgentToken(r.agentToken); err != nil {
		errs = append(errs, fmt.Errorf("agent.token (%s): %w", setting.EnvAgentToken, err))
	}
	return errs
}

// ValidateHosts는 이 서버의 이름이 정해진 뒤에 할 수 있는 검사다.
func (c Config) ValidateHosts(local string) error {
	var errs []error
	if i := slices.Index(c.Ingest.Hosts, local); i >= 0 {
		errs = append(errs, fmt.Errorf("ingest.hosts[%d]: must not be the name of this server", i))
	}
	for i, rule := range c.Alerts.Rules {
		if rule.Host != "" && rule.Host != local && !slices.Contains(c.Ingest.Hosts, rule.Host) {
			errs = append(errs, fmt.Errorf("alerts.rules[%d].host: must be this server or one of ingest.hosts", i))
		}
	}
	return errors.Join(errs...)
}

// validateServer는 비밀번호가 평문으로 네트워크에 나가거나, 비밀번호 없이 외부에서
// 볼 수 있는 설정을 막는다.
func (r *rawConfig) validateServer() []error {
	var errs []error
	external, err := parseListen(r.listen)
	if err != nil {
		errs = append(errs, fmt.Errorf("server.listen (%s): %w", envListen, err))
	}
	if external && r.tlsCert == "" && r.tlsKey == "" {
		errs = append(errs, fmt.Errorf("server.listen (%s): needs server.tls_cert (%s) and server.tls_key (%s) unless it is a loopback address", envListen, envTLSCert, envTLSKey))
	}
	if external && len(r.allowedHosts) == 0 {
		errs = append(errs, fmt.Errorf("server.listen (%s): needs server.allowed_hosts unless it is a loopback address", envListen))
	}
	if (external || len(r.allowedHosts) > 0) && !r.password.IsSet() {
		errs = append(errs, fmt.Errorf("server.password (%s): is required when the dashboard can be reached from other computers", envWebPassword))
	}
	if (r.tlsCert == "") != (r.tlsKey == "") {
		errs = append(errs, fmt.Errorf("server.tls_cert (%s), server.tls_key (%s): must be set together", envTLSCert, envTLSKey))
	}
	if r.password.IsSet() {
		if !regexp.MustCompile(`^[!-~]{16,128}$`).MatchString(r.password.Reveal()) {
			errs = append(errs, fmt.Errorf("server.password (%s): must be 16 to 128 ASCII characters without spaces (for example from: openssl rand -hex 16)", envWebPassword))
		}
		// 에이전트를 설치한 서버는 모두 토큰을 갖고 있다.
		if r.password.Reveal() == r.agentToken.Reveal() {
			errs = append(errs, fmt.Errorf("server.password (%s): must not be the same as %s", envWebPassword, setting.EnvAgentToken))
		}
	}
	return append(errs, validateAllowedHosts(r.allowedHosts)...)
}

func validateAllowedHosts(names []string) []error {
	if len(names) > maxAllowedHosts {
		return []error{fmt.Errorf("server.allowed_hosts: must have at most %d names", maxAllowedHosts)}
	}
	const label = `[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?`
	domain := regexp.MustCompile(`^` + label + `(\.` + label + `)*$`)
	var errs []error
	seen := map[string]bool{}
	for i, name := range names {
		key := strings.ToLower(name)
		addr, err := netip.ParseAddr(name)
		if err == nil {
			key = addr.Unmap().String() // IPv6은 같은 주소를 여러 방법으로 적을 수 있다
		}
		if isIP := err == nil && addr.Zone() == ""; !isIP && (len(name) > 253 || !domain.MatchString(name)) {
			errs = append(errs, fmt.Errorf("server.allowed_hosts[%d]: must be a domain name or an IP address, without http://, a port or *", i))
		} else if seen[key] {
			errs = append(errs, fmt.Errorf("server.allowed_hosts[%d]: is already in the list", i))
		}
		seen[key] = true
	}
	return errs
}

// parseListen은 다른 컴퓨터에서 닿을 수 있는 주소인지 알려준다. 이름은 다른 곳으로
// 해석될 수 있어 localhost만 받는다.
func parseListen(listen string) (external bool, err error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return false, errors.New("must be in IP:port form")
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return false, errors.New("port must be a number between 0 and 65535")
	}
	if host == "localhost" {
		return false, nil
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false, errors.New("must be in IP:port form, or localhost:port")
	}
	return !addr.Unmap().IsLoopback(), nil
}
