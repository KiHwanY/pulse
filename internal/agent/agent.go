package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	mathrand "math/rand/v2"
	"sync"
	"time"

	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/docker"
	"github.com/KiHwanY/pulse/internal/metric"
	"github.com/KiHwanY/pulse/internal/outbound"
	"github.com/KiHwanY/pulse/internal/report"
)

// Run은 ctx가 취소될 때까지 수집하고 보낸다. 서버에 닿지 못해도 끝내지 않는다.
// 취소되면 요청을 끊고, 보내지 못한 값은 버린다.
func Run(ctx context.Context, cfg Config, logger *slog.Logger) error {
	started := time.Now()
	mono := func() time.Duration { return time.Since(started) }
	buf := newBuffer(mono, logger)
	options := collector.Options{
		Host:     cfg.Host,
		Interval: cfg.Interval,
		Source:   collector.SystemSource{},
		Sink:     buf,
		Read:     func() collector.Reading { return collector.Reading{Wall: time.Now().Round(0).UTC(), Mono: mono()} },
		Logger:   logger,
	}
	var containers *docker.Poller // nil이면 수집하지 않는다
	if cfg.Docker != "" {
		var err error
		containers, err = docker.New(docker.Options{Socket: cfg.Docker, Interval: cfg.Interval, Read: options.Read, Logger: logger})
		if err != nil {
			return err
		}
		options.Extra = containers.Take
		logger.Info("docker monitoring is on")
	}
	c, err := collector.New(options)
	if err != nil {
		return err
	}
	probes := func() ([]collector.ProbeStatus, metric.Containers) { return containers.Join(c.Status()) }
	s := newSender(cfg, buf, probes, logger)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() { s.run(ctx) })
	if containers != nil {
		wg.Go(func() { containers.Run(ctx) })
	}
	err = c.Run(ctx)
	cancel() // 수집이 에러로 끝나면 전송도 멈춘다
	return err
}

func newSender(cfg Config, buf *buffer, probes func() ([]collector.ProbeStatus, metric.Containers), logger *slog.Logger) *sender {
	instance := make([]byte, 16)
	_, _ = rand.Read(instance) // 실패를 반환하지 않는다
	return &sender{
		client:   outbound.NewClient(idleTimeout),
		url:      cfg.ServerURL + report.Path(cfg.Host),
		token:    cfg.Token,
		instance: hex.EncodeToString(instance),
		interval: cfg.Interval,
		buffer:   buf,
		probes:   probes,
		now:      time.Now,
		random:   mathrand.Float64, // 재시도를 흩뜨리는 값이라 예측할 수 있어도 된다
		logger:   logger,
	}
}
