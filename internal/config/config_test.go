package config

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KiHwanY/pulse/internal/alert"
	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/setting"
)

const testToken = "test-secret-123"

func envFrom(values map[string]string) setting.LookupEnv {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pulse.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

const fullYAML = `
server:
  listen: 127.0.0.1:9000
  shutdown_timeout: 20s
log:
  level: warn
  format: json
display:
  timezone: UTC
`

func TestLoadPrecedence(t *testing.T) {
	type want struct {
		listen   string
		timeout  time.Duration
		level    string
		format   string
		timezone string
	}
	defaults := want{"127.0.0.1:8080", 10 * time.Second, "info", "text", "Asia/Seoul"}
	fromYAML := want{"127.0.0.1:9000", 20 * time.Second, "warn", "json", "UTC"}

	tests := []struct {
		name string
		yaml *string
		env  map[string]string
		want want
	}{
		{"defaults", nil, nil, defaults},
		{"empty file", ptr(""), nil, defaults},
		{"comments only", ptr("# nothing\n"), nil, defaults},
		{"empty section", ptr("server:\n"), nil, defaults},
		{"yaml overrides defaults", ptr(fullYAML), nil, fromYAML},
		{"env overrides yaml", ptr(fullYAML), map[string]string{
			envListen: "[::1]:7000", envShutdownTimeout: "1s", setting.EnvLogLevel: "debug",
			setting.EnvLogFormat: "text", envTimezone: "America/New_York",
		}, want{"[::1]:7000", time.Second, "debug", "text", "America/New_York"}},
		{"empty env is ignored", ptr(fullYAML), map[string]string{
			envListen: "", envShutdownTimeout: "", setting.EnvLogLevel: "", setting.EnvLogFormat: "", envTimezone: "",
		}, fromYAML},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := ""
			if tt.yaml != nil {
				path = writeConfig(t, *tt.yaml)
			}
			cfg, err := Load(path, envFrom(tt.env))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			got := want{cfg.Server.Listen, cfg.Server.ShutdownTimeout, cfg.Log.Level, cfg.Log.Format, cfg.Display.Timezone}
			if got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
			if cfg.Display.Location == nil || cfg.Display.Location.String() != tt.want.timezone {
				t.Errorf("Location = %v, want %s", cfg.Display.Location, tt.want.timezone)
			}
		})
	}
}

func ptr(s string) *string { return &s }

func TestLoadCollectorAndStorage(t *testing.T) {
	yaml := "collector:\n  interval: 1m\n  host: from-yaml\nstorage:\n  path: a.db\n  retention: 24h\n  rollup_retention: 24h\n"
	tests := []struct {
		name string
		yaml string
		env  map[string]string
		coll CollectorConfig
		stor StorageConfig
	}{
		{"defaults", "", nil, CollectorConfig{10 * time.Second, ""}, StorageConfig{"data/pulse.db", 168 * time.Hour, 2160 * time.Hour}},
		{"yaml", yaml, nil, CollectorConfig{time.Minute, "from-yaml"}, StorageConfig{"a.db", 24 * time.Hour, 24 * time.Hour}},
		{"env", yaml, map[string]string{
			setting.EnvCollectInterval: "5s", setting.EnvHostName: "web-1", envStoragePath: "b.db", envStorageRetention: "336h",
			envRollupRetention: "8784h",
		}, CollectorConfig{5 * time.Second, "web-1"}, StorageConfig{"b.db", 336 * time.Hour, 8784 * time.Hour}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Load(writeConfig(t, tt.yaml), envFrom(tt.env))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Collector != tt.coll || cfg.Storage != tt.stor {
				t.Errorf("got %+v %+v, want %+v %+v", cfg.Collector, cfg.Storage, tt.coll, tt.stor)
			}
		})
	}
}

