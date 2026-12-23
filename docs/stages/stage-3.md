# Stage 3: 알림

> 상태: **구현 완료** (2026-12-23, [QA 보고서](../qa/stage-3-report.md)). 사용자 승인 2026-12-23. 7장의 질문 4개는 모두 추천안대로 확정했다.

이 문서의 용량·시간 수치는 "측정"이라고 적지 않은 한 모두 **추정 또는 목표값**이다. 외부 사실은 2026-12-23에 확인했고 링크는 8장에 있다.

## 1. 목표

지표가 기준을 넘은 채 이어지거나 수집·저장이 실패하면 텔레그램으로 한 번 알리고, 정상으로 돌아오면 복구를 알린다.

## 2. 범위 / 범위 밖

**범위**: YAML 규칙과 기본 규칙, 상태 머신, 쿨다운 재알림, 수집·저장 실패 알림, 재시작 후 상태 유지, 텔레그램 발송, 대시보드의 경고·발송 상태 표시, 개발·QA용 mock 서버

**범위 밖**

- 호스트별 규칙과 호스트 다운 알림(4단계), 컨테이너 알림(5단계), 화면에서의 규칙 편집(인증이 없다. 6단계 이후)
- 알림 끄기(일시 중지)·확인 처리, 봇 명령 수신, 텔레그램 외의 채널, 대화방 여러 개, 심각도 구분, 여러 지표를 묶는 조건, 평균·변화율 조건
- 알림 기록 화면, `/api/v1/*` 변경
- 서버 자체가 꺼진 것의 알림. 꺼진 프로세스는 알릴 수 없다

## 3. 설계

### 3.1 패키지 구조와 데이터 흐름

```text
internal/alert/    rule.go(규칙·검증) state.go(전이 함수) manager.go(평가·발송 루프, 보낼 목록)
                   saved.go(상태 저장 형식) message.go(본문)
internal/notify/   telegram.go(sendMessage 호출, 오류 분류)
internal/tools/telegrammock/   main.go, 개발·QA용. 배포 바이너리에 넣지 않는다
```

```text
collector → Writer(최근 배치, 저장 상태) ──┐ 1초마다 복사해 읽음
collector.Status ─────────────────────────┴→ 평가 고루틴 → 상태, 보낼 목록(메모리)
                                                  │               └→ 발송 고루틴 → 텔레그램
                                                  └→ Writer.SaveAlerts → bbolt
web ← Manager.Status (복사본)
```

- **평가**는 SSE와 같은 방식이다. 1초마다 상태를 읽고 `Latest().At` 이 바뀌었을 때만 임계값 규칙을 평가한다. 수집과 저장은 알림의 존재를 모른다. 수집이 멈춰도 평가는 계속 돌아 멈춤을 알아챈다.
- **평가 고루틴은 네트워크와 디스크를 기다리지 않는다.** 발송과 저장은 다른 고루틴이 맡는다.
- 의존 방향: `cmd → web, notify, alert, config`, `web → alert`(상태 타입), `notify → alert`(오류 타입), `config`; `config → alert`(규칙 타입과 검증), `alert → collector, storage`(타입, 단위). 순환은 없다.
- 새 Go 의존성은 없다.

```go
// internal/alert
type Direction string // "above"(이상) | "below"(이하)

type Rule struct {
	Name, Metric  string
	Label         string // 비우면 모든 라벨
	When          Direction
	Threshold     float64
	For, Cooldown time.Duration
}

func (r Rule) Validate(interval time.Duration) []error // 값은 담지 않고 항목 이름만 담는다
func DefaultRules() []Rule

type Input struct {
	Collectors []collector.ProbeStatus
	Storage    storage.WriterStatus
	Latest     storage.Batch
}

// Sender는 메시지 하나를 보낸다. 실패는 *SendError로 반환한다.
type Sender interface {
	Send(ctx context.Context, text string) error
}

type SendError struct {
	Reason     string        // 3.6의 값. 외부에서 온 문자열을 담지 않는다
	Status     int           // HTTP 상태 코드. 응답을 받지 못했으면 0
	RetryAfter time.Duration // 텔레그램이 정한 대기. 없으면 0
}

type Options struct {
	Host     string
	Interval time.Duration
	Rules    []Rule
	Location *time.Location
	Input    func() Input
	Read     func() (wall time.Time, mono time.Duration)
	Sender   Sender             // nil이면 평가만 하고 보내지 않는다
	Missing  []string           // Sender가 nil일 때 빠진 환경변수 이름
	Saved    []byte             // 지난 실행의 상태. 없으면 nil
	Save     func(state []byte) // 막히지 않아야 한다
	Logger   *slog.Logger
}

func New(o Options) (*Manager, error)
func (m *Manager) Run(ctx context.Context) // 평가와 발송을 실행한다. 둘 다 끝난 뒤 반환
func (m *Manager) Status() Status          // 복사본. 동시 호출 가능

type Status struct {
	Active   []Alert  // 경고와 복구 확인 중. 시작 시각순
	Rules    int
	NoValue  []string // 현재 값이 하나도 없는 규칙의 이름
	Delivery DeliveryStatus
}

type Alert struct {
	Name, Target  string // Target은 표시용 대상 이름
	Metric, Label string // 현재 값은 화면이 같은 배치에서 찾는다
	Condition     string // "90 % 이상" 또는 실패 원인
	Since         time.Time
	Recovering    bool
}

type DeliveryStatus struct {
	State           string // "off" | "unknown" | "up" | "down"
	Reason          string
	LastSuccess     time.Time
	Queued, Dropped int
}

// internal/notify
func NewTelegram(baseURL string, token, chatID config.Secret) *Telegram // alert.Sender 구현

// internal/storage
func (w *Writer) SaveAlerts(state []byte)                    // 최신 값 1개만 기억하고 바로 돌아온다
func (b *Bolt) AlertState(ctx context.Context) ([]byte, error) // 없으면 nil
func (s WriterStatus) Delayed() bool                         // web의 저장 지연 판단을 옮긴다
```

`Store` 인터페이스에는 `PutAlertState(ctx, []byte) error` 를 더한다.

