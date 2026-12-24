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
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // 타임존 데이터가 없는 서버에서도 동작하게 한다

	"github.com/KiHwanY/pulse/internal/alert"
	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/config"
	"github.com/KiHwanY/pulse/internal/docker"
	"github.com/KiHwanY/pulse/internal/hosts"
	"github.com/KiHwanY/pulse/internal/ingest"
	"github.com/KiHwanY/pulse/internal/metric"
	"github.com/KiHwanY/pulse/internal/notify"
	"github.com/KiHwanY/pulse/internal/serve"
	"github.com/KiHwanY/pulse/internal/setting"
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

func run(ctx context.Context, args []string, lookup setting.LookupEnv, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("pulse-server", flag.ContinueOnError)
	flags.SetOutput(io.Discard) // 에러는 main에서 한 번만 출력한다
	configPath := flags.String("config", "", "설정 파일 경로 (기본: PULSE_CONFIG, 없으면 ./pulse.yaml)")
	printConfig := flags.Bool("print-config", false, "비밀값을 가린 최종 설정을 JSON으로 출력하고 종료")
	testTelegram := flags.Bool("test-telegram", false, "텔레그램으로 시험 메시지 하나를 보내고 종료")
	showVersion := flags.Bool("version", false, "버전을 출력하고 종료")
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
	if *showVersion { // 설정이 잘못돼 있어도 확인할 수 있게 먼저 처리한다
		if _, err := fmt.Fprintln(stdout, setting.VersionLine("pulse-server")); err != nil {
			return fmt.Errorf("print version: %w", err)
		}
		return nil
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

	if *testTelegram {
		return sendTest(ctx, cfg, stdout)
	}

	logger := cfg.Log.NewLogger(stderr)
	logger.Debug("configuration loaded", slog.String("path", path), slog.Any("config", cfg))
	return runServer(ctx, cfg, logger)
}

// sendTest는 토큰과 대화 ID가 맞는지 확인한다. 데이터베이스와 포트는 열지
// 않는다.
func sendTest(ctx context.Context, cfg config.Config, stdout io.Writer) error {
	if missing := cfg.Telegram.Missing(); len(missing) > 0 {
		return configError{fmt.Errorf("telegram is not configured, set %s", strings.Join(missing, " and "))}
	}
	host, err := setting.HostName(cfg.Collector.Host)
	if err != nil {
		return configError{err}
	}
	if err := newTelegram(cfg.Telegram).Send(ctx, "[시험] "+host+" · Pulse 알림을 받을 수 있습니다"); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(stdout, "test message sent"); err != nil {
		return fmt.Errorf("print result: %w", err)
	}
	return nil
}

func newTelegram(cfg config.TelegramConfig) *notify.Telegram {
	return notify.NewTelegram(cfg.APIURL, cfg.BotToken, cfg.ChatID)
}

// closeTimeout은 저장 마무리와 데이터베이스 닫기를 각각 기다리는 시간이다.
const closeTimeout = 5 * time.Second

// runServer는 저장소, 수집, 두 HTTP 서버를 연결해 실행한다. 데이터베이스를 포트보다
// 먼저 열어 같은 데이터베이스로 두 번 실행하는 것을 막는다.
func runServer(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	started := time.Now()
	read := func() (time.Time, time.Duration) {
		now := time.Now()
		return now.Round(0).UTC(), now.Sub(started)
	}
	host, err := setting.HostName(cfg.Collector.Host)
	if err != nil {
		return configError{err}
	}
	if err := cfg.ValidateHosts(host); err != nil {
		return configError{fmt.Errorf("invalid configuration:\n%w", err)}
	}
	var cert, ingestCert *serve.Certificate // nil이면 TLS를 쓰지 않는다
	if cfg.Server.TLSCert != "" {
		if cert, err = serve.LoadCertificate(cfg.Server.TLSCert, cfg.Server.TLSKey, read, logger); err != nil {
			return configError{fmt.Errorf("server.tls_cert, server.tls_key: %w", err)}
		}
	}
	if cfg.Ingest.Listen != "" && cfg.Ingest.TLSCert != "" {
		if ingestCert, err = serve.LoadCertificate(cfg.Ingest.TLSCert, cfg.Ingest.TLSKey, read, logger); err != nil {
			return configError{fmt.Errorf("ingest.tls_cert, ingest.tls_key: %w", err)}
		}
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

	alertState, err := store.AlertState(ctx)
	if err != nil {
		logger.Warn("read alert state failed, starting empty", slog.Any("error", err))
	}

	// 신호를 받아도 바로 멈추지 않고 runServers가 종료를 시작하며 취소한다.
	// 서버 하나가 에러로 끝났을 때도 같은 순서로 멈추기 위해서다.
	runCtx, stopAll := context.WithCancel(context.WithoutCancel(ctx))
	defer stopAll()

	pipeline, err := newPipeline(cfg, host, store, alertState, read, logger)
	if err != nil {
		return errors.Join(err, store.Close())
	}
	handler, err := web.NewHandler(web.Deps{
		Logger:          logger,
		Static:          static,
		Location:        cfg.Display.Location,
		Now:             time.Now,
		Store:           store,
		Retention:       cfg.Storage.Retention,
		RollupRetention: cfg.Storage.RollupRetention,
		Status:          pipeline.status,
		Done:            runCtx.Done(),
		Password:        cfg.Server.Password,
		AllowedHosts:    cfg.Server.AllowedHosts,
		Read:            read,
	})
	if err != nil {
		return errors.Join(err, store.Close())
	}

	ln, err := listen(ctx, "server.listen", cfg.Server.Listen)
	if err != nil {
		return errors.Join(err, store.Close())
	}
	servers := []httpServer{{"http", web.NewServer(handler, read, logger), serve.NewListener(ln, cert)}}
	if cfg.Ingest.Listen != "" {
		receiver, err := newIngest(ctx, cfg, pipeline.hosts, ingestCert, read, logger)
		if err != nil {
			return errors.Join(err, ln.Close(), store.Close())
		}
		servers = append(servers, receiver)
	}

	received := make(chan struct{})
	stop := pipeline.start(runCtx, received)
	logger.Info("server started", slog.String("addr", ln.Addr().String()), slog.String("version", setting.Version()),
		slog.String("host", host), slog.Duration("interval", cfg.Collector.Interval),
		slog.Bool("password", cfg.Server.Password.IsSet()), slog.Bool("tls", cert != nil))

	err = runServers(ctx, runCtx, stopAll, servers, cfg.Server.ShutdownTimeout, logger)
	close(received)
	if err = errors.Join(err, stop()); err != nil {
		return err
	}
	logger.Info("shutdown complete")
	return nil
}

type httpServer struct {
	name string
	srv  *http.Server
	ln   net.Listener
}

func listen(ctx context.Context, key, addr string) (net.Listener, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("%s: listen on %s: %w", key, addr, err)
	}
	return ln, nil
}

// newIngest는 에이전트의 보고를 받는 서버를 만들고 포트를 연다.
func newIngest(ctx context.Context, cfg config.Config, registry *hosts.Registry, cert *serve.Certificate,
	read func() (time.Time, time.Duration), logger *slog.Logger,
) (httpServer, error) {
	handler, err := ingest.NewHandler(ingest.Options{Token: cfg.Agent.Token, Hosts: registry, Read: read, Logger: logger})
	if err != nil {
		return httpServer{}, err
	}
	ln, err := listen(ctx, "ingest.listen", cfg.Ingest.Listen)
	if err != nil {
		return httpServer{}, err
	}
	logger.Info("accepting agent reports", slog.String("addr", ln.Addr().String()),
		slog.Bool("tls", cert != nil), slog.Int("hosts", len(cfg.Ingest.Hosts)))
	return httpServer{"ingest", ingest.NewServer(handler, read, logger), serve.NewListener(ln, cert)}, nil
}

// runServers는 신호를 받거나 서버 하나가 에러로 끝날 때까지 기다린 뒤, stopAll로
// 수집, 알림, 모든 서버를 함께 멈추고 서버가 끝나기를 기다린다.
func runServers(signal, runCtx context.Context, stopAll func(), servers []httpServer, timeout time.Duration, logger *slog.Logger) error {
	done := make(chan error, len(servers))
	for _, s := range servers {
		go func() { done <- serve.Run(runCtx, s.name, s.srv, s.ln, timeout, logger) }()
	}
	var errs []error
	select {
	case <-signal.Done():
	case err := <-done:
		errs = append(errs, err)
	}
	logger.Info("shutdown started", slog.Duration("timeout", timeout))
	stopAll()
	for range len(servers) - len(errs) {
		errs = append(errs, <-done)
	}
	return errors.Join(errs...)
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

// pipeline은 수집에서 저장과 알림까지의 흐름이다.
type pipeline struct {
	store     storage.Store
	writer    *storage.Writer
	collector *collector.Collector
	docker    *docker.Poller // nil이면 컨테이너를 수집하지 않는다
	hosts     *hosts.Registry
	alerts    *alert.Manager
}

func newPipeline(cfg config.Config, host string, store storage.Store, alertState []byte,
	read func() (time.Time, time.Duration), logger *slog.Logger,
) (*pipeline, error) {
	interval := cfg.Collector.Interval
	p := &pipeline{store: store}
	p.writer = storage.NewWriter(store, storage.WriterOptions{
		Retention: cfg.Storage.Retention, RollupRetention: cfg.Storage.RollupRetention,
		Interval: interval, Read: read, Logger: logger,
	})
	var err error
	p.hosts, err = hosts.New(hosts.Options{
		Local: host, Interval: interval, Names: cfg.Ingest.Hosts,
		Probes: func() ([]collector.ProbeStatus, metric.Containers) { return p.docker.Join(p.collector.Status()) }, // 둘은 바로 아래에서 만든다
		Read:   read, Queue: p.writer, Logger: logger,
	})
	if err != nil {
		return nil, err
	}
	collectorOptions := collector.Options{
		Host:     host,
		Interval: interval,
		Source:   collector.SystemSource{},
		Sink:     p.hosts,
		Read: func() collector.Reading {
			wall, mono := read()
			return collector.Reading{Wall: wall, Mono: mono}
		},
		Logger: logger,
	}
	if cfg.Docker.Socket != "" {
		p.docker, err = docker.New(docker.Options{Socket: cfg.Docker.Socket, Interval: interval, Read: collectorOptions.Read, Logger: logger})
		if err != nil {
			return nil, err
		}
		collectorOptions.Extra = p.docker.Take
		logger.Info("docker monitoring is on")
	}
	if p.collector, err = collector.New(collectorOptions); err != nil {
		return nil, err
	}

	options := alert.Options{
		Rules:    cfg.Alerts.Rules,
		Muted:    cfg.Alerts.MuteContainers,
		Location: cfg.Display.Location,
		Input:    p.alertInput,
		Read:     read,
		Missing:  cfg.Telegram.Missing(),
		Saved:    alertState,
		Save:     p.writer.SaveAlerts,
		Logger:   logger,
	}
	if len(options.Missing) == 0 {
		options.Sender = newTelegram(cfg.Telegram)
		if cfg.Telegram.APIURL != config.DefaultTelegramAPIURL {
			logger.Warn("telegram alerts go to a test server on this computer")
		}
	} else {
		logger.Warn("telegram alerts are off", slog.String("missing", strings.Join(options.Missing, ", ")))
	}
	if p.alerts, err = alert.New(options); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *pipeline) alertInput() alert.Input {
	return alert.Input{Hosts: p.hosts.Snapshot(), Storage: p.writer.Status()}
}

func (p *pipeline) status() web.StatusData {
	in := p.alertInput()
	saved := make(map[string]time.Time, len(in.Hosts))
	for _, h := range in.Hosts {
		saved[h.Name] = p.writer.SavedAt(h.Name)
	}
	return web.StatusData{Hosts: in.Hosts, Storage: in.Storage, SavedAt: saved, Alerts: p.alerts.Status()}
}

// start는 수집, 알림, 저장을 시작한다. ctx가 취소되면 수집과 알림이 먼저
// 끝나고, 에이전트의 보고를 더 받지 않게 되면(received) 남은 배치와 알림 상태를
// 저장한다. stop은 저장이 끝나기를 기다려 데이터베이스를 닫는다. received가
// 닫힌 뒤에 불러야 한다.
func (p *pipeline) start(ctx context.Context, received <-chan struct{}) (stop func() error) {
	writeCtx, stopWriting := context.WithCancel(context.WithoutCancel(ctx))
	collected, written := make(chan error, 1), make(chan error, 1)
	alerted := make(chan struct{})
	go func() {
		defer close(alerted)
		p.alerts.Run(ctx)
	}()
	polled := make(chan struct{})
	go func() {
		defer close(polled)
		if p.docker != nil {
			p.docker.Run(ctx)
		}
	}()
	go func() {
		err := p.collector.Run(ctx)
		<-polled
		collected <- err
		<-alerted
		<-received
		stopWriting()
	}()
	go func() { written <- p.writer.Run(writeCtx) }()

	return func() error {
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