func TestLoadSecretsFromEnv(t *testing.T) {
	cfg, err := Load("", envFrom(map[string]string{envTelegramBotToken: "bot", setting.EnvAgentToken: "agent"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Telegram.BotToken.Reveal() != "bot" || cfg.Agent.Token.Reveal() != "agent" {
		t.Error("tokens were not read from the environment")
	}
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		name, env, value, wantKey string
	}{
		{"listen all interfaces", envListen, "0.0.0.0:8080", "server.listen"},
		{"listen all ipv6", envListen, "[::]:8080", "server.listen"},
		{"listen private address", envListen, "192.168.0.10:8080", "server.listen"},
		{"listen empty host", envListen, ":8080", "server.listen"},
		{"listen hostname", envListen, "example.com:8080", "server.listen"},
		{"listen without port", envListen, "127.0.0.1", "server.listen"},
		{"listen bad port", envListen, "127.0.0.1:70000", "server.listen"},
		{"timeout too short", envShutdownTimeout, "999ms", "server.shutdown_timeout"},
		{"timeout too long", envShutdownTimeout, "61s", "server.shutdown_timeout"},
		{"timeout without unit", envShutdownTimeout, "10", "server.shutdown_timeout"},
		{"log level", setting.EnvLogLevel, "verbose", "log.level"},
		{"log format", setting.EnvLogFormat, "xml", "log.format"},
		{"timezone", envTimezone, "Asia/Nowhere", "display.timezone"},
		{"local timezone", envTimezone, "Local", "display.timezone"},
		{"interval too short", setting.EnvCollectInterval, "4s", "collector.interval"},
		{"interval too long", setting.EnvCollectInterval, "2m", "collector.interval"},
		{"interval not a divisor", setting.EnvCollectInterval, "7s", "collector.interval"},
		{"interval fraction", setting.EnvCollectInterval, "7500ms", "collector.interval"},
		{"host with space", setting.EnvHostName, "web 1", "collector.host"},
		{"host too long", setting.EnvHostName, strings.Repeat("a", 65), "collector.host"},
		{"storage folder", envStoragePath, "data/", "storage.path"},
		{"storage nul", envStoragePath, "a\x00b", "storage.path"},
		{"retention too short", envStorageRetention, "23h", "storage.retention"},
		{"retention too long", envStorageRetention, "337h", "storage.retention"},
		{"rollup shorter than raw", envRollupRetention, "167h", "storage.rollup_retention"},
		{"rollup too long", envRollupRetention, "8785h", "storage.rollup_retention"},
		{"rollup fraction", envRollupRetention, "2160h30m", "storage.rollup_retention"},
		{"rollup garbage", envRollupRetention, "90d", "storage.rollup_retention"},
		{"retention fraction", envStorageRetention, "24h30m", "storage.retention"},
		{"bot token with slash", envTelegramBotToken, "1:a/b", "telegram.bot_token"},
		{"chat id zero", envTelegramChatID, "0", "telegram.chat_id"},
		{"chat id text", envTelegramChatID, "team", "telegram.chat_id"},
		{"chat id empty name", envTelegramChatID, "@", "telegram.chat_id"},
		{"chat id too large", envTelegramChatID, "9223372036854775808", "telegram.chat_id"},
		{"api url elsewhere", envTelegramAPIURL, "https://example.com", "telegram.api_url"},
		{"api url hostname", envTelegramAPIURL, "http://localhost:1", "telegram.api_url"},
		{"api url private address", envTelegramAPIURL, "http://192.168.0.1:1", "telegram.api_url"},
		{"api url with path", envTelegramAPIURL, "http://127.0.0.1:1/", "telegram.api_url"},
		{"api url with user", envTelegramAPIURL, "http://a@127.0.0.1:1", "telegram.api_url"},
		{"api url without port", envTelegramAPIURL, "http://127.0.0.1", "telegram.api_url"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load("", envFrom(map[string]string{tt.env: tt.value}))
			if err == nil {
				t.Fatal("Load succeeded, want an error")
			}
			if !strings.Contains(err.Error(), tt.wantKey) {
				t.Errorf("error %q does not name %s", err, tt.wantKey)
			}
		})
	}
}

func TestLoadReportsAllErrorsWithoutValues(t *testing.T) {
	_, err := Load("", envFrom(map[string]string{
		envListen: testToken, envShutdownTimeout: testToken, setting.EnvLogLevel: testToken,
		setting.EnvLogFormat: testToken, envTimezone: testToken,
	}))
	if err == nil {
		t.Fatal("Load succeeded, want an error")
	}
	for _, key := range []string{"server.listen", "server.shutdown_timeout", "log.level", "log.format", "display.timezone"} {
		if !strings.Contains(err.Error(), key) {
			t.Errorf("error does not mention %s: %v", key, err)
		}
	}
	if strings.Contains(err.Error(), testToken) {
		t.Errorf("error contains the invalid value: %v", err)
	}
}

func TestLoadRejectsBadYAMLWithoutLeakingValues(t *testing.T) {
	tests := []struct {
		name, yaml, wantText string
	}{
		{"typo", "server:\n  lisen: x\n", `line 2: unknown key "lisen"`},
		{"token in yaml", "telegram:\n  bot_token: " + testToken + "\n", `unknown key "telegram"`},
		{"scalar section", "server: " + testToken + "\n", "line 1"},
		{"scalar document", testToken + "\n", "line 1"},
		{"list value", "server:\n  listen: [" + testToken + "]\n", "line 2"},
		{"syntax", "a: b: " + testToken + "\n", "invalid yaml syntax"},
		{"unknown anchor", "server: *" + testToken + "\n", "invalid yaml syntax"},
		{"duplicate key", "server:\nserver:\n", "line 2"},
		{"two documents", "server:\n---\nlog:\n", "exactly one"},
		{"empty listen", "server:\n  listen: \"\"\n", "server.listen"},
		{"empty storage path", "storage:\n  path: \"\"\n", "storage.path"},
		{"empty timezone", "display:\n  timezone: \"\"\n", "display.timezone"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tt.yaml), envFrom(nil))
			if err == nil {
				t.Fatal("Load succeeded, want an error")
			}
			if !strings.Contains(err.Error(), tt.wantText) {
				t.Errorf("error %q does not contain %q", err, tt.wantText)
			}
			if strings.Contains(err.Error(), testToken) {
				t.Errorf("error leaks a file value: %v", err)
			}
		})
	}
}