### 3.2 규칙

```yaml
alerts:
  rules: # 이 목록을 적으면 기본 규칙을 대신한다. []면 임계값 규칙이 없다
    - name: CPU 사용률
      metric: cpu.usage_percent
      when: above # above(이상), below(이하)
      threshold: 90
      for: 10m
      cooldown: 4h
    - name: 메모리 사용률
      metric: mem.used_percent
      when: above
      threshold: 90
      for: 10m
      cooldown: 4h
    - name: 디스크 사용률
      metric: disk.used_percent # label을 비우면 모든 마운트에 적용
      when: above
      threshold: 90
      for: 5m
      cooldown: 4h
```

위의 3개가 **기본 규칙**이다(질문 1). `pulse.example.yaml` 에 그대로 적는다. 스왑과 네트워크는 서버마다 적절한 값이 달라 넣지 않는다.

| 항목 | 필수 | 규칙 |
| --- | --- | --- |
| `name` | 예 | 1~64자, 출력 가능한 문자, 목록 안에서 중복 금지 |
| `metric` | 예 | `collector.Unit` 이 아는 이름 |
| `label` | 아니요 | 정확히 일치. 255바이트 이하. 라벨이 없는 지표(CPU, 메모리, 스왑)에 적으면 에러 |
| `when` | 아니요 | `above`(기본), `below`. 경곗값을 포함한다. `>` 는 YAML에서 여러 줄 문자열 기호라 따옴표를 빠뜨리기 쉬워 쓰지 않는다 |
| `threshold` | 예 | 유한한 수. `percent` 는 0~100, 나머지는 0 이상. 단위는 지표의 단위 그대로(바이트, 바이트/초) |
| `for` | 아니요 | 기본 `5m`. 수집 주기 이상 `24h` 이하 |
| `cooldown` | 아니요 | 기본 `4h`. `1m` 이상 `168h` 이하 |

- 규칙은 **최대 20개**다. 모르는 키는 거부하고, 에러는 모아서 `alerts.rules[2].threshold: ...` 처럼 위치와 항목 이름만 알려주고 값은 넣지 않는다. 종료 코드는 2다.
- `rules:` 처럼 값을 비우면 기본 규칙을 쓴다(다른 빈 항목과 같은 방식).
- **라벨마다 상태를 따로 갖는다.** `/` 가 경고인 동안 `/data` 가 넘으면 새 경고다. 같은 대상에 규칙 두 개가 걸리면 둘 다 알린다.
- 이름을 잘못 적은 `label` 은 시작할 때 알 수 없다. 값이 없는 규칙은 대시보드에 `값이 없는 규칙: 이름` 으로 표시한다.

**최대 개수**: 임계값 20 × 16(마운트·인터페이스 상한) = 320, 수집 항목 21, 저장 1, 수집 멈춤 1로 **343개**다. 이름이 계속 바뀌는 인터페이스에 대비해 추적은 400개로 막는다. 넘으면 새 대상을 추적하지 않고 `warn` 을 한 번 남긴다.

### 3.3 상태 머신

평가 때마다 대상(규칙 + 라벨)의 관측은 넷 중 하나다.

| 관측 | 조건 |
| --- | --- |
| 초과 | 새 배치에 값이 있고 기준을 넘음 |
| 정상 | 새 배치에 값이 있고 기준을 넘지 않음 |
| 값 없음 | 새 배치가 없거나, 배치에 값이 없음(수집 실패, 첫 주기, 카운터 리셋) |
| 사라짐 | 배치에 값이 없는데 담당 항목은 `up`. 디스크는 `disk:/경로` 가 상태 목록에 없고 `disk` 가 `up`, 네트워크는 `network`, 스왑은 `swap` 이 `up` |

`down` 인 항목은 배치에 값을 넣지 않으므로 임계값 평가에서 수집 상태를 따로 볼 필요가 없다.

| 상태 | 초과 | 정상 | 값 없음 | 사라짐 |
| --- | --- | --- | --- | --- |
| 정상 | → 지속 중 | 유지 | 유지 | 유지 |
| 지속 중 | `for` 가 지나면 → 경고, **[경고]** | → 정상 | 유지. 마지막 값에서 `3 × 주기` 가 지나면 → 정상 | 왼쪽과 같음 |
| 경고 | 유지. 쿨다운이 지났으면 **[계속]** | → 복구 확인 중 | 유지. 알리지 않음 | `max(for, 3 × 주기)` 동안 이어지면 → 정상, **[종료]** |
| 복구 확인 중 | → 경고(새 [경고] 없음). 쿨다운이 지났으면 **[계속]** | `for` 가 지나면 → 정상, **[복구]** | 유지. 마지막 값에서 `3 × 주기` 가 지나면 → 경고(확인을 처음부터) | 경고 행과 같음 |

- **오르내림(히스테리시스)**: 경고에 들어갈 때와 나올 때 모두 `for` 만큼 이어져야 한다. 값이 기준 근처에서 흔들리면 경고 전에는 경고가 되지 않고, 경고 뒤에는 복구되지 않는다. 대상 하나의 경고·복구 한 쌍은 `2 × for` 보다 자주 나올 수 없다. 별도의 복구 임계값은 두지 않는다. 대신 복구 알림이 `for` 만큼 늦으며, 본문에는 실제로 정상으로 돌아온 시각을 적는다. Prometheus의 `for`, `keep_firing_for` 와 같은 방식이다.
- **값이 없는 것은 정상도 초과도 아니다.** 수집이 실패했다고 복구로 알리지 않고, 지난 값으로 다시 알리지도 않는다. 수집 실패는 3.4가 따로 알린다.
- **시간**: 경과(`for`, 쿨다운, `3 × 주기`)는 모두 평가할 때 읽은 **단조 시계**로 잰다. 배치 시각은 새 배치인지 구별하는 데만 쓴다. 벽시계가 앞뒤로 뛰어도 경고가 앞당겨지거나 미뤄지지 않는다. 같은 배치 시각이 다시 오면 그 배치만 건너뛴다.
- 1초 간격의 확인으로 생기는 오차 때문에 한 주기를 더 기다리지 않도록, `for` 와 쿨다운은 `주기 ÷ 2` 의 여유를 둔다(`probe.due` 와 같다). 매초 확인하는 3.4의 실패 알림은 여유가 0.5초다.
- 절전 중에는 단조 시계가 멈출 수 있어 깨어난 뒤 이어서 센다. 서버에서는 드문 일이라 받아들인다.
- 전이는 시각과 관측을 인자로 받는 순수 함수로 만들어 표 전체를 테이블 테스트로 확인한다.

