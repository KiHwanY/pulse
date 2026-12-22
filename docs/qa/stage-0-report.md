# Stage 0 QA 보고서

- 일시: 2026-12-22 13:53 ~ 13:56 KST (실행 검증 시각)
- 환경: macOS 26.6 (25G72), arm64, Apple M5 Pro, 논리 CPU 15개, 메모리 48 GiB, Go 1.27.5 darwin/arm64, golangci-lint 2.16.0
- 대상: `main` 브랜치, HEAD `c7ce081` 위의 **커밋하지 않은 작업 트리** (바이너리 `vcs.modified=true`)
- 종합 판정: **실패**. 사유는 AC5의 "사용자의 최종 선택 기록"이 아직 없는 것 하나다(사용자가 1단계 시작 전에 정하기로 한 보류 항목). 구현 관련 기준(AC1~AC4, AC6~AC11)은 통과했다. AC7은 메인 세션의 확인 결과에 의존한다.

| 기준 | 결과 | 근거 |
| --- | --- | --- |
| AC1 `make lint` | 통과 | `go vet ./...` 후 `golangci-lint run` 출력 `0 issues.`, 종료 코드 0 |
| AC2 `make test` | 통과 | `go test -race -count=1 ./...` 종료 코드 0. `cmd/pulse-server`, `internal/config`, `internal/web` 모두 `ok`, 레이스 보고 없음. 요구 항목의 테스트 존재를 확인: 기본값·YAML·환경변수 우선(`TestLoadPrecedence`), 모르는 키(`TestLoadRejectsBadYAMLWithoutLeakingValues`), 설정 5개 항목의 잘못된 값(`TestLoadRejectsInvalidValues`), `fmt`·`slog` text/json·`encoding/json` 마스킹(`TestSecretIsMaskedOnEveryOutputPath`) |
| AC3 빌드·healthz | 통과 | `make build` 종료 코드 0, `bin/` 에 `pulse-server` 1개. 시작 0.464초 후 200. `curl -i` 결과 `HTTP/1.1 200 OK`, `{"status":"ok"}`. 리슨 주소 `127.0.0.1:8080` |
| AC4 종료 | 통과 | SIGINT, SIGTERM, 의사 터미널의 Ctrl+C 모두 `shutdown started` → `shutdown complete`, 종료 코드 0, 0.002~0.004초. 처리 중 요청 완료는 `TestServeFinishesInFlightRequest` PASS(`-race -v`) |
| AC5-1 비교표·추천안·링크 | 통과 | `docs/decisions/001-storage.md`: 후보 5개, 배포 방식·시계열 쿼리·보존·다운샘플링·성능·라이선스 행 있음. 추천안 A(bbolt + 자체 계층). 문서의 URL 19개를 `curl -L` 로 요청해 모두 200(링크 응답만 확인했고 본문 주장의 정확성은 검증하지 않음) |
| AC5-2 사용자의 최종 선택 기록 | **실패(미충족)** | 문서 상태가 `제안 (최종 선택은 사용자)` 이고 선택 기록이 없다. 설계 문서는 1단계 시작 전에 확정한다고 적고 있다 |
| AC6 단일 바이너리 | 통과 | 바이너리만 복사한 임시 폴더에서 실행(폴더 내용 `['pulse-server']`). `/`, `/fragments/status`, `/static/htmx.min.js` 모두 200. `/` 는 `<html` 포함, 조각은 미포함. `src`·`href` 는 `/static/favicon.svg`, `/static/app.css`, `/static/htmx.min.js` 뿐(외부 도메인 0개) |
| AC7 브라우저 동작 | 통과 (**메인 세션 확인**, QA는 브라우저를 직접 실행하지 않음) | 아래 "AC7 근거" 참고 |
| AC8 마스킹 | 통과 | `PULSE_TELEGRAM_BOT_TOKEN=test-secret-123`, `PULSE_LOG_LEVEL=debug` 로 `-print-config` 후 서버 실행·`/` 요청·종료. `text`, `json` 형식 각각 전체 출력에서 토큰 0회, `[REDACTED]` 2회 |
| AC9 외부 주소 거부 | 통과 | `PULSE_LISTEN=0.0.0.0:8080`: 종료 코드 2, `server.listen (PULSE_LISTEN): must be a loopback address ...`. 실행 중 `lsof` 반복 조회와 종료 후 조회에서 리슨 0건 |
| AC10 `make generate-check` | 통과 | 종료 코드 0, `updates=0`. 소스 수정 가능성을 피하려고 작업 트리의 복사본(scratchpad)에서 실행했고, 실행 후 `internal/` 은 원본과 차이 없음 |
| AC11 Linux 크로스 빌드 | 통과 | `CGO_ENABLED=0 GOOS=linux` 로 `amd64`, `arm64` 모두 종료 코드 0, `file` 결과 정적 링크 ELF |

