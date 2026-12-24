// Package agent는 이 컴퓨터의 지표를 수집해 Pulse 서버로 보낸다.
package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/KiHwanY/pulse/internal/setting"
)

const envServerURL = "PULSE_SERVER_URL"

// Config는 검증을 마친 에이전트 설정이다. 모두 환경변수로 받는다.
type Config struct {
	ServerURL string // 끝에 /가 없다
	Token     setting.Secret
	Host      string
	Interval  time.Duration
	Docker    string // 소켓의 경로. 비어 있으면 컨테이너를 수집하지 않는다
	Log       setting.Log
}

// MarshalJSON은 기간을 문자열로 출력한다. 토큰은 Secret이 가린다.
func (c Config) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ServerURL string         `json:"server_url"`
		Token     setting.Secret `json:"token"`
		Host      string         `json:"host"`
		Interval  string         `json:"interval"`
		Docker    string         `json:"docker_socket"`
		Log       setting.Log    `json:"log"`
	}{c.ServerURL, c.Token, c.Host, c.Interval.String(), c.Docker, c.Log})
}

// LoadConfig는 환경변수를 읽고 검증한다. 에러는 모아서 한 번에 반환하고 값은
// 담지 않는다.
func LoadConfig(lookup setting.LookupEnv) (Config, error) {
	get := func(key, fallback string) string {
		if value, ok := lookup(key); ok && value != "" {
			return value
		}
		return fallback
	}
	c := Config{
		ServerURL: get(envServerURL, ""),
		Token:     setting.NewSecret(get(setting.EnvAgentToken, "")),
		Docker:    get(setting.EnvDockerSocket, ""),
		Log:       setting.Log{Level: get(setting.EnvLogLevel, "info"), Format: get(setting.EnvLogFormat, "text")},
	}
	errs := c.Log.Validate()
	if !validServerURL(c.ServerURL) {
		errs = append(errs, fmt.Errorf("%s: must be https://host[:port], or http://127.0.0.1:port for a tunnel", envServerURL))
	}
	if err := setting.ValidateDockerSocket(c.Docker); err != nil {
		errs = append(errs, fmt.Errorf("%s: %w", setting.EnvDockerSocket, err))
	}
	if err := setting.ValidateAgentToken(c.Token); err != nil {
		errs = append(errs, fmt.Errorf("%s: %w", setting.EnvAgentToken, err))
	}
	var err error
	if c.Interval, err = setting.ParseInterval(get(setting.EnvCollectInterval, "10s")); err != nil {
		errs = append(errs, fmt.Errorf("%s: %w", setting.EnvCollectInterval, err))
	}
	if c.Host = get(setting.EnvHostName, ""); c.Host != "" {
		err = setting.ValidateHostName(c.Host)
	} else {
		c.Host, err = setting.HostName("")
	}
	if err != nil {
		errs = append(errs, fmt.Errorf("%s: %w", setting.EnvHostName, err))
	}
	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	return c, nil
}

// validServerURL은 토큰이 평문으로 네트워크에 나가지 않는 주소만 허용한다.
func validServerURL(raw string) bool {
	if setting.IsLoopbackURL(raw) {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || raw != "https://"+u.Host {
		return false // 경로, 쿼리, 사용자 정보가 있으면 다시 만든 주소와 다르다
	}
	if u.Port() == "" {
		return u.Host == u.Hostname() || u.Host == "["+u.Hostname()+"]" // "host:"처럼 포트만 빠진 주소를 거른다
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	return err == nil && port != 0
}
