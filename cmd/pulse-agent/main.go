// Command pulse-agent는 이 컴퓨터의 지표를 Pulse 서버로 보낸다.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/KiHwanY/pulse/internal/agent"
	"github.com/KiHwanY/pulse/internal/setting"
)

const (
	exitOK     = 0
	exitError  = 1
	exitConfig = 2
)

func main() {
	os.Exit(realMain())
}

func realMain() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop) // 신호를 한 번 더 받으면 즉시 끝나게 한다

	code, err := run(ctx, os.Args[1:], os.LookupEnv, os.Stdout, os.Stderr)
	if err != nil {
		// stderr에 쓰지 못하면 알릴 방법이 없다. 종료 코드로는 전달된다.
		_, _ = fmt.Fprintln(os.Stderr, "pulse-agent:", err)
	}
	return code
}

func run(ctx context.Context, args []string, lookup setting.LookupEnv, stdout, stderr io.Writer) (code int, err error) {
	flags := flag.NewFlagSet("pulse-agent", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	printConfig := flags.Bool("print-config", false, "토큰을 가린 최종 설정을 JSON으로 출력하고 종료")
	showVersion := flags.Bool("version", false, "버전을 출력하고 종료")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			flags.SetOutput(stdout)
			flags.Usage()
			return exitOK, nil
		}
		return exitConfig, err
	}
	if flags.NArg() > 0 {
		return exitConfig, errors.New("unexpected positional arguments")
	}
	if *showVersion { // 설정이 잘못돼 있어도 확인할 수 있게 먼저 처리한다
		if _, err := fmt.Fprintln(stdout, setting.VersionLine("pulse-agent")); err != nil {
			return exitError, fmt.Errorf("print version: %w", err)
		}
		return exitOK, nil
	}
	cfg, err := agent.LoadConfig(lookup)
	if err != nil {
		return exitConfig, fmt.Errorf("invalid configuration:\n%w", err)
	}
	if *printConfig {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(cfg); err != nil {
			return exitError, fmt.Errorf("print config: %w", err)
		}
		return exitOK, nil
	}

	logger := cfg.Log.NewLogger(stderr)
	logger.Debug("configuration loaded", slog.Any("config", cfg))
	logger.Info("agent started", slog.String("version", setting.Version()), slog.String("host", cfg.Host), slog.Duration("interval", cfg.Interval))
	if err := agent.Run(ctx, cfg, logger); err != nil {
		return exitError, err
	}
	logger.Info("agent stopped")
	return exitOK, nil
}
