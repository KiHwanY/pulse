package config

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KiHwanY/pulse/internal/alert"
	"github.com/KiHwanY/pulse/internal/collector"
)

func envFrom(values map[string]string) LookupEnv {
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
			envListen: "[::1]:7000", envShutdownTimeout: "1s", envLogLevel: "debug",
			envLogFormat: "text", envTimezone: "America/New_York",
		}, want{"[::1]:7000", time.Second, "debug", "text", "America/New_York"}},
		{"empty env is ignored", ptr(fullYAML), map[string]string{
			envListen: "", envShutdownTimeout: "", envLogLevel: "", envLogFormat: "", envTimezone: "",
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
	yaml := "collector:\n  interval: 1m\n  host: from-yaml\nstorage:\n  path: a.db\n  retention: 24h\n"
	tests := []struct {
		name string
		yaml string
		env  map[string]string
		coll CollectorConfig
		stor StorageConfig
	}{
		{"defaults", "", nil, CollectorConfig{10 * time.Second, ""}, StorageConfig{"data/pulse.db", 168 * time.Hour}},
		{"yaml", yaml, nil, CollectorConfig{time.Minute, "from-yaml"}, StorageConfig{"a.db", 24 * time.Hour}},
		{"env", yaml, map[string]string{
			envCollectInterval: "5s", envHostName: "web-1", envStoragePath: "b.db", envStorageRetention: "336h",
		}, CollectorConfig{5 * time.Second, "web-1"}, StorageConfig{"b.db", 336 * time.Hour}},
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
	cfg, err := Load("", envFrom(map[string]string{envTelegramBotToken: "bot", envAgentToken: "agent"}))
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
		{"log level", envLogLevel, "verbose", "log.level"},
		{"log format", envLogFormat, "xml", "log.format"},
		{"timezone", envTimezone, "Asia/Nowhere", "display.timezone"},
		{"local timezone", envTimezone, "Local", "display.timezone"},
		{"interval too short", envCollectInterval, "4s", "collector.interval"},
		{"interval too long", envCollectInterval, "2m", "collector.interval"},
		{"interval not a divisor", envCollectInterval, "7s", "collector.interval"},
		{"interval fraction", envCollectInterval, "7500ms", "collector.interval"},
		{"host with space", envHostName, "web 1", "collector.host"},
		{"host too long", envHostName, strings.Repeat("a", 65), "collector.host"},
		{"storage folder", envStoragePath, "data/", "storage.path"},
		{"storage nul", envStoragePath, "a\x00b", "storage.path"},
		{"retention too short", envStorageRetention, "23h", "storage.retention"},
		{"retention too long", envStorageRetention, "337h", "storage.retention"},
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
		envListen: testToken, envShutdownTimeout: testToken, envLogLevel: testToken,
		envLogFormat: testToken, envTimezone: testToken,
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
    - {name: a, metric: disk.used_percent, label: /data, when: below, threshold: 5.5, for: 1m, cooldown: 2h}
    - {name: b, metric: net.rx_bytes_per_second, threshold: 1e6}
`
	for yaml, want := range map[string][]alert.Rule{
		"":                       alert.DefaultRules(),
		"alerts:\n":              alert.DefaultRules(),
		"alerts:\n  rules:\n":    alert.DefaultRules(),
		"alerts:\n  rules: []\n": {},
		full: {
			{Name: "a", Metric: collector.MetricDiskPercent, Label: "/data", When: alert.Below, Threshold: 5.5, For: time.Minute, Cooldown: 2 * time.Hour},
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

	check := func(name, flag string, lookup LookupEnv, want string) {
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

func TestSlogLevel(t *testing.T) {
	for level, want := range map[string]slog.Level{
		"debug": slog.LevelDebug, "info": slog.LevelInfo, "warn": slog.LevelWarn, "error": slog.LevelError,
	} {
		if got := (LogConfig{Level: level}).SlogLevel(); got != want {
			t.Errorf("SlogLevel(%s) = %v, want %v", level, got, want)
		}
	}
}