func TestLoadRules(t *testing.T) {
	full := `alerts:
  rules:
    - {name: a, metric: disk.used_percent, host: db-1, label: /data, when: below, threshold: 5.5, for: 1m, cooldown: 2h}
    - {name: b, metric: net.rx_bytes_per_second, threshold: 1e6}
`
	for yaml, want := range map[string][]alert.Rule{
		"":                       alert.DefaultRules(),
		"alerts:\n":              alert.DefaultRules(),
		"alerts:\n  rules:\n":    alert.DefaultRules(),
		"alerts:\n  rules: []\n": {},
		full: {
			{Name: "a", Host: "db-1", Metric: collector.MetricDiskPercent, Label: "/data", When: alert.Below, Threshold: 5.5, For: time.Minute, Cooldown: 2 * time.Hour},
			{Name: "b", Metric: collector.MetricNetReceive, When: alert.Above, Threshold: 1e6, For: alert.DefaultFor, Cooldown: alert.DefaultCooldown},
		},
	} {
		cfg, err := Load(writeConfig(t, yaml), envFrom(nil))
		if err != nil || !slices.Equal(cfg.Alerts.Rules, want) {
			t.Errorf("%q: rules = %+v, %v", yaml, cfg.Alerts.Rules, err)
		}
	}
}

