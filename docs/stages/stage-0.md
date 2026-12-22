# Stage 0: 기반

> 상태: **사용자 승인** (2026-12-22), T1~T4 구현 완료. 저장소 최종 선택(T5, AC5)은 1단계 시작 전에 확정한다.

## 1. 목표

규칙에 맞는 Go 프로젝트 뼈대를 세팅하고 시계열 저장소를 결정한다.

## 2. 범위 / 범위 밖

**범위**: Go 모듈, 폴더 구조, Makefile, 린트·테스트, 빈 HTTP 서버, templ + HTMX 샘플, 설정 로드, 저장소 결정 문서

**범위 밖**: 지표 수집, 저장소 구현, 차트, 알림, 에이전트 통신, 인증, SSE

## 3. 설계

### 3.1 도구와 라이브러리

모두 2026-12-22에 공식 출처에서 확인했다.

| 항목 | 고정 버전 | 유지보수 상태 | 설치·포함 방법 |
| --- | --- | --- | --- |
| Go | 1.27.5 | 최신 stable ([다운로드](https://go.dev/dl/)) | 설치되어 있음. `go.mod` 에 `go 1.27.5` |
| templ | v0.3.1118 (2026-11-12) | 활발. 아직 v1 이전 ([릴리스](https://github.com/a-h/templ/releases), [패키지](https://pkg.go.dev/github.com/a-h/templ)) | `go get -tool github.com/a-h/templ/cmd/templ@v0.3.1118`, 실행은 `go tool templ` ([설치 문서](https://templ.guide/quick-start/installation/)) |
| HTMX | 2.0.11 (2026-11-01) | 무기한 지원 ([공지](https://four.htmx.org/announcements/2026-08-28-htmx-4.0.0-is-released), [문서](https://htmx.org/docs/)) | `htmx.min.js` 를 `web/static/` 에 커밋하고 embed |
| golangci-lint | v2.16.0 (2026-12-09) | 활발. Go 1.27은 v2.13.0부터 지원 ([변경 기록](https://golangci-lint.run/docs/product/changelog/)) | 공식 설치 스크립트로 `.tools/` 에 설치 |
| YAML | `go.yaml.in/yaml/v4` v4.0.0 (2026-11-04) | YAML 공식 조직이 관리하는 안정판 ([저장소](https://github.com/yaml/go-yaml), [버전 목록](https://pkg.go.dev/go.yaml.in/yaml/v4?tab=versions)) | 일반 의존성 |

선택 이유:

- **YAML**: 널리 쓰이던 `gopkg.in/yaml.v3` 의 저장소 [go-yaml/yaml](https://github.com/go-yaml/yaml)은 **2025-04-01에 보관(archive)됐고 유지보수 중단이 명시되어 있다. 쓰지 않는다.** 후속인 `go.yaml.in/yaml` 은 v3가 보안 수정만 받고 v4에서 개발이 이어지므로 새 프로젝트는 v4로 시작한다. 대안 `goccy/go-yaml` 은 v1.19.2(2026-01-08)가 최신이다.
- **HTMX 2**: 4.0.2가 나와 있지만 npm `latest` 는 2027년 초까지 2.x로 유지되고 2.x는 무기한 지원된다. 4.x는 속성 상속, 오류 응답 처리, SSE 확장이 바뀌었다([이전 안내](https://four.htmx.org/migration-guide-htmx-4/)). SSE를 처음 쓰는 2단계 설계에서 버전을 한 번 더 검토한다.
- **golangci-lint를 `go tool` 로 쓰지 않는 이유**: 공식 문서가 `go install` 과 `go tool` 방식을 권하지 않고 바이너리 설치를 권장한다([설치 문서](https://golangci-lint.run/docs/welcome/install/local/)). 설치 스크립트는 SHA-256 체크섬을 검증한다.
- **templ을 `go tool` 로 쓰는 이유**: 생성기와 런타임 버전이 `go.mod` 하나로 묶여 어긋나지 않는다. 전역 설치도 필요 없다.

**결정: 생성된 `*_templ.go` 는 커밋한다.** templ 공식 문서도 이 방식을 안내한다([CI 문서](https://templ.guide/developer-tools/cicd)). templ 없이도 `go build` 와 `go vet` 이 되고, 검수 때 실제로 컴파일되는 코드를 볼 수 있다. 대신 원본과 어긋날 수 있으므로 `make generate-check` 로 확인하고, 생성 파일은 손으로 고치지 않는다.

### 3.2 패키지 구조

```text
cmd/pulse-server/main.go     플래그, 설정 로드, 조립, 신호 처리, 종료 코드
cmd/pulse-agent/.gitkeep     4단계에서 구현
internal/config/             설정 로드·검증, Secret 타입
internal/web/                라우터, 핸들러, HTTP 서버 실행, *.templ, *_templ.go
internal/collector/doc.go    패키지 설명만 (1단계)
internal/storage/doc.go      패키지 설명만 (1단계)
internal/alert/doc.go        패키지 설명만 (3단계)
internal/notify/doc.go       패키지 설명만 (3단계)
web/embed.go                 package assets, static/ 을 embed
web/static/                  htmx.min.js, app.css, favicon.svg
deploy/.gitkeep              6단계에서 작성
Makefile, .golangci.yml, .gitignore, .env.example, pulse.example.yaml
```

- 의존 방향은 `cmd → internal/web, internal/config, web` 이다. `internal/web` 은 `config` 를 import하지 않고 필요한 값만 받는다.
- `go:embed` 는 상위 폴더(`..`)를 참조할 수 없어 `web/` 에 작은 Go 패키지를 둔다.
- **전역 변수 금지의 유일한 예외**: `go:embed` 는 패키지 수준 변수에만 쓸 수 있다. 변수는 비공개로 두고 `Static()` 함수로만 노출한다.
- 버전 정보는 전역 변수에 주입하지 않고 `runtime/debug.ReadBuildInfo` 로 읽는다.
- `.gitignore` 에는 `bin/`, `.tools/`, `.env`, `pulse.yaml`, `data/` 를 넣는다.

### 3.3 핵심 인터페이스

```go
// internal/config
type LookupEnv func(key string) (string, bool)

// Load는 기본값 → YAML → 환경변수 순으로 합치고 검증한다.
// path가 비어 있으면 YAML을 건너뛴다. 검증 오류는 모아서 한 번에 반환한다.
func Load(path string, lookup LookupEnv) (Config, error)

type Config struct {
	Server   ServerConfig
	Log      LogConfig
	Display  DisplayConfig
	Telegram TelegramConfig // BotToken Secret
	Agent    AgentConfig    // Token Secret
}

type Secret struct{ /* 비공개 값 */ }

func NewSecret(value string) Secret
func (s Secret) Reveal() string // 원문이 필요한 곳에서만 호출
func (s Secret) IsSet() bool
func (s Secret) String() string
func (s Secret) GoString() string
func (s Secret) LogValue() slog.Value
func (s Secret) MarshalText() ([]byte, error)

// internal/web
type Deps struct {
	Logger   *slog.Logger
	Static   fs.FS
	Location *time.Location
	Now      func() time.Time
}

func NewHandler(d Deps) (http.Handler, error)
func NewServer(addr string, h http.Handler) *http.Server

// Serve는 ctx가 취소되면 shutdownTimeout 안에 종료하고 반환한다.
func Serve(ctx context.Context, srv *http.Server, ln net.Listener, shutdownTimeout time.Duration, log *slog.Logger) error

// web (package assets)
func Static() (fs.FS, error)

// cmd/pulse-server
func run(ctx context.Context, args []string, lookup config.LookupEnv, stdout, stderr io.Writer) error
```

**저장소 인터페이스 (1단계용 초안, 0단계에서는 코드로 만들지 않는다)**

```go
// internal/storage
type SeriesKey struct {
	Host   string
	Metric string // 예: cpu.usage_percent
	Label  string // 예: 마운트 경로, 인터페이스 이름. 없으면 ""
}

type Sample struct {
	Key   SeriesKey
	Value float64
}

// Batch는 한 호스트의 한 수집 주기다. 전부 저장되거나 전부 저장되지 않는다.
type Batch struct {
	Host    string
	At      time.Time // UTC
	Samples []Sample
}

type Query struct {
	Key      SeriesKey
	From, To time.Time     // [From, To), UTC
	Step     time.Duration // 0이면 원본, 아니면 간격별 집계
}

type Point struct {
	At            time.Time
	Avg, Min, Max float64
}

type Store interface {
	Append(ctx context.Context, b Batch) error
	Range(ctx context.Context, q Query) ([]Point, error)
	Series(ctx context.Context, host string) ([]SeriesKey, error)
	Close() error
}
```

보존 정리와 다운샘플링 메서드는 5단계에서 추가한다. 저장소 비교는 [001-storage.md](../decisions/001-storage.md)를 본다.

### 3.4 데이터 흐름

```text
0단계:   설정(기본값 → YAML → 환경변수) → 검증 → HTTP 서버
         브라우저 → GET /                 → 전체 페이지 (templ)
         브라우저 → GET /fragments/status → HTML 조각 → HTMX가 해당 영역만 교체
1단계부터: collector → storage.Append → storage.Range → web / alert
```

| 경로 | 응답 |
| --- | --- |
| `GET /healthz` | 200, `application/json`, `{"status":"ok"}`, `Cache-Control: no-store` |
| `GET /` | 200, 전체 HTML. 5초마다 자동 갱신되는 상태 영역과 수동 갱신 버튼 |
| `GET /fragments/status` | 200, `<html>` 없는 조각. 서버 시각(설정 타임존)과 가동 시간 |
| `GET /static/*` | embed된 파일. 폴더 목록은 보여주지 않음 |
| 그 외 경로 / 허용되지 않은 메서드 | 404 / 405 |

모든 HTML 응답에 `Content-Security-Policy: default-src 'self'` 와 `X-Content-Type-Options: nosniff` 를 붙인다. HTMX는 기본으로 인라인 스타일을 넣고 eval을 허용하므로 `includeIndicatorStyles` 와 `allowEval` 을 `false` 로 설정한다.

### 3.5 설정 항목

| 키 | 환경변수 | 기본값 | 검증 규칙 |
| --- | --- | --- | --- |
| `server.listen` | `PULSE_LISTEN` | `127.0.0.1:8080` | `호스트:포트` 형식. **루프백 주소만 허용** (인증이 생기는 6단계까지) |
| `server.shutdown_timeout` | `PULSE_SHUTDOWN_TIMEOUT` | `10s` | 1초 이상 60초 이하 |
| `log.level` | `PULSE_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `log.format` | `PULSE_LOG_FORMAT` | `text` | `text`, `json` |
| `display.timezone` | `PULSE_TIMEZONE` | `Asia/Seoul` | `time.LoadLocation` 성공 |
| (YAML 금지) | `PULSE_TELEGRAM_BOT_TOKEN` | 없음 | 선택. 0단계에서는 읽기와 마스킹만 |
| (YAML 금지) | `PULSE_AGENT_TOKEN` | 없음 | 선택. 0단계에서는 읽기와 마스킹만 |

- **우선순위**: 환경변수 > YAML > 기본값. 빈 환경변수는 설정하지 않은 것으로 본다.
- **설정 파일 위치**: `-config` 플래그 > `PULSE_CONFIG` > 현재 폴더의 `pulse.yaml`. 앞의 두 방법으로 지정한 파일이 없으면 오류, 기본 위치에 없으면 기본값으로 실행한다.
- **모르는 키는 오류**로 처리한다(`WithKnownFields`). 오타와 YAML에 적은 토큰이 여기서 걸린다. 오류에는 키 이름만 담고 값은 담지 않는다.
- **`.env`**: 서버가 직접 읽지 않는다. 개발에서는 `make dev` 가, 운영에서는 systemd `EnvironmentFile`(6단계)이 환경변수로 넣는다.
- `time/tzdata` 를 포함해 타임존 데이터가 없는 서버에서도 동작하게 한다.
- `-print-config` 는 최종 설정을 마스킹된 JSON으로 출력하고 종료한다.

### 3.6 비밀값 마스킹

- 토큰은 `string` 이 아닌 `config.Secret` 타입으로만 다룬다. 값이 있으면 `[REDACTED]`, 없으면 `(unset)` 으로 출력한다. 앞뒤 일부 글자나 길이도 보여주지 않는다.
- `fmt`(`%v`, `%+v`, `%#v`, `%s`), `slog`(text, json), `encoding/json` 경로를 모두 테스트한다.
- `fmt` 는 비공개 필드의 메서드를 호출하지 않으므로 `Secret` 은 반드시 공개 필드에 둔다.
- 텔레그램 API는 URL에 토큰이 들어가 HTTP 오류 메시지로 새기 쉽다. 3단계 설계에서 따로 다룬다.

### 3.7 HTTP 서버 제한과 종료

| 항목 | 값 | 이유 |
| --- | --- | --- |
| `ReadHeaderTimeout` | 5초 | 느린 헤더 공격 차단 |
| `ReadTimeout` | 10초 | 요청 본문이 작음 |
| `WriteTimeout` | 15초 | 느린 클라이언트 격리. 2단계 SSE는 `ResponseController` 로 연결별 조정 |
| `IdleTimeout` | 60초 | 유휴 연결 정리 |
| `MaxHeaderBytes` | 64 KiB | 메모리 상한 |
| 종료 제한 시간 | 10초 | `server.shutdown_timeout` 으로 조정 |

종료 순서:

1. SIGINT 또는 SIGTERM을 받으면 `shutdown started` 를 기록하고 새 연결을 받지 않는다.
2. 진행 중인 요청을 제한 시간까지 기다린다.
3. 모두 끝나면 `shutdown complete` 를 기록하고 코드 0으로 종료한다. 시간을 넘기면 연결을 강제로 닫고 코드 1로 종료한다.
4. 종료 중에 신호를 한 번 더 받으면 즉시 종료한다.

종료 코드는 0 정상, 1 실행 오류, 2 설정 오류다.

### 3.8 Makefile과 린트

| 타깃 | 동작 |
| --- | --- |
| `make tools` | golangci-lint v2.16.0을 `.tools/` 에 설치 |
| `make generate` | `go tool templ generate` |
| `make generate-check` | 생성 전후의 `*_templ.go` 체크섬을 비교해 다르면 실패 |
| `make dev` | `.env` 가 있으면 불러온 뒤 generate, `go run ./cmd/pulse-server` |
| `make test` | `go test -race -count=1 ./...` |
| `make lint` | `go vet ./...` + `golangci-lint run` |
| `make build` | `CGO_ENABLED=0 go build -trimpath -o bin/pulse-server ./cmd/pulse-server` |

`.golangci.yml` 은 `version: "2"`, 기본 `standard` 묶음에 `bodyclose`, `contextcheck`, `errorlint`, `gochecknoglobals`, `gosec`, `noctx`, `sloglint` 를 더하고 `gofmt` 포맷터를 켠다. 생성 파일은 기본 설정으로 제외된다. `nolint` 에는 린터 이름과 이유를 반드시 적는다.

## 4. 작업 분할

| 작업 | 내용 | 의존 | 예상 |
| --- | --- | --- | --- |
| T1 | Go 모듈(`github.com/KiHwanY/pulse`) + 폴더 구조 + Makefile + golangci-lint 설정 + `.gitignore`·예시 설정 파일 | 승인 | 반나절 |
| T4 | config 패키지 (YAML + 환경변수, 검증, `Secret`, `-print-config`) + 테스트 | T1 | 반나절 |
| T2 | pulse-server 빈 HTTP 서버 + `/healthz` + 타임아웃 + graceful shutdown + 테스트 | T1, T4 | 반나절 |
| T3 | templ 컴포넌트 1개 + HTMX로 부분 갱신되는 샘플 페이지 + 정적 파일 embed + 테스트 | T2 | 반나절 |
| T5 | 저장소 결정 문서 (`docs/decisions/001-storage.md`) | 없음 | 작성 완료, 사용자 선택 대기 |

구현 순서는 T1 → T4 → T2 → T3이다. T5의 최종 선택은 0단계 구현을 막지 않지만 1단계 시작 전에는 필요하다.

## 5. 완료 기준

전제: 저장소 루트에서 실행하고, `make tools` 를 마쳤으며, 8080 포트가 비어 있다. AC3·AC4·AC6은 `make build` 로 만든 `bin/pulse-server` 를 직접 실행해 확인한다.

| AC | 명령·입력 | 기대 결과 |
| --- | --- | --- |
| AC1 | `make lint` | 종료 코드 0, 지적 0건 |
| AC2 | `make test` | 종료 코드 0, 레이스 0건. 테스트에 포함: 기본값, YAML 적용, 환경변수 우선, 모르는 키 거부, 잘못된 값 거부(설정 항목마다 1개 이상), 3.6의 모든 출력 경로 마스킹 |
| AC3 | `make build` 후 서버 실행, `curl -i http://localhost:8080/healthz` | `bin/` 에 실행 파일 1개. 시작 후 2초 안에 200과 `{"status":"ok"}` |
| AC4 | 실행 중 Ctrl+C(SIGINT), 따로 SIGTERM도 확인 | `shutdown started`, `shutdown complete` 로그. 요청이 없을 때 2초 안에 종료, 종료 코드 0. 처리 중인 요청은 끊기지 않고 완료(자동 테스트) |
| AC5 | `docs/decisions/001-storage.md` 확인 | 후보 3개 이상 비교표(배포 방식, 시계열 쿼리, 보존·다운샘플링, 성능, 라이선스), 추천안, 근거 링크, 사용자의 최종 선택 기록 |
| AC6 | 빈 임시 폴더로 바이너리만 복사해 실행. `curl` 로 `/`, `/fragments/status`, `/static/htmx.min.js` 요청 | 모두 200. `/` 는 `<html` 포함, 조각은 미포함. 외부 도메인을 가리키는 `src`·`href` 0개 |
| AC7 | 브라우저에서 `/` 를 열고 15초 대기 후 갱신 버튼 클릭 | 전체 새로고침 없이 시각이 2회 이상 바뀌고, 클릭 시 즉시 바뀜. 콘솔 오류(CSP 포함) 0건 |
| AC8 | `PULSE_TELEGRAM_BOT_TOKEN=test-secret-123` 과 `PULSE_LOG_LEVEL=debug` 로 `-print-config` 실행, 이어서 서버 실행·종료 | 전체 출력에서 `test-secret-123` 0회. 설정 출력에 `[REDACTED]` 표시 |
| AC9 | `PULSE_LISTEN=0.0.0.0:8080` 으로 실행 | 포트를 열지 않고 종료 코드 2. 오류 메시지에 `server.listen` 포함 |
| AC10 | `make generate-check` | 종료 코드 0 |
| AC11 | `CGO_ENABLED=0 GOOS=linux` 로 `GOARCH=amd64`, `arm64` 각각 `go build ./cmd/pulse-server` | 둘 다 종료 코드 0 |

기준값 없이 기록만 하는 항목: 바이너리 크기, 유휴 상태 메모리(RSS). 이후 단계의 비교 기준으로 쓴다.

## 6. 리스크·보안

| 리스크 | 대응 |
| --- | --- |
| 인증 없는 화면이 외부에 노출됨 | 루프백이 아닌 주소는 실행을 거부한다(AC9). 원격 서버는 SSH 터널로 접속한다 |
| 비밀값이 로그·커밋에 노출됨 | `Secret` 타입, YAML 토큰 거부, `.env` 는 `.gitignore`, 예시 파일에는 빈 값만 |
| 외부 웹페이지가 로컬 대시보드를 읽음 (DNS rebinding) | 0단계는 민감 정보와 변경 동작이 없다. 실제 지표를 보여주는 2단계에서 Host 헤더 검증을 넣는다 |
| 외부에서 받은 파일의 변조 | HTMX는 공식 문서의 SRI 해시(`sha384-2OatzQy1H+Zd/IIrjr1TcuDGqLXeHhbooAyJY1KdQMKnr4LZ22k31GBLdYKHmVjg`)와 대조한 뒤 커밋하고 버전과 출처를 남긴다. Go 모듈은 `go.sum` 으로 검증한다 |
| templ이 v1 이전이라 호환성이 깨질 수 있음 | 버전을 고정하고 업그레이드는 별도 커밋으로 한다. templ 코드는 `internal/web` 안에만 둔다 |
| YAML v4.0.0이 나온 지 약 7주밖에 안 됨 | 사용 범위를 `config` 패키지의 단순 디코딩으로 제한한다. 문제가 생기면 같은 조직의 v3로 바꾼다 |
| `go test -race` 는 Linux에서 C 컴파일러가 필요함 | 개발 환경(macOS)을 기준으로 하고, Linux CI를 만들 때 반영한다 |

**구현 중 확인할 것 (미확인)**: `gochecknoglobals` 가 `go:embed` 변수를 허용하는지. 지적되면 그 한 줄에만 이유를 적은 `nolint` 를 단다.

## 7. 열린 질문

| # | 질문 | 추천안 | 근거와 필요한 시점 |
| --- | --- | --- | --- |
| 1 | 저장소 최종 선택 | **bbolt + 자체 시계열 계층**, 차선은 Prometheus tsdb | [001-storage.md](../decisions/001-storage.md). 1단계 시작 전 |
| 2 | 모니터링 대상 서버 수와 OS | **Linux 5대 이하**(amd64·arm64)로 가정, 20대까지 여유 확인 | 용량 계산의 기준이다. 20대를 넘으면 저장소를 다시 비교한다. 1단계 시작 전 |
| 3 | 대시보드를 외부에 공개할지, 내부망 전용인지 | **6단계까지 로컬 전용 + SSH 터널** | 인증이 6단계에 있다. 더 일찍 다른 기기에서 접속해야 하면 인증을 앞당겨야 한다. 0단계 승인 시 |
| 4 | 기본 수집 주기 | **10초** (설정 가능, 1단계에서 범위 확정) | 실시간성이 충분하고 7일 원본이 시계열당 60,480점으로 감당할 만하다. 1단계 시작 전 |
| 5 | Go 모듈 경로 | **확정: `github.com/KiHwanY/pulse`** (2026-12-22) | 사용자가 만든 GitHub 공개 저장소 주소를 따른다. 대소문자를 그대로 쓴다 |