## AC7 근거

메인 세션이 앱의 내장 브라우저로 실행해 전달한 결과다. QA가 재현한 것이 아니다.

- 15초 동안 서버 시각이 13:51:27 → 13:51:32 → 13:51:37 → 13:51:42 로 3회 변경
- 페이지에 심은 전역 표식이 유지됨(전체 새로고침 없음)
- 갱신 버튼 클릭 13ms 뒤 13:51:42 → 13:51:44
- 파비콘을 정적 파일로 바꾼 뒤의 페이지 로드에서 콘솔 오류 0건. 수정 전에는 `data:` 파비콘이 CSP에 막혀 1건 발생했고 수정함

QA가 서버 쪽에서 직접 확인한 항목:

- 모든 응답에 `Content-Security-Policy: default-src 'self'`, `X-Content-Type-Options: nosniff`
- `/` 에 `hx-get="/fragments/status"`, `hx-trigger="every 5s, click from:#refresh"`, 버튼 `id="refresh"`, `htmx-config` 의 `includeIndicatorStyles:false`, `allowEval:false`
- 파비콘은 `/static/favicon.svg` (200, `image/svg+xml`), HTML에 `data:` URL 없음
- 조각 응답은 `<html>` 없이 시각·가동 시간을 담고, 1.2초 간격의 두 응답이 서로 다름
- `htmx.min.js` 52,182바이트의 SHA-384가 설계 문서·`web/static/README.md` 의 값과 일치

## 추가 확인: 설계 3.7 (종료)

느린 연결 두 가지를 열어 둔 채 시험했다. (a) 헤더를 끝까지 보내지 않는 연결, (b) `Content-Length: 100` 을 선언하고 본문을 보내지 않는 `GET /healthz`.

**두 번째 신호(3.7의 4번): 재현 성공, 통과.** (a), (b) 각각에 SIGINT→SIGINT, SIGTERM→SIGTERM, SIGINT→SIGTERM, SIGTERM→SIGINT 총 8회를 실행했다. 첫 신호 0.5초 뒤 프로세스가 살아 있고 `shutdown started` 가 기록됐으며 새 연결은 거부됐다. 두 번째 신호 뒤 0.003~0.004초에 종료됐다. 프로세스는 신호에 의해 끝나며(Python 반환값 -2, -15. 셸에서는 130, 143에 해당) `shutdown complete` 는 기록되지 않는다.

**두 번째 신호가 없는 대조군:**

| 연결 | `shutdown_timeout` | 종료까지 | 종료 코드 | 로그 |
| --- | --- | --- | --- | --- |
| (a) 미완성 헤더 | 10s | 4.765초 | 0 | `shutdown complete` |
| (b) 본문 미전송 | 10s | 10.012초 | 1 | `context deadline exceeded` |
| (b) 본문 미전송 | 1s | 1.005초 | 1 | `context deadline exceeded` |

(b)의 코드 1은 3.7의 3번(시간 초과 시 강제 종료)과 일치한다.