### 3.4 수집·저장 실패 알림

임계값 규칙은 값이 없으면 조용하다. 디스크 수집이 죽은 채 디스크가 차는 일을 막기 위해 **항상 켜 둔다**(질문 2). 같은 상태 머신을 쓰고 `for` 는 5분, 쿨다운은 4시간으로 고정한다. 관측은 1초마다 한다.

| 대상 | 초과 | 정상 | 값 없음 |
| --- | --- | --- | --- |
| 수집 항목마다 | `down` | `up` | `unknown` |
| 저장 | `down` 이거나 `Delayed()`(대기 3건 초과) | 그 외의 `up` | `unknown` |
| 수집 멈춤 | `Latest().At` 이 `3 × 주기` 넘게 그대로 | 새 배치가 옴 | - |

- 수집 재시도 간격이 최대 5분이라 복구 알림은 실제 복구보다 최대 10분 늦을 수 있다.
- 상태 목록에서 빠진 마운트는 "사라짐" 으로 처리한다. **정상이던 마운트가 해제된 것 자체는 알리지 않는다.** USB처럼 일부러 빼는 경우와 구별할 수 없다.
- 여러 항목이 함께 실패하면 메시지 하나로 묶인다(3.5).

### 3.5 보낼 목록과 발송 루프

- 이벤트는 발생 순서대로 목록에 넣는다. **상한은 100개**다. 넘치면 가장 오래된 것을 버리고 `Dropped` 에 세며, 처음 한 번 `warn` 을 남긴다. 다음 메시지 끝에 `보내지 못하고 버린 알림 n건` 을 붙인다.
- 같은 대상의 보내지 못한 [경고]나 [계속]이 남아 있으면 새 [계속]은 넣지 않는다. 장애가 길어져도 같은 내용이 쌓이지 않는다. 쿨다운은 목록에 넣은 때부터 세고, 발송에 성공하면 그때부터 다시 센다. 그래야 늦게 도착한 [경고] 바로 뒤에 [계속]이 붙지 않는다.
- **묶기**: 보낼 때 목록 앞에서부터 한 메시지에 들어가는 만큼 담는다. 한 번의 평가에서 함께 생긴 이벤트와 장애 동안 쌓인 이벤트가 모두 이 규칙으로 묶인다. 따로 기다리지는 않는다.
- **길이**: 한도는 1~4,096자다. 세는 단위를 문서에서 확인하지 못해 UTF-16 단위로 4,000 이하로 자른다. 이벤트 하나를 나누지는 않는다(이름 64자, 라벨 255바이트라 하나는 항상 들어간다).
- **간격**: 발송 사이에 3초 이상 둔다. 텔레그램은 대화 하나에 초당 1건, 그룹에 분당 20건을 넘기지 말라고 안내한다.
- **순서**: 고루틴 하나가 하나씩 보내고, 앞의 묶음이 성공해야 다음으로 넘어간다.

| 결과 | 다음 시도 |
| --- | --- |
| 성공 | 보낸 이벤트를 목록에서 지우고 상태를 저장 |
| 429 | `retry_after` 초 뒤(1초 이상, 최대 1시간). 없으면 아래의 백오프 |
| 시간 초과, 네트워크 오류, 5xx, 3xx, 해석할 수 없는 응답 | 1초부터 두 배씩, 최대 5분 |
| 그 외 4xx (토큰, 대화 ID, 권한) | 5분 뒤. 봇에게 말을 걸거나 권한을 고치면 재시작 없이 복구된다 |

실패한 이벤트는 버리지 않는다. 응답만 잃어버린 경우에는 같은 메시지가 두 번 갈 수 있다. 빠뜨리는 것보다 낫다고 본다.

**종료**: `ctx` 가 취소되면 평가는 바로 끝나고, 진행 중인 요청은 끊는다. 종료를 늦추지 않도록 마지막 발송은 시도하지 않는다. 남은 목록은 저장했다가 다음 실행에서 보낸다.

### 3.6 텔레그램 호출

확인한 버전은 Bot API 10.5(2026-11-22)다. `POST {API 주소}/bot{토큰}/sendMessage`, `Content-Type: application/json`.

```json
{"chat_id": "-1001234567890", "text": "...", "link_preview_options": {"is_disabled": true}}
```

- 응답은 `ok` 를 항상 담고, 실패하면 `description`, `error_code`, 선택으로 `parameters.retry_after`(초), `parameters.migrate_to_chat_id` 를 담는다. `error_code` 의 내용은 바뀔 수 있다고 적혀 있어, **판단은 HTTP 상태 코드로** 하고 본문에서는 `ok` 와 `parameters` 만 쓴다. 성공은 200이면서 `ok: true` 일 때뿐이다.
- 401, 403, 404의 뜻은 공식 문서에서 찾지 못했다. 아래 분류는 HTTP의 일반적인 뜻에 따른 것이다.
- 요청 하나의 제한은 본문 읽기까지 10초, 응답은 64 KiB까지만 읽는다.

| `Reason` | 경우 | 화면 문구 |
| --- | --- | --- |
| `auth` | 401, 404 | 토큰을 확인하세요 |
| `chat` | 400, 403 | 대화 ID와 봇의 권한을 확인하세요 |
| `chat_moved` | `migrate_to_chat_id` 가 있음 | 그룹의 ID가 바뀌었습니다. 다시 확인해 설정하세요 |
| `rate_limited` | 429 | 전송 제한. 잠시 뒤 다시 보냅니다 |
| `timeout`, `dns`, `tls`, `network` | 전송 오류의 종류 | 텔레그램에 연결할 수 없습니다(종류) |
| `server` | 5xx | 텔레그램 서버 오류 |
| `bad_response` | 3xx, 그 외 4xx, JSON이 아님 | 예상하지 못한 응답 |