func TestLoadRejectsInvalidRules(t *testing.T) {
	valid := "{name: ok, metric: cpu.usage_percent, threshold: 90}"
	tests := []struct {
		name, rule, wantText string
	}{
		{"no threshold", "{name: a, metric: cpu.usage_percent}", "alerts.rules[1].threshold"},
		{"threshold text", "{name: a, metric: cpu.usage_percent, threshold: " + testToken + "}", "alerts.rules[1].threshold"},
		{"threshold list", "{name: a, metric: cpu.usage_percent, threshold: [" + testToken + "]}", "line 4"},
		{"no name", "{metric: cpu.usage_percent, threshold: 90}", "alerts.rules[1].name"},
		{"same name", valid, "alerts.rules[1].name"},
		{"metric", "{name: a, metric: " + testToken + ", threshold: 90}", "alerts.rules[1].metric"},
		{"label", "{name: a, metric: cpu.usage_percent, label: " + testToken + ", threshold: 90}", "alerts.rules[1].label"},
		{"when", "{name: a, metric: cpu.usage_percent, when: " + testToken + ", threshold: 90}", "alerts.rules[1].when"},
		{"for", "{name: a, metric: cpu.usage_percent, for: " + testToken + ", threshold: 90}", "alerts.rules[1].for"},
		{"for below interval", "{name: a, metric: cpu.usage_percent, for: 9s, threshold: 90}", "alerts.rules[1].for"},
		{"cooldown", "{name: a, metric: cpu.usage_percent, cooldown: 1s, threshold: 90}", "alerts.rules[1].cooldown"},
		{"unknown key", "{name: a, metric: cpu.usage_percent, limit: 1, threshold: 90}", `unknown key "limit"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, "alerts:\n  rules:\n    - "+valid+"\n    - "+tt.rule+"\n"), envFrom(nil))
			if err == nil || !strings.Contains(err.Error(), tt.wantText) {
				t.Errorf("error %v does not contain %q", err, tt.wantText)
			}
			if err != nil && strings.Contains(err.Error(), testToken) {
				t.Errorf("error leaks a file value: %v", err)
			}
		})
	}

	many := "alerts:\n  rules:\n"
	for i := range alert.MaxRules + 1 {
		many += fmt.Sprintf("    - {name: r%d, metric: cpu.usage_percent, threshold: 90}\n", i)
	}
	if _, err := Load(writeConfig(t, many), envFrom(nil)); err == nil || !strings.Contains(err.Error(), "alerts.rules: ") {
		t.Errorf("21 rules: %v", err)
	}
}

func TestLoadIngest(t *testing.T) {
	const token = "test-secret-agent-token-0123456789ab"
	names := func(n int) string {
		var list []string
		for i := range n {
			list = append(list, fmt.Sprintf("h%d", i))
		}
		return "[" + strings.Join(list, ", ") + "]"
	}
	tests := []struct {
		name, yaml string
		env        map[string]string // PULSE_AGENT_TOKEN은 따로 적지 않으면 token이다
		wantText   string            // 비어 있으면 성공
	}{
		{"off ignores a short token", "", map[string]string{setting.EnvAgentToken: "short"}, ""},
		{"loopback", "listen: 127.0.0.1:8081, hosts: [web-1]", nil, ""},
		{"ipv6 loopback", "listen: '[::1]:8081', hosts: [web-1]", nil, ""},
		{"most hosts", "listen: 127.0.0.1:8081, hosts: " + names(15), nil, ""},
		{"public with certificate", "listen: 0.0.0.0:8081, hosts: [web-1], tls_cert: SECRET-a, tls_key: SECRET-b", nil, ""},
		{"address from env", "hosts: [web-1]", map[string]string{envIngestListen: "127.0.0.1:8081"}, ""},
		{"free ports", "listen: 127.0.0.1:0, hosts: [web-1]", map[string]string{envListen: "127.0.0.1:0"}, ""},

		{"public without certificate", "listen: 0.0.0.0:8081, hosts: [web-1]", nil, "ingest.listen"},
		{"mapped public address", "listen: '[::ffff:192.0.2.1]:8081', hosts: [web-1]", nil, "ingest.listen"},
		{"host name", "listen: SECRET.example:8081, hosts: [web-1]", nil, "ingest.listen"},
		{"no address", "listen: ':8081', hosts: [web-1]", nil, "ingest.listen"},
		{"port of the dashboard", "listen: 127.0.0.1:8080, hosts: [web-1]", nil, "ingest.listen"},
		{"certificate only", "listen: 127.0.0.1:8081, hosts: [web-1], tls_cert: SECRET", nil, "ingest.tls_cert"},
		{"key only from env", "listen: 127.0.0.1:8081, hosts: [web-1]", map[string]string{envIngestTLSKey: "SECRET"}, "ingest.tls_key"},
		{"no hosts", "listen: 127.0.0.1:8081", nil, "ingest.hosts"},
		{"too many hosts", "listen: 127.0.0.1:8081, hosts: " + names(16), nil, "ingest.hosts"},
		{"bad host", "listen: 127.0.0.1:8081, hosts: [web-1, SECRET/x]", nil, "ingest.hosts[1]"},
		{"same host twice", "listen: 127.0.0.1:8081, hosts: [SECRET, SECRET]", nil, "ingest.hosts[1]"},
		{"hosts without address", "hosts: [SECRET]", nil, "ingest.hosts"},
		{"no token", "listen: 127.0.0.1:8081, hosts: [web-1]", map[string]string{setting.EnvAgentToken: ""}, setting.EnvAgentToken},
		{"short token", "listen: 127.0.0.1:8081, hosts: [web-1]", map[string]string{setting.EnvAgentToken: token[:24] + "SECRET1"}, setting.EnvAgentToken},
		{"unknown key", "tls: SECRET", nil, `unknown key "tls"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := map[string]string{setting.EnvAgentToken: token}
			maps.Copy(env, tt.env)
			_, err := Load(writeConfig(t, "ingest: {"+tt.yaml+"}\n"), envFrom(env))
			if tt.wantText == "" {
				if err != nil {
					t.Error(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantText) || strings.Contains(err.Error(), "SECRET") {
				t.Errorf("error = %v, want it to name %s without the value", err, tt.wantText)
			}
		})
	}
}

func TestLoadServerAccess(t *testing.T) {
	const password, token = "test-secret-web-0123456789", "test-secret-agent-token-0123456789ab"
	const external = "listen: 0.0.0.0:8443, tls_cert: SECRET-a, tls_key: SECRET-b, allowed_hosts: [pulse.example.com]"
	var many []string
	for i := range maxAllowedHosts + 1 {
		many = append(many, fmt.Sprintf("SECRET%d.test", i))
	}
	tests := []struct {
		name, yaml string
		env        map[string]string // PULSE_WEB_PASSWORD는 따로 적지 않으면 password다
		wantTexts  []string          // 비어 있으면 성공
	}{
		{"loopback without password", "", map[string]string{envWebPassword: ""}, nil},
		{"loopback with password", "", nil, nil},
		{"loopback with certificate", "tls_cert: a, tls_key: b", map[string]string{envWebPassword: ""}, nil},
		{"behind a proxy", "allowed_hosts: [pulse.example.com, 192.0.2.1, '2001:db8::1', a-b.c]", nil, nil},
		{"external", external, nil, nil},
		{"external from env", "allowed_hosts: [a.test]", map[string]string{envListen: "[::]:8443", envTLSCert: "a", envTLSKey: "b"}, nil},
		{"shortest password", "", map[string]string{envWebPassword: strings.Repeat("a", 16)}, nil},
		{"longest password", "", map[string]string{envWebPassword: strings.Repeat("~", 128)}, nil},

		{"external without password", external, map[string]string{envWebPassword: ""}, []string{envWebPassword}},
		{"external without certificate", "listen: 0.0.0.0:8443, allowed_hosts: [a.test]", nil, []string{"server.tls_cert"}},
		{"external without names", "listen: 0.0.0.0:8443, tls_cert: a, tls_key: b", nil, []string{"server.allowed_hosts"}},
		{"external with nothing", "listen: 192.0.2.1:8443", map[string]string{envWebPassword: ""}, []string{"server.tls_cert", "server.allowed_hosts", envWebPassword}},
		{"mapped external address", "listen: '[::ffff:192.0.2.1]:8443'", nil, []string{"server.tls_cert"}},
		{"names without password", "allowed_hosts: [SECRET.test]", map[string]string{envWebPassword: ""}, []string{envWebPassword}},
		{"certificate only", "tls_cert: SECRET", nil, []string{"server.tls_cert"}},
		{"key only", "", map[string]string{envTLSKey: "SECRET"}, []string{"server.tls_key"}},
		{"short password", "", map[string]string{envWebPassword: "SECRET-89012345"}, []string{envWebPassword}},
		{"long password", "", map[string]string{envWebPassword: "SECRET" + strings.Repeat("a", 123)}, []string{envWebPassword}},
		{"password with space", "", map[string]string{envWebPassword: "SECRET 0123456789"}, []string{envWebPassword}},
		{"password with line break", "", map[string]string{envWebPassword: "SECRET0123456789\n"}, []string{envWebPassword}},
		{"password not ascii", "", map[string]string{envWebPassword: strings.Repeat("비", 20)}, []string{envWebPassword}},
		{"password is the agent token", "", map[string]string{envWebPassword: token}, []string{envWebPassword, setting.EnvAgentToken}},
		{"wildcard", "allowed_hosts: ['*']", nil, []string{"server.allowed_hosts[0]"}},
		{"name with port", "allowed_hosts: [a.test, 'SECRET.test:80']", nil, []string{"server.allowed_hosts[1]"}},
		{"url", "allowed_hosts: ['http://SECRET.test']", nil, []string{"server.allowed_hosts[0]"}},
		{"empty name", "allowed_hosts: ['']", nil, []string{"server.allowed_hosts[0]"}},
		{"address with zone", "allowed_hosts: ['fe80::1%SECRET']", nil, []string{"server.allowed_hosts[0]"}},
		{"long name", "allowed_hosts: [" + strings.Repeat("a.", 126) + "aa]", nil, []string{"server.allowed_hosts[0]"}},
		{"same name", "allowed_hosts: [secret.test, SECRET.test]", nil, []string{"server.allowed_hosts[1]"}},
		{"same address", "allowed_hosts: ['2001:db8::1', '2001:DB8:0::1']", nil, []string{"server.allowed_hosts[1]"}},
		{"too many names", "allowed_hosts: [" + strings.Join(many, ", ") + "]", nil, []string{"server.allowed_hosts"}},
		{"password in yaml", "password: SECRET", nil, []string{`unknown key "password"`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := map[string]string{envWebPassword: password, setting.EnvAgentToken: token}
			maps.Copy(env, tt.env)
			cfg, err := Load(writeConfig(t, "server: {"+tt.yaml+"}\n"), envFrom(env))
			if len(tt.wantTexts) == 0 {
				if err != nil {
					t.Fatal(err)
				}
				out, err := json.Marshal(cfg)
				if err != nil || env[envWebPassword] != "" && (strings.Contains(string(out), env[envWebPassword]) || cfg.Server.Password.Reveal() != env[envWebPassword]) {
					t.Errorf("config = %s, %v", out, err)
				}
				return
			}
			for _, want := range tt.wantTexts {
				if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), token) {
					t.Errorf("error = %v, want it to name %s without the value", err, want)
				}
			}
		})
	}
}

