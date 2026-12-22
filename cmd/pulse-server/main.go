// Command pulse-server는 Pulse 대시보드 서버를 실행한다.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"
	_ "time/tzdata" // 타임존 데이터가 없는 서버에서도 동작하게 한다

	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/config"
	"github.com/KiHwanY/pulse/internal/storage"
	"github.com/KiHwanY/pulse/internal/web"
	assets "github.com/KiHwanY/pulse/web"
)

const (
	exitOK     = 0
	exitError  = 1
	exitConfig = 2
)

// configError는 플래그나 설정이 잘못된 경우다. 종료 코드 2로 구분한다.
type configError struct{ err error }

func (e configError) Error() string { return e.err.Error() }
func (e configError) Unwrap() error { return e.err }

func main() {
	os.Exit(realMain())
}

func realMain() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// 첫 신호 뒤에는 기본 동작을 되살려, 종료 중 신호를 한 번 더 받으면 즉시
	// 끝나게 한다.
	context.AfterFunc(ctx, stop)

	err := run(ctx, os.Args[1:], os.LookupEnv, os.Stdout, os.Stderr)
	if err != nil {
		// stderr에 쓰지 못하면 알릴 방법이 없다. 종료 코드로는 전달된다.
		_, _ = fmt.Fprintln(os.Stderr, "pulse-server:", err)
	}
	return exitCode(err)
}

func exitCode(err error) int {
	var ce configError
	switch {
	case err == nil:
		return exitOK
	case errors.As(err, &ce):
		return exitConfig
	default:
		return exitError
	}
}

func run(ctx context.Context, args []string, lookup config.LookupEnv, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("pulse-server", flag.ContinueOnError)
	flags.SetOutput(io.Discard) // 에러는 main에서 한 번만 출력한다
	configPath := flags.String("config", "", "설정 파일 경로 (기본: PULSE_CONFIG, 없으면 ./pulse.yaml)")
	printConfig := flags.Bool("print-config", false, "비밀값을 가린 최종 설정을 JSON으로 출력하고 종료")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			flags.SetOutput(stdout)
			flags.Usage()
			return nil
		}
		return configError{err}
	}
	if flags.NArg() > 0 {
		return configError{errors.New("unexpected positional arguments")}
	}

	path, err := config.ResolvePath(*configPath, lookup)
	if err != nil {
		return configError{err}
	}
	cfg, err := config.Load(path, lookup)
	if err != nil {
		return configError{fmt.Errorf("invalid configuration:\n%w", err)}
	}

	if *printConfig {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(cfg); err != nil {
			return fmt.Errorf("print config: %w", err)
		}
		return nil
	}

	logger := newLogger(cfg.Log, stderr)
	logger.Debug("configuration loaded", slog.String("path", path), slog.Any("config", cfg))
	return serve(ctx, cfg, logger)
}

// closeTimeout은 저장 마무리와 데이터베이스 닫기를 각각 기다리는 시간이다.
const closeTimeout = 5 * time.Second

// serve는 저장소, 수집, HTTP 서버를 연결해 실행한다. 데이터베이스를 포트보다
// 먼저 열어 같은 데이터베이스로 두 번 실행하는 것을 막는다.
func serve(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	host, err := hostName(cfg.Collector.Host)
	if err != nil {
		return configError{err}
	}
	static, err := assets.Static()
	if err != nil {
		return err
	}

	store, err := storage.OpenBolt(cfg.Storage.Path)
	if err != nil {
		return fmt.Errorf("storage.path: %w", err)
	}
	warnLoosePermissions(cfg.Storage.Path, logger)

	pipeline, err := newPipeline(cfg, host, store, logger)
	if err != nil {
		return errors.Join(err, store.Close())
	}
	handler, err := web.NewHandler(web.Deps{
		Logger:   logger,
		Static:   static,
		Location: cfg.Display.Location,
		Now:      time.Now,
		Store:    store,
		Status:   pipeline.status,
		Host:     host,
		Interval: cfg.Collector.Interval,
		Done:     ctx.Done(),
	})
	if err != nil {
		return errors.Join(err, store.Close())
	}

	srv := web.NewServer(cfg.Server.Listen, handler)
	srv.ErrorLog = slog.NewLogLogger(logger.Handler(), slog.LevelWarn)
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", srv.Addr)
	if err != nil {
		return errors.Join(fmt.Errorf("listen on %s: %w", srv.Addr, err), store.Close())
	}

	stop := pipeline.start(ctx)
	logger.Info("server started", slog.String("addr", ln.Addr().String()), slog.String("version", version()),
		slog.String("host", host), slog.Duration("interval", cfg.Collector.Interval))

	// 신호를 받으면 ctx가 취소되어 수집 정지와 HTTP 정리가 동시에 시작된다.
	err = errors.Join(web.Serve(ctx, srv, ln, cfg.Server.ShutdownTimeout, logger), stop())
	if err != nil {
		return err
	}
	logger.Info("shutdown complete")
	return nil
}

