# Stage 6 QA 보고서

## 요약

| 부분 | 판정 |
| --- | --- |
| 6a (외부 접속), AC1 ~ AC12 | **통과** (macOS, 루프백, 가짜 Docker·텔레그램) |
| 6a, AC13 [브라우저] | **일부 확인** (Chromium 기반 내장 브라우저). 비밀번호 창과 Safari는 미확인 |
| 6b (배포), AC1 재실행·AC14·AC15 | **통과** (macOS). 아래 "6b (배포)" |
| 6b, AC16 ~ AC19 | **통과** (Ubuntu 24.04 amd64·arm64, 커밋 `ba68da8`). 아래 "6b Linux 검증" |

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

## 6b (배포)

- 일시: 2026-12-24 23:19 ~ 23:43 KST
- 환경: macOS 26.6, arm64, Go 1.27.5 darwin/arm64, golangci-lint 2.16.0. Linux 실행 환경은 없었고 `shellcheck` 는 설치돼 있지 않았다.
- 대상: `main` 브랜치, HEAD `e1b7a51` 위의 **커밋하지 않은 작업 트리**. 추적·미추적 파일 149개(git 무시 대상 제외)를 저장소 밖에 복사해 검사·빌드·실행했다.
- 종합 판정: **통과** (macOS에서 확인할 수 있는 AC1, AC14, AC15). 실패 항목 없음. AC16 ~ AC19는 이 검증 뒤 GitHub Actions에서 통과했다("6b Linux 검증").

`<임시>` 는 저장소 밖의 임시 폴더다. 사용자의 Docker에는 요청을 보내지 않았고(`docker`, `make image` 를 실행하지 않음) 실제 텔레그램 API도 호출하지 않았다. Docker는 `dockermock`, 텔레그램은 `telegrammock` 만 썼다.

| 기준 | 결과 | 근거 |
| --- | --- | --- |
| AC1 (6b 재실행) | 통과 | `make lint`: `0 issues.`, 코드 0. `make test`(`-race`): 코드 0, 테스트가 있는 패키지 16개 모두 `ok`, `DATA RACE` 0건. `make generate-check`: 코드 0, `updates=0`. `CGO_ENABLED=0 GOOS=linux` amd64·arm64의 두 바이너리 코드 0, 정적 링크 ELF. `git diff HEAD -- go.mod go.sum` 없음. `go list -deps` 에서 `ingest` 와 `web` 사이의 의존은 양쪽 모두 0건 |
| AC14 배포물 | 통과 | 아래 "AC14" |
| AC15 파일 검사 | 통과 | 아래 "AC15" |
| AC16 기본 (Linux) | macOS에서는 미검증. Linux에서 통과 | |
| AC17 유닛 | macOS에서는 미검증. Linux에서 통과 | `systemd-analyze` 가 없다 |
| AC18 재시작 | macOS에서는 미검증. Linux에서 통과 | |
| AC19 이미지·Docker | macOS에서는 미검증. Linux에서 통과 | 이미지를 만들지 않았다. `.dockerignore` 의 실제 동작도 미확인 |

### AC14

저장소를 `<임시>/rel` 에 복제하고 작업 트리를 덮어쓴 뒤, 그 복사본에서만 시험용 git 사용자로 커밋하고 태그 `v0.0.1` 을 붙였다. 이것을 이름과 길이가 다른 두 폴더에 `git clone` 해 동시에 `make dist` 를 실행했다.

| 확인 | 결과 |
| --- | --- |
| 두 `SHA256SUMS` 비교 | 같음 (`diff` 출력 없음) |
| 두 폴더에서 `shasum -a 256 -c SHA256SUMS` | 각각 4개 모두 `OK` |
| `go version -m` (4개) | `mod ... v0.0.1`, `-trimpath=true`, `CGO_ENABLED=0`, `vcs.modified=false`, `GOOS=linux`, `GOARCH` 는 파일 이름과 같음. 경고 0줄 |
| `make dist` 뒤 `git status --porcelain` | 출력 없음 (`dist/` 는 무시됨) |
| Go 파일에 주석 한 줄을 더하고 `make dist` | 코드 0, `경고: 커밋하지 않은 변경이 들어간 빌드입니다.`, 4개 모두 `v0.0.1+dirty`, `vcs.modified=true`. 미리 둔 파일은 `dist/` 에서 지워짐 |
| 추적하지 않는 파일만 더한 다른 폴더 | 같은 경고, `v0.0.1+dirty` |
| `bin/pulse-server -version`, `bin/pulse-agent -version` | 각 한 줄, 코드 0, stderr 없음. `pulse-server v0.0.1 darwin/arm64 go1.27.5`. 잘못된 `PULSE_LISTEN`·`PULSE_SERVER_URL`·`PULSE_CONFIG` 를 넣어도 같음 (대조: 같은 `PULSE_LISTEN` 으로 `-print-config` 는 코드 2) |
| `make image` 의 태그 계산 (Docker 없이 `awk`·`tr` 부분만) | 깨끗한 빌드 `v0.0.1`, 수정한 빌드 `v0.0.1-dirty` |