func TestLoadDocker(t *testing.T) {
	load := func(yaml string, env map[string]string) (Config, error) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "pulse.yaml")
		if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(path, func(key string) (string, bool) { v, ok := env[key]; return v, ok })
	}
	cfg, err := load("log: {level: info}", nil)
	if err != nil || cfg.Docker.Socket != "" || len(cfg.Alerts.MuteContainers) != 0 {
		t.Errorf("default = %+v, %v; want docker off", cfg.Docker, err)
	}
	const yaml = "docker: {socket: /var/run/docker.sock}\nalerts: {mute_containers: [backup-job, web_1]}"
	cfg, err = load(yaml, nil)
	if err != nil || cfg.Docker.Socket != "/var/run/docker.sock" || len(cfg.Alerts.MuteContainers) != 2 || len(cfg.Alerts.Rules) == 0 {
		t.Errorf("config = %+v, %v", cfg, err)
	}
	cfg, err = load(yaml, map[string]string{setting.EnvDockerSocket: "/run/other.sock"})
	if err != nil || cfg.Docker.Socket != "/run/other.sock" {
		t.Errorf("env override = %+v, %v", cfg.Docker, err)
	}

	many := make([]string, 101)
	for i := range many {
		many[i] = fmt.Sprintf("c%d", i)
	}
	for yaml, key := range map[string]string{
		"docker: {socket: 'unix:///hidden'}":                            "docker.socket",
		"docker: {socket: 'tcp://hidden:2375'}":                         "docker.socket",
		"docker: {socket: hidden.sock}":                                 "docker.socket",
		"docker: {socket: /hidden" + strings.Repeat("a", 100) + "}":     "docker.socket",
		"alerts: {mute_containers: [ok, 'hidden name']}":                "alerts.mute_containers[1]",
		"alerts: {mute_containers: [hidden, hidden]}":                   "alerts.mute_containers[1]",
		"alerts: {mute_containers: [" + strings.Join(many, ", ") + "]}": "alerts.mute_containers",
	} {
		if _, err := load(yaml, nil); err == nil || !strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "hidden") {
			t.Errorf("%s: error = %v", yaml, err)
		}
	}
}

