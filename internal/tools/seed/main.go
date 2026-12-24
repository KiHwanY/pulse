// Command seed는 개발과 QA에 쓸 가짜 지표를 새 데이터베이스에 넣는다. 배포
// 바이너리에는 들어가지 않는다.
//
//	go run ./internal/tools/seed -db /tmp/seed.db -host qa -days 7
//
// 시계열 i의 값은 ((Unix 초 ÷ 주기) + 7i) mod 1000 ÷ 10 이다.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"

	"github.com/KiHwanY/pulse/internal/storage"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "seed:", err)
		os.Exit(1)
	}
}

type options struct {
	db, host     string
	days, series int
	interval     time.Duration
	retention    time.Duration
	end          time.Time
}

func parse(args []string) (options, error) {
	var o options
	var end string
	flags := flag.NewFlagSet("seed", flag.ContinueOnError)
	flags.StringVar(&o.db, "db", "", "새로 만들 데이터베이스 경로 (필수)")
	flags.StringVar(&o.host, "host", "qa", "호스트 이름")
	flags.IntVar(&o.days, "days", 1, "일수 (1~90)")
	flags.IntVar(&o.series, "series", 50, "시계열 수 (1~256)")
	flags.DurationVar(&o.interval, "interval", 10*time.Second, "수집 주기 (1시간의 약수, 정수 초)")
	flags.DurationVar(&o.retention, "retention", 0, "원본 보존 기간. 지난 원본은 지우고 1시간 요약만 남긴다 (0: 지우지 않음)")
	flags.StringVar(&end, "end", "", "마지막 시각, RFC 3339 (기본: 현재)")
	if err := flags.Parse(args); err != nil {
		return o, err
	}
	if o.db == "" || o.host == "" || o.days < 1 || o.days > 90 || o.series < 1 || o.series > 256 {
		return o, errors.New("invalid -db, -host, -days or -series")
	}
	if o.retention < 0 {
		return o, errors.New("invalid -retention")
	}
	if o.interval < time.Second || o.interval%time.Second != 0 || time.Hour%o.interval != 0 {
		return o, errors.New("invalid -interval")
	}
	o.end = time.Now()
	if end != "" {
		var err error
		if o.end, err = time.Parse(time.RFC3339, end); err != nil {
			return o, errors.New("invalid -end")
		}
	}
	o.end = o.end.UTC().Truncate(o.interval)
	return o, nil
}

func value(at time.Time, interval time.Duration, series int) float64 {
	return float64((at.Unix()/int64(interval/time.Second)+7*int64(series))%1000) / 10
}

func key(series int) (metric, label string) {
	if series == 0 {
		return "cpu.usage_percent", ""
	}
	return "disk.used_percent", fmt.Sprintf("/seed/%02d", series)
}

func run(ctx context.Context, args []string, out io.Writer) (err error) {
	o, err := parse(args)
	if err != nil {
		return err
	}
	if _, err := os.Stat(o.db); !errors.Is(err, fs.ErrNotExist) {
		return errors.New("database file already exists or cannot be checked")
	}
	store, err := storage.OpenBolt(o.db)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()

	started := time.Now()
	samples := 0
	for from := o.end.Add(-time.Duration(o.days) * 24 * time.Hour); from.Before(o.end); from = from.Add(time.Hour) {
		var batches []storage.Batch
		for at := from; at.Before(from.Add(time.Hour)) && at.Before(o.end); at = at.Add(o.interval) {
			batch := storage.Batch{Host: o.host, At: at, Samples: make([]storage.Sample, 0, o.series)}
			for i := range o.series {
				metric, label := key(i)
				batch.Samples = append(batch.Samples, storage.Sample{Metric: metric, Label: label, Value: value(at, o.interval, i)})
			}
			batches = append(batches, batch)
			samples += o.series
		}
		if _, err := store.Append(ctx, batches); err != nil {
			return err
		}
		for more := true; more; {
			if more, err = store.Maintain(ctx, storage.MaintainRequest{Now: from.Add(time.Hour), Retention: o.retention}); err != nil {
				return err
			}
		}
	}
	elapsed := time.Since(started)

	stats, err := store.Stats(ctx)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "samples=%d elapsed=%s file_bytes=%d free_bytes=%d file_bytes_per_sample=%.2f\n",
		samples, elapsed.Round(time.Millisecond), stats.FileBytes, stats.FreeBytes,
		float64(stats.FileBytes)/float64(samples))
	return err
}
