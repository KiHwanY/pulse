package main

import (
	"bytes"
	"context"
	"maps"
	"strings"
	"testing"
	"time"
)

const testToken = "test-secret-agent-token-0123456789ab"

func TestRunExitCodes(t *testing.T) {
	valid := map[string]string{"PULSE_SERVER_URL": "http://127.0.0.1:1", "PULSE_AGENT_TOKEN": testToken, "PULSE_HOST_NAME": "web-1"}
	tests := []struct {
		name     string
		args     []string
		env      map[string]string
		wantCode int
		wantText string
	}{
		{"help", []string{"-h"}, nil, exitOK, "-print-config"},
		{"print config", []string{"-print-config"}, nil, exitOK, "[REDACTED]"},
		{"version despite bad settings", []string{"-version"}, map[string]string{"PULSE_SERVER_URL": ""}, exitOK, "pulse-agent "},
		{"unknown flag", []string{"-nope"}, nil, exitConfig, "nope"},
		{"positional argument", []string{"start"}, nil, exitConfig, "positional"},
		{"no server", nil, map[string]string{"PULSE_SERVER_URL": ""}, exitConfig, "PULSE_SERVER_URL"},
		{"plain http elsewhere", nil, map[string]string{"PULSE_SERVER_URL": "http://192.0.2.1:1"}, exitConfig, "PULSE_SERVER_URL"},
		{"short token", nil, map[string]string{"PULSE_AGENT_TOKEN": testToken[:31]}, exitConfig, "PULSE_AGENT_TOKEN"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := maps.Clone(valid)
			maps.Copy(env, tt.env)
			lookup := func(key string) (string, bool) { value, ok := env[key]; return value, ok }
			var stdout, stderr bytes.Buffer
			code, err := run(t.Context(), tt.args, lookup, &stdout, &stderr)
			text := stdout.String()
			if err != nil {
				text += err.Error()
			}
			if code != tt.wantCode || !strings.Contains(text, tt.wantText) || strings.Contains(text, testToken[:31]) || strings.Contains(text, "192.0.2.1") {
				t.Errorf("exit code %d, output %q", code, text)
			}
		})
	}
}

// 서버가 없어도 계속 실행되고, 신호를 받으면 바로 끝나야 한다.
func TestRunWithoutServer(t *testing.T) {
	env := map[string]string{
		"PULSE_SERVER_URL": "http://127.0.0.1:1", "PULSE_AGENT_TOKEN": testToken, "PULSE_HOST_NAME": "web-1",
		"PULSE_COLLECT_INTERVAL": "5s", "PULSE_LOG_LEVEL": "debug",
	}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second) // 한 번은 보내 본다
	defer cancel()
	var stderr bytes.Buffer
	began := time.Now()
	code, err := run(ctx, nil, func(key string) (string, bool) { value, ok := env[key]; return value, ok }, &bytes.Buffer{}, &stderr)
	if took := time.Since(began); code != exitOK || err != nil || took < 6*time.Second || took > 8*time.Second {
		t.Errorf("exit code %d, %v after %s", code, err, took)
	}
	if logs := stderr.String(); !strings.Contains(logs, "agent stopped") || strings.Contains(logs, testToken) {
		t.Errorf("logs = %s", logs)
	}
}