**토큰이 새는 경로와 대응** (Go 1.27.5 소스에서 확인)

| 경로 | 대응 |
| --- | --- |
| `Client.Do` 의 에러는 `*url.Error` 이고 URL 경로를 그대로 담는다. 비밀번호만 가린다 | 에러를 감싸거나 출력하지 않는다. `errors.As`, `errors.Is` 로 종류만 골라 `SendError` 를 새로 만든다 |
| 요청을 만들 때의 URL 해석 에러도 주소를 담는다 | 토큰을 설정 검증에서 `[A-Za-z0-9:_-]+` 로 제한한다. 남는 에러도 고정 문구로 바꾼다 |
| 리다이렉트를 따라가면 https끼리는 `Referer` 에 이전 주소가 들어간다 | `CheckRedirect` 가 `http.ErrUseLastResponse` 를 반환한다. 3xx는 실패다 |
| `GODEBUG=http2debug=1` 이면 HTTP/2 요청 경로를 로그로 찍는다 | 이 클라이언트만 `Transport.Protocols` 를 HTTP/1로 제한한다 |
| 텔레그램의 `description` | 외부 문자열이므로 로그와 화면에 넣지 않는다. HTTP 상태 코드와 `Reason` 만 남긴다 |
| 설정 출력 | 토큰과 대화 ID 모두 `config.Secret` 이라 가려진다 |

`HTTPS_PROXY` 는 그대로 따른다. https는 프록시에 접속할 주소만 알리므로 토큰이 보이지 않는다.

### 3.7 설정 항목

| 키 | 환경변수 | 기본값 | 검증 규칙 |
| --- | --- | --- | --- |
| `alerts.rules` | 없음 | 3.2의 3개 | 3.2 |
| (YAML 금지) | `PULSE_TELEGRAM_BOT_TOKEN` | 없음 | 영문·숫자·`:`·`_`·`-` |
| (YAML 금지) | `PULSE_TELEGRAM_CHAT_ID` | 없음 | 0이 아닌 64비트 정수(그룹은 음수), 또는 `@이름`(영문·숫자·`_`) |
| (YAML 금지) | `PULSE_TELEGRAM_API_URL` | `https://api.telegram.org` | 기본값, 또는 `http://루프백IP:포트` 만. 경로·쿼리·사용자 정보 금지 |

- **대화 ID는 토큰과 짝**이고 개인을 가리킬 수 있어 토큰과 같이 환경변수로만 받는다. `.env.example` 에 두 이름을 적는다.
- **API 주소**: 자유롭게 열면 오타나 잘못 베낀 설정이 토큰을 남의 서버나 평문으로 보낸다. 테스트에 필요한 루프백만 허용하면 토큰이 이 컴퓨터를 벗어나지 않는다. `localhost` 는 이름 해석에 의존하므로 받지 않는다. 기본값이 아니면 시작할 때 `warn` 을 남긴다. `.env.example` 에는 넣지 않고 이 문서에만 적는다.
- **토큰과 대화 ID가 모두 있어야 보낸다.** 하나라도 없으면 서버는 정상 실행되고 평가와 화면 표시도 계속된다. 시작 로그에 `warn` 으로 빠진 환경변수 이름을 남기고 대시보드에 `꺼짐` 으로 표시한다. 토큰만 넣어 둔 기존 설치가 갱신 후 실행되지 않는 일을 막는다. 형식이 틀리면 코드 2로 끝낸다.

**대화 ID 확인 방법** (README에 적는다): 봇은 먼저 말을 걸 수 없으므로, 봇에게 메시지를 보내거나 그룹에 봇을 넣고 메시지를 쓴다. 그다음 아래를 실행해 `chat.id` 를 찾는다. 토큰이 셸 기록과 프로세스 목록에 남지 않는 형태다. 수신 메시지는 최대 24시간 보관되고, 웹훅을 쓰는 봇에서는 동작하지 않는다.

```bash
set -a; . ./.env; set +a
printf 'url = "https://api.telegram.org/bot%s/getUpdates"\n' "$PULSE_TELEGRAM_BOT_TOKEN" | curl -sS -K -
```

**`-test-telegram`** (질문 4): 시험 메시지 하나를 보내고 끝내는 플래그다. 성공은 코드 0, 실패는 `Reason` 과 코드 1, 설정 누락은 코드 2다. DB와 포트를 열지 않는다.

### 3.8 재시작과 상태 저장

메모리에만 두면 재시작할 때마다 같은 경고가 다시 가고, 꺼져 있는 동안의 복구를 알리지 못한다. **같은 DB의 새 버킷에 저장한다**(질문 3).

| 버킷 | 키 | 값 |
| --- | --- | --- |
| `alert` | `state` | JSON |

```json
{"version": 1,
 "active": [{"name": "디스크 사용률", "metric": "disk.used_percent", "label": "/",
   "condition": "90 % 이상", "since": "2026-12-23T05:03:20Z", "last_notified": "2026-12-23T05:03:20Z"}],
 "outbox": [{"kind": "firing", "name": "...", "label": "/", "at": "...", "value": 92.3}]}
```

- **저장 형식 버전은 1 그대로다.** `checkFormat` 은 기존 버킷 5개와 버전만 확인하고 모르는 버킷은 무시한다. 이전 바이너리도 이 파일을 열 수 있다. 버킷은 처음 쓸 때 만든다.
- **경고 상태와 보내지 못한 목록만 저장한다.** 지속 중과 복구 확인 중은 저장하지 않고 처음부터 센다. 재시작이 `for` 보다 잦으면 경고가 나오지 않는다(한계).
- 바뀔 때만 쓴다. 평가 고루틴은 `SaveAlerts` 로 최신 값을 맡기고, `Writer` 가 배치를 저장한 뒤 별도 트랜잭션으로 쓴다. 저장이 실패하면 값을 들고 있다가 다음 저장 때 다시 쓴다. 지표 저장의 성공 여부에는 영향을 주지 않는다.
- 읽지 못하거나 모르는 버전이면 `warn` 을 남기고 빈 상태로 시작한다. 알림 상태 때문에 서버가 멈추지 않게 한다.