### AC15

| 확인 | 결과 |
| --- | --- |
| 서버 유닛과 3.7의 ini | 주석·빈 줄을 뺀 40줄이 완전히 같음 (`diff` 출력 없음) |
| 에이전트 유닛과 표 | 3.7의 ini에 표의 차이(`EnvironmentFile`, `StateDirectory`·`PULSE_*`·작업 폴더 없음, `64MiB`·`96M`, `10s`, 이름)를 적용한 35줄과 완전히 같음 |
| 설치 위치·권한 표 | `smoke.sh` 와 README의 `useradd` 옵션, 0755·0644·0600, 키 `pulse` 0400 안내가 표와 같음. `/var/lib/pulse` 는 `StateDirectoryMode=0700` |
| "수집을 깨뜨리는 옵션" | 두 유닛에 `ProtectSystem=strict`, `PrivateDevices=yes`, `ProtectHome=read-only` 있음. `ProtectProc`, `DynamicUser`, 비밀값 없음 |
| 금지 옵션 `grep` | 0줄 (코드 1) |
| `sh -n`, `dash -n deploy/smoke.sh` | 코드 0 |
| `.dockerignore` | 첫 규칙 `*`, 예외는 `!dist/pulse-server-linux-*`, `!deploy/state` 뿐 |
| `/etc/pulse` 가 있을 때 | 소스에서 `cleanup` 의 `trap` 보다 앞에서 `fail` 함을 확인. 아래 모의 실행으로도 확인 |

추가 확인

| 확인 | 결과 |
| --- | --- |
| macOS에서 `deploy/smoke.sh` 실행 (root 아님) | `sh`, `dash` 모두 코드 1, `실패: Linux에서만 실행한다`. stdout 0바이트. 복사본의 파일 목록·크기·수정 시각과 `/etc/pulse` 등의 상태 변화 없음. 가짜 `docker`·`systemctl`·`useradd`·`install` 호출 0회 |
| 모의 실행: 시스템 경로를 `<임시>` 로 바꾼 사본, `uname`·`id`·`docker`·`systemctl` 등은 가짜 | `etc/pulse` 가 있으면, 또 `var/lib/pulse` 가 있으면 각각 코드 1, 명령 호출 0회, 폴더 안의 파일 유지. 둘 다 없으면 앞의 확인을 지나 `먼저 make image 를 실행한다` 로 끝나고 변경 명령 0회. 실제 Linux 실행을 대신하지 않는다 |
| 실행 권한 | 커밋한 복사본에서 `deploy/smoke.sh` 는 `100755` |
| `Dockerfile` 과 3.8 | 바탕 이미지의 다이제스트 고정만 다름. 그 다이제스트는 `gcr.io` 에서 HTTP 200 (image index) |
| `.github/workflows/check.yml` | YAML 해석 성공. `permissions` 는 `contents: read` 뿐(작업 단위 재정의 없음), `secrets`·쓰기 권한·업로드 없음, `persist-credentials: false`, `timeout-minutes: 15`, `ubuntu-24.04`·`ubuntu-24.04-arm`. 액션 2개의 해시는 `git ls-remote` 의 `v7.0.1`(checkout), `v7.1.0`(setup-go)과 같음. 단계는 3.10의 순서에 `make tools` 와 `shellcheck` 를 더한 것. Actions에서의 실행은 미확인 |

### 6b 필수 시나리오

서버(`127.0.0.1:18082`, 비밀번호, 수신 18083, SSE 1개)와 에이전트 `web-1` 이 각각 가짜 컨테이너 50개, 10초 주기, 빈 DB. 규칙은 `mem.used_percent` 1% 이상, `for: 10s`, `cooldown: 2m`. 23:23:01 ~ 23:29:54.

| 시나리오 | 결과 |
| --- | --- |
| 1. 알림 상태 머신 | 통과. 임계값 [경고] 1회 뒤 [계속]은 정확히 2분 간격(2분, 4분, 6분 뒤)이고 그 사이에는 없음. `mock-01` 을 코드 1로 종료: 121초 뒤 [경고] 1회, 되살리고 121초 뒤 [복구] 1회. 임계값 규칙의 복구는 이번에 실행하지 않았다 |
| 2. 대상 다운 | 통과. 에이전트를 `kill -9`, 두 `dockermock` 종료 50초 뒤 `web-1` 은 `down`, `main` 은 `up`, `docker` 수집은 `down`(`not_found`). `/healthz`, `/`, `/?host=web-1`, `/fragments/status`, `/api/v1/status`, `/api/v1/hosts` 모두 200, `응답 없는 호스트 1대: web-1` |
| 3. 조회 성능 | 측정함. 아래 |
| 4. 자원 사용량 | 통과(macOS). CPU 1% 미만, 메모리는 5단계 AC23의 기준(서버 60 MB, 에이전트 40 MB) 이하 |

