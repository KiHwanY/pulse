# Pulse

단일 Go 바이너리로 실행하는 경량 셀프호스팅 서버·Docker 모니터링 도구입니다. 실시간 대시보드와 텔레그램 알림을 목표로 개발하고 있습니다.

> **개발 중입니다.** 지금은 서버 한 대의 지표를 수집·저장하고 실시간 대시보드로 볼 수 있습니다. 알림은 아직 없습니다.

## 진행 상황

| 단계 | 내용 | 상태 |
| --- | --- | --- |
| 0. 기반 | 프로젝트 뼈대, HTTP 서버, 설정, 샘플 화면, 저장소 선정 | 완료 |
| 1. 단일 호스트 수집·저장 | CPU·메모리·디스크·네트워크 수집, 저장, 조회 API | 완료 |
| 2. 대시보드 | 차트, 실시간 갱신, 기간 선택 | 완료 |
| 3. 알림 | 임계값 규칙, 텔레그램 알림·복구 알림 | 설계 완료, 구현 예정 |
| 4. 다중 호스트 | 에이전트 분리, 토큰 인증, 호스트 상태 | 예정 |
| 5. 컨테이너·보존 | Docker 지표, 다운샘플링 | 예정 |
| 6. 배포·운영 | systemd, Dockerfile, 대시보드 인증 | 예정 |

## 지금 동작하는 것

- CPU·메모리·스왑·디스크·네트워크를 10초마다 수집해 파일 하나에 저장하고, 보존 기간(기본 7일)이 지나면 삭제
- 항목 하나가 실패하거나 멈춰도 나머지는 계속 수집
- 지표 조회 JSON API
- `/`: 현재 값과 수집·저장 상태, 최근 1시간·24시간·7일 차트. 새로고침 없이 갱신
  - 실패하거나 오래된 값은 숨기고 이유를 표시. 데이터가 없는 구간은 차트에서 비워 둠
  - 차트에는 선택한 디스크와 네트워크를 하나씩 표시. 좁은 화면과 다크 모드 지원
  - 실시간 연결은 전체 4개까지. 탭을 더 열면 `지금 갱신` 버튼으로 갱신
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
| `display.timezone` | `PULSE_TIMEZONE` | `Asia/Seoul` | IANA 타임존 이름 (`Local` 제외) |
| `collector.interval` | `PULSE_COLLECT_INTERVAL` | `10s` | `5s` ~ `60s` 중 60초를 나누어떨어뜨리는 값 |
| `collector.host` | `PULSE_HOST_NAME` | 시스템 호스트 이름 | 지표에 붙는 이름 |
| `storage.path` | `PULSE_STORAGE_PATH` | `data/pulse.db` | 데이터 파일 경로 (실행 폴더 기준) |
| `storage.retention` | `PULSE_STORAGE_RETENTION` | `168h` | `24h` ~ `336h` |
| (환경변수 전용) | `PULSE_TELEGRAM_BOT_TOKEN` | 없음 | 3단계에서 사용 예정 |
| (환경변수 전용) | `PULSE_AGENT_TOKEN` | 없음 | 4단계에서 사용 예정 |

- `storage.retention` 을 줄이면 기간을 넘긴 데이터가 시작 후 약 1시간 뒤부터 차례로 삭제되며 되돌릴 수 없습니다.
- `collector.host` 를 바꾸면 새 이름으로 저장됩니다. 이전 데이터는 이전 이름으로 조회합니다.
- 다른 위치의 설정 파일은 `-config <경로>` 또는 `PULSE_CONFIG` 로 지정합니다.
- `./bin/pulse-server -print-config` 는 토큰을 가린 최종 설정을 출력합니다.
- 서버는 `.env` 를 직접 읽지 않습니다. `make dev` 로 실행할 때만 환경변수로 불러옵니다.

## 조회 API

| 경로 | 내용 |
| --- | --- |
| `GET /api/v1/status` | 수집 항목과 저장의 현재 상태 |
| `GET /api/v1/series` | 저장된 지표 목록 (`host` 로 거르기) |
| `GET /api/v1/query` | 지표의 구간별 평균·최소·최대 |

`query` 는 `metric` 이 필수이고 `label`, `host`, `from`, `to`(RFC 3339), `step`(예: `1m`)을 받습니다. 기본은 최근 1시간이며 한 번에 7일, 2,000점까지 조회합니다. 데이터가 없는 구간은 `null` 입니다.

```bash
curl 'http://localhost:8080/api/v1/query?metric=cpu.usage_percent'
```

## 보안

대시보드 인증이 아직 없어 외부 주소로는 실행되지 않습니다. 원격 서버의 화면은 SSH 터널로 봅니다. `Host` 헤더가 `localhost` 나 루프백 주소가 아닌 요청은 거부합니다.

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

기술 스택: Go, [templ](https://templ.guide), [HTMX](https://htmx.org), [bbolt](https://github.com/etcd-io/bbolt), [gopsutil](https://github.com/shirou/gopsutil), [uPlot](https://github.com/leeoniya/uPlot). 포함한 웹 파일의 버전과 라이선스는 [web/static](web/static/README.md)에 있습니다.

## 문서

- [아키텍처와 로드맵](docs/architecture.md)
- [저장소 결정](docs/decisions/001-storage.md)
- [0단계 설계](docs/stages/stage-0.md)와 [QA 보고서](docs/qa/stage-0-report.md)
- [1단계 설계](docs/stages/stage-1.md)와 [QA 보고서](docs/qa/stage-1-report.md)
- [2단계 설계](docs/stages/stage-2.md)와 [QA 보고서](docs/qa/stage-2-report.md)
- [3단계 설계](docs/stages/stage-3.md)
- [개발 규칙](CLAUDE.md)