| 상황 | 동작 |
| --- | --- |
| 경고 중 재시작, 아직 초과 | 새 [경고] 없음. 쿨다운은 벽시계로 이어서 센다. 시계가 뒤로 갔으면 0부터 센다 |
| 꺼진 동안 정상으로 돌아옴 | 켜진 뒤 `for` 동안 정상이면 [복구] |
| 꺼진 동안 대상이 사라짐 | `max(for, 3 × 주기)` 뒤 [종료] |
| 규칙의 기준만 바뀜 | 상태를 이어받고 새 기준으로 평가 |
| 규칙이 없어지거나 지표가 바뀜 | 보내지 못한 것까지 알림 없이 지운다. `info` 로그 |
| 텔레그램 설정 없이 경고가 됐다가 설정 후 재시작 | `last_notified` 가 비어 있으므로 [경고]를 보낸다 |
| 저장 전에 강제 종료, 또는 저장 실패 중 재시작 | 마지막으로 저장된 상태로 돌아간다. 알림이 한 번 더 가거나 `for` 만큼 늦을 수 있다 |

### 3.9 시작과 종료, 장애 격리

- **시작**: DB 열기 → `AlertState` 읽기 → 포트 열기 → `Writer`, `Collector`, `Manager` → HTTP.
- **종료**: 신호를 받으면 수집과 `Manager.Run` 을 함께 멈추고, **둘 다 끝난 뒤** `Writer` 를 취소한다. 그래야 마지막 상태가 마지막 저장에 들어간다. 나머지 순서와 제한 시간은 1단계와 같다.

| 장애 | 영향 |
| --- | --- |
| 텔레그램 응답 없음, 네트워크 끊김 | 발송 고루틴만 기다린다. 목록은 100개로 막힌다. 평가, 수집, 저장, 화면은 그대로다 |
| 디스크가 응답하지 않음 | `Writer` 만 멈춘다. 평가와 발송은 계속되어 저장 지연을 알린다 |
| 수집이 멈춤 | 평가는 계속되어 수집 멈춤을 알린다 |
| 느린 브라우저 | `Manager.Status` 의 복사본만 읽는다 |

새 고루틴은 평가와 발송 2개이고 둘 다 `ctx` 로 끝난다. `CLAUDE.md` 의 고루틴 예외는 늘리지 않는다.

### 3.10 메시지

**`parse_mode` 를 쓰지 않고 일반 텍스트로 보낸다.** 마운트 경로와 규칙 이름에 `_`, `<` 가 있어도 이스케이프할 필요가 없고, 잘못된 서식 때문에 발송이 거부되지 않는다. 이름과 라벨의 출력할 수 없는 문자(줄바꿈 포함)와 잘못된 UTF-8은 `?` 로 바꾼다. 링크 미리보기는 끈다.

```text
[경고] web-1 · 디스크 사용률
대상: /data
현재 92.3 % (기준 90 % 이상, 5분 지속)
시작: 2026-12-23 14:03:20 KST
```

```text
[계속] web-1 · 디스크 사용률
대상: /data
현재 94.1 % (기준 90 % 이상)
시작: 2026-12-23 14:03:20 KST (4시간 5분째)
```

```text
[복구] web-1 · 디스크 사용률
대상: /data
현재 71.0 % (기준 90 % 이상)
경고: 2026-12-23 14:03:20 ~ 18:40:10 KST (4시간 36분)
```

```text
[경고] web-1 · 수집 실패
대상: 디스크 /backup
원인: 응답 없음 (5분 지속)
시작: 2026-12-23 14:03:20 KST
```

- [종료]는 `대상이 사라져 감시를 끝냅니다` 를 적는다. 복구로 표현하지 않는다.
- 시각은 `display.timezone` 으로 표시하고 날짜를 항상 적는다. 늦게 도착해도 언제 일인지 알 수 있다. "시작" 은 기준을 처음 넘은 시각이다.
- 여러 건이면 빈 줄로 나눠 한 메시지에 담는다.
- 값의 표기는 화면과 같게 한다. `web` 의 `formatPercent`, `formatBytes` 를 `collector` 의 `Unit` 옆으로 옮겨 함께 쓴다.

### 3.11 대시보드

```text
경고 2건: 디스크 사용률 /data 외 1건 · 마지막 수집 14:08:20 KST (2초 전)
경고: 디스크 사용률 /data  92.3 % (기준 90 % 이상) · 14:03:20 KST부터
경고: 수집 실패 디스크 /backup  응답 없음 · 14:04:10 KST부터
...
디스크     /data    92.3 %  =========-   ...   경고
...
알림 규칙  3개 · 값이 없는 규칙: 없음
텔레그램   정상 · 마지막 발송 14:08:21 KST
```

- 경고 목록은 `#status` 안, 요약 바로 아래에 둔다. 조작 요소는 넣지 않는다. 하나도 없으면 목록을 그리지 않는다.
- **요약 우선순위**: 오래됨 → **경고 n건** → 저장 실패 → 저장 지연 → 수집 실패 n건 → **알림 발송 실패** → 수집 중 → 모두 정상. 오래됨이 먼저인 이유는 그때 모든 값이 `-` 이기 때문이다. 경고 문구에는 계속 바뀌는 값을 넣지 않아 화면 낭독기가 10초마다 읽지 않는다.
- 지표 칸의 상태는 수집이 `정상` 이고 그 대상이 경고일 때만 `경고` 로 바꾼다. 95 %인 디스크 옆에 `정상` 이라고 적히지 않게 한다. 아래쪽의 `CPU 수집` 같은 수집 상태는 바꾸지 않는다.

| 상황 | 표시 |
| --- | --- |
| 복구 확인 중 | `경고(복구 확인 중)` |
| 경고인데 현재 값이 없음 | 목록에 `현재 값 없음 (기준 90 % 이상)`. 지표 칸은 수집 실패 이유를 그대로 표시 |
| 텔레그램 설정 없음 | `꺼짐: PULSE_TELEGRAM_CHAT_ID가 없습니다` (빠진 이름) |
| 아직 보낸 적 없음 | `발송 대기: 아직 보낸 알림이 없습니다` |
| 발송 실패 | `발송 실패: 토큰을 확인하세요 · 대기 2건 · 버림 0건` |

