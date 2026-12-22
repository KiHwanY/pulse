# Stage 1 QA 보고서

- 일시: 2026-12-22 18:53 ~ 19:00 KST (실행 검증 시각)
- 환경: macOS 26.6 (25G72), arm64, Apple M5 Pro, 논리 CPU 15개, 메모리 48 GiB, Go 1.27.5 darwin/arm64, golangci-lint 2.16.0. Linux 실행 환경은 없었다.
- 대상: `main` 브랜치, HEAD `9b1764b` 위의 **커밋하지 않은 작업 트리**
- 종합 판정: **통과** (macOS 기준). AC1~AC18에서 실패한 항목은 없다. Linux에서 실행해야 하는 항목(AC3의 `df` 2%p 비교, AC6의 `HOST_PROC`, AC12의 Linux 측정)은 **미실행**이며 통과로 세지 않았다.

명령의 `<임시>` 는 저장소 밖의 임시 폴더다. 서버는 `make build` 의 바이너리를 `PULSE_HOST_NAME=qa`, 임시 폴더의 DB, 루프백의 18080번 이후 포트로 실행했다.

| 기준 | 결과 | 근거 |
| --- | --- | --- |
| AC1 lint·test·generate | 통과 | `make lint`: `0 issues.`, 코드 0. `make test`(`-race`): 코드 0, 테스트가 있는 5개 패키지 모두 `ok`, 레이스 보고 없음. `make generate-check`: 코드 0, `updates=0`. 생성 명령이 소스를 다시 쓸 수 있어 작업 트리의 복사본에서 실행했고, 실행 후 `internal/` 은 원본과 같았다 |
| AC2 Linux 빌드 | 통과 | `CGO_ENABLED=0 GOOS=linux go build ./cmd/pulse-server`: `amd64`, `arm64` 모두 코드 0, `file` 결과 정적 링크 ELF. 빌드만 했고 실행하지 않았다 |
| AC3 수집 | 통과 (macOS). `df` 비교 판정은 Linux **미실행** | 36초 실행. `/api/v1/series` 에 cpu·mem·swap·disk·net 지표. `cpu`, `memory`, `swap`, `network`, `disk`, 마운트 2개 모두 `up`. `null` 이 아닌 점: CPU 3개(36.6~49.6), `/` 사용률 4개(2.174). 모든 percent 시계열에서 0~100 밖의 값 0건. macOS 기록: `df -k /` 의 used ÷ (used + avail) = 2.174%, API 값 2.174% |
| AC4 차이 계산 | 통과 | `go test -race -count=1 -run TestRate -v ./internal/collector`: `TestRateCPU`, `TestRateNetwork` PASS. 테스트 코드에서 첫 주기, 카운터 감소, 새 인터페이스, 절전 간격, 벽시계 역행 사례를 확인 |
| AC5 실패 격리 | 통과 | `-run '^TestProbe' -race -v`: 7개 PASS(`TestProbeBlocked`, `TestProbeBackoff` 포함). 테스트 코드 확인: 멈춘 디스크 1개로 100주기 진행, 멈춘 호출 1개, mem·`/` 디스크 100회 이상, cpu·net 99회 이상(첫 주기는 기준값), 해제 후 `up`, 재시도 간격 10·20·40·80·160·300초 |
| AC6 실제 실패 (macOS) | 통과 | `PATH=/nonexistent` 로 절대 경로 실행. `network` 만 `down`(`error`, 연속 3회), net 시계열 없음. cpu·mem·disk는 `up` 이고 점이 3~4개씩 저장, 저장소 `up`, `/healthz` 200, 프로세스 유지. 로그에 `netstat` 실행 파일이 없다는 `WARN` 1건 |
| AC6 실제 실패 (Linux) | **미실행** | Linux 환경 없음 |
| AC7 저장 실패 | 통과 | `-run TestWriter -race -v ./internal/storage`: 5개 PASS. 테스트 코드 확인: `ENOSPC` 중 70개 투입, 대기열 60개 이하, 버린 배치 10개, `disk_full`, 복구 뒤 11~70이 순서대로 저장(빠짐·중복 없음) |
| AC8 블록·시각 | 통과 | `-run '^TestTimeline' -race -v`: `TestTimelineBlock`, `Clock`, `Interval`, `Retention` PASS |
| AC9 강제 종료 (테스트) | 통과 | `go test -count=1 -run TestCrashRecovery -v ./internal/storage`: PASS, 하위 테스트 20개 모두 PASS. 테스트가 유실·중복·순서와 `Tx.Check` 를 확인 |
| AC9 강제 종료 (실제 서버) | 통과 | `PULSE_COLLECT_INTERVAL=5s` 로 31.1초 실행 후 띄운 PID에 SIGKILL(반환 -9). 재시작 0.015초 후 `/healthz` 200. 종료 전에 조회한 CPU 점 4개가 모두 그대로 조회됨 |
| AC10 주입과 크기 | 통과 | `seed -host qa -days 1 -series 50`: 432,000 샘플. `-days 7`: 3,024,000 샘플, 3.033초(프로세스 전체 3.05초, 기준 60초). 7일 파일 50,528,256 바이트(50.5 MB, 기준 72 MB 이하). 추정 비교는 아래 |
| AC11 7일 조회 | 통과 | 7일·24시간 각 50회 모두 200. 7일: `step_seconds` 600, 점 1,009개, 중앙값 2.12 ms, 최대 5.98 ms. 무작위 완전 구간 3개와 완전 구간 1,007개 전체의 avg가 주입 식과 상대 오차 0 |
| AC12 CPU (macOS) | 통과 | 빈 DB, 10초 주기, `/usr/bin/time -l` 로 감싸 330.64초 실행 후 SIGINT(코드 0). user 0.06 + sys 0.16 = 0.22초, **0.067%** (기준 1% 미만) |
| AC12 CPU (Linux) | **미실행** | Linux 환경 없음 |
| AC13 메모리 | 통과 (macOS) | AC12 최대 RSS 19,873,792 바이트(19.9 MB, 기준 50 MB 이하). AC11 직후 RSS 24,480 KiB(25.1 MB, 기준 150 MB 이하) |
| AC14 API 오류 | 통과 | 잘못된 `from`, `from = to`, 10일, `step=1s`, 24시간 `step=10s`, 모르는 파라미터: 모두 400 `invalid_parameter`. 없는 지표: 404 `series_not_found`. `POST`(`query`, `series`, `status`): 405. 400 본문에 입력값 없음. 결측 `null` 은 `TestQueryFillsGapsWithNull` PASS |
| AC15 Host 검증 | 통과 | `Host: evil.example` 로 `/`, `/healthz`, `/api/v1/status`: 모두 421, 본문 `misdirected request`. `localhost:9999`, 루프백 IPv4, 루프백 IPv6(`:8080`): 세 경로 모두 200 |
| AC16 종료 | 통과 | SIGINT, SIGTERM 각각 0.004초에 코드 0. 로그 `shutdown started` → `http server stopped` → `shutdown complete`. 재시작 후 `/healthz` 200(0.018초, 0.030초), 종료 전 CPU 점 2개씩이 그대로 조회됨 |
| AC17 중복 실행·권한 | 통과 | 같은 DB, 다른 포트의 두 번째 서버: 0.976초에 코드 1, `storage.path: database is in use by another process`. 첫 서버 `/healthz` 200. 서버가 만든 폴더 2단계 `0700`, DB 파일 `0600` |
| AC18 설정 | 통과 | 수집 주기, 호스트 이름, 저장 경로, 보존 기간에 각각 잘못된 값: 모두 코드 2, 출력에 키 이름과 환경변수 이름 포함, 입력값 없음, DB 파일과 폴더가 생기지 않음 |

