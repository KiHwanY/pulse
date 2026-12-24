# Pulse

Go 바이너리 하나로 실행하는 경량 셀프호스팅 서버·Docker 모니터링 도구입니다. 실시간 대시보드와 텔레그램 알림을 제공합니다.

> 첫 버전은 **v0.6.0** 입니다. 계획한 0~6단계를 모두 마쳤습니다. Linux용 바이너리는 [릴리스](https://github.com/KiHwanY/pulse/releases)에서 내려받아 [설치](#linux-서버에-설치하기)합니다.

## 진행 상황

| 단계 | 내용 | 상태 |
| --- | --- | --- |
| 0. 기반 | 프로젝트 뼈대, HTTP 서버, 설정, 샘플 화면, 저장소 선정 | 완료 |
| 1. 단일 호스트 수집·저장 | CPU·메모리·디스크·네트워크 수집, 저장, 조회 API | 완료 |
| 2. 대시보드 | 차트, 실시간 갱신, 기간 선택 | 완료 |
| 3. 알림 | 임계값 규칙, 텔레그램 알림·복구 알림 | 완료 |
| 4. 다중 호스트 | 에이전트 분리, 토큰 인증, 호스트 상태 | 완료 |
| 5. 컨테이너·보존 | 1시간 요약과 90일 보존, Docker 지표 | 완료 |
| 6. 배포·운영 | systemd, Dockerfile, 대시보드 인증 | 완료 |

## 지금 동작하는 것

- CPU·메모리·스왑·디스크·네트워크를 10초마다 수집해 파일 하나에 저장. 원본은 7일, 1시간마다의 평균·최소·최대는 90일 보관한 뒤 삭제(기본값)
- 항목 하나가 실패하거나 멈춰도 나머지는 계속 수집
- 지표 조회 JSON API
- `/`: 현재 값과 수집·저장 상태, 최근 1시간·24시간·7일·30일·90일 차트. 새로고침 없이 갱신
  - 실패하거나 오래된 값은 숨기고 이유를 표시. 데이터가 없는 구간은 차트에서 비워 둠
  - 차트에는 선택한 디스크와 네트워크를 하나씩 표시. 좁은 화면과 다크 모드 지원
  - 실시간 연결은 접속한 컴퓨터마다 4개, 전체 12개까지. 탭을 더 열면 `지금 갱신` 버튼으로 갱신
- CPU·메모리·디스크가 기준을 넘거나 수집·저장이 실패하면 텔레그램으로 경고, 정상으로 돌아오면 복구 알림. 대시보드에도 진행 중인 경고를 표시
- 다른 서버에 설치한 에이전트(`pulse-agent`)의 값을 받아 호스트별로 표시. 최대 15대
  - 서버에 연결할 수 없으면 최근 1시간의 값을 모아 두었다가 이어서 보냄
  - 응답 없는 호스트를 화면에 표시하고 텔레그램으로 알림
- Docker 컨테이너의 상태와 CPU·메모리·네트워크를 표시하고, 꺼지거나 재시작을 반복하면 텔레그램으로 알림. 기본은 꺼져 있음
- 비밀번호를 정하면 리버스 프록시나 직접 TLS로 외부에서 접속. 비밀번호 없이는 이 컴퓨터에서만 열림
- `/healthz`: 상태 확인. 비밀번호 없이 열리며 정상이면 200과 `{"status":"ok"}`
- YAML과 환경변수 설정, 시작 시 검증, 출력에서 토큰 마스킹
- SIGINT·SIGTERM을 받으면 진행 중인 요청을 마치고 종료
- 서버와 에이전트가 각각 단일 바이너리. 화면과 정적 파일 포함 (Linux amd64·arm64, 개발용 macOS arm64)
- systemd 유닛과 서버 컨테이너 이미지. push할 때마다 GitHub Actions가 Ubuntu 24.04(amd64·arm64)에 실제로 설치해 수집, 재시작, 종료를 검사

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
| `server.listen` | `PULSE_LISTEN` | `127.0.0.1:8080` | `IP:포트` 또는 `localhost:포트`. 루프백이 아니면 아래 세 가지가 모두 필요 |
| `server.allowed_hosts` | 없음 | 없음 | 외부에서 접속할 도메인이나 IP. 최대 10개. 있으면 비밀번호 필수 |
| `server.tls_cert`, `server.tls_key` | `PULSE_TLS_CERT`, `PULSE_TLS_KEY` | 없음 | 인증서와 키의 PEM 파일 경로 |
| (환경변수 전용) | `PULSE_WEB_PASSWORD` | 없음 | 대시보드 비밀번호. 공백 없는 ASCII 16~128자 |
| `server.shutdown_timeout` | `PULSE_SHUTDOWN_TIMEOUT` | `10s` | `1s` ~ `60s` |
| `log.level` | `PULSE_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `log.format` | `PULSE_LOG_FORMAT` | `text` | `text`, `json` |
| `display.timezone` | `PULSE_TIMEZONE` | `Asia/Seoul` | IANA 타임존 이름 (`Local` 제외) |
| `collector.interval` | `PULSE_COLLECT_INTERVAL` | `10s` | `5s` ~ `60s` 중 60초를 나누어떨어뜨리는 값 |
| `collector.host` | `PULSE_HOST_NAME` | 시스템 호스트 이름 | 지표에 붙는 이름 |
| `storage.path` | `PULSE_STORAGE_PATH` | `data/pulse.db` | 데이터 파일 경로 (실행 폴더 기준) |
| `storage.retention` | `PULSE_STORAGE_RETENTION` | `168h` | 원본. `24h` ~ `336h` |
| `storage.rollup_retention` | `PULSE_STORAGE_ROLLUP_RETENTION` | `2160h` | 1시간 요약. `storage.retention` ~ `8784h` |
| `alerts.rules` | 없음 | 아래 참고 | 규칙 최대 20개 |
| `alerts.mute_containers` | 없음 | 없음 | 알리지 않을 컨테이너 이름. 최대 100개 |
| `docker.socket` | `PULSE_DOCKER_SOCKET` | 없음(수집하지 않음) | Docker 소켓의 절대 경로. 103바이트 이하 |
| (환경변수 전용) | `PULSE_TELEGRAM_BOT_TOKEN` | 없음 | 텔레그램 봇 토큰 |
| (환경변수 전용) | `PULSE_TELEGRAM_CHAT_ID` | 없음 | 알림을 받을 대화의 숫자 ID 또는 `@채널이름` |
| `ingest.listen` | `PULSE_INGEST_LISTEN` | 없음(받지 않음) | 에이전트를 받을 `IP:포트`. 루프백이 아니면 인증서 필수 |
| `ingest.hosts` | 없음 | 없음 | 받을 호스트 이름 1~15개. 이 서버의 이름은 제외 |
| `ingest.tls_cert`, `ingest.tls_key` | `PULSE_INGEST_TLS_CERT`, `PULSE_INGEST_TLS_KEY` | 없음 | 인증서와 키의 PEM 파일 경로 |
| (환경변수 전용) | `PULSE_AGENT_TOKEN` | 없음 | 에이전트와 함께 쓰는 32~256자 토큰. `ingest.listen` 이 있으면 필수 |

- `storage.retention` 이나 `storage.rollup_retention` 을 줄이면 기간을 넘긴 데이터가 시작 후 약 1시간 뒤부터 차례로 삭제되며 되돌릴 수 없습니다.
- 데이터 파일은 지운 만큼 줄지 않습니다. 빈 곳은 새 데이터가 다시 씁니다.
- 원본 보존 기간보다 긴 차트는 1시간 요약으로 그립니다. 요약 기능이 없던 버전에서 올리면 남아 있는 원본의 요약을 차례로 만듭니다. 기본 설정이면 7일분에 약 30분이고, 보존 기간이나 수집 주기가 길면 그만큼 오래 걸립니다. 그보다 앞의 데이터는 생기지 않습니다.
- 비밀번호가 없던 이전 버전으로 되돌리려면 **리버스 프록시부터 내립니다.** 이전 버전은 `PULSE_WEB_PASSWORD` 를 무시하므로 프록시를 거치면 비밀번호 없이 열릴 수 있습니다. 그다음 `server.allowed_hosts`, `server.tls_cert`, `server.tls_key` 를 `pulse.yaml` 에서 지우고 `server.listen` 을 루프백으로 바꿉니다. 데이터 파일은 그대로 쓸 수 있습니다.
- 1시간 요약이나 컨테이너 기능이 없던 버전으로 되돌리려면 `storage.rollup_retention`, `docker`, `alerts.mute_containers`, `container.` 으로 시작하는 지표의 규칙을 `pulse.yaml` 에서 지우고 이전 프로그램을 실행합니다. 남아 있으면 시작하지 않습니다. 데이터 파일은 그대로 쓸 수 있습니다. 되돌린 직후 에이전트가 늦게 보낸 값은 앞선 약 3시간의 요약에 반영되지 않을 수 있습니다. 컨테이너가 많던 호스트에서는 새 디스크처럼 처음 보는 항목이 저장되지 않을 수 있습니다.
- `collector.host` 를 바꾸면 새 이름으로 저장됩니다. 이전 데이터는 이전 이름으로 조회합니다.
- 다른 위치의 설정 파일은 `-config <경로>` 또는 `PULSE_CONFIG` 로 지정합니다.
- `./bin/pulse-server -print-config` 는 토큰과 비밀번호를 가린 최종 설정을, `-version` 은 버전을 출력합니다.
- 서버는 `.env` 를 직접 읽지 않습니다. `make dev` 로 실행할 때만 환경변수로 불러옵니다.

## 다른 서버 추가하기

지켜볼 서버마다 `pulse-agent` 를 실행합니다. 에이전트가 서버로 접속하므로 지켜볼 서버에는 포트를 열지 않습니다.

1. 토큰을 만들어 서버의 `.env` 에 `PULSE_AGENT_TOKEN` 으로 적습니다. 모든 에이전트가 같은 토큰을 씁니다.

   ```bash
   openssl rand -hex 32
   ```

2. 서버의 `pulse.yaml` 에 받을 주소와 호스트 이름을 적고, 토큰을 환경변수로 넣어 다시 시작합니다. 목록에 없는 이름은 거부합니다.

   ```yaml
   ingest:
     listen: 0.0.0.0:8081
     hosts: [web-1, db-1]
     tls_cert: /etc/pulse/cert.pem
     tls_key: /etc/pulse/key.pem
   ```

3. 지켜볼 서버에 `bin/pulse-agent` 를 복사하고 환경변수를 넣어 실행합니다. Linux용은 `make dist` 로 만들고, systemd 유닛은 [Linux 서버에 설치하기](#linux-서버에-설치하기)를 봅니다.

| 환경변수 | 기본값 | 내용 |
| --- | --- | --- |
| `PULSE_SERVER_URL` | 필수 | `https://호스트[:포트]`. `http://` 는 루프백 IP만 |
| `PULSE_AGENT_TOKEN` | 필수 | 서버와 같은 토큰 |
| `PULSE_HOST_NAME` | 시스템 호스트 이름 | 서버의 `ingest.hosts` 에 적은 이름. `-print-config` 로 확인 |
| `PULSE_COLLECT_INTERVAL` | `10s` | 서버와 달라도 됨 |
| `PULSE_DOCKER_SOCKET` | 없음(수집하지 않음) | 그 서버의 Docker 소켓. 아래 "Docker 컨테이너" 참고 |
| `PULSE_LOG_LEVEL`, `PULSE_LOG_FORMAT` | `info`, `text` | 서버와 같음 |

- 사설 인증서는 에이전트에 `SSL_CERT_FILE` 로 발급자의 인증서를 지정합니다. 검증을 끄는 설정은 없습니다. 서버의 인증서 파일을 갱신하면 1분 안에 새로 읽으며 재시작할 필요가 없습니다.
- 8081 포트는 방화벽에서 에이전트의 IP에만 여는 것을 권합니다.
- 토큰을 가진 쪽은 목록의 어떤 이름으로도 값을 보낼 수 있습니다. 에이전트를 설치한 서버가 침해되면 토큰을 바꾸세요.
- 호스트를 빼려면 `ingest.hosts` 에서 지우고 다시 시작합니다. 저장된 값은 보존 기간이 지나면 삭제됩니다.
- 데이터는 7일에 시계열당 약 1 MB입니다. 6대면 약 300 MB(호스트당 시계열 50개), 최대인 16대면 약 1.4 GB(85개)로 추정합니다. 90일의 1시간 요약은 원본의 약 10 %가 더 듭니다.
- 두 서버의 시계가 60초 넘게 다르면 값을 저장하지 않고 화면에 표시합니다. NTP를 켜 두세요. 모든 호스트에 시계 문구가 나오면 Pulse 서버의 시계를 확인하세요.
- 새 버전으로 바꿀 때는 서버를 먼저 바꾸고 에이전트를 바꿉니다. 에이전트가 더 새 버전이면 컨테이너만 보이지 않고 나머지는 그대로 동작합니다.

인증서가 없으면 서버의 `ingest.listen` 을 `127.0.0.1:8081` 로 두고 다음 중 하나를 씁니다.

- **SSH 터널**: 지켜볼 서버에서 아래 명령을 계속 켜 두고 `PULSE_SERVER_URL=http://127.0.0.1:8081` 로 실행합니다.

  ```bash
  ssh -N -L 127.0.0.1:8081:127.0.0.1:8081 user@server
  ```

- **리버스 프록시**: 인증서를 가진 프록시가 8081로 넘깁니다. Caddy의 예입니다.

  ```text
  pulse.example.com {
  	reverse_proxy 127.0.0.1:8081
  }
  ```

  이 주소는 에이전트만 씁니다. 대시보드(8080)를 외부에 여는 방법은 [외부에서 접속하기](#외부에서-접속하기)를 봅니다.

## Docker 컨테이너

> **소켓에 접근할 수 있는 프로그램은 사실상 그 서버의 root 권한을 갖습니다.** Pulse는 조회(GET) 요청만 보내지만, Pulse가 침해되면 서버 전체가 침해될 수 있습니다. 그래서 기본으로 꺼져 있습니다. 소켓을 읽기 전용으로 마운트해도 이 위험은 줄지 않습니다.

컨테이너를 볼 서버마다 소켓의 경로를 적고 다시 시작합니다. 서버는 `docker.socket`, 에이전트는 환경변수입니다.

```bash
PULSE_DOCKER_SOCKET=/var/run/docker.sock ./bin/pulse-agent
```

| 환경 | 소켓 경로 |
| --- | --- |
| Linux | `/var/run/docker.sock`. Pulse를 실행하는 사용자가 `docker` 그룹에 있어야 함 |
| Linux rootless | `/run/user/<UID>/docker.sock`. 일부 값이 없을 수 있음 |
| Docker Desktop (macOS) | `~/.docker/run/docker.sock` 의 절대 경로. 비율은 가상 머신 기준 |

- Docker 20.10(API 1.41) 이상이 필요합니다. Podman은 지원하지 않습니다.
- CPU는 `docker stats` 와 달리 **서버 전체를 100 %** 로 계산합니다. 메모리는 `docker stats` 와 같습니다.
- 한 서버에서 50개까지 수집합니다. 넘으면 꺼지거나 헬스체크에 실패한 것(최대 25개)을 먼저 넣고, 나머지는 이름순입니다. 새로 만든 컨테이너는 1분 뒤부터 나옵니다. 다시 만들어도 이름이 같으면 차트가 이어집니다.
- 헬스체크 실패, 10분 안에 재시작의 흔적이 3번 이상, 0과 143이 아닌 종료 코드로 꺼진 상태가 2분 이어지면 알립니다. 0과 143은 의도한 중지로 봅니다. `docker stop` 에 10초 안에 응답하지 않는 컨테이너는 137로 끝나 알림이 옵니다.
- Pulse가 켜져 있는 동안 실행 중인 것을 본 컨테이너만 꺼짐을 알립니다. 서버를 재부팅한 뒤 다시 뜨지 않은 컨테이너는 화면의 중지 수에만 나옵니다.
- 50개를 넘는 서버에서는 목록에 들지 못한 컨테이너의 재시작 반복을 놓칠 수 있습니다. 경고 중인 컨테이너를 삭제하거나 정상 종료하면 종료 알림이 오지 않고 경고가 남을 수 있습니다.
- 알리지 않을 컨테이너는 서버의 `alerts.mute_containers` 에 이름을 적습니다. `container.mem_percent` 같은 지표로 임계값 규칙도 쓸 수 있습니다. `label` 이 컨테이너 이름입니다.
- 환경변수, 라벨, 실행 명령은 저장하거나 전송하지 않습니다. 컨테이너 이름은 에이전트에서 서버로, 알림이 생기면 텔레그램으로 전송됩니다.
- 컨테이너 20개면 데이터가 서버당 약 170 MB(원본 7일과 90일 요약)로 추정됩니다. 이름이 계속 바뀌는 컨테이너가 많으면 1시간 넘게 값이 없던 이름부터 지워지며, 지워진 이름의 과거 값은 볼 수 없습니다.

## 텔레그램 알림

1. 텔레그램에서 [@BotFather](https://t.me/BotFather)에게 `/newbot` 을 보내 봇을 만들고 토큰을 받습니다.
2. `.env.example` 을 `.env` 로 복사해 `PULSE_TELEGRAM_BOT_TOKEN` 에 토큰을 적습니다.
3. 봇에게 아무 메시지나 보냅니다. 그룹에서 받으려면 그룹에 봇을 넣고 메시지를 씁니다.
4. 아래 명령의 결과에서 `chat` 안의 `id` 를 찾아 `PULSE_TELEGRAM_CHAT_ID` 에 적습니다. 그룹의 ID는 음수입니다. 토큰이 셸 기록에 남지 않는 방법이며, 웹훅을 쓰는 봇에서는 동작하지 않습니다.

   ```bash
   set -a; . ./.env; set +a
   printf 'url = "https://api.telegram.org/bot%s/getUpdates"\n' "$PULSE_TELEGRAM_BOT_TOKEN" | curl -sS -K -
   ```

5. 값을 다시 불러와 시험 메시지를 보냅니다. 성공하면 `test message sent` 가 나옵니다.

   ```bash
   set -a; . ./.env; set +a
   ./bin/pulse-server -test-telegram
   ```

토큰과 대화 ID 중 하나라도 없으면 서버는 그대로 실행되고 알림만 꺼집니다. 발송 상태는 대시보드의 `텔레그램` 항목에 나옵니다.

### 규칙

기본 규칙은 CPU와 메모리가 90 % 이상으로 10분, 디스크가 90 % 이상으로 5분 이어질 때입니다. 바꾸려면 `pulse.yaml` 의 `alerts.rules` 에 적습니다. 적은 목록이 기본 규칙을 대신합니다. 예시는 `pulse.example.yaml` 에 있습니다.

| 항목 | 기본값 | 내용 |
| --- | --- | --- |
| `name` | 필수 | 알림에 나오는 이름. 겹치면 안 됨 |
| `metric` | 필수 | `/api/v1/series` 에 나오는 지표 이름 |
| `host` | 전체 | 이 호스트에만 적용. 이 서버나 `ingest.hosts` 의 이름 |
| `label` | 전체 | 마운트 경로, 네트워크 이름, 컨테이너 이름. 비우면 각각 따로 감시 |
| `when` | `above` | `above`(이상), `below`(이하) |
| `threshold` | 필수 | 기준. 단위는 %, 바이트, 바이트/초 |
| `for` | `5m` | 이만큼 이어져야 경고. 복구도 같은 시간이 필요 |
| `cooldown` | `4h` | 경고가 계속될 때 다시 알리는 간격 |

- 수집이나 저장이 5분 넘게 실패하면 규칙과 관계없이 알립니다.
- 다른 호스트의 보고가 끊기면 약 2분 30초 뒤 `호스트 응답 없음` 을 알립니다. 그동안 그 호스트의 다른 알림은 보내지 않습니다.
- 텔레그램에 연결할 수 없으면 최대 500건까지 모아 두었다가 보냅니다. 정상적으로 재시작하면 같은 경고를 다시 보내지 않습니다.
- **Pulse 서버가 꺼지거나 그 네트워크가 끊기면 알림이 오지 않습니다.** 중요한 서버와는 다른 곳에 두세요.
- 호스트 이름, 마운트 경로, 컨테이너 이름, 지표 값이 텔레그램 서버로 전송됩니다.

## 조회 API

| 경로 | 내용 |
| --- | --- |
| `GET /api/v1/hosts` | 호스트 목록과 상태 |
| `GET /api/v1/status` | 수집 항목과 저장의 현재 상태 (`host` 로 선택, 기본은 이 서버) |
| `GET /api/v1/containers` | 컨테이너의 현재 상태 (`host` 로 선택) |
| `GET /api/v1/series` | 저장된 지표 목록 (`host` 로 거르기) |
| `GET /api/v1/query` | 지표의 구간별 평균·최소·최대 |

`query` 는 `metric` 이 필수이고 `label`, `host`, `from`, `to`(RFC 3339), `step`(예: `1m`)을 받습니다. 기본은 최근 1시간이며 한 번에 366일, 2,000점까지 조회합니다. `step` 이 1시간보다 크면 1시간의 배수여야 합니다. 원본이 지워진 구간은 `step` 이 1시간 이상일 때만 값이 나옵니다. 데이터가 없는 구간은 `null` 입니다.

```bash
curl 'http://localhost:8080/api/v1/query?metric=cpu.usage_percent'
```

## Linux 서버에 설치하기

systemd가 있는 Linux(amd64, arm64)에 바이너리와 유닛을 설치합니다. 컨테이너로 실행하려면 [컨테이너로 실행하기](#컨테이너로-실행하기)를 봅니다.

1. 서버에서 [릴리스](https://github.com/KiHwanY/pulse/releases)의 파일을 내려받습니다. arm64 서버에서는 아래의 `amd64` 를 모두 `arm64` 로 바꿉니다.

   ```bash
   for f in pulse-server-linux-amd64 SHA256SUMS pulse-server.service pulse.example.yaml; do
     curl -fLO "https://github.com/KiHwanY/pulse/releases/download/v0.6.0/$f"
   done
   ```

   소스에서 직접 만들려면 개발 컴퓨터에서 아래처럼 만들어 복사합니다. `dist/` 에 두 프로그램의 Linux용 바이너리와 `SHA256SUMS` 가 생깁니다.

   ```bash
   make dist
   ```

   ```bash
   scp dist/pulse-server-linux-amd64 dist/SHA256SUMS deploy/pulse-server.service pulse.example.yaml user@server:
   ```

2. 서버에서 체크섬을 확인하고 설치합니다.

   ```bash
   sha256sum -c --ignore-missing SHA256SUMS
   sudo useradd --system --no-create-home --shell /usr/sbin/nologin pulse
   sudo install -m 755 pulse-server-linux-amd64 /usr/local/bin/pulse-server
   sudo install -d -m 755 /etc/pulse
   sudo install -m 644 pulse.example.yaml /etc/pulse/pulse.yaml
   sudo install -m 600 /dev/null /etc/pulse/server.env
   sudo install -m 644 pulse-server.service /etc/systemd/system/
   ```

3. 토큰과 비밀번호는 `/etc/pulse/server.env` 에 `이름=값` 으로 적습니다. 쓰는 것만 적고 따옴표는 쓰지 않습니다. 항목은 `.env.example` 과 같습니다.

   ```bash
   sudoedit /etc/pulse/server.env
   ```

4. 시작합니다. 재부팅해도 다시 뜹니다.

   ```bash
   sudo systemctl daemon-reload
   sudo systemctl enable --now pulse-server
   curl --retry 10 --retry-delay 1 --retry-connrefused http://127.0.0.1:8080/healthz
   ```

화면은 [SSH 터널이나 도메인](#외부에서-접속하기)으로 봅니다. 로그는 `journalctl -u pulse-server` 입니다.

**에이전트**는 지켜볼 서버에 같은 방법으로 설치합니다. `pulse-agent-linux-amd64` 와 `pulse-agent.service` 를 쓰고, `pulse` 사용자를 만든 뒤 설정을 모두 `/etc/pulse/agent.env`(root, 0600)에 적습니다. 항목은 [다른 서버 추가하기](#다른-서버-추가하기)에 있습니다.

- 데이터는 `/var/lib/pulse/pulse.db` 에 저장됩니다. 유닛이 `storage.path` 보다 먼저 적용되므로 `pulse.yaml` 에서 바꿔도 듣지 않습니다.
- 메모리는 서버 512 MB, 에이전트 96 MB까지입니다. 바꾸려면 `sudo systemctl edit pulse-server` 에서 `MemoryMax` 와 `Environment=GOMEMLIMIT=` 을 함께 고치고 `sudo systemctl restart pulse-server` 를 실행합니다.
- 설정이 틀리면 10초마다 다시 시작하며 같은 오류를 로그에 남깁니다. 고치면 스스로 살아납니다.
- 직접 TLS를 쓰면 `pulse` 사용자가 키를 읽을 수 있어야 합니다. 키의 소유자는 `pulse`, 권한은 `0400` 으로 둡니다.
- Docker 컨테이너를 보려면 `sudo systemctl edit pulse-server` 에 아래를 적고, 환경변수 파일에 `PULSE_DOCKER_SOCKET=/var/run/docker.sock` 을 더한 뒤 `sudo systemctl restart pulse-server` 를 실행합니다. 이때부터 Pulse는 사실상 root 권한을 가지며 유닛의 보호 옵션은 큰 의미가 없습니다.

  ```ini
  [Service]
  SupplementaryGroups=docker
  ```

### 컨테이너로 실행하기

Linux의 서버만 지원합니다. 에이전트는 위의 유닛으로 설치하세요. 이미지는 공개 저장소에 올리지 않으므로 실행할 서버에서 직접 만듭니다.

```bash
make image
```

`이미지태그` 는 만들어진 이미지의 버전(`docker image ls pulse-server`)으로 바꿉니다. 설정 파일은 위의 2~3번처럼 `/etc/pulse` 에 둡니다.

```bash
sudo docker run -d --name pulse --network host --restart unless-stopped --stop-timeout 90 \
  --read-only --cap-drop ALL --security-opt no-new-privileges --memory 512m \
  --log-opt max-size=10m --log-opt max-file=3 \
  -v pulse-data:/var/lib/pulse -v /:/host:ro,rslave \
  -v /etc/pulse/pulse.yaml:/etc/pulse/pulse.yaml:ro -e PULSE_CONFIG=/etc/pulse/pulse.yaml \
  --env-file /etc/pulse/server.env -e PULSE_HOST_NAME=main pulse-server:이미지태그
```

- `PULSE_HOST_NAME` 을 반드시 적습니다. 바뀌면 새 호스트로 저장됩니다.
- `--network host` 가 있어야 서버의 네트워크 값이 나오고 `127.0.0.1` 로 접속할 수 있습니다. `-p` 로 여는 방법은 직접 TLS를 쓸 때만 됩니다. 이때는 인증서도 연결하고, 65532 사용자가 키를 읽을 수 있어야 합니다.
- `-v /:/host:ro,rslave` 는 디스크 사용률을 읽기 위한 것입니다. 디스크 이름이 `/host` 로 나옵니다. 서버의 파일을 Pulse에 읽기 전용으로 보여주므로 디스크 값이 필요 없으면 뺍니다.
- 이름 있는 볼륨 대신 서버의 폴더를 연결하면 소유자를 `65532:65532`, 권한을 `700` 으로 바꿔야 합니다.

## 백업과 업그레이드

**백업**은 서버를 멈추고 파일을 복사합니다. 실행 중에 복사한 파일은 깨져 있을 수 있습니다. 에이전트는 그동안의 값을 모아 두었다가 보내므로, 이 서버의 몇 초만 빕니다.

```bash
sudo systemctl stop pulse-server
sudo install -d -m 700 /var/backups/pulse
sudo install -m 600 /var/lib/pulse/pulse.db "/var/backups/pulse/pulse-$(date +%F).db"
sudo systemctl start pulse-server
```

`/etc/pulse` 도 함께 백업합니다. `*.env` 에는 비밀값이 있습니다. 컨테이너로 실행하면 `sudo docker stop pulse` 로 멈춘 뒤 `sudo docker cp pulse:/var/lib/pulse/pulse.db .` 로 복사하고 `sudo docker start pulse` 로 다시 켭니다. 복구할 때는 볼륨에 놓은 파일의 소유자가 65532여야 합니다.

**복구**는 멈춘 뒤 지금 파일을 옮겨 두고 백업을 놓습니다. 경고 상태도 백업한 때로 돌아가므로 지난 경고의 알림이 다시 올 수 있습니다.

```bash
sudo systemctl stop pulse-server
sudo mv /var/lib/pulse/pulse.db /var/lib/pulse/pulse.db.old
sudo install -o pulse -g pulse -m 600 /var/backups/pulse/pulse-2026-12-24.db /var/lib/pulse/pulse.db
sudo systemctl start pulse-server
```

**업그레이드**는 백업한 뒤 바이너리만 바꿉니다. 서버를 먼저, 에이전트를 나중에 합니다. 이전 바이너리를 남겨 두면 되돌릴 수 있습니다. 되돌리기 전에 지울 설정은 [설정](#설정)에 있습니다.

```bash
sha256sum -c --ignore-missing SHA256SUMS
sudo cp -p /usr/local/bin/pulse-server /usr/local/bin/pulse-server.prev
sudo systemctl stop pulse-server
sudo install -m 755 pulse-server-linux-amd64 /usr/local/bin/pulse-server
sudo systemctl start pulse-server
pulse-server -version
curl --retry 10 --retry-delay 1 --retry-connrefused http://127.0.0.1:8080/healthz
```

- 데이터 파일이 손상되면 서버가 시작하자마자 끝나고 10초마다 다시 시작합니다. 위의 방법으로 백업을 놓거나, 파일을 옮기고 새로 시작합니다.
- ext4의 fast commit을 켠 서버는 커널이 5.10.94, 5.15.27, 5.17 이상이어야 합니다. 그보다 낮으면 데이터 파일이 손상될 수 있습니다.

## 외부에서 접속하기

기본 설정은 Pulse를 실행한 컴퓨터에서만 열립니다. 원격 서버의 화면은 SSH 터널로 보는 것이 가장 안전하고, 설정도 필요 없습니다.

```bash
ssh -L 8080:127.0.0.1:8080 user@server
```

도메인으로 접속하려면 비밀번호와 HTTPS가 필요합니다. 비밀번호가 평문으로 나가는 설정(외부 주소에서 HTTP)은 거부하며, VPN 안에서도 같습니다.

1. **비밀번호를 먼저 정합니다.** `.env` 에 `PULSE_WEB_PASSWORD` 로 적습니다. `PULSE_AGENT_TOKEN` 과 같은 값은 쓸 수 없습니다.

   ```bash
   openssl rand -hex 16
   ```

2. `pulse.yaml` 에 접속할 이름을 적고 다시 시작합니다. 목록에 없는 이름으로 온 요청은 거부합니다(421).

   ```yaml
   server:
     allowed_hosts: [pulse.example.com]
   ```

3. 아래 두 방법 중 하나로 HTTPS를 엽니다.

> **비밀번호 없이 프록시를 연결하지 마세요.** nginx의 기본 설정은 `Host` 를 `127.0.0.1:8080` 으로 바꿔 보내므로 누구나 대시보드를 볼 수 있게 되고, Pulse는 이를 알아챌 수 없습니다.

**리버스 프록시(권장)**: 프록시가 인증서를 받고 갱신합니다. Pulse는 `127.0.0.1:8080` 그대로 둡니다. 프록시에 별도의 기본 인증을 걸면 충돌하므로 한쪽만 씁니다.

```text
# Caddy
pulse.example.com {
	reverse_proxy 127.0.0.1:8080
}
```

```nginx
# nginx의 HTTPS server 블록 안
location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $remote_addr;
}
```

**직접 TLS**: 인증서를 준비해 Pulse가 직접 받습니다. 갱신한 파일은 1분 안에 다시 읽습니다.

```yaml
server:
  listen: 0.0.0.0:8443
  allowed_hosts: [pulse.example.com]
  tls_cert: /etc/pulse/tls/fullchain.pem
  tls_key: /etc/pulse/tls/privkey.pem
```

브라우저가 물으면 사용자 이름 `pulse` 와 비밀번호를 입력합니다. `curl` 은 `-u pulse` 를 쓰면 비밀번호를 물어봅니다.

- 로그아웃은 없습니다. 공용 컴퓨터에서는 시크릿 창을 쓰고 닫습니다.
- 비밀번호를 바꾸려면 환경변수를 고치고 다시 시작합니다. 열려 있던 탭은 새로고침합니다.
- 비밀번호를 10번 틀리면 그 주소는 6초에 한 번씩만 시도할 수 있습니다(429). 이때는 맞는 비밀번호도 거부합니다. 프록시가 `X-Forwarded-For` 를 보내지 않으면 프록시를 거친 사용자가 모두 함께 제한됩니다.

## 보안

- **외부에 열면서 Docker 소켓까지 연결하면 위험이 커집니다.** Pulse가 침해되면 서버 전체가 침해될 수 있으므로, 이때는 SSH 터널이나 VPN을 권합니다.
- 비밀번호가 있으면 `/healthz` 를 뺀 화면, API, 정적 파일이 모두 비밀번호를 요구합니다. 화면과 API는 조회만 하며 서버를 조작하는 기능은 없습니다.
- `Host` 헤더가 `localhost`, 루프백 주소, `server.allowed_hosts` 가 아닌 요청은 거부합니다.
- 에이전트를 받는 포트는 따로 열리며 화면과 조회 API를 제공하지 않습니다.
- 토큰, 비밀번호, 대화 ID는 YAML에 적을 수 없고 환경변수로만 받습니다. `.env` 는 커밋하지 마세요.

## 개발

| 명령 | 동작 |
| --- | --- |
| `make tools` | golangci-lint를 `.tools/` 에 설치 (최초 1회) |
| `make dev` | `.env` 를 불러와 개발 실행 |
| `make test` | 레이스 검사를 포함한 전체 테스트 |
| `make lint` | `go vet` 과 golangci-lint |
| `make generate` | `.templ` 에서 Go 코드 생성 |
| `make generate-check` | 생성된 코드가 최신인지 확인 |
| `make build` | `bin/pulse-server`, `bin/pulse-agent` 빌드 |
| `make dist` | Linux용 바이너리와 체크섬을 `dist/` 에 생성. 커밋하지 않은 변경이 있으면 경고 |
| `make image` | `make dist` 뒤에 서버 이미지 생성 (Docker 필요) |
| `sudo deploy/smoke.sh` | 유닛과 이미지를 실제로 실행해 검사. **버려도 되는 Linux에서만** 실행 |

기술 스택: Go, [templ](https://templ.guide), [HTMX](https://htmx.org), [bbolt](https://github.com/etcd-io/bbolt), [gopsutil](https://github.com/shirou/gopsutil), [uPlot](https://github.com/leeoniya/uPlot). 포함한 웹 파일의 버전과 라이선스는 [web/static](web/static/README.md)에 있습니다.

## 문서

- [아키텍처와 로드맵](docs/architecture.md)
- [저장소 결정](docs/decisions/001-storage.md)
- [0단계 설계](docs/stages/stage-0.md)와 [QA 보고서](docs/qa/stage-0-report.md)
- [1단계 설계](docs/stages/stage-1.md)와 [QA 보고서](docs/qa/stage-1-report.md)
- [2단계 설계](docs/stages/stage-2.md)와 [QA 보고서](docs/qa/stage-2-report.md)
- [3단계 설계](docs/stages/stage-3.md)와 [QA 보고서](docs/qa/stage-3-report.md)
- [4단계 설계](docs/stages/stage-4.md)와 [QA 보고서](docs/qa/stage-4-report.md)
- [5단계 설계](docs/stages/stage-5.md)와 [QA 보고서](docs/qa/stage-5-report.md)
- [6단계 설계](docs/stages/stage-6.md)와 [QA 보고서](docs/qa/stage-6-report.md)
- [개발 규칙](CLAUDE.md)

## 라이선스

[MIT](LICENSE). 포함한 웹 파일의 라이선스는 [web/static/LICENSES.txt](web/static/LICENSES.txt)에 있습니다.