- **발송 실패는 텔레그램으로 알릴 수 없으므로** 화면과 로그가 유일한 통로다. 로그는 상태가 바뀔 때만 남긴다(실패 `warn`, 복구 `info`). 실패 중에 토큰·대화 ID처럼 사람이 고쳐야 하는 원인으로 바뀌면 한 번 더 남긴다.
- 모든 상태를 글자로 적고, 테두리 색은 보조로만 쓴다. CSP는 그대로이고 `style=` 을 쓰지 않는다. `app.js` 는 바꾸지 않는다.
- SSE는 경고 목록과 발송 상태가 바뀔 때도 보낸다(`statusChanged` 에 조건 추가).

### 3.12 파일별 변경

| 파일 | 변경 |
| --- | --- |
| `internal/alert/`, `internal/notify/` | 3.1의 파일. `doc.go` 의 "3단계에서 구현한다" 문구 정리 |
| `internal/config/config.go`, `file.go` | 3.7의 항목. `-print-config` 에 규칙(기간은 문자열), 대화 ID(가림), API 주소 |
| `internal/collector/metrics.go` | 값 표기 함수, 라벨이 있는 지표인지 알려주는 함수 |
| `internal/storage/store.go`, `bolt.go`, `format.go`, `writer.go` | `alert` 버킷 읽기·쓰기, `SaveAlerts`, `Delayed` |
| `internal/web/handler.go`, `dashboard.go`, `events.go`, `index.templ`, `index_templ.go` | `StatusData.Alerts`, 3.11 |
| `web/static/app.css` | 경고 목록 |
| `cmd/pulse-server/main.go` | `Manager` 연결, 종료 순서, `-test-telegram` |
| `pulse.example.yaml`, `.env.example`, `README.md` | 규칙, 환경변수 이름, 대화 ID 확인 방법, 진행 상황 |
| `go.mod`, `Makefile`, `.golangci.yml`, `app.js`, `/api/v1/*` | 바꾸지 않는다 |

기존 테스트 중 가짜 `Store` 를 쓰는 것은 메서드를 추가한다. `TestSecretsNeverAppearInOutput` 은 토큰만 넣으므로 발송하지 않는다.

### 3.13 테스트 전략

**자동 테스트와 QA는 실제 텔레그램 API를 부르지 않는다.** 토큰은 가짜 값만 쓴다. 토큰과 대화 ID를 함께 넣는 테스트는 반드시 `PULSE_TELEGRAM_API_URL` 을 루프백으로 지정한다.

| 대상 | 방법 |
| --- | --- |
| 전이 | 3.3의 표 16칸과 경계(`for` 1초 전후, `3 × 주기` 전후)를 테이블 테스트 |
| 평가·발송 루프, 쿨다운, 백오프, 시계 점프 | `testing/synctest` 와 가짜 `Sender`. 실제 네트워크 대기는 가짜 시계를 막으므로 넣지 않는다 |
| 텔레그램 클라이언트 | `httptest` 서버: 요청 형식, 상태 코드별 분류, 리다이렉트, 큰 응답, 느린 응답, 끊긴 연결. TLS 서버로 HTTP/1만 쓰는지 확인 |
| 토큰 유출 | 모든 실패에서 에러의 `%v`, `%+v`, `%#v`, 로그, 화면에 토큰이 없는지 확인 |
| 상태 저장 | 실제 bbolt 파일: 이전 형식 파일 열기, 버킷이 추가된 파일의 지표 조회, 손상된 JSON, 저장 실패 후 재시도 |
| 전체 연결 | `run` 과 `httptest` 서버로 경고 → 재시작 → 복구 |

**mock 서버**: `go run ./internal/tools/telegrammock -listen 127.0.0.1:18090 [-script 429:3,500,200]`. 받은 요청마다 시각, 메서드, 경로의 토큰을 가린 값, 본문을 JSON 한 줄로 출력한다. `-script` 는 응답을 차례로 정하고(`429:3` 은 `retry_after` 3초), 끝나면 200을 준다. 루프백 외의 주소는 거부한다.

## 4. 작업 분할

작업마다 반나절 이내이고, 해당 테스트를 포함한다.

| 작업 | 내용 | 의존 |
| --- | --- | --- |
| T1 | 규칙 타입·검증·기본 규칙, 설정 4개, 예시 파일 | 승인 |
| T2 | 전이 함수와 표 전체 테스트 | 승인 |
| T3 | `alert` 버킷, `SaveAlerts`, `Delayed` | 승인 |
| T4 | 텔레그램 클라이언트, 오류 분류, 토큰 유출 테스트, mock 서버 | T1 |
| T5 | `Manager` 평가: 관측, 수집·저장 실패, 저장 형식과 복원 | T1, T2 |
| T6 | `Manager` 발송: 목록, 묶기, 재시도, 메시지 | T4, T5 |
| T7 | `cmd` 연결, 종료 순서, `-test-telegram`, 전체 연결 테스트 | T3, T6 |
| T8 | 대시보드, SSE 조건, CSS | T5 |
| T9 | 자원 측정, README | T7, T8 |

## 5. 완료 기준

전제: 저장소 루트에서 `make tools`, `make build` 를 마쳤다. 서버는 임시 폴더의 DB와 `PULSE_HOST_NAME=qa`, `PULSE_LISTEN=127.0.0.1:18080`, `PULSE_COLLECT_INTERVAL=5s`, `PULSE_TELEGRAM_BOT_TOKEN=123456:QA-FAKE-TOKEN`, `PULSE_TELEGRAM_CHAT_ID=1001`, `PULSE_TELEGRAM_API_URL=http://127.0.0.1:18090` 으로 띄우고 mock 서버를 먼저 켠다. `B=http://127.0.0.1:18080`. 테스트 이름은 이 표대로 만들고 `no tests to run` 이면 실패다.