## 필수 시나리오

| 시나리오 | 결과 |
| --- | --- |
| 1. 알림 상태 머신 | 해당 없음(3단계) |
| 2. 대상 다운 | 해당 없음(에이전트 4단계, Docker 5단계). 수집 항목의 `down` 표시는 AC6에서 확인 |
| 3. 조회 성능 | 해당 단계(2단계) 전이지만 AC11로 측정. 24시간 조회 중앙값 1.42 ms(50회, 최대 5.07 ms) |
| 4. 자원 사용량 | 통과 (macOS). AC12, AC13 |

## 측정값

### AC10: 추정과 실측 (시계열 50개, 10초 주기)

| 7일 파일 | 크기 | 샘플당 | 실측 ÷ 추정 |
| --- | ---: | ---: | ---: |
| 001의 추정 (페이지 빈 공간 제외) | 약 36 MB | 12 B | 1.40 |
| 설계 3.7의 추정 (4 KiB 페이지) | 34 MB | 11.4 B | 1.49 |
| **실측** (macOS arm64, 16 KiB 페이지) | **50.5 MB** | **16.71 B** | |

- 이번에 다시 잰 7일 파일(50,528,256 바이트, 재사용 가능 공간 344,064 바이트)은 설계 3.7에 적힌 50.5 MB와 일치한다.
- 1일 파일: 8,388,608 바이트(8.4 MB), 샘플당 19.42 B, 재사용 가능 공간 327,680 바이트.
- 7일 실측은 001이 상한으로 둔 2배(72 MB) 안이다. 4 KiB 페이지인 Linux의 크기는 **미측정**이다.

