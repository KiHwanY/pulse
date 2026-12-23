// Command telegrammock은 개발과 QA에서 텔레그램 대신 쓰는 시험 서버다. 배포
// 바이너리에는 들어가지 않는다. 받은 요청을 한 줄씩 JSON으로 출력한다.
//
//	go run ./internal/tools/telegrammock -listen 127.0.0.1:18090 -script 429:3,500,200
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "telegrammock:", err)
		os.Exit(1)
	}
}

// reply는 정해 둔 응답 하나다.
type reply struct{ status, retryAfter int }

func run(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("telegrammock", flag.ContinueOnError)
	listen := flags.String("listen", "127.0.0.1:18090", "루프백 주소")
	script := flags.String("script", "", "차례로 돌려줄 상태 코드. 429:3은 retry_after 3초. 끝나면 200")
	if err := flags.Parse(args); err != nil {
		return err
	}
	addr, err := netip.ParseAddrPort(*listen)
	if err != nil || !addr.Addr().IsLoopback() {
		return errors.New("listen must be a loopback address such as 127.0.0.1:18090")
	}
	replies, err := parseScript(*script)
	if err != nil {
		return err
	}

	srv := &http.Server{Addr: *listen, Handler: newHandler(replies, out), ReadHeaderTimeout: 5 * time.Second}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() }) // 끝내는 중이라 알릴 곳이 없다
	defer stop()
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}

func parseScript(script string) ([]reply, error) {
	var replies []reply
	for item := range strings.SplitSeq(script, ",") {
		if item == "" {
			continue
		}
		code, after, _ := strings.Cut(item, ":")
		status, err := strconv.Atoi(code)
		if err != nil || status < 200 || status > 599 {
			return nil, fmt.Errorf("script: %q is not a status code", item)
		}
		r := reply{status: status}
		if after != "" {
			if r.retryAfter, err = strconv.Atoi(after); err != nil {
				return nil, fmt.Errorf("script: %q has no valid retry_after", item)
			}
		}
		replies = append(replies, r)
	}
	return replies, nil
}

func newHandler(replies []reply, out io.Writer) http.Handler {
	token := regexp.MustCompile(`^/bot[^/]*`)
	var mu sync.Mutex
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			return // 보내는 쪽이 먼저 끊었다
		}

		mu.Lock()
		next := reply{status: http.StatusOK}
		if len(replies) > 0 {
			next, replies = replies[0], replies[1:]
		}
		payload := json.RawMessage(body)
		if !json.Valid(body) {
			payload = json.RawMessage(`null`)
		}
		err = json.NewEncoder(out).Encode(map[string]any{
			"at": time.Now().UTC().Format(time.RFC3339Nano), "method": r.Method, "status": next.status,
			"path": token.ReplaceAllString(r.URL.Path, "/bot[REDACTED]"), "body": payload,
		})
		mu.Unlock()
		if err != nil {
			http.Error(w, "cannot record the request", http.StatusInternalServerError)
			return
		}

		answer := map[string]any{"ok": next.status == http.StatusOK}
		if next.status != http.StatusOK {
			answer["error_code"], answer["description"] = next.status, "mock failure"
		}
		if next.retryAfter > 0 {
			answer["parameters"] = map[string]int{"retry_after": next.retryAfter}
		}
		w.Header().Set("Content-Type", "application/json")
		if next.status >= 300 && next.status < 400 {
			w.Header().Set("Location", "/redirected")
		}
		w.WriteHeader(next.status)
		_ = json.NewEncoder(w).Encode(answer) // 보내는 쪽이 끊었으면 할 일이 없다
	})
}
