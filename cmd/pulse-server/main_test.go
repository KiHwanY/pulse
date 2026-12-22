package main

import (
	"bytes"
	"context"
	"net"
	"strings"
	"testing"

	"github.com/KiHwanY/pulse/internal/config"
)

const testToken = "test-secret-123"

func envFrom(values map[string]string) config.LookupEnv {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}

func TestRunExitCodes(t *testing.T) {
	t.Chdir(t.TempDir()) // 개발자의 pulse.yaml이 섞이지 않게 한다

	var lc net.ListenConfig
	busy, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := busy.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})

	tests := []struct {
		name     string
		args     []string
		env      map[string]string
		wantCode int
		wantText string
	}{
		{"help", []string{"-h"}, nil, exitOK, "-print-config"},
		{"print config", []string{"-print-config"}, nil, exitOK, "127.0.0.1:8080"},
		{"unknown flag", []string{"-nope"}, nil, exitConfig, "nope"},
		{"positional argument", []string{"serve"}, nil, exitConfig, "positional"},
		{"missing config file", []string{"-config", "missing.yaml"}, nil, exitConfig, "missing.yaml"},
		{"external address", nil, map[string]string{"PULSE_LISTEN": "0.0.0.0:8080"}, exitConfig, "server.listen"},
		{"port in use", nil, map[string]string{"PULSE_LISTEN": busy.Addr().String()}, exitError, "listen on"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := run(t.Context(), tt.args, envFrom(tt.env), &stdout, &stderr)
			if code := exitCode(err); code != tt.wantCode {
				t.Errorf("exit code = %d, want %d (err: %v)", code, tt.wantCode, err)
			}
			text := stdout.String()
			if err != nil {
				text += err.Error()
			}
			if !strings.Contains(text, tt.wantText) {
				t.Errorf("output %q does not contain %q", text, tt.wantText)
			}
		})
	}
}

// cancelOnStart는 서버가 시작되면 ctx를 취소해 시작과 종료 로그를 모두
// 남기게 하는 버퍼다.
type cancelOnStart struct {
	bytes.Buffer
	cancel context.CancelFunc
}

func (c *cancelOnStart) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("server started")) {
		c.cancel()
	}
	return c.Buffer.Write(p)
}

func TestSecretsNeverAppearInOutput(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, format := range []string{"text", "json"} {
		env := envFrom(map[string]string{
			"PULSE_TELEGRAM_BOT_TOKEN": testToken, "PULSE_AGENT_TOKEN": testToken,
			"PULSE_LOG_LEVEL": "debug", "PULSE_LOG_FORMAT": format, "PULSE_LISTEN": "127.0.0.1:0",
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var stdout bytes.Buffer
		stderr := cancelOnStart{cancel: cancel}
		if err := run(ctx, []string{"-print-config"}, env, &stdout, &stderr); err != nil {
			t.Fatalf("print config: %v", err)
		}

		if err := run(ctx, nil, env, &stdout, &stderr); err != nil {
			t.Fatalf("run: %v", err)
		}
		if !strings.Contains(stderr.String(), "shutdown complete") {
			t.Errorf("format %s: shutdown log is missing: %s", format, stderr.String())
		}

		output := stdout.String() + stderr.String()
		if strings.Contains(output, testToken) {
			t.Errorf("format %s: output leaks the token: %s", format, output)
		}
		if !strings.Contains(stdout.String(), "[REDACTED]") || !strings.Contains(stderr.String(), "[REDACTED]") {
			t.Errorf("format %s: masked token is missing: %s", format, output)
		}
	}
}
