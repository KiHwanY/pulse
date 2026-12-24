package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"

	"go.yaml.in/yaml/v4"
)

// fileConfig는 YAML 파일의 구조다. 토큰과 비밀번호 항목은 일부러 두지 않는다. YAML에
// 적으면 모르는 키로 거부된다.
type fileConfig struct {
	Server struct {
		Listen          *string  `yaml:"listen"`
		ShutdownTimeout *string  `yaml:"shutdown_timeout"`
		AllowedHosts    []string `yaml:"allowed_hosts"`
		TLSCert         *string  `yaml:"tls_cert"`
		TLSKey          *string  `yaml:"tls_key"`
	} `yaml:"server"`
	Log struct {
		Level  *string `yaml:"level"`
		Format *string `yaml:"format"`
	} `yaml:"log"`
	Display struct {
		Timezone *string `yaml:"timezone"`
	} `yaml:"display"`
	Collector struct {
		Interval *string `yaml:"interval"`
		Host     *string `yaml:"host"`
	} `yaml:"collector"`
	Storage struct {
		Path            *string `yaml:"path"`
		Retention       *string `yaml:"retention"`
		RollupRetention *string `yaml:"rollup_retention"`
	} `yaml:"storage"`
	Ingest struct {
		Listen  *string  `yaml:"listen"`
		Hosts   []string `yaml:"hosts"`
		TLSCert *string  `yaml:"tls_cert"`
		TLSKey  *string  `yaml:"tls_key"`
	} `yaml:"ingest"`
	Docker struct {
		Socket *string `yaml:"socket"`
	} `yaml:"docker"`
	Alerts struct {
		Rules          *[]fileRule `yaml:"rules"` // 비우면 nil, []면 빈 목록이다
		MuteContainers []string    `yaml:"mute_containers"`
	} `yaml:"alerts"`
}

// fileRule은 알림 규칙 하나다. 형식 오류를 항목 이름과 함께 알려주려고 값을
// 문자열로 받는다.
type fileRule struct {
	Name      string  `yaml:"name"`
	Host      string  `yaml:"host"`
	Metric    string  `yaml:"metric"`
	Label     string  `yaml:"label"`
	When      *string `yaml:"when"`
	Threshold string  `yaml:"threshold"`
	For       *string `yaml:"for"`
	Cooldown  *string `yaml:"cooldown"`
}

func readFile(path string) (fileConfig, error) {
	data, err := os.ReadFile(path) //nolint:gosec // 운영자가 직접 지정한 설정 파일 경로다
	if err != nil {
		return fileConfig{}, fmt.Errorf("read config file: %w", err)
	}
	file, err := parseFile(data)
	if err != nil {
		return fileConfig{}, fmt.Errorf("parse config file %s: %w", path, err)
	}
	return file, nil
}

func parseFile(data []byte) (fileConfig, error) {
	loader, err := yaml.NewLoader(bytes.NewReader(data), yaml.WithKnownFields())
	if err != nil {
		return fileConfig{}, fmt.Errorf("create yaml loader: %w", err)
	}

	var file fileConfig
	if err := loader.Load(&file); err != nil {
		// 비어 있거나 주석만 있는 파일은 기본값을 쓴다.
		if errors.Is(err, io.EOF) {
			return fileConfig{}, nil
		}
		return fileConfig{}, sanitizeYAMLError(err)
	}
	if err := loader.Load(&fileConfig{}); !errors.Is(err, io.EOF) {
		return fileConfig{}, errors.New("must contain exactly one yaml document")
	}
	return file, nil
}

// sanitizeYAMLError는 YAML 에러에서 위치와 모르는 키 이름만 남긴다. 원래
// 메시지에는 파일에 적힌 값이 들어갈 수 있어 감싸지 않고 새로 만든다.
func sanitizeYAMLError(err error) error {
	unknownField := regexp.MustCompile(`^field (\S+) not found in type `)

	var many *yaml.LoadErrors
	if errors.As(err, &many) {
		errs := make([]error, 0, len(many.Errors))
		for _, e := range many.Errors {
			if m := unknownField.FindStringSubmatch(e.Message); m != nil {
				errs = append(errs, fmt.Errorf("line %d: unknown key %q", e.Mark.Line, m[1]))
				continue
			}
			errs = append(errs, fmt.Errorf("line %d: invalid value or duplicate key", e.Mark.Line))
		}
		return errors.Join(errs...)
	}

	var one *yaml.LoadError
	if errors.As(err, &one) {
		return fmt.Errorf("line %d, column %d: invalid yaml syntax", one.Mark.Line, one.Mark.Column)
	}
	return errors.New("invalid yaml")
}
