package setting

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

const testToken = "test-secret-123"

func TestSecretIsMaskedOnEveryOutputPath(t *testing.T) {
	type telegram struct{ BotToken Secret }
	cfg := struct{ Telegram telegram }{telegram{BotToken: NewSecret(testToken)}}

	outputs := map[string]string{}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%d", "%x"} {
		outputs["secret "+verb] = fmt.Sprintf(verb, cfg.Telegram.BotToken)
		outputs["config "+verb] = fmt.Sprintf(verb, cfg)
	}
	for name, newHandler := range map[string]func(*bytes.Buffer) slog.Handler{
		"slog text": func(b *bytes.Buffer) slog.Handler { return slog.NewTextHandler(b, nil) },
		"slog json": func(b *bytes.Buffer) slog.Handler { return slog.NewJSONHandler(b, nil) },
	} {
		var buf bytes.Buffer
		slog.New(newHandler(&buf)).Info("test", slog.Any("secret", cfg.Telegram.BotToken), slog.Any("config", cfg))
		outputs[name] = buf.String()
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	outputs["json"] = string(encoded)

	hexToken := fmt.Sprintf("%x", testToken)
	for name, out := range outputs {
		if strings.Contains(out, testToken) || strings.Contains(out, hexToken) {
			t.Errorf("%s leaks the token: %s", name, out)
		}
		if !strings.Contains(out, redactedText) {
			t.Errorf("%s = %q, want it to contain %q", name, out, redactedText)
		}
	}
}

func TestSecretInUnexportedFieldDoesNotLeak(t *testing.T) {
	wrapper := struct{ hidden Secret }{NewSecret(testToken)}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		if out := fmt.Sprintf(verb, wrapper); strings.Contains(out, testToken) {
			t.Errorf("%s leaks the token: %s", verb, out)
		}
	}
}

func TestSecretValue(t *testing.T) {
	tests := []struct {
		name, value, wantText string
		wantSet               bool
	}{
		{"set", testToken, redactedText, true},
		{"empty", "", unsetText, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewSecret(tt.value)
			if s.Reveal() != tt.value || s.IsSet() != tt.wantSet || s.String() != tt.wantText {
				t.Errorf("got Reveal=%q IsSet=%v String=%q", s.Reveal(), s.IsSet(), s.String())
			}
		})
	}
}