// hostName은 지표에 붙일 호스트 이름을 정한다.
func hostName(configured string) (string, error) {
	if configured != "" {
		return configured, nil
	}
	name, err := os.Hostname()
	if err == nil {
		err = config.ValidateHostName(name)
	}
	if err != nil {
		return "", fmt.Errorf("the system host name cannot be used, set collector.host: %w", err)
	}
	return name, nil
}

func warnLoosePermissions(path string, logger *slog.Logger) {
	info, err := os.Stat(path)
	if err != nil {
		logger.Warn("cannot check database permissions")
		return
	}
	if info.Mode().Perm()&0o077 != 0 {
		logger.Warn("database file is accessible to other users", slog.String("mode", info.Mode().Perm().String()))
	}
}

// pipeline은 수집에서 저장까지의 흐름이다.
type pipeline struct {
	store     storage.Store
	writer    *storage.Writer
	collector *collector.Collector
}

func newPipeline(cfg config.Config, host string, store storage.Store, logger *slog.Logger) (*pipeline, error) {
	started := time.Now()
	read := func() (time.Time, time.Duration) {
		now := time.Now()
		return now.Round(0).UTC(), now.Sub(started)
	}
	writer := storage.NewWriter(store, storage.WriterOptions{Retention: cfg.Storage.Retention, Read: read, Logger: logger})
	c, err := collector.New(collector.Options{
		Host:     host,
		Interval: cfg.Collector.Interval,
		Source:   collector.SystemSource{},
		Sink:     writer,
		Read: func() collector.Reading {
			wall, mono := read()
			return collector.Reading{Wall: wall, Mono: mono}
		},
		Logger: logger,
	})
	if err != nil {
		return nil, err
	}
	return &pipeline{store: store, writer: writer, collector: c}, nil
}

func (p *pipeline) status() web.StatusData {
	latest, _ := p.writer.Latest() // 없으면 시각이 zero다
	return web.StatusData{Collectors: p.collector.Status(), Storage: p.writer.Status(), Latest: latest}
}

// start는 수집과 저장을 시작한다. ctx가 취소되면 수집이 먼저 끝나고, 그 뒤에
// 남은 배치를 저장한다. stop은 저장이 끝나기를 기다려 데이터베이스를 닫는다.
func (p *pipeline) start(ctx context.Context) (stop func() error) {
	collectCtx, stopCollecting := context.WithCancel(ctx)
	writeCtx, stopWriting := context.WithCancel(context.WithoutCancel(ctx))
	collected, written := make(chan error, 1), make(chan error, 1)
	go func() {
		collected <- p.collector.Run(collectCtx)
		stopWriting()
	}()
	go func() { written <- p.writer.Run(writeCtx) }()

	return func() error {
		stopCollecting() // HTTP 서버가 에러로 끝난 경우에는 ctx가 살아 있다
		err := waitFor(written, "save remaining batches")
		if errors.Is(err, errWaitTimeout) {
			// 저장이 멈춰 있으면 Close도 끝나지 않는다. 커밋된 데이터는 안전하다.
			return err
		}
		closed := make(chan error, 1)
		go func() { closed <- p.store.Close() }()
		return errors.Join(<-collected, err, waitFor(closed, "close database"))
	}
}

var errWaitTimeout = errors.New("timed out")

func waitFor(done <-chan error, what string) error {
	timer := time.NewTimer(closeTimeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return fmt.Errorf("%s: %w", what, errWaitTimeout)
	}
}

func newLogger(cfg config.LogConfig, w io.Writer) *slog.Logger {
	opts := &slog.HandlerOptions{Level: cfg.SlogLevel()}
	if cfg.Format == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

func version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	return info.Main.Version
}
