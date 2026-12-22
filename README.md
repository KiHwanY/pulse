# Pulse

단일 Go 바이너리로 실행하는 경량 셀프호스팅 서버·Docker 모니터링 도구입니다. 실시간 대시보드와 텔레그램 알림을 목표로 개발하고 있습니다.

> **개발 중입니다.** 지금은 서버 뼈대와 샘플 화면만 동작합니다. 지표 수집, 차트, 알림은 아직 없습니다.

## 진행 상황

| 단계 | 내용 | 상태 |
| --- | --- | --- |
| 0. 기반 | 프로젝트 뼈대, HTTP 서버, 설정, 샘플 화면, 저장소 선정 | 완료 |
| 1. 단일 호스트 수집·저장 | CPU·메모리·디스크·네트워크 수집, 조회 API | 설계 완료, 승인 대기 |
| 2. 대시보드 | 차트, 실시간 갱신, 기간 선택 | 예정 |
| 3. 알림 | 임계값 규칙, 텔레그램 알림·복구 알림 | 예정 |
| 4. 다중 호스트 | 에이전트 분리, 토큰 인증, 호스트 상태 | 예정 |
| 5. 컨테이너·보존 | Docker 지표, 보존 기간 정리, 다운샘플링 | 예정 |
| 6. 배포·운영 | systemd, Dockerfile, 대시보드 인증 | 예정 |

## 지금 동작하는 것

- `/`: 서버 시각과 가동 시간을 5초마다 갱신하는 샘플 화면
- `/healthz`: 상태 확인. 정상이면 200과 `{"status":"ok"}`
- YAML과 환경변수 설정, 시작 시 검증, 출력에서 토큰 마스킹
- SIGINT·SIGTERM을 받으면 진행 중인 요청을 마치고 종료
- 화면과 정적 파일을 포함한 단일 바이너리 (Linux amd64·arm64, macOS arm64 빌드 확인)

## 시작하기

Go 1.27.5 이상과 make가 필요합니다. Node.js는 필요 없습니다.

```bash
git clone https://github.com/KiHwanY/pulse.git
cd pulse
make build
./bin/pulse-server
```

브라우저에서 <http://localhost:8080> 을 엽니다. 종료는 Ctrl+C입니다.

## 설정

설정 파일 없이도 기본값으로 실행됩니다. 바꾸려면 `pulse.example.yaml` 을 `pulse.yaml` 로 복사해 고칩니다. 우선순위는 환경변수 > YAML > 기본값입니다.

| YAML 키 | 환경변수 | 기본값 | 허용 값 |
| --- | --- | --- | --- |
| `server.listen` | `PULSE_LISTEN` | `127.0.0.1:8080` | 루프백 주소만 |
| `server.shutdown_timeout` | `PULSE_SHUTDOWN_TIMEOUT` | `10s` | `1s` ~ `60s` |
| `log.level` | `PULSE_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `log.format` | `PULSE_LOG_FORMAT` | `text` | `text`, `json` |
| `display.timezone` | `PULSE_TIMEZONE` | `Asia/Seoul` | IANA 타임존 이름 |
| (환경변수 전용) | `PULSE_TELEGRAM_BOT_TOKEN` | 없음 | 3단계에서 사용 예정 |
| (환경변수 전용) | `PULSE_AGENT_TOKEN` | 없음 | 4단계에서 사용 예정 |

- 다른 위치의 설정 파일은 `-config <경로>` 또는 `PULSE_CONFIG` 로 지정합니다.
- `./bin/pulse-server -print-config` 는 토큰을 가린 최종 설정을 출력합니다.
- 서버는 `.env` 를 직접 읽지 않습니다. `make dev` 로 실행할 때만 환경변수로 불러옵니다.

## 보안

대시보드 인증이 아직 없어 외부 주소로는 실행되지 않습니다. 원격 서버의 화면은 SSH 터널로 봅니다.

```bash
ssh -L 8080:127.0.0.1:8080 user@server
```

토큰은 YAML에 적을 수 없고 환경변수로만 받습니다. `.env` 는 커밋하지 마세요.

## 개발

| 명령 | 동작 |
| --- | --- |
| `make tools` | golangci-lint를 `.tools/` 에 설치 (최초 1회) |
| `make dev` | `.env` 를 불러와 개발 실행 |
| `make test` | 레이스 검사를 포함한 전체 테스트 |
| `make lint` | `go vet` 과 golangci-lint |
| `make generate` | `.templ` 에서 Go 코드 생성 |
| `make generate-check` | 생성된 코드가 최신인지 확인 |
| `make build` | `bin/pulse-server` 빌드 |

기술 스택: Go, [templ](https://templ.guide), [HTMX](https://htmx.org). 저장소는 [bbolt](https://github.com/etcd-io/bbolt), 차트는 [uPlot](https://github.com/leeoniya/uPlot)으로 정했고 아직 구현 전입니다.

## 문서

- [아키텍처와 로드맵](docs/architecture.md)
- [저장소 결정](docs/decisions/001-storage.md)
- [0단계 설계](docs/stages/stage-0.md)와 [QA 보고서](docs/qa/stage-0-report.md)
- [1단계 설계](docs/stages/stage-1.md) (승인 대기)
- [개발 규칙](CLAUDE.md)
