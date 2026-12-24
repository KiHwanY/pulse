# Stage 6 QA 보고서

## 요약

| 부분 | 판정 |
| --- | --- |
| 6a (외부 접속), AC1 ~ AC12 | **통과** (macOS, 루프백, 가짜 Docker·텔레그램) |
| 6a, AC13 [브라우저] | **일부 확인** (Chromium 기반 내장 브라우저). 비밀번호 창과 Safari는 미확인 |
| 6b (배포), AC14 ~ AC19 | 6b에서 확인 |

## 6a (외부 접속)

- 일시: 2026-12-24 22:36 ~ 22:48 KST
- 환경: macOS 26.6, arm64, Apple M5 Pro, 논리 CPU 15개, 메모리 48 GiB, Go 1.27.5 darwin/arm64, golangci-lint 2.16.0. Linux 실행 환경은 없었다.
- 대상: `main` 브랜치, HEAD `c52ecfb` 위의 **커밋하지 않은 작업 트리**. 추적·미추적 파일(git 무시 대상 제외)을 저장소 밖 임시 폴더에 복사해 검사·빌드·실행했다. "5단계 바이너리"는 `git archive 9dd6806` 을 저장소 밖에 풀어 빌드했다.
- 종합 판정: **통과** (AC1 ~ AC12). 실패 항목 없음. AC13은 판정에 넣지 않았다.

`<임시>` 는 저장소 밖의 임시 폴더, `$P` 는 `PULSE_WEB_PASSWORD` 에 넣은 시험용 가짜 비밀번호다. Docker는 `internal/tools/dockermock`, 텔레그램은 `internal/tools/telegrammock` 만 썼다. 실제 Docker와 실제 텔레그램 API에는 요청을 보내지 않았다.

**설계 문서와 다르게 한 것**: 포트를 18080 ~ 18099(18085 제외)로 제한했다. 그래서 AC3의 `0.0.0.0:18443` 은 `0.0.0.0:18089`, AC8의 `18443` 은 `18093` 으로 바꿨고, AC마다 다른 포트를 써서 동시에 실행했다. 인증서는 모두 임시 폴더에서 `generate_cert.go` 로 만든 것이며 내용은 열어 보지 않았다.

