package serve

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"sync"
	"time"
)

const certCheckEvery = time.Minute

// Certificate는 파일이 바뀌면 다시 읽는 TLS 인증서다. 인증서를 갱신한 뒤
// 재시작을 잊어도 연결이 끊기지 않는다.
type Certificate struct {
	certPath, keyPath string
	read              func() (time.Time, time.Duration)
	logger            *slog.Logger

	mu      sync.Mutex
	current *tls.Certificate
	version string
	checked time.Duration
}

// LoadCertificate는 인증서와 키를 읽고 짝이 맞는지 확인한다. 에러에는 경로를
// 담지 않는다.
func LoadCertificate(certPath, keyPath string, read func() (time.Time, time.Duration), logger *slog.Logger) (*Certificate, error) {
	c := &Certificate{certPath: certPath, keyPath: keyPath, read: read, logger: logger}
	version, err := c.fileVersion()
	if err != nil {
		return nil, err
	}
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, withoutPath(err)
	}
	c.current, c.version = &pair, version
	_, c.checked = read()

	if info, err := os.Stat(keyPath); err == nil && info.Mode().Perm()&0o077 != 0 {
		logger.Warn("TLS key file is accessible to other users", slog.String("mode", info.Mode().Perm().String()))
	}
	return c, nil
}

func (c *Certificate) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	_, mono := c.read()
	c.mu.Lock()
	defer c.mu.Unlock()
	if mono-c.checked < certCheckEvery {
		return c.current, nil
	}
	c.checked = mono
	version, err := c.fileVersion()
	if err == nil && version == c.version {
		return c.current, nil
	}
	var pair tls.Certificate
	if err == nil {
		pair, err = tls.LoadX509KeyPair(c.certPath, c.keyPath)
	}
	if err != nil {
		c.logger.Warn("reload TLS certificate failed, using the previous one", slog.Any("error", withoutPath(err)))
		return c.current, nil
	}
	c.current, c.version = &pair, version
	c.logger.Info("TLS certificate reloaded")
	return c.current, nil
}

// fileVersion은 두 파일의 수정 시각과 크기다.
func (c *Certificate) fileVersion() (string, error) {
	var version string
	for _, path := range []string{c.certPath, c.keyPath} {
		info, err := os.Stat(path)
		if err != nil {
			return "", withoutPath(err)
		}
		version += fmt.Sprintf("%d/%d ", info.ModTime().UnixNano(), info.Size())
	}
	return version, nil
}

// withoutPath는 파일 에러에서 원인만 남긴다.
func withoutPath(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}