조회 시간: `seed -days 1 -series 50 -interval 5s`(864,000 샘플, 16,777,216 바이트), 루프백 평문, 비밀번호 켬, 각 30회, 모두 200. 1분 부하 평균 5.66.

| 대상 | 중앙값 (최소 ~ 최대) | 응답 크기 |
| --- | --- | --- |
| `GET /api/v1/query` 24시간 (721점, `null` 아닌 점 720) | 0.71 ms (0.62 ~ 1.33) | 23,114 B |
| `GET /?range=24h` | 0.48 ms (0.43 ~ 0.93) | 7,102 B |
| `GET /fragments/status` | 0.45 ms (0.40 ~ 0.55) | 1,909 B |

자원(`/usr/bin/time -l`). 측정 끝의 1분 부하 평균은 확인하지 않았다. SSE 이벤트 40개, `dockermock` 이 받은 3,656건은 모두 `GET`.

| 프로세스 | 측정 시간(초) | user + sys (초) | CPU (코어 1개 기준) | 최대 RSS (바이트) | peak footprint (바이트) |
| --- | --- | --- | --- | --- | --- |
| 서버 | 415.40 | 0.29 + 0.38 | 0.161 % | 24,035,328 | 13,632,184 |
| 에이전트 | 365.29 | 0.16 + 0.26 | 0.115 % | 21,594,112 | 13,681,312 |

### 6b 실패 항목 재현 절차

실패 항목 없음. 검증 스크립트의 오류 때문에 다시 실행한 것이 있다.

- 필수 시나리오의 첫 실행은 환경변수에서 `PATH` 를 빼 macOS의 네트워크 수집(`netstat`)이 실패해 중단했다.
- 두 번째 실행은 첫 실행의 서버가 남아 포트를 점유한 채 시작돼 중단했다(기록한 PID가 `time` 이었다). 임시 폴더의 실행 파일인 것을 확인해 PID로 종료한 뒤, 세 번째 실행의 결과를 위에 적었다.
- 조회 시간의 첫 시도는 셸 변수 이름 충돌과 설정 파일 혼입으로 측정되지 않아 다시 실행했다.

### 6b 프로세스 정리 확인

- QA가 띄운 프로세스는 모두 PID로 종료했다. 끝에 임시 폴더의 실행 파일이나 스크립트로 남은 프로세스가 없고 18080 ~ 18099에 리슨이 없다. 이름 기반 일괄 종료는 쓰지 않았다.
- 시작할 때 18080·18081에는 QA가 띄우지 않은 `pulse-server` 가, 8081에는 다른 프로그램이 리슨 중이어서 건드리지 않고 다른 포트를 썼다.
- 검증 전후로 저장소의 149개 파일의 SHA-256과 `git status` 가 같았다(이 보고서를 쓰기 전 비교). 저장소에는 커밋·태그를 만들지 않았다.

### 6b Linux 검증

2026-12-24, 커밋 `ba68da8`(태그 `v0.6.0`), [GitHub Actions 실행](https://github.com/KiHwanY/pulse/actions/runs/51607350466). `ubuntu-24.04` 와 `ubuntu-24.04-arm` 에서 모든 단계가 첫 실행에 통과했다. 메인 세션이 실행 기록을 확인해 적었다.

| 기준 | 결과 | 근거 |
| --- | --- | --- |
| AC16 | 통과 | `make generate-check`, `make lint`, `make test`, `make image`(`dist` 포함), `shellcheck` 모두 성공 |
| AC17 | 통과 | `smoke.sh` 의 "유닛 설치", "수집과 저장". 디스크 사용률은 Pulse 42.2 %와 df 43 %(amd64), 27.1 %와 28 %(arm64). 시작 직후 메모리는 서버 6.1 ~ 6.4 MB, 에이전트 3.8 ~ 4.0 MB |
| AC18 | 통과 | "재시작". 강제 종료 뒤 고정한 기간의 점이 그대로이고, 틀린 설정을 고치면 살아나며, 종료 코드는 0 |
| AC19 | 통과 | "이미지", "Docker 수집". `/host` 사용률이 위와 같고, 실행 중인 컨테이너의 메모리 값을 읽음 |

남은 미검증: Ubuntu 24.04 이외의 배포판, 실제 도메인과 리버스 프록시, 실제 텔레그램 발송, 며칠 이상의 연속 실행.