| 기준 | 결과 | 근거 |
| --- | --- | --- |
| AC1 lint·test·generate·빌드 | 통과 | `make lint`: `0 issues.`, 코드 0. `make test`(`-race`): 코드 0, 테스트가 있는 16개 패키지 모두 `ok`, 레이스 보고 없음. `make generate-check`: 코드 0, `updates=0`. `CGO_ENABLED=0 GOOS=linux` amd64·arm64의 두 바이너리 코드 0, 정적 링크 ELF(실행하지 않음). `git diff go.mod go.sum` 없음. `go list -deps` 에서 `ingest` 와 `web` 사이의 의존은 양쪽 모두 0건 |
| AC2 기존 사용 | 통과 | 5단계 바이너리로 약 22초 실행해 만든 DB를 비밀번호 없이 6a로 열었다. 5단계에서 조회된 점 3개가 6a에서 `avg`·`min`·`max` 까지 같음. `/`, `/api/v1/status`, `/static/app.js`, `/events`(5초, 이벤트 3개) 모두 200, `WWW-Authenticate` 없음. `Host: evil.example` 421 |
| AC3 설정 오류 | 통과 | 13가지 입력 모두 코드 2, 항목 이름 포함, 입력값 0회, DB 파일 없음. 아래 "AC3" |
| AC4 인증 | 통과 | 인증 없음, `pulse:틀림`, `admin:$P` 는 10개 경로 모두 401이고 날짜를 뺀 헤더와 본문이 서로 같음(차이 0건). 401의 헤더·본문에 지표·호스트 이름 0회. `pulse:$P` 는 200(`/none` 만 404). `/healthz` 200. 401 30건의 CSP는 모두 `default-src 'self'`. `WWW-Authenticate: Basic realm="Pulse", charset="UTF-8"`, `Cache-Control: no-store`, `nosniff`. `/api/` 는 JSON `unauthorized`, 나머지는 `a valid password is required`. `Host: evil.example` 은 올바른 비밀번호가 있어도, `/healthz` 도 421 |
| AC5 메서드 | 통과 | 등록된 10개 경로(`/static/app.js` 로 정적 경로 확인)에 `pulse:$P` 로 POST·PUT·PATCH·DELETE: 40건 모두 405 |
| AC6 시도 제한 | 통과 | 서로 다른 틀린 값 11번(1초 안): 401 10번, 429 1번. 바로 맞는 값 429, `Retry-After: 6`, `too_many_attempts`, CSP·`no-store`·`nosniff` 있음. 7초 뒤 200. 다시 켠 뒤 같은 틀린 값 100번: 401 100번, 이어서 맞는 값 200. `dashboard login failed` `warn` 은 두 실행에서 각 1줄(`client=loopback`) |
| AC7 자동 테스트 | 통과 | `go test -race -count=1 -run '^TestAuth\|^TestHost\|^TestEvents' -v ./internal/web`: 최상위 16개 PASS, 코드 0. `X-Forwarded-For` 마지막 값, 직접 원격의 헤더 무시, IPv6 /64, 1,024개 상한, 클라이언트당 4개·전체 12개, `allowed_hosts` 대소문자·포트·421 사례가 테스트에 있음을 확인 |
| AC8 TLS | 통과 | `--cacert`, `--resolve pulse.test` 로 200, HTTP/1.1, `ssl_verify=0`. `--http2` 를 요청해도 HTTP/1.1. 인증 없음 401. `evil.test`(`-k`) 421. 평문 400. TLS 1.1 이하는 연결 실패(curl 코드 35). 인증서를 새로 만들고 70초 뒤 지문이 바뀌고 새 인증서로 200, 옛 인증서로는 curl 코드 60. 같은 PID, `server started` 1줄 |
| AC9 유출 | 통과 | AC4·AC6·AC8을 `PULSE_LOG_LEVEL=debug`, `GODEBUG=http2debug=2` 로 실행. 로그, `-print-config`, 화면, API 응답, 401 응답, DB 파일 73개에서 `qa-fake-web-password` 와 `pulse:$P` 의 base64(패딩 유무 모두) 0회. `-print-config` 와 `debug` 로그의 설정은 `[REDACTED]` |
| AC10 종료 | 통과 | TLS, SSE 4개가 연결된 상태(각 200, 이벤트 2개, 다섯 번째는 503)에서 SIGTERM: 0.005초, 코드 0, `shutdown complete` 1줄, SSE 4개 모두 정상 종료 |
| AC11 되돌리기 | 통과 | AC8에서 6a가 약 75초 쓴 DB를 5단계 바이너리로 열어 계속 실행, `/healthz` 정상, 점 14개(22:40:10 ~ 22:41:15) 조회. `allowed_hosts` 가 든 YAML: 코드 2, `unknown key "allowed_hosts"`, DB의 SHA-256과 수정 시각 변화 없음 |
| AC12 컨테이너 | 통과 | `go test -race -count=1 -run '^TestPoller' -v ./internal/docker`: 최상위 17개 PASS. 실행 결과는 아래 "AC12" |
| AC13 [브라우저] | 일부 확인 | 메인 세션이 앱의 내장 브라우저(Chromium)로 확인했다. 비밀번호 없이 열면 401, 넣으면 차트 4개와 `실시간 연결됨`. 62초 뒤에도 갱신이 이어짐, 24시간으로 바꿔도 차트가 나옴, CSP 위반 0건. 비밀번호를 바꿔 재시작하면 옛 값은 401, 새 값으로 열림. 내장 브라우저는 비밀번호 창을 띄우지 않아 주소에 시험용 값을 넣어 인증했다. **창이 한 번만 뜨는지와 Safari는 확인하지 못했다** |
| AC14 ~ AC19 | 6b에서 확인 | |

### AC3