func TestValidateHosts(t *testing.T) {
	cfg := Config{
		Ingest: IngestConfig{Hosts: []string{"web-1", "web-2"}},
		Alerts: AlertsConfig{Rules: []alert.Rule{{}, {Host: "main"}, {Host: "web-2"}}},
	}
	if err := cfg.ValidateHosts("main"); err != nil {
		t.Error(err)
	}
	err := cfg.ValidateHosts("web-1") // main은 이제 모르는 이름이다
	if err == nil || !strings.Contains(err.Error(), "ingest.hosts[0]") || !strings.Contains(err.Error(), "alerts.rules[1].host") ||
		strings.Contains(err.Error(), "web-1") || strings.Contains(err.Error(), "main") {
		t.Errorf("error = %v", err)
	}
}

func TestTelegramConfig(t *testing.T) {
	for _, id := range []string{"1001", "-1001234567890", "@my_channel"} {
		cfg, err := Load("", envFrom(map[string]string{envTelegramChatID: id, envTelegramAPIURL: "http://[::1]:18090"}))
		if err != nil || cfg.Telegram.ChatID.Reveal() != id {
			t.Errorf("chat id %s: %v", id, err)
		}
		if missing := cfg.Telegram.Missing(); !slices.Equal(missing, []string{envTelegramBotToken}) {
			t.Errorf("missing = %q", missing)
		}
		if out, err := json.Marshal(cfg); err != nil || strings.Contains(string(out), id) {
			t.Errorf("printed config shows the chat id: %s, %v", out, err)
		}
	}
}