**시험 규칙 R**: 이름 `시험`, `mem.used_percent`, `above`, 기준 `0`, `for: 5s`, `cooldown: 1m`. 항상 경고가 된다. **R100** 은 R에서 기준만 `100` 으로 바꾼 것으로, 메모리를 완전히 쓰지 않는 한 정상이다.

| AC | 명령·입력 | 기대 결과 |
| --- | --- | --- |
| AC1 | `make lint`, `make test`, `make generate-check`, `CGO_ENABLED=0 GOOS=linux` 의 amd64·arm64 빌드 | 모두 코드 0, 지적·레이스 0건. `git diff go.mod go.sum` 변경 없음 |
| AC2 전이 | `go test -race -count=1 -run '^TestTransition' -v ./internal/alert` | 통과. 3.3의 표 16칸, `for`·쿨다운·`3 × 주기` 의 경계, 기준 근처에서 100회 오르내릴 때 [경고] 최대 1건 |
| AC3 평가·발송 | `go test -race -count=1 -run '^TestManager' -v ./internal/alert` | 통과. 라벨별 상태, 수집 실패·저장 지연·수집 멈춤, 마운트 해제 [종료], 벽시계 ±1일 점프에 알림 없음, 목록 100개 상한과 버림 수, 4,000 단위 분할, 순서 유지, `Sender` 가 멈춘 동안에도 평가 계속 |
| AC4 클라이언트 | `go test -race -count=1 -run '^TestTelegram' -v ./internal/notify` | 통과. 3.6의 `Reason` 전부, `retry_after`, 리다이렉트 대상이 받은 요청 0건, HTTP/1만 사용, 모든 에러에 토큰 0회 |
| AC5 경고·재알림 | 규칙 R 하나로 시작해 150초 실행 | mock이 받은 요청: [경고] 정확히 1건(시작 후 20초 이내), [계속] 정확히 2건(각각 앞의 알림에서 60 ± 10초). `chat_id`, `text`, 링크 미리보기 끔이 3.6과 같고 `parse_mode` 없음 |
| AC6 재시작 | AC5의 서버를 SIGINT로 끄고 바로 R로 다시 켜 40초, 다시 끄고 R100으로 켜 40초 | 두 번째 실행에서 [경고] 0건. 세 번째 실행에서 [복구] 정확히 1건, [경고] 0건 |
| AC7 강제 종료 | [경고]를 받은 뒤 10초 지나 `kill -9`, 같은 설정으로 재시작해 40초 | [경고] 0건 |
| AC8 텔레그램 장애 | mock 없이 R로 시작, 60초 뒤 `/api/v1/status` 와 `/fragments/status`. 그다음 mock을 켠다 | 저장 `up`, `queued_batches` 0, 메모리 점이 9개 이상. 화면에 `발송 실패`, 대기 1건. mock을 켠 뒤 70초 안에 [경고] 1건이 도착하고 화면이 `정상` |
| AC9 429·5xx | `-script 429:3,500,200` | 두 번째 요청은 첫 응답 3초 이후, 세 번째는 그 뒤 1초 이상. [경고] 본문이 같은 요청 3건, 이후 중복 없음 |
| AC10 장애 중 종료 | mock 없이 R로 20초 실행 후 SIGTERM, 따로 응답하지 않는 서버(`nc -lk 127.0.0.1 18090`)로 같은 시험. mock을 켜고 재시작 | 2초 안에 코드 0, 로그 순서는 1단계와 같음. 재시작 후 보내지 못한 [경고]가 정확히 1건 도착 |
| AC11 수집 실패 | macOS에서 `PATH=/nonexistent`, `rules: []`, 6분 실행. Linux는 `HOST_PROC=/nonexistent` | 5분이 지난 뒤 `수집 실패`, `네트워크` 를 담은 [경고] 1건. 5분 전에는 0건(Linux는 `CPU`, `메모리` 등이 한 메시지로 묶임) |
| AC12 설정 오류 | 3.2와 3.7의 항목마다 잘못된 값 하나씩, 규칙 21개, 라벨 없는 지표에 `label`, `PULSE_TELEGRAM_API_URL=https://example.com`, `http://localhost:1` | 모두 코드 2, 항목 이름 포함, 입력값 없음, DB 파일이 생기지 않음 |
| AC13 설정 없음 | 대화 ID를 빼고 R로 30초 실행 | 서버 정상. mock 요청 0건. 화면에 경고 1건과 `꺼짐`, 빠진 환경변수 이름. 로그 `warn` 1건 |
| AC14 토큰 유출 | `PULSE_LOG_LEVEL=debug`, `GODEBUG=http2debug=2` 로 AC8, AC9와 401·403·302 응답을 재현한 전체 로그, `-print-config`, `$B/`, `$B/events`, `/api/v1/status` | `QA-FAKE-TOKEN` 0회. `-print-config` 에 토큰과 대화 ID가 가려짐 |
| AC15 화면 | `go test -race -count=1 -run '^TestDashboard' -v ./internal/web`. 따로 R 실행 중 `curl $B/fragments/status`, `$B/` | 3.11의 표시와 우선순위 전부. 요약 `경고 1건: 시험`, 메모리 칸 `경고`. CSP가 정확히 `default-src 'self'`, `style=` 0개 |
| AC16 이전 DB | 2단계 바이너리(`be0b2f9`)로 만든 DB를 새 바이너리로 열어 R을 실행하고, 같은 DB를 다시 2단계 바이너리로 연다 | 둘 다 정상 실행. 기존 점이 그대로 조회됨 |
| AC17 자원 | 10초 주기, 기본 규칙, 빈 DB로 5분 실행 후 SIGINT(1단계 AC12와 같은 측정) | CPU 1% 미만(코어 1개 기준), 최대 RSS 50 MB 이하 |
| AC18 시험 발송 | `-test-telegram` 을 mock 정상, mock 401(`-script 401`), 대화 ID 없음으로 실행 | 코드 0과 요청 1건, 코드 1과 `auth`, 코드 2. DB 파일이 생기지 않음 |