| 입력 | 에러의 항목 |
| --- | --- |
| `0.0.0.0` 에서 인증서 뺌 / `allowed_hosts` 뺌 / 비밀번호 뺌 | `server.tls_cert`·`server.tls_key` / `server.allowed_hosts` / `server.password` |
| 루프백 + `allowed_hosts`, 비밀번호 없음 | `server.password` |
| 비밀번호 15자 / 공백 포함 / `PULSE_AGENT_TOKEN` 과 같음 | `server.password` |
| 인증서만 지정 | `server.tls_cert`, `server.tls_key` (함께 설정) |
| `allowed_hosts` 에 `*` / `a.test:80` / `http://a.test` / 11개 | `server.allowed_hosts[0]` (11개는 `server.allowed_hosts`) |
| YAML의 `server.password` | `unknown key "password"` |

대조로, 빠짐없이 채운 외부 설정은 `-print-config` 가 코드 0이고 비밀번호가 `[REDACTED]` 였다. `0.0.0.0` 에는 실제로 포트를 열지 않았다.

### AC12

`dockermock -containers 60`, 5초 주기, 텔레그램 mock. 시작 25초 뒤 `mock-01` ~ `mock-03` 을 코드 1로 종료, 3분 뒤 되살리고 3분을 더 봤다.

| 시점 | 화면 | 목록 / `omitted` |
| --- | --- | --- |
| 종료 전 | `실행 50 · 이상 0 · 중지 0` | 50 / 10 |
| 종료 15초 뒤, 180초 뒤 | `실행 47 · 이상 3 · 중지 0`, 셋이 `exited`(1)로 목록 맨 앞 | 50 / 10 |
| 되살린 15초 뒤, 180초 뒤 | `실행 50 · 이상 0 · 중지 0` | 50 / 10 |

| 메시지 | mock이 받은 시점 | 내용 |
| --- | --- | --- |
| [경고] | 종료 125초 뒤 | 한 메시지에 `mock-01`, `mock-02`, `mock-03` 3건(`꺼짐(종료 코드 1) (2분 지속)`) |
| [복구] | 되살리고 125초 뒤 | 한 메시지에 같은 3건(`경고: ... (3분)`) |

mock이 받은 요청은 이 둘뿐이다. `dockermock` 이 받은 4,024건은 모두 `GET`(`/version` 1, 목록 81, stats 3,942), 본문 0건. `WARN` 은 시험 서버 안내와 `too many containers` 각 1줄이다.

## 필수 시나리오

| 시나리오 | 결과 |
| --- | --- |
| 1. 알림 상태 머신 | 통과. AC12: 경고 1회, 지속 중 관찰 시간(경고 뒤 약 1분) 안에 재알림 없음, 복구 1회. 쿨다운이 지난 뒤의 재알림은 실행하지 않았고 `alert` 패키지 테스트(`make test`)로만 확인 |
| 2. 대상 다운 | 통과. 서버의 `dockermock` 을 끄고 에이전트 `web-1` 을 `kill -9`, 50초 뒤 `web-1` 만 `down`, `main` 은 `up`, Docker는 `down`(`not_found`). `/healthz`, `/`, `/?host=web-1`, `/fragments/status`, `/api/v1/status` 모두 200, 화면에 `응답 없는 호스트 1대: web-1` |
| 3. 조회 성능 | 측정함. 아래 "조회 시간" |
| 4. 자원 사용량 | 통과(macOS). 아래 "자원" |

## 측정값

### 조회 시간 (필수 시나리오 3)

`seed -days 1 -series 50`(432,000 샘플, 8,388,608 바이트), 5초 주기, 루프백 평문, 기본 인증 켬, 각 30회(`curl` 의 `time_total`, 매번 새 연결), 모두 200. 1분 부하 평균 5.3이며 AC12와 자원 측정이 함께 돌고 있었다.

