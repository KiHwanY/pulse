// Package docker는 Docker 소켓에서 컨테이너의 상태와 지표를 읽는다. 읽기만
// 하며, 컨테이너를 조작하는 요청은 보낼 수 없게 되어 있다.
package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	maxParallel  = 4
	maxListBody  = 4 << 20
	maxStatsBody = 256 << 10

	// one-shot은 1.41부터 있다. 1.57보다 새 버전의 응답은 확인하지 못했다.
	minAPIMinor = 41
	maxAPIMinor = 57
)

// 수집이 실패한 이유다.
const (
	reasonNotFound    = "not_found"
	reasonPermission  = "permission"
	reasonRefused     = "refused"
	reasonTimeout     = "timeout"
	reasonUnsupported = "unsupported"
	reasonError       = "error"
)

var (
	errUnsupported = errors.New("docker api version is not supported")
	errGone        = errors.New("container is gone")
	errForbidden   = errors.New("request is not allowed")
)

// client는 소켓 하나에 정해진 GET 요청만 보낸다. 소켓에 접근할 수 있으면 사실상
// root이므로 http.Client를 밖으로 내보내지 않는다.
type client struct {
	http *http.Client
}

func newClient(socket string) *client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
		MaxConnsPerHost:     maxParallel,
		MaxIdleConnsPerHost: maxParallel,
		IdleConnTimeout:     2 * time.Minute, // 가장 긴 수집 주기보다 길다
		DisableCompression:  true,
	}
	return &client{http: &http.Client{
		Transport:     newReadOnly(transport),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (c *client) close() { c.http.CloseIdleConnections() }

// readOnly는 허용한 요청이 아니면 소켓에 연결하기 전에 거부한다. 아래의 get이
// GET만 만들지만, 코드가 바뀌어도 조작 요청이 나가지 않게 한 번 더 확인한다.
type readOnly struct {
	next    http.RoundTripper
	allowed *regexp.Regexp
}

func newReadOnly(next http.RoundTripper) *readOnly {
	return &readOnly{next, regexp.MustCompile(
		`^(/version|/v1\.\d{2}/containers/json\?all=1|/v1\.\d{2}/containers/[0-9a-f]{64}/stats\?stream=false&one-shot=1)$`)}
}

func (t *readOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet || r.Body != nil && r.Body != http.NoBody || !t.allowed.MatchString(r.URL.RequestURI()) {
		if r.Body != nil {
			_ = r.Body.Close() // 보내지 않을 본문이다
		}
		return nil, errForbidden
	}
	return t.next.RoundTrip(r)
}

func (t *readOnly) CloseIdleConnections() {
	if c, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// get은 요청을 만드는 유일한 함수다.
func (c *client) get(ctx context.Context, path string, limit int64, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("send request: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if closeErr := res.Body.Close(); err == nil {
		err = closeErr
	}
	switch {
	case err != nil:
		return fmt.Errorf("read response: %w", err)
	case res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusConflict:
		return errGone
	case res.StatusCode != http.StatusOK:
		return fmt.Errorf("unexpected status %d", res.StatusCode)
	case int64(len(data)) > limit:
		return errors.New("response is too large")
	}
	if err := json.Unmarshal(data, out); err != nil {
		return errors.New("response is not valid json") // 원래 에러에는 받은 내용이 들어갈 수 있다
	}
	return nil
}

// version은 요청에 쓸 API 버전을 정한다. 버전을 고정하면 Docker가 최소 버전을
// 올릴 때 깨진다.
func (c *client) version(ctx context.Context) (string, error) {
	var v struct{ APIVersion, MinAPIVersion string }
	if err := c.get(ctx, "/version", maxStatsBody, &v); err != nil {
		return "", err
	}
	return negotiate(v.APIVersion, v.MinAPIVersion)
}

func negotiate(newest, oldest string) (string, error) {
	major, minor, ok := parseVersion(newest)
	if !ok {
		return "", errUnsupported
	}
	if major > 1 || minor > maxAPIMinor {
		major, minor = 1, maxAPIMinor
	}
	if major < 1 || minor < minAPIMinor {
		return "", errUnsupported
	}
	if oldest != "" {
		if a, b, ok := parseVersion(oldest); !ok || a > major || a == major && b > minor {
			return "", errUnsupported
		}
	}
	return fmt.Sprintf("%d.%d", major, minor), nil
}

func parseVersion(text string) (major, minor int, ok bool) {
	a, b, found := strings.Cut(text, ".")
	major, errA := strconv.Atoi(a)
	minor, errB := strconv.Atoi(b)
	return major, minor, found && errA == nil && errB == nil && major >= 0 && minor >= 0
}

func (c *client) list(ctx context.Context, version string) ([]summary, error) {
	var out []summary
	if err := c.get(ctx, "/v"+version+"/containers/json?all=1", maxListBody, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *client) stats(ctx context.Context, version, id string) (stats, error) {
	var out stats
	err := c.get(ctx, "/v"+version+"/containers/"+id+"/stats?stream=false&one-shot=1", maxStatsBody, &out)
	return out, err
}

// reasonOf는 에러를 화면에 적을 원인으로 바꾼다. 에러 원문에는 소켓 경로가 있어
// 로그에도 남기지 않는다.
func reasonOf(err error) string {
	var timeout net.Error
	switch {
	case errors.Is(err, errUnsupported):
		return reasonUnsupported
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return reasonTimeout
	case errors.Is(err, fs.ErrNotExist):
		return reasonNotFound
	case errors.Is(err, fs.ErrPermission):
		return reasonPermission
	case errors.Is(err, syscall.ECONNREFUSED):
		return reasonRefused
	default:
		return reasonError
	}
}