**사용자 직접 확인** (QA 판정에 넣지 않고 "미검증" 으로 적는다): 실제 봇 토큰과 대화 ID로 시험 메시지, [경고], [복구]가 휴대폰에 도착하는지, 한글과 줄바꿈이 제대로 보이는지. **[브라우저]** 경고 목록의 360px 폭, 다크 모드, 흑백에서의 구별은 메인 세션이 확인한다.

기록만 하는 항목: 바이너리 크기 증가, 상태 저장 1회의 시간, 경고 343건일 때의 화면 조각 크기.

## 6. 리스크와 미확인

| 리스크 | 대응 |
| --- | --- |
| **토큰 유출** | 3.6의 경로별 대응. AC4, AC14 |
| **알림 폭주** | `for` 의 양방향 적용, 쿨다운, 묶기, 3초 간격, 목록 100개. AC2, AC3 |
| **알림이 오지 않는 것을 모름** | 발송 상태를 화면과 로그에 표시하고 `-test-telegram` 으로 미리 확인한다. 화면을 보지 않으면 모를 수 있다 |
| 서버나 Pulse 자체가 죽으면 아무 알림도 없음 | 이 단계에서는 막을 수 없다. README에 적는다. 외부에서 `/healthz` 를 확인하는 방법이 필요하면 따로 설계한다 |
| 호스트 이름, 마운트 경로, 지표 값이 텔레그램 서버로 나감 | 알림의 목적상 피할 수 없다. 설정해야만 보내고 README에 적는다 |
| 텔레그램이 특정 본문만 계속 거부하면 뒤의 알림도 막힘 | 일반 텍스트, 길이 제한, 문자 정리로 원인을 없앤다. 그래도 생기면 화면에 실패로 나온다 |
| 같은 메시지가 두 번 갈 수 있음 | 응답 유실과 강제 종료 때만 생긴다. 빠뜨리는 것보다 낫다 |
| 기본 규칙이 환경에 맞지 않음 | YAML에서 바꾸거나 `[]` 로 끈다. macOS의 메모리 사용률은 Linux와 의미가 달라 자주 울릴 수 있다 |

**미확인**

- 실제 텔레그램 API의 동작 전부. 문서로만 확인했고 호출하지 않았다.
- 401, 403, 404와 "대화를 찾을 수 없음" 이 어떤 상태 코드로 오는지. 공식 문서에 목록이 없다. 분류가 틀려도 재시도와 표시는 동작하고 문구만 부정확해진다.
- 4,096자를 세는 단위(문자, UTF-16). 가장 엄격한 쪽으로 계산한다.
- `retry_after` 의 최댓값. 1시간에서 자른다.
- YAML 라이브러리가 `rules: []` 와 빈 `rules:` 를 구별해 주는지. T1에서 테스트로 확인한다.
- 디스크가 멈춘 상태에서의 상태 저장과 종료. 가짜 `Store` 로만 재현한다.

## 7. 결정 사항 (2026-12-23, 추천안대로 확정)

네 가지 모두 확정한 안은 `CLAUDE.md` 를 바꾸지 않는다.

| # | 질문 | 확정한 안 | 근거와 대안 | 되돌리기 어려움 |
| --- | --- | --- | --- | --- |
| 1 | 기본 규칙을 둘지, 값은 무엇으로 할지 | **둔다.** CPU·메모리 90 % 10분, 디스크 90 % 5분, 재알림 4시간 | 설정을 하지 않은 서버도 가장 흔한 문제를 알린다. 텔레그램을 설정하기 전에는 화면에만 나온다. 대안은 규칙을 직접 적게 하는 것인데, 빠뜨려도 조용해서 알아채기 어렵다 | 아니요 |
| 2 | 수집·저장 실패도 알릴지 | **항상 알린다.** 5분 지속, 재알림 4시간, 설정 없음 | 수집이 죽으면 임계값 규칙은 조용해지므로 "알림 없음 = 정상" 이 깨진다. 대안은 켜고 끄는 설정을 두는 것이다. 계속 실패하는 항목이 있는 환경에서 불편하면 추가한다 | 아니요 |
| 3 | 알림 상태를 DB에 저장할지 | **저장한다.** 새 버킷 하나, 형식 버전은 1 그대로 | 재시작할 때 중복 경고와 놓친 복구를 막는다. 대안은 메모리만 쓰는 것이다. 코드는 줄지만 배포할 때마다 진행 중인 경고가 다시 가고, 재시작 사이의 복구는 영영 알리지 못한다 | 약간. 버킷이 남지만 이전 버전이 무시한다 |
| 4 | 시험 발송 플래그 `-test-telegram` 을 넣을지 | **넣는다** | 토큰이나 대화 ID가 틀린 것을 실제 장애 때 처음 알게 되는 일을 막는다. 대안은 기준이 0인 임시 규칙을 적어 확인하고 지우는 것이다 | 아니요 |

## 8. 근거 링크 (모두 2026-12-23 확인)

- 텔레그램: [Bot API 10.5](https://core.telegram.org/bots/api)([요청과 응답](https://core.telegram.org/bots/api#making-requests), [sendMessage](https://core.telegram.org/bots/api#sendmessage), [ResponseParameters](https://core.telegram.org/bots/api#responseparameters), [LinkPreviewOptions](https://core.telegram.org/bots/api#linkpreviewoptions), [getUpdates](https://core.telegram.org/bots/api#getupdates)), [전송 제한 FAQ](https://core.telegram.org/bots/faq), [봇은 먼저 대화를 시작할 수 없음](https://core.telegram.org/bots), [토큰 보관과 재발급](https://core.telegram.org/bots/features)
- Go: [net/http](https://pkg.go.dev/net/http), [client.go 1.27.5](https://github.com/golang/go/blob/go1.27.5/src/net/http/client.go)(`uerr`, `stripPassword`, `refererForURL`, `ErrUseLastResponse`), HTTP/2 디버그 로그와 `Transport.Protocols`, 루프백의 프록시 제외는 설치된 1.27.5 소스에서 확인, [testing/synctest](https://pkg.go.dev/testing/synctest)
- 지속 시간 방식: [Prometheus alerting rules](https://prometheus.io/docs/prometheus/latest/configuration/alerting_rules/)