### 조회 (AC11, `curl` 의 `time_total`)

| 구간 | 횟수 | 점 | 응답 크기 | 최소 | 중앙값 | 최대 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 7일 (step 600초) | 50 | 1,009 | 27,089 바이트 | 1.48 ms | 2.12 ms | 5.98 ms |
| 24시간 (step 120초) | 50 | 721 | 22,816 바이트 | 1.06 ms | 1.42 ms | 5.07 ms |

- 데이터: 7일 주입 DB(3,024,000 샘플). 서버가 시작한 뒤 수집한 실측 점이 끝에 더해지므로 값 검산은 주입 구간 안의 완전한 구간만 대상으로 했다.
- 측정 시 다른 검증 작업은 없었지만 컴퓨터의 1분 부하 평균은 8.6~10.1이었다.

### 자원

- AC12 동안 30초 간격의 서버 RSS: 16,320 ~ 19,376 KiB. 서버 프로세스의 누적 CPU 시간은 330초에 0.11초(`ps`, 자식 제외). `/usr/bin/time` 의 0.22초는 `netstat` 자식 프로세스를 포함한다(별도 시험으로 손자 프로세스의 CPU 시간이 합산되는 것을 확인).
- AC12의 `peak memory footprint`: 11,649,696 바이트. 종료 후 DB 262,144 바이트.
- AC11 서버의 시작 직후 RSS: 14,080 KiB.

### 기록 항목

| 항목 | 값 |
| --- | --- |
| 바이너리 darwin/arm64 (`make build`) | 12,632,274 바이트 |
| 바이너리 linux/amd64 (AC2 명령, `-trimpath` 없음) | 13,061,833 바이트 |
| 바이너리 linux/arm64 (AC2 명령, `-trimpath` 없음) | 12,153,211 바이트 |
| `BenchmarkRange7Days` (`-count=3`, 시계열 1개) | 0.36 / 0.48 / 0.40 ms/op, 약 1.17 MB/op, 695 allocs/op |

`Append` 1회(fsync 포함) 시간. 저장소 복사본에 임시 테스트를 넣어 쟀고 저장소에는 남기지 않았다. 새 DB에 1배치씩 500회를 연달아 저장했으며 `Maintain` 은 부르지 않았다. 내장 SSD의 값이며 저속 저장 장치는 **미측정**이다.

| 배치의 샘플 수 | 중앙값 | p95 | 최대 |
| ---: | ---: | ---: | ---: |
| 25 | 7.76 ms | 10.92 ms | 16.53 ms |
| 50 | 8.13 ms | 12.10 ms | 25.20 ms |
| 85 | 6.90 ms | 10.06 ms | 30.00 ms |

## 확인하지 못한 것

- Linux 실행 전부: AC3의 `df` 비교, AC6의 `HOST_PROC=/nonexistent`, AC12의 `/usr/bin/time -v`. 4 KiB 페이지의 파일 크기도 같다.
- 멈춘 마운트의 실제 동작, 전원 차단, 디스크가 실제로 가득 찬 경우. 자동 테스트의 가짜 수집원·저장소와 SIGKILL로만 확인했다.

## 실패 항목 재현 절차

실패 항목 없음.

## 프로세스 정리 확인

- 서버는 검증 스크립트가 띄운 PID로만 신호를 보내 종료했다. 이름 기반 일괄 종료는 쓰지 않았다.
- 띄운 PID(서버와 AC12의 `time`)를 `ps -p` 로 조회해 남은 것이 없음을 확인했다. 이름으로 조회해도 `pulse-server`, 주입 도구 프로세스가 없었다.
- 18080~18099 포트에 리슨 없음. 8080 포트에는 검증 시작과 종료 시점 모두 리슨이 없었고 사용하지 않았다.
- mock 텔레그램 서버는 띄우지 않았고(1단계 해당 없음), 실제 텔레그램 API는 호출하지 않았다.
- 검증 전후 저장소 파일(`.git`, `.tools`, `bin`, `data` 제외)의 SHA-256 비교에서 변경 없음(이 보고서 작성 전). `data/` 는 생기지 않았다. `bin/pulse-server` 는 `make build` 산출물이며 git이 무시한다.
- DB, 로그, 스크립트, Linux 빌드 산출물: 저장소 밖의 임시 폴더