| 대상 | 중앙값 (최소 ~ 최대) | 응답 크기 |
| --- | --- | --- |
| `GET /api/v1/query` 24시간 (721점, 120초, `null` 아닌 점 720) | 0.87 ms (0.66 ~ 3.34) | 22,868 B |
| `GET /?range=24h` | 0.57 ms (0.51 ~ 1.08) | 8,832 B |
| `GET /fragments/status` | 0.51 ms (0.42 ~ 0.70) | 2,898 B |

### 자원 (필수 시나리오 4)

10초 주기, 빈 DB. 서버(비밀번호, TLS, 수신, SSE 1개)와 에이전트 `web-1` 이 각각 가짜 컨테이너 50개. `/usr/bin/time -l`. 서버는 300초 측정 뒤 대상 다운 확인 50초를 더해 352.60초, 에이전트는 302.27초에 `kill -9`. 측정 동안 SSE 이벤트 32개, 끝에 두 호스트 `up`, 컨테이너 각 50개. 같은 시간에 AC12 등 다른 QA 실행이 있었고 측정 끝의 1분 부하 평균은 8.08이었다. 데몬이 쓰는 자원은 포함되지 않는다.

| 프로세스 | user + sys (초) | CPU (코어 1개 기준) | 최대 RSS (바이트) | peak footprint (바이트) |
| --- | --- | --- | --- | --- |
| 서버 | 0.23 + 0.31 | 0.153 % | 25,378,816 | 13,173,408 |
| 에이전트 | 0.13 + 0.22 | 0.116 % | 21,987,328 | 12,485,280 |

CPU 1% 미만이고, 메모리는 5단계 AC23의 기준(서버 60 MB, 에이전트 40 MB) 이하다.

### 기타

| 항목 | 값 |
| --- | --- |
| 서버·에이전트 darwin/arm64 (`make build`) | 15,068,866 / 10,782,322 바이트 |
| AC10 SIGTERM 뒤 종료까지 | 0.005초 |

## 확인하지 못한 것

- Linux에서의 실행. 빌드만 확인했다(AC16 ~ AC19).
- AC13 중 Chrome과 Safari의 비밀번호 창(한 번만 묻는지, 비밀번호를 바꾼 뒤 다시 묻는지).
- 루프백이 아닌 원격에서의 실제 접속. 원격 IP별 구분, IPv6 /64, 연결 상한 64·16, 실시간 연결 전체 12개는 자동 테스트로만 확인했다.
- 실제 리버스 프록시(Caddy, nginx) 뒤의 동작.
- 쿨다운이 지난 뒤의 재알림의 실행 확인.
- AC2의 DB는 약 22초 실행분이라 점이 3개다. 큰 5단계 DB로는 열어 보지 않았다.

## 실패 항목 재현 절차

실패 항목 없음. AC12의 첫 실행은 QA 스크립트의 오류(가짜 서버를 잘못된 인자 순서로 실행)로 무효였고, 그 PID만 종료한 뒤 처음부터 다시 실행했다. 위 결과는 두 번째 실행이다.

## 프로세스 정리 확인

- 실행 스크립트가 `pids/all` 에 기록한 PID 20개가 모두 종료됐고, 임시 폴더의 실행 파일로 남은 프로세스가 없었다. 이름 기반 일괄 종료는 쓰지 않았다.
- 22:48 KST에 18000 ~ 19999와 8080 포트에 리슨이 없었다. 메인 세션이 18085에 띄웠던 서버는 QA가 건드리지 않았고, 이 시점에는 리슨하지 않았다.
- 직접 만든 `/tmp/pulse.*` 폴더는 남지 않았다.
- 보고서 작성 전 비교에서 `.claude/launch.json` 한 파일만 검증 시작 때와 달랐다. 시작 때는 수정 상태였고 끝에는 HEAD와 같았다. QA는 이 파일을 쓰지 않았다(검증 중 다른 세션이 되돌린 것으로 보인다). 그 밖의 추적·미추적 파일의 SHA-256은 같았다. `data/` 는 생기지 않았다.
- DB, 로그, 스크립트, 인증서, 빌드 산출물은 저장소 밖의 임시 폴더에 있다. 커밋하지 않았다.