**참고(결함으로 판정하지 않음):** 부모가 SIGINT를 무시 상태로 넘긴 채 시작하면(비대화형 셸의 `&` 백그라운드 실행 등), 첫 SIGINT는 정상 종료를 시작하지만 **두 번째 SIGINT는 무시된다.** 두 번째 SIGINT 1초 뒤에도 프로세스가 살아 있었고 SIGTERM으로 종료됐다. 터미널의 Ctrl+C나 SIGTERM 경로에는 영향이 없다.

## 필수 시나리오

| 시나리오 | 결과 |
| --- | --- |
| 1. 알림 상태 머신 | 해당 없음(3단계) |
| 2. 대상 다운 | 해당 없음(에이전트 4단계, Docker 5단계) |
| 3. 조회 성능 | 해당 없음(2단계) |
| 4. 자원 사용량 | 해당 없음(수집 구현 후). 아래 유휴 측정값은 참고용이며 판정하지 않음 |

## 측정값

기준값 없이 기록만 한다.

| 바이너리 (`-trimpath`) | 크기 |
| --- | --- |
| darwin/arm64 (`make build`) | 11,425,378 바이트 |
| linux/amd64 (`CGO_ENABLED=0 go build`, `-trimpath` 없음) | 12,019,461 바이트 |
| linux/arm64 (`CGO_ENABLED=0 go build`, `-trimpath` 없음) | 11,186,757 바이트 |

linux 빌드는 AC11 명령 그대로라 디버그 정보가 포함되어 있다.

유휴 상태 (darwin/arm64, 시작 확인용 `/healthz` 요청 뒤 요청 없음, 5초 대기 후 5초 간격으로 `ps -o rss=,time=,%cpu=` 측정, 60.2초):

- RSS: 시작 시점 13,408 KiB, 안정 후 10,976 KiB (최소 10,800, 최대 13,408)
- CPU: 누적 CPU 시간 `0:00.01` → `0:00.01` (`ps` 해상도 0.01초에서 증가 없음), `%cpu` 0.0
- 화면을 열어 둔 상태(5초 폴링)의 사용량은 측정하지 않았다.

## 실패 항목 재현 절차

1. AC5-2: `docs/decisions/001-storage.md` 를 연다 → 실제: 상태가 `제안 (최종 선택은 사용자)`, 선택 기록 없음 → 기대: 사용자의 최종 선택 기록. 1단계 시작 전에 사용자가 정한 뒤 문서에 기록하고 AC5만 다시 확인하면 된다.

## 프로세스 정리 확인

- 서버는 모두 검증 스크립트가 띄운 PID로만 신호를 보내 종료했다. 이름 기반 일괄 종료는 쓰지 않았다.
- 검증 스크립트 종료 시점에 띄운 프로세스가 모두 종료된 것을 확인했고, 강제 kill이 필요한 것은 없었다. 추가 SIGINT 시험의 PID 7419도 종료됐다.
- `lsof -nP -iTCP:8080 -sTCP:LISTEN` 결과 없음. `ps` 에 남은 `pulse-server` 서버 프로세스 없음(검색에 걸린 것은 검색을 실행한 셸 자신뿐).
- mock 텔레그램 서버는 띄우지 않았고(0단계 해당 없음), 실제 텔레그램 API는 호출하지 않았다.
- 검증 전후 저장소 파일(`.git`, `.tools`, `bin` 제외)의 SHA-256 비교에서 변경 없음(이 보고서 작성 전). `bin/pulse-server` 는 `make build` 산출물이며 git이 무시한다.
- 임시 파일과 AC11 산출물: 저장소 밖의 임시 디렉터리

## 추가 기록 (메인 세션, 2026-12-22)

보고서 작성 후 사용자가 저장소를 bbolt + 자체 시계열 계층으로 확정했고 `docs/decisions/001-storage.md` 에 기록했다. 유일한 미충족 항목이던 AC5-2가 해소됐다. 위의 판정과 측정값은 작성 당시 그대로 둔다.