func TestResolvePath(t *testing.T) {
	t.Chdir(t.TempDir())
	env := envFrom(map[string]string{envConfig: "from-env.yaml"})

	check := func(name, flag string, lookup setting.LookupEnv, want string) {
		t.Helper()
		got, err := ResolvePath(flag, lookup)
		if err != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", name, got, err, want)
		}
	}
	check("flag wins", "from-flag.yaml", env, "from-flag.yaml")
	check("env next", "", env, "from-env.yaml")
	check("no default file", "", envFrom(nil), "")

	if err := os.WriteFile(defaultPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	check("default file", "", envFrom(nil), defaultPath)

	if _, err := Load("missing.yaml", envFrom(nil)); err == nil {
		t.Error("Load succeeded for a missing explicit file")
	}
}

func TestExampleFileMatchesDefaults(t *testing.T) {
	fromExample, err := Load(filepath.Join("..", "..", "pulse.example.yaml"), envFrom(nil))
	if err != nil {
		t.Fatalf("load example: %v", err)
	}
	defaults, err := Load("", envFrom(nil))
	if err != nil {
		t.Fatalf("load defaults: %v", err)
	}
	a, errA := json.Marshal(fromExample)
	b, errB := json.Marshal(defaults)
	if errA != nil || errB != nil {
		t.Fatalf("marshal: %v, %v", errA, errB)
	}
	if string(a) != string(b) {
		t.Errorf("example = %s\ndefaults = %s", a, b)
	}
}
