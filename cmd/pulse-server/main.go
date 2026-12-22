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

	"github.com/KiHwanY/pulse/internal/config"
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

func serve(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	static, err := assets.Static()
	if err != nil {
		return err
	}
	handler, err := web.NewHandler(web.Deps{
		Logger:   logger,
		Static:   static,
		Location: cfg.Display.Location,
		Now:      time.Now,
	})
	if err != nil {
		return err
	}

	srv := web.NewServer(cfg.Server.Listen, handler)
	srv.ErrorLog = slog.NewLogLogger(logger.Handler(), slog.LevelWarn)

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", srv.Addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", srv.Addr, err)
	}
	logger.Info("server started", slog.String("addr", ln.Addr().String()), slog.String("version", version()))
	return web.Serve(ctx, srv, ln, cfg.Server.ShutdownTimeout, logger)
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
