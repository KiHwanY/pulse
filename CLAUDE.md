# Pulse (가칭)

셀프호스팅 서버 모니터링 + 텔레그램 알림 봇.

## 프로젝트 개요

- **핵심 가치**: 내 서버와 컨테이너 상태를 단일 바이너리 하나로 수집·시각화하고, 문제가 생기면 텔레그램으로 즉시 알려준다.
- **플랫폼**: Linux 서버(1차), macOS(개발용). 웹 대시보드는 브라우저.
- **주요 기능**
  - CPU·메모리·디스크·네트워크 수집
  - Docker 컨테이너 상태·자원 사용량
  - 실시간 대시보드(시계열 차트)
  - 임계값 알림 규칙, 텔레그램 알림·복구 알림
  - 다중 호스트(에이전트 → 서버)
  - 데이터 보존 기간 관리

상세 구조와 단계 로드맵은 `docs/architecture.md`, 단계별 설계는 `docs/stages/stage-N.md` 를 본다.

## 기술 스택 (확정)

| 영역 | 선택 |
| --- | --- |
| 언어 | Go (최신 stable), 표준 라이브러리 우선 (`net/http`, `log/slog`, `context`) |
| 웹 | Templ (서버 렌더링 템플릿) + HTMX (부분 갱신, SSE로 실시간 업데이트) |
| 스타일 | 순수 CSS 또는 classless CSS. **Node.js 빌드 도구 사용 금지** |
| 차트 | uPlot (정적 파일로 바이너리에 embed) |
| 지표 수집 | gopsutil (호스트), Docker Engine API (컨테이너) |
| 알림 | Telegram Bot API (`net/http` 로 직접 호출) |
| 설정 | 서버는 YAML 파일 + 환경변수 덮어쓰기, 에이전트는 환경변수만 |
| 테스트·린트 | `go test` (테이블 기반 테스트), golangci-lint, `go vet` |
| 빌드 | Makefile, 정적 파일은 `embed` 로 바이너리에 포함 |
| 저장소 | bbolt + 자체 시계열 계층 (`docs/decisions/001-storage.md`) |

저장소 조건: DuckDB·SQLite·PostgreSQL 제외 / 단일 바이너리 배포를 해치지 않을 것(임베디드 또는 Go 단일 바이너리) / 시계열 쿼리·보존 기간·다운샘플링을 지원하거나 구현하기 쉬울 것 / 라이선스 적합성.

## 폴더 구조

```text
cmd/
  pulse-server/        서버 실행 진입점
  pulse-agent/         에이전트 실행 진입점
internal/
  collector/           지표 수집
  docker/              컨테이너 상태와 지표 수집 (GET 요청만 보낸다)
  storage/             저장소 인터페이스와 구현
  alert/               규칙 평가, 알림 상태 머신
  notify/              텔레그램 발송
  web/                 핸들러, templ 컴포넌트
  config/              서버 설정 로드·검증
  agent/               에이전트의 버퍼, 전송, 설정
  report/              에이전트와 서버가 함께 쓰는 전송 형식과 검증
  serve/               대시보드와 수신 서버의 공용 실행 코드 (연결 상한, 인증서, 로그 줄이기)
  ingest/              에이전트 수신 전용 서버 (web을 import하지 않는다)
  hosts/               호스트별 최근 값과 상태
  metric/              지표 배치 등 공용 타입
  setting/             공용 설정 타입과 검증, 마스킹
  outbound/            밖으로 나가는 HTTP 클라이언트와 오류 분류
web/static/            uPlot, CSS (embed 대상)
docs/                  architecture.md, stages/, decisions/, qa/
deploy/                systemd 유닛, Dockerfile, Linux 검사(smoke.sh)
```

## 작업 방식 (멀티 에이전트)

1. **architect** 서브에이전트가 `docs/stages/stage-N.md` 를 작성·보완한다 (코드 작성 금지).
2. **사용자 승인 후에만** 구현을 시작한다.
3. 메인 세션(개발자)이 구현하고 테스트를 작성한다.
4. **reviewer** 서브에이전트가 `git diff` 기준으로 검수한다 (코드 수정 금지). [차단] 항목은 수정 후 재검수한다.
5. **qa** 서브에이전트가 완료 기준을 실제 실행으로 검증한다.
6. 통과하면 Conventional Commits 로 커밋하고 사용자에게 요약 보고한다. **다음 단계로 넘어가기 전 사용자 확인 필수.**

## 코딩 규칙

- 에러는 반드시 처리하거나 `%w` 로 감싸서 반환한다. 무시 금지.
- 모든 I/O·외부 호출에 `context` 와 타임아웃을 둔다.
- 전역 변수 금지. 의존성은 주입한다. 유일한 예외는 `go:embed` 변수다(문법상 패키지 수준에만 선언 가능). 비공개로 두고 함수로만 노출한다.
- 저장소는 인터페이스로 추상화한다.
- 고루틴은 종료 경로(ctx 취소)가 반드시 있어야 한다. 유일한 예외는 취소할 수 없는 수집 시스템 호출(`statfs` 등)이다. `internal/collector/probe.go` 한 곳에서만 띄우고, 항목당 1개·전체 21개를 넘지 않으며, 저장소에 접근하지 않는다.
- 로그는 `log/slog` 구조화 로그를 쓴다.

## 도메인 규칙

- **에이전트는 가볍게**: 평상시 CPU 1% 미만, 메모리 상한 명시. 수집 주기는 설정 가능.
- 수집 실패나 대상 다운이 대시보드와 알림 루프를 멈추게 하지 않는다 (타임아웃, 지수 백오프, `down` 상태로 표시).
- **알림은 상태 변화 기반**: 정상→경고 전환 시 1회, 지속 중 재알림은 쿨다운 이후에만, 복구 시 복구 알림. 알림 폭주 금지.
- 서버 시간은 UTC 로 저장하고, 화면은 설정 타임존(기본 `Asia/Seoul`)으로 표시한다.
- 보존 기간을 넘긴 데이터는 자동 삭제하거나 다운샘플링한다.

## 보안 규칙

- 텔레그램 봇 토큰·에이전트 인증 토큰은 환경변수 또는 `.env` 로만 받는다. 코드·로그·커밋에 넣지 않으며, 로그 출력 시 마스킹한다.
- 서버는 `.env` 를 직접 읽지 않는다. 개발에서는 `make dev` 가, 운영에서는 systemd `EnvironmentFile` 이 환경변수로 넣는다.
- 대시보드는 기본 `127.0.0.1` 에 바인딩한다. 외부 공개 시 인증(기본 인증 또는 토큰) 필수.
- 에이전트 → 서버 통신은 공유 토큰 인증 필수, 프로덕션은 TLS 권장.
- Docker 소켓은 읽기 전용 용도로만 사용한다. 컨테이너 조작 기능 금지.

## 자주 쓰는 명령

```bash
make tools                    # golangci-lint를 .tools/ 에 설치 (최초 1회)
make dev                      # .env를 불러와 개발 실행
make test                     # 테스트
make lint                     # golangci-lint + go vet
make build                    # 서버와 에이전트 바이너리 빌드
make dist                     # Linux 배포용 바이너리와 체크섬 (dist/)
make image                    # 서버 컨테이너 이미지 (Docker 필요)
sudo deploy/smoke.sh          # 버려도 되는 Linux에서 유닛과 이미지 검사
make generate                 # templ → Go 코드 생성 (templ 버전은 go.mod로 고정)
make generate-check           # 생성 코드가 최신인지 확인
go run ./cmd/pulse-server     # 서버 직접 실행
```
