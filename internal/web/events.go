package web

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/KiHwanY/pulse/internal/collector"
	"github.com/KiHwanY/pulse/internal/hosts"
)

const (
	// 브라우저는 HTTP/1.1에서 주소당 6개까지만 연결한다. 실시간 연결이 모두
	// 차지하면 차트를 조회할 수 없으므로 2개를 남긴다.
	maxStreams         = 4
	streamPoll         = time.Second
	streamKeepAlive    = 15 * time.Second
	streamWriteTimeout = 5 * time.Second
)

// events는 상태가 바뀔 때마다 화면 조각을 보낸다(SSE). 연결마다 자기 요청의
// 고루틴에서 상태를 읽기만 하므로 느린 브라우저가 수집과 저장을 막지 않는다.
func (h *handler) events(w http.ResponseWriter, r *http.Request) {
	// 외부 웹페이지는 내용을 읽을 수 없어도 연결을 모두 차지할 수 있다.
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	name, err := parseHost(r.URL.RawQuery, h.Status())
	if err != nil {
		failPage(w, err)
		return
	}
	select {
	case h.streams <- struct{}{}:
		defer func() { <-h.streams }()
	default:
		w.Header().Set("Retry-After", "5")
		http.Error(w, "too many live connections", http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		return
	}

	s := stream{w: w, rc: http.NewResponseController(w)}
	if err := errors.Join(h.stream(r, name, &s), s.limitClosing()); err != nil {
		h.Logger.DebugContext(r.Context(), "live connection ended", slog.Any("error", err))
	}
}

func (h *handler) stream(r *http.Request, name string, s *stream) error {
	if err := s.send([]byte("retry: 2000\n\n")); err != nil {
		return err
	}
	ticker := time.NewTicker(streamPoll)
	defer ticker.Stop()

	var sent StatusData
	var sentAt time.Time
	for {
		if data := h.Status(); sentAt.IsZero() || statusChanged(sent, data, name) || time.Since(sentAt) >= streamKeepAlive {
			var html bytes.Buffer
			err := statusSection(h.statusView(data, name)).Render(r.Context(), &html) //nolint:contextcheck // templ 컴포넌트는 ctx를 Render에서 받는다
			if err != nil {
				return fmt.Errorf("render status: %w", err)
			}
			if err := s.send(statusEvent(html.String())); err != nil {
				return err
			}
			sent, sentAt = data, time.Now()
		}
		select {
		case <-ticker.C:
		case <-r.Context().Done():
			return nil
		case <-h.Done:
			return nil
		}
	}
}

// statusChanged는 바로 보내야 할 변화가 있는지 알려준다. 값과 저장은 보고 있는
// 호스트의 것만 본다. 다른 호스트의 새 값까지 보면 호스트 수만큼 자주 보내게 된다.
func statusChanged(a, b StatusData, name string) bool {
	x, errX := a.host(name)
	y, errY := b.host(name)
	return errX != nil || errY != nil ||
		!x.Latest.At.Equal(y.Latest.At) || !a.SavedAt[name].Equal(b.SavedAt[name]) ||
		!slices.EqualFunc(x.Collectors, y.Collectors, func(x, y collector.ProbeStatus) bool {
			return x.Name == y.Name && x.State == y.State && x.Reason == y.Reason
		}) ||
		!slices.Equal(x.Containers.List, y.Containers.List) ||
		x.Containers.Stopped != y.Containers.Stopped || x.Containers.Omitted != y.Containers.Omitted ||
		!slices.EqualFunc(a.Hosts, b.Hosts, func(x, y hosts.Status) bool {
			return x.State == y.State && x.Conflict == y.Conflict && x.Rejecting() == y.Rejecting()
		}) ||
		a.Storage.State != b.Storage.State || a.Storage.Reason != b.Storage.Reason || a.Storage.Delayed != b.Storage.Delayed ||
		!slices.Equal(a.Alerts.Active, b.Alerts.Active) || !slices.Equal(a.Alerts.Rules[name].NoValue, b.Alerts.Rules[name].NoValue) ||
		a.Alerts.Delivery != b.Alerts.Delivery
}

// statusEvent는 HTML을 이벤트 하나로 만든다. 디스크 경로에 줄바꿈이 있을 수
// 있어 줄마다 data를 붙인다.
func statusEvent(html string) []byte {
	var out bytes.Buffer
	out.WriteString("event: status\n")
	html = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(html)
	for line := range strings.SplitSeq(html, "\n") {
		out.WriteString("data: " + line + "\n")
	}
	out.WriteString("\n")
	return out.Bytes()
}

// stream은 SSE 연결 하나다. 서버의 WriteTimeout은 응답 전체에 걸리므로
// 전송할 때마다 제한 시간을 새로 건다.
type stream struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func (s *stream) send(event []byte) error {
	if err := s.rc.SetWriteDeadline(time.Now().Add(streamWriteTimeout)); err != nil {
		return fmt.Errorf("set write deadline: %w", err)
	}
	if _, err := s.w.Write(event); err != nil {
		return fmt.Errorf("write event: %w", err)
	}
	if err := s.rc.Flush(); err != nil {
		return fmt.Errorf("flush event: %w", err)
	}
	// 지난 제한은 늘릴 수 없으므로 다음 전송까지 해제해 둔다.
	if err := s.rc.SetWriteDeadline(time.Time{}); err != nil {
		return fmt.Errorf("clear write deadline: %w", err)
	}
	return nil
}

// limitClosing은 핸들러가 끝난 뒤 서버가 응답을 마무리하는 시간을 제한한다.
func (s *stream) limitClosing() error {
	if err := s.rc.SetWriteDeadline(time.Now().Add(streamWriteTimeout)); err != nil {
		return fmt.Errorf("limit closing time: %w", err)
	}
	return nil
}
