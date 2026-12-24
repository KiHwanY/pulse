# Stage 6: 배포·운영

> 상태: **승인됨** (2026-12-24). 7장의 질문 6개를 모두 추천안으로 정했다. **6a는 구현과 QA를 마쳤고**([QA 보고서](../qa/stage-6-report.md)), 6b가 남았다.

이 문서의 용량·시간 수치는 "측정"이라고 적지 않은 한 모두 **추정 또는 목표값**이다. 외부 사실은 2026-12-24에 확인했고 링크는 8장에 있다. 기존 동작은 HEAD `9dd6806` 의 코드에서 확인했다. Linux에서 실행해 본 것은 아직 없다.

## 1. 목표

Linux 서버에 Pulse를 설치해 재부팅과 장애 뒤에도 스스로 살아나게 하고, 비밀번호로 보호한 대시보드를 외부에서 안전하게 본다.

## 2. 범위 / 범위 밖

두 부분으로 나눠 **6a를 먼저** 구현·검수·QA·커밋하고 6b로 넘어간다.

- **6a 외부 접속**: 대시보드 비밀번호, 직접 TLS, 외부 이름 허용, 시도 제한, 컨테이너 50개 초과 시의 순서 변경
- **6b 배포**: 배포용 바이너리와 체크섬, `-version`, systemd 유닛, 서버 이미지, Linux 검증, 백업·업그레이드 안내

| 꼭 필요한 것 | 넣지 않는 것과 이유 |
| --- | --- |
| 비밀번호 하나 | 사용자 여러 명, 권한, 2단계 인증, OAuth. 혼자 쓰는 읽기 전용 화면이다 |
| 직접 TLS와 리버스 프록시 | 인증서 자동 발급(ACME). 프록시가 한다 |
| systemd 유닛 2개 | deb·rpm·Homebrew, 설치 스크립트, Kubernetes, 자동 갱신 |
| 서버 이미지 | 에이전트 이미지(3.8), 이미지 저장소에 올리기 |
| 멈추고 복사하는 백업 | 실행 중 백업, 예약 백업 기능(3.9) |

화면에서의 규칙 편집과 호스트 추가는 계속 범위 밖이다. 상태를 바꾸는 요청이 생기면 CSRF 방어부터 설계해야 한다.

## 3. 설계

### 3.1 패키지와 요청의 흐름

```text
internal/serve/    ingest와 web에서 옮긴 것: 연결 상한, 인증서 다시 읽기, 로그 줄이기, Serve   (신규 폴더, 동작 그대로)
internal/web/      auth.go(비밀번호, 시도 제한) 추가. host.go에 외부 이름 추가
internal/config/   server.allowed_hosts, server.tls_cert, server.tls_key, 비밀번호
deploy/            pulse-server.service, pulse-agent.service, Dockerfile, smoke.sh
```

```text
연결 상한 → (TLS) → 보안 헤더 → Host 확인(421) → 비밀번호(401, 429) → 경로
                                                    └ /healthz 는 통과
```

- `ingest` 는 앞으로도 `web` 을 import하지 않고, `web` 도 `ingest` 를 import하지 않는다. 둘이 함께 쓰는 것만 `internal/serve` 로 옮긴다.
- **새 Go 의존성은 없다.** 저장 형식과 전송 형식은 바꾸지 않는다.

```go
// internal/serve
func LoadCertificate(certPath, keyPath string, read func() (time.Time, time.Duration), logger *slog.Logger) (*Certificate, error)
func NewListener(ln net.Listener, cert *Certificate) net.Listener // 연결 상한, cert가 있으면 TLS
func Run(ctx context.Context, name string, srv *http.Server, ln net.Listener, shutdownTimeout time.Duration, log *slog.Logger) error

// internal/web
type Deps struct {
	// 기존 항목
	Password     setting.Secret // 비어 있으면 인증하지 않는다. config가 외부 접속과의 조합을 막는다
	AllowedHosts []string       // 루프백 외에 받을 Host 이름
	Read         func() (wall time.Time, mono time.Duration)
}
```

### 3.2 대시보드 인증 (6a)

**HTTP 기본 인증, 비밀번호 하나**(질문 1). 사용자 이름은 `pulse` 로 고정한다. 비밀번호는 환경변수 `PULSE_WEB_PASSWORD` 로만 받는다.

| 방법 | 판단 |
| --- | --- |
| **기본 인증** | **추천.** 브라우저, SSE, `curl` 이 그대로 지원한다. 로그인 화면, 세션, JavaScript가 필요 없다. Fetch 표준은 같은 출처의 요청에 저장한 인증 정보를 자동으로 붙인다. 단점은 로그아웃이 없다는 것이다. 브라우저를 닫거나 시크릿 창을 쓴다 |
| 로그인 화면 + 세션 쿠키 | 로그아웃과 만료가 있다. 대신 세션 저장·만료, 로그인 요청의 CSRF 방어, 만료 시 화면 처리가 필요하고 `curl` 은 따로 다뤄야 한다 |
| Bearer 토큰 | 버린다. 브라우저의 주소 이동과 `EventSource` 는 헤더를 넣을 수 없어 토큰이 URL에 들어간다 |

**언제 요구하는가**

| 설정 | 동작 |
| --- | --- |
| 비밀번호 없음 + 루프백 + `allowed_hosts` 없음 | **지금과 똑같다.** 인증 없이 열린다. 기존 설치와 SSH 터널에서 바꿀 것이 없다 |
| 비밀번호 있음 | 루프백에서도 요구한다 |
| 루프백이 아닌 주소, 또는 `allowed_hosts` 있음 | 비밀번호가 없으면 코드 2로 시작하지 않는다 |

**경로별 처리**: `/healthz` 만 비밀번호 없이 연다. 상태 한 줄뿐이고 외부 감시 도구가 쓴다. Host 확인은 그대로 받는다. 화면, 조각, SSE, API, **정적 파일도 모두** 비밀번호를 요구한다. 예외가 적을수록 실수가 적다.

| 상황 | 응답 |
| --- | --- |
| 없음, 틀림, 다른 사용자 이름, 다른 방식 | 401. `WWW-Authenticate: Basic realm="Pulse", charset="UTF-8"`. 셋을 구별하지 않는다 |
| 시도 제한 | 429, `Retry-After: 6` |
| 본문 | `/api/` 는 기존 형식의 JSON(`unauthorized`, `too_many_attempts`), 나머지는 짧은 글. 입력값을 넣지 않는다 |
| 공통 | `Cache-Control: no-store`. CSP `default-src 'self'` 와 `nosniff` 는 401과 429에도 붙는다 |

- **비교**: 사용자 이름과 비밀번호를 각각 SHA-256으로 바꿔 `subtle.ConstantTimeCompare` 로 비교하고, 둘 다 계산한 뒤 합친다. 길이도 드러나지 않는다. 느린 해시(bcrypt)는 쓰지 않는다. 평문이 환경변수에 있어 얻는 것이 없고 SSE와 조회마다 CPU를 쓴다.
- **형식**: 공백을 뺀 ASCII 16~128자. `openssl rand -hex 16` 으로 만든다. `PULSE_AGENT_TOKEN` 과 같으면 거부한다. 에이전트가 설치된 모든 서버가 그 값을 갖고 있기 때문이다.
- **로그**: 실패는 1분에 최대 한 줄 `warn` 과 횟수, 원격 IP. 보낸 이름과 비밀번호는 넣지 않는다. `Secret` 을 쓰므로 `-print-config` 와 `debug` 로그는 가려진다. HTTP/1만 써서 `GODEBUG=http2debug` 로도 새지 않게 한다(4단계와 같은 이유).
- **CSRF**: 등록된 경로는 모두 `GET` 이고 상태를 바꾸는 요청이 **없다**(`NewHandler` 에서 확인). 그래서 토큰을 두지 않는다. AC5가 다른 메서드의 거부를 지킨다. 외부 페이지가 SSE 자리를 차지하는 것은 기존 `Sec-Fetch-Site` 확인이 막는다. CORS 헤더는 없다.
- **교체**: 환경변수를 바꾸고 재시작한다. 열려 있던 탭은 새로고침해 다시 입력한다.

**시도 제한**: 클라이언트마다 실패 10번까지 받고, 6초마다 한 번씩 다시 채운다(1분에 10번).

1. 그 클라이언트가 직전에 틀린 값(이름과 비밀번호)과 같으면 401만 주고 세지 않는다. 남은 횟수가 없어도 같다. 비밀번호를 바꾼 뒤 옛 값을 계속 보내는 탭이 같은 주소의 사용자를 막지 않게 한다.
2. 남은 횟수가 없으면 **비교하지 않고** 429다. 맞는 비밀번호도 이때는 429다. 구별되면 제한이 아니다.
3. 맞으면 통과하고 횟수를 쓰지 않는다. 틀리면 하나 쓴다. 인증 정보가 없는 요청은 세지 않는다.

**클라이언트의 구별**: 원격 IP다(IPv6은 앞 64비트). 원격이 루프백이면 `X-Forwarded-For` 의 **마지막** 값을 쓰고, 없으면 `루프백` 하나로 센다. 이 값은 제한에만 쓰고 접근 허용에는 쓰지 않는다. 그래서 프록시로 들어온 공격이 SSH 터널의 사용자를 막지 않는다. 기억하는 주소는 1,024개까지이고, 다 채워진 것부터 지우며, 자리가 없으면 나머지를 하나로 묶어 센다. `루프백` 은 이 상한과 관계없이 따로 센다.

여러 IP를 쓰는 공격은 이 제한으로 막지 못한다. 그때의 방어는 비밀번호의 길이다. 임의의 32자(128비트)를 쓰면 추측할 수 없다.

### 3.3 외부 접속 (6a)

**원칙: 비밀번호가 평문으로 네트워크에 나가는 설정은 만들 수 없다**(질문 2). 4단계 수신 서버의 규칙과 같다.

| 방법 | 설정 | 판단 |
| --- | --- | --- |
| SSH 터널 | 없음 | 지금과 같다. 가장 안전하다 |
| **리버스 프록시** | 루프백 + `allowed_hosts` + 비밀번호 | **추천.** 프록시가 인증서를 받고 갱신한다 |
| 직접 TLS | 외부 주소 + 인증서 + `allowed_hosts` + 비밀번호 | 바이너리만으로 끝난다. 인증서를 준비해야 한다 |
| 외부 주소에서 평문 | - | **거부한다.** VPN 안에서도 같다 |

- **Host 확인**: 루프백 이름과 주소는 계속 받는다. 그 밖에는 `allowed_hosts` 와 대소문자 구분 없이 같을 때만 받고 포트는 보지 않는다. 와일드카드는 없다. 아니면 421이다. 비밀번호가 있어도 확인한다. DNS rebinding으로 온 요청에 브라우저가 인증 정보를 붙이지는 않지만, 비밀번호 없이 쓰는 설치와 같은 코드를 쓴다.
- **TLS**: 1.2 이상, HTTP/1만. 인증서를 주면 루프백에서도 TLS를 쓴다. 갱신한 파일은 1분 안에 다시 읽는다. 수신 서버의 코드를 그대로 쓴다. HSTS는 붙이지 않는다. 같은 이름의 다른 서비스까지 영향을 준다.
- **연결 상한**: 전체 64, 같은 IP 16(루프백 제외). 유휴 60초 등 기존 제한 시간은 그대로다.
- **실시간 연결**: 2단계에서 미룬 결정이다. **클라이언트마다 4개, 전체 12개**로 바꾼다. 브라우저의 주소당 6개 제한 때문에 클라이언트당 4개는 그대로 두고, 휴대전화와 PC를 함께 쓸 여유를 준다. 구별은 3.2와 같다. 연결이 끊긴 휴대전화의 자리는 TCP가 알아챌 때까지 남을 수 있고, 그동안은 `지금 갱신` 으로 본다.
- `/events` 에 `X-Accel-Buffering: no` 를 더한다. nginx는 기본으로 응답을 모아 보내기 때문이다. Caddy는 `text/event-stream` 을 바로 보낸다.

README에 적을 예:

```text
pulse.example.com {
	reverse_proxy 127.0.0.1:8080
}
```

```nginx
location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $remote_addr;
}
```

**프록시를 걸기 전에 비밀번호를 먼저 설정해야 한다.** Caddy는 Host를 그대로 넘겨 421로 막히지만, nginx의 기본값은 Host를 `127.0.0.1:8080` 으로 바꾸므로 비밀번호가 없으면 그대로 열린다. Pulse는 이 경우를 알아챌 수 없다. 프록시에 따로 기본 인증을 걸면 같은 헤더를 써서 충돌하므로 한쪽만 쓴다.

### 3.4 컨테이너 50개 초과 (6a)

지금은 실행 중인 것이 이름순으로 50자리를 먼저 채운다. 그래서 50개 이상이면 꺼진 컨테이너가 밀려나 **알림이 가지 않는다**(5단계 QA 특이사항 1). **이상이 있는 것을 먼저 채우도록** 순서만 바꾼다(질문 5). 상한 50개와 전송 형식은 그대로다.

| 순서 | 대상 |
| --- | --- |
| 1 | 실행 중인 것을 본 적이 있고 코드 0·143이 아닌 것으로 꺼짐, 또는 `unhealthy`, 또는 같은 이름에 최근 10분 안에 그런 이상이 있었음. **이상이 생긴 때가 늦은 것부터 최대 25개** |
| 2 | 나머지 실행 중·일시 중지·재시작 중인 것. 이름순 |
| 3 | 1에서 25개를 넘은 것 |
| 4 | 예전부터 꺼져 있던 것 |

- Docker 목록에는 50개를 넘는 것도 모두 나오므로 `Poller` 는 이미 전부의 상태를 알고 있다. 요청은 늘지 않는다.
- 최근 10분을 두는 이유는 복구 알림이다. 다시 살아난 컨테이너가 곧바로 목록에서 빠지면 2분의 복구 확인을 채우지 못해 [복구]가 가지 않는다.
- 25개로 막는 이유는 지우지 않은 실패 컨테이너가 쌓여도 실행 중인 것의 차트를 모두 잃지 않게 하기 위해서다.
- 그 대가로 이상이 생기는 만큼 이름이 뒤쪽인 정상 컨테이너의 값이 비고, 화면의 "수집하지 않습니다" 수에 들어간다.
- **남는 한계**: 재시작 반복은 50개 안에서만 CPU 누적값으로 알아챈다. 50개를 넘는 호스트에서 경고 중인 컨테이너를 삭제하거나 정상 종료하면, 빠진 것과 구별할 수 없어 [종료]가 오지 않고 경고가 남을 수 있다.

### 3.5 설정

| 키 | 환경변수 | 기본값 | 검증 규칙 |
| --- | --- | --- | --- |
| `server.listen` | `PULSE_LISTEN` | `127.0.0.1:8080` | `localhost:포트` 또는 `IP:포트`. 루프백이 아니면 인증서, `allowed_hosts`, 비밀번호가 모두 필요하고 빠진 것마다 알려준다 |
| `server.allowed_hosts` | 없음 | 빈 목록 | 10개 이하. 도메인 이름(253자 이하) 또는 IP. 포트, `http://`, `*` 금지, 중복 금지. 있으면 비밀번호 필수 |
| `server.tls_cert`, `server.tls_key` | `PULSE_TLS_CERT`, `PULSE_TLS_KEY` | 빈 값 | 둘 다 또는 둘 다 없음. 시작할 때 짝을 확인. 에러에 경로를 넣지 않는다. 키를 다른 사용자가 읽을 수 있으면 `warn` |
| (YAML 금지) | `PULSE_WEB_PASSWORD` | 없음 | 3.2의 형식 |

- 오류는 모두 코드 2이고 DB를 만들기 전이다. 값은 출력하지 않는다. YAML에 `password` 를 적으면 지금처럼 모르는 키로 거부한다.
- 시작할 때 `info` 한 줄로 비밀번호와 TLS가 켜졌는지만 남긴다.
- 두 프로그램에 `-version` 을 더한다. 설정을 읽지 않고 한 줄을 출력한다. 예: `pulse-server v0.6.0 linux/amd64 go1.27.5`

### 3.6 배포물 (6b)

`make dist` 가 `dist/` 를 비우고 다시 만든다. `dist/` 는 커밋하지 않는다.

```text
dist/pulse-server-linux-amd64   dist/pulse-agent-linux-amd64
dist/pulse-server-linux-arm64   dist/pulse-agent-linux-arm64
dist/SHA256SUMS
```

- 빌드는 지금과 같은 `CGO_ENABLED=0 go build -trimpath` 에 `GOOS`, `GOARCH` 만 더한다. 체크섬은 이미 쓰는 `shasum -a 256` 이고 Linux의 `sha256sum -c` 로 확인된다.
- **버전은 Go가 넣는다.** Go 1.24부터 `go build` 는 git 태그나 커밋으로 메인 모듈의 버전을 적고, 커밋하지 않은 변경이 있으면 `+dirty` 를 붙인다. 이미 `version()` 이 이 값을 읽는다. `-ldflags -X` 는 전역 변수가 필요해 `CLAUDE.md` 와 맞지 않고, 필요도 없다.
- `+dirty` 이면 `make dist` 가 경고를 출력하고 계속한다. 배포에는 쓰지 않는다.
- **재현성**: 같은 커밋, 태그, Go 버전, 변경 없는 작업 폴더면 폴더가 달라도 바이너리가 같다. cgo를 쓰지 않고 `-trimpath` 를 쓰기 때문이다. Go 버전은 `go.mod` 의 1.27.5로 맞춘다. 이미지의 재현성은 보장하지 않는다.
- `.gitignore` 에 `/dist/` 를 더한다. Node.js는 쓰지 않는다.

### 3.7 systemd 유닛 (6b)

| 위치 | 소유자, 권한 | 내용 |
| --- | --- | --- |
| `/usr/local/bin/pulse-server`, `pulse-agent` | root, 0755 | 바이너리 |
| `/etc/pulse/pulse.yaml` | root, 0644 | 서버 설정. 비밀값 없음 |
| `/etc/pulse/server.env`, `agent.env` | **root, 0600** | 비밀값. systemd가 읽어 넘기므로 `pulse` 사용자는 파일을 읽을 수 없어도 된다 |
| 인증서의 키 | `pulse`, 0400 | 서버가 직접 읽는다 |
| `/var/lib/pulse` | `pulse`, 0700 | `StateDirectory` 가 만든다 |

사용자는 `useradd --system --no-create-home --shell /usr/sbin/nologin pulse` 로 만든다. `DynamicUser` 는 인증서 키의 권한을 정하기 어려워 쓰지 않는다.

```ini
[Unit]
Description=Pulse server
Wants=network-online.target
After=network-online.target
StartLimitIntervalSec=0

[Service]
Type=exec
User=pulse
Group=pulse
ExecStart=/usr/local/bin/pulse-server
Environment=PULSE_CONFIG=/etc/pulse/pulse.yaml
Environment=PULSE_STORAGE_PATH=/var/lib/pulse/pulse.db
Environment=GOMEMLIMIT=400MiB
EnvironmentFile=-/etc/pulse/server.env
StateDirectory=pulse
StateDirectoryMode=0700
WorkingDirectory=/var/lib/pulse
UMask=0077

Restart=on-failure
RestartSec=10s
TimeoutStopSec=90s
MemoryMax=512M

NoNewPrivileges=yes
CapabilityBoundingSet=
ProtectSystem=strict
ProtectHome=read-only
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6
RestrictNamespaces=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
SystemCallArchitectures=native
SystemCallFilter=@system-service
SystemCallErrorNumber=EPERM

[Install]
WantedBy=multi-user.target
```

에이전트 유닛은 다음만 다르다. 나머지 보호 옵션은 같다.

| 항목 | 에이전트 | 이유 |
| --- | --- | --- |
| `EnvironmentFile` | `/etc/pulse/agent.env`(`-` 없음) | 필수 설정이 모두 여기에 있다. 없으면 시작하지 않는 편이 낫다 |
| `StateDirectory`, `PULSE_CONFIG`, `PULSE_STORAGE_PATH` | 없음 | 디스크에 쓰지 않는다 |
| `GOMEMLIMIT`, `MemoryMax` | **`64MiB`, `96M`** | 측정값은 최대 RSS 22 MB(macOS)이고, 가득 찬 버퍼가 약 9 MB를 더한다 |
| `TimeoutStopSec` | `10s` | 1초 안에 끝난다 |

**메모리**: `GOMEMLIMIT` 은 Go가 스스로 지키려는 부드러운 상한이고 `MemoryMax` 는 커널이 강제하는 상한이다. 서버는 16대 × 335개 시험에서 158,941,184바이트를 썼다. DB 파일의 페이지 캐시도 `MemoryMax` 에 들어가지만 커널이 먼저 회수한다. 값은 `server.env` 와 `systemctl edit` 로 바꾼다. `EnvironmentFile` 이 `Environment=` 보다 우선한다.

**수집을 깨뜨리는 옵션**

| 옵션 | 판단 |
| --- | --- |
| `ProcSubset=pid` | **쓰면 안 된다.** 프로세스와 관계없는 `/proc` 파일이 사라져 `/proc/stat`, `/proc/meminfo` 를 읽지 못한다 |
| `ProtectHome=yes`, `tmpfs` | **쓰면 안 된다.** `/home` 이 따로 마운트된 서버에서 빈 폴더의 용량을 읽는다. `read-only` 는 원래의 마운트가 남는다 |
| `PrivateNetwork=yes` | 쓰면 안 된다. 루프백만 남는다 |
| `ProtectProc=invisible` | 쓰지 않는다. gopsutil은 `/proc/1/mountinfo` 를 먼저 읽고 안 되면 `/proc/self` 를 읽으므로 동작할 것으로 보지만, 확인하지 못한 경로로 바뀐다 |
| `ProtectSystem=strict` | 쓴다. 읽기 전용으로 바꿀 뿐 용량을 읽는 `statfs` 는 막지 않는다. `StateDirectory` 는 쓸 수 있다 |
| `PrivateDevices=yes` | 쓴다. 용량은 장치가 아니라 마운트 경로로 읽는다 |

- **Docker**: 기본 유닛에는 권한을 넣지 않는다. 없는 그룹을 적으면 유닛이 시작하지 않는다. 켤 때만 `systemctl edit` 로 `SupplementaryGroups=docker` 를 더하고 환경변수에 소켓을 적는다. 이 순간 위의 보호 옵션은 의미가 크게 준다. 소켓은 root 권한과 같다.
- **환경변수와 비밀값**: systemd 문서는 환경변수가 비밀값에 알맞지 않다고 적고 `LoadCredential` 을 권한다. `Environment=` 는 D-Bus로 보이기 때문이다. 그래서 유닛에는 비밀값을 적지 않고 `EnvironmentFile` 만 쓴다. `CLAUDE.md` 의 규칙(환경변수로만)을 따른다.
- **재시작**: 10초 간격으로 계속 다시 시작한다. 횟수 제한은 `StartLimitIntervalSec=0` 으로 끈다. **`RestartPreventExitStatus=2` 는 쓰지 않는다.** 설정 오류가 코드 2이지만 Go의 panic도 코드 2로 끝나서, 이 옵션을 쓰면 panic 뒤에 살아나지 않는다. 대신 설정이 틀리면 10초마다 같은 에러가 로그에 남는다.
- **종료**: `shutdown_timeout`(최대 60초) + 저장 마무리 5초 + DB 닫기 5초 = 최대 70초다. `TimeoutStopSec=90s` 는 설정과 관계없이 이보다 길다. 기본 설정에서는 최대 20초이고 보통 2초 안에 끝난다.

### 3.8 컨테이너 이미지 (6b)

**서버 이미지만 만들고, 호스트 네트워크로 실행한다**(질문 3).

컨테이너 안에서 gopsutil이 읽는 것(v4.26.11 소스와 man page로 확인. 실행하지 않음):

| 지표 | 기본 컨테이너 | 호스트 값을 보려면 |
| --- | --- | --- |
| CPU, 메모리, 스왑 | 호스트 값으로 본다. `/proc/stat`, `/proc/meminfo` 를 나누는 네임스페이스가 없다(추정) | 할 일 없음 |
| 네트워크 | **컨테이너의 인터페이스.** `/proc/net` 은 읽는 프로세스의 네트워크 네임스페이스를 따른다. `HOST_PROC` 을 호스트의 `/proc` 로 바꿔도 `/proc/net` 은 `/proc/self/net` 의 링크라 마찬가지다 | `--network host` |
| 디스크 | **나오지 않는다.** `overlay` 는 실제 장치가 아니고, 볼륨은 폴더 하나를 연결한 것이라 gopsutil이 둘 다 거른다 | `-v /:/host:ro,rslave`. 이름이 `/host`, `/host/data` 로 나온다 |

**`HOST_PROC`, `HOST_ROOT` 는 쓰지 않는다.** gopsutil의 `HOST_PROC` 은 읽을 파일만 바꾸고, 디스크 용량은 목록에 나온 경로를 그대로 `statfs` 한다. 호스트의 `/` 라고 적혀도 컨테이너의 `/` 를 잰다. 틀린 값이 정상처럼 보이므로 위의 마운트 방법이 낫다.

| 대상 | 지원 | 이유 |
| --- | --- | --- |
| **서버 + `--network host`** | **예(Linux)** | 루프백 바인딩, SSH 터널, 프록시, 수신 포트가 설치형과 똑같이 동작한다 |
| 서버 + `-p` | 직접 TLS일 때만 | 컨테이너의 `127.0.0.1` 은 밖에서 닿지 않아 `0.0.0.0` 에 열어야 한다. 3.3의 규칙대로 인증서와 비밀번호가 필요하다. 예외는 만들지 않는다. 네트워크 지표는 컨테이너의 값이다 |
| 에이전트 | 아니요 | 호스트 네트워크와 호스트의 `/` 가 필요해 격리의 이점이 없다. 바이너리 하나와 유닛이 더 단순하다 |
| Docker Desktop | 아니요 | 지표가 가상 머신의 값이다 |

```dockerfile
FROM gcr.io/distroless/static-debian13:nonroot
ARG TARGETARCH
COPY dist/pulse-server-linux-${TARGETARCH} /usr/local/bin/pulse-server
COPY --chown=65532:65532 deploy/state/ /var/lib/pulse/
ENV PULSE_STORAGE_PATH=/var/lib/pulse/pulse.db GOMEMLIMIT=400MiB
USER 65532:65532
VOLUME /var/lib/pulse
ENTRYPOINT ["/usr/local/bin/pulse-server"]
```

- `make image` 가 `make dist` 뒤에 이 컴퓨터의 구조로 `pulse-server:<버전>` 을 만든다. 저장소에는 올리지 않는다. 바이너리는 체크섬을 확인한 것과 같다. 이미지 안에서 빌드하면 `.git` 을 넘기거나 버전을 따로 넣어야 한다.
- 바탕 이미지는 셸이 없고 CA 인증서가 들어 있다. 텔레그램 연결에 필요하다. 사용자 65532는 root가 아니다. 구현할 때 다이제스트로 고정한다.
- `.dockerignore` 는 전부 막고 `dist/pulse-server-linux-*` 와 `deploy/state` 만 연다. `.env`, 키, `data/` 가 빌드에 넘어가지 않는다.
- **볼륨 권한**: 이름 있는 볼륨은 이미지의 폴더 내용을 이어받아 65532가 쓸 수 있을 것으로 본다(소유자까지 이어받는지는 문서에서 찾지 못했다). 호스트 폴더를 연결하면 `chown 65532:65532` 와 `chmod 700` 이 필요하다.
- **헬스체크는 넣지 않는다.** 셸과 `curl` 이 없어 전용 명령을 만들어야 하는데, 재시작 정책은 프로세스의 종료만 다룬다. `unhealthy` 가 되어도 다시 시작하지 않을 것으로 본다. 외부 감시 도구로 `/healthz` 를 본다.

```bash
docker run -d --name pulse --network host --restart unless-stopped --stop-timeout 90 \
  --read-only --cap-drop ALL --security-opt no-new-privileges --memory 512m \
  --log-opt max-size=10m --log-opt max-file=3 \
  -v pulse-data:/var/lib/pulse -v /:/host:ro,rslave \
  -v /etc/pulse/pulse.yaml:/etc/pulse/pulse.yaml:ro -e PULSE_CONFIG=/etc/pulse/pulse.yaml \
  --env-file /etc/pulse/server.env -e PULSE_HOST_NAME=main pulse-server:v0.6.0
```

- `PULSE_HOST_NAME` 을 반드시 적는다. 컨테이너의 이름을 쓰면 다시 만들 때마다 새 호스트가 될 수 있다.
- `docker stop` 의 기본 대기는 10초라 `--stop-timeout` 을 적는다.
- `server.env` 의 값에는 따옴표를 쓰지 않는다. systemd와 Docker의 처리 방식이 다를 수 있다.
- `-v /:/host` 는 다른 사용자도 읽을 수 있는 호스트의 파일을 Pulse에 보여준다. 디스크 지표가 필요 없으면 뺀다.

### 3.9 백업, 업그레이드, 되돌리기 (6b, README)

**백업**: 서버를 멈추고 파일을 복사한 뒤 다시 켠다. **실행 중에 복사하면 안 된다.** 쓰는 도중의 파일이 될 수 있다. 다른 호스트의 값은 에이전트가 1시간까지 들고 있다가 보내므로, 비는 것은 이 서버의 그 몇 초뿐이다.

```bash
sudo systemctl stop pulse-server
sudo install -m 600 /var/lib/pulse/pulse.db /var/backups/pulse-$(date +%F).db
sudo systemctl start pulse-server
```

- bbolt에는 실행 중 복사(`Tx.WriteTo`)가 있지만 파일을 잠그므로 서버 안에 기능을 만들어야 한다. 몇 초의 공백을 없애자고 상태를 바꾸는 경로를 추가하지 않는다.
- `pulse.yaml`, `*.env`, 인증서도 함께 백업한다. `*.env` 에는 비밀값이 있다.
- **복구**: 멈추고, 지금 파일을 옮겨 두고, `install -o pulse -g pulse -m 600` 으로 백업을 놓고, 켠다. 경고 상태도 백업 시점으로 돌아가므로 지난 경고의 [복구]나 재알림이 올 수 있다.
- **파일이 손상되면** 열자마자 프로세스가 죽고 10초마다 다시 시작한다. 파일을 옮기고 백업을 놓거나 새로 시작한다.
- 커널이 5.10.94, 5.15.27, 5.17보다 낮고 ext4의 fast commit을 켰으면 bbolt 파일이 손상될 수 있다(1단계에서 미룬 안내).

**업그레이드**: 백업 → 체크섬 확인 → 지금 바이너리를 `pulse-server.prev` 로 남김 → 교체 → 시작 → `/healthz` 와 `-version` 확인. 서버를 먼저, 에이전트를 나중에 한다.

**5단계로 되돌리기**: DB 형식이 같아 그대로 열린다. `server.allowed_hosts`, `server.tls_*` 를 YAML에서 지우고 `listen` 을 루프백으로 돌린다. 남아 있으면 5단계는 코드 2로 끝난다. **프록시를 쓰고 있었으면 프록시부터 내린다.** 5단계는 `PULSE_WEB_PASSWORD` 를 무시하므로, Host를 바꾸는 프록시 뒤에서는 인증 없이 열린다.

### 3.10 Linux 검증 (6b)

지금까지 모든 단계가 Linux에서 미검증이다. 배포 단계에서 이것을 남기면 안 된다.

- **`deploy/smoke.sh`**: 버려도 되는 systemd Linux에서 root로 실행하는 검사다. 유닛을 설치하고 서버와 에이전트를 실행해 AC17~AC19를 확인한다. 바이너리와 이미지는 미리 `make image` 로 만들어 둔다. root로 빌드하면 Go의 경로와 git의 소유자 확인에 걸리기 때문이다. 사용자, `/etc/pulse`, 서비스를 만들고 끝나면 지운다. `/etc/pulse` 나 `/var/lib/pulse` 가 이미 있으면 아무것도 하지 않고 끝낸다. 실제 서버를 망가뜨리지 않기 위해서다.
- **GitHub Actions**(질문 4): push할 때 `ubuntu-24.04`, `ubuntu-24.04-arm` 에서 `make generate-check`, `lint`, `test`, `image`(`dist` 포함)와 `smoke.sh` 를 실행한다. 공개 저장소에서는 무료다. `permissions: contents: read`, 비밀값 없음, 액션은 커밋 해시로 고정, 작업마다 15분 제한이다. 배포와 업로드는 하지 않는다.

### 3.11 격리

| 장애 | 영향 |
| --- | --- |
| 비밀번호 대입 | 그 클라이언트만 429. 주소 1,024개를 넘게 쓰는 공격이 이어지는 동안에는 처음 접속하는 외부 사용자도 429를 받을 수 있다(SSH 터널은 된다). 비교 비용은 SHA-256 두 번이다. 수집·저장·알림은 별도다 |
| 같은 프록시가 `X-Forwarded-For` 를 보내지 않음 | 그 프록시의 사용자가 함께 429를 받을 수 있다. SSH 터널도 같은 묶음이 된다. 알림은 계속 간다 |
| 인증서 갱신 실패 | 이전 인증서를 계속 쓰고 `warn` |
| 메모리 상한 초과 | 커널이 끝내고 10초 뒤 다시 시작한다. 저장된 데이터는 남는다 |
| 대시보드 포트의 대량 접속 | 연결 64개에서 막힌다. 수신 포트는 따로 센다 |

새 고루틴은 없다. `CLAUDE.md` 의 고루틴 예외도 늘지 않는다.

### 3.12 파일별 변경

| 파일 | 변경 |
| --- | --- |
| `internal/serve/`(신규), `internal/ingest`, `internal/web/server.go` | 공용 코드 이동. 동작 그대로 |
| `internal/web/auth.go`(신규), `host.go`, `handler.go`, `events.go` | 3.2, 3.3 |
| `internal/config`, `internal/setting`, `cmd/*` | 3.5 |
| `internal/docker/poller.go` | 3.4의 순서. 이상이 생긴 때를 이름별로 기억 |
| `deploy/`(신규 파일), `.dockerignore`, `.gitignore`, `Makefile`(`dist`, `image`), `.github/workflows/check.yml` | 6b |
| `LICENSE`(신규) | 질문 6에서 정한 라이선스 |
| `README.md`, `pulse.example.yaml`, `.env.example` | 설치, 외부 접속, 백업, 되돌리기. "인증이 아직 없다" 는 문구와 50개 한계 문구 고치기 |
| `go.mod`, 저장·전송 형식, CSP, templ, `app.js` | 바꾸지 않는다 |

`CLAUDE.md` 의 폴더 구조(`internal/serve`)와 명령(`make dist`, `make image`)은 승인 뒤 메인 세션이 고친다.

## 4. 작업 분할

작업마다 반나절 이내이고, 해당 테스트를 포함한다.

| 작업 | 내용 | 의존 |
| --- | --- | --- |
| **6a** T1 | `internal/serve` 로 이동. 동작 변경 없음 | 승인 |
| T2 | 설정: `allowed_hosts`, TLS, 비밀번호, 조합 검증 | T1 |
| T3 | 비밀번호 확인, 경로별 처리, 로그 | T1 |
| T4 | 클라이언트 구별, 시도 제한, 실시간 연결 상한 | T3 |
| T5 | Host 허용 목록, TLS 연결, `cmd` 연결, 전체 연결 테스트 | T2, T4 |
| T6 | 컨테이너 순서 | 승인 |
| T7 | README의 외부 접속·되돌리기, 예시 파일 | T5, T6 |
| **6b** T8 | `-version`, `make dist` | 6a 커밋 |
| T9 | systemd 유닛 2개 | T8 |
| T10 | Dockerfile, `.dockerignore`, `make image` | T8 |
| T11 | `smoke.sh`, GitHub Actions | T9, T10 |
| T12 | README의 설치·백업·업그레이드, `LICENSE`(질문 6) | T9, T10 |

**T11에서 보호 옵션이 수집을 깨뜨리면 그 옵션을 빼고 3.7의 표에 적는다.**

## 5. 완료 기준

전제: 저장소 루트에서 `make tools`, `make build` 를 마쳤다. 서버는 임시 폴더의 DB, `PULSE_HOST_NAME=main`, `PULSE_LISTEN=127.0.0.1:18080`, `PULSE_COLLECT_INTERVAL=5s` 로 띄운다. `B=http://127.0.0.1:18080`, `P=qa-fake-web-password-0123456789`(`PULSE_WEB_PASSWORD`). "5단계 바이너리"는 `git archive 9dd6806` 을 저장소 밖에 풀어 빌드한 것이다. 테스트 이름은 이 표대로 만들고 `no tests to run` 이면 실패다. 모든 시험은 루프백에서 한다.

### 5.1 QA가 macOS에서 확인

**6a 외부 접속**

| AC | 명령·입력 | 기대 결과 |
| --- | --- | --- |
| AC1 | `make lint`, `make test`, `make generate-check`, `CGO_ENABLED=0 GOOS=linux` 의 amd64·arm64로 두 바이너리 빌드 | 모두 코드 0, 지적·레이스 0건. `git diff go.mod go.sum` 변경 없음. `go list -deps ./internal/ingest` 에 `internal/web` 없음, 반대도 없음. 6b에서 다시 실행한다 |
| AC2 기존 사용 | 비밀번호 없이 5단계 바이너리로 만든 DB를 연다. `curl $B/`, `$B/api/v1/status`, `$B/static/app.js`, `$B/events`(5초) | 모두 200, `WWW-Authenticate` 없음, 기존 점이 조회됨. `Host: evil.example` 은 421 |
| AC3 설정 오류 | `0.0.0.0:18443` 에 인증서·`allowed_hosts`·비밀번호를 하나씩 뺌. `allowed_hosts` 만 있고 비밀번호 없음. 비밀번호 15자, 공백 포함, `PULSE_AGENT_TOKEN` 과 같음. 인증서만 지정. `allowed_hosts` 에 `*`, `a.test:80`, `http://a.test`, 11개. YAML에 `password` | 모두 코드 2, 항목 이름 포함, 입력값 없음, DB 파일이 생기지 않음 |
| AC4 인증 | `P` 를 설정. 경로 `/`, `/fragments/status`, `/events`, `/api/v1/query?metric=cpu.usage_percent`, `/api/v1/series`, `/api/v1/status`, `/api/v1/containers`, `/api/v1/hosts`, `/static/app.js`, `/none` 에 인증 없음, `-u pulse:틀림`, `-u admin:$P`, `-u pulse:$P`. **인증 값마다 모든 경로를 돌고 다음 값으로 넘어간다**(섞으면 시도 제한에 걸린다). `/healthz` 는 인증 없이 | 앞의 셋은 모든 경로에서 401이고 응답이 서로 같음(날짜 제외), 지표와 호스트 이름 없음. 넷째는 200(`/none` 만 404). `/healthz` 200. 401에도 CSP가 정확히 `default-src 'self'` |
| AC5 메서드 | 등록된 모든 경로에 올바른 비밀번호로 POST, PUT, PATCH, DELETE | 모두 405 |
| AC6 시도 제한 | 서로 다른 틀린 비밀번호 11번을 5초 안에, 바로 이어서 맞는 비밀번호, 7초 뒤 맞는 비밀번호. 서버를 다시 켜고 같은 틀린 값 100번 뒤 맞는 비밀번호 | 401 열 번, 429, 429(`Retry-After: 6`), 200. 다음은 401 백 번, 200. 로그는 1분에 `warn` 한 줄 이하 |
| AC7 자동 테스트 | `go test -race -count=1 -run '^TestAuth\|^TestHost\|^TestEvents' -v ./internal/web` | 통과. `X-Forwarded-For` 의 마지막 값으로 구별, 루프백이 아닌 원격의 이 헤더는 무시, IPv6 /64, 주소 1,024개 상한, 실시간 연결 클라이언트당 4개·전체 12개, `allowed_hosts` 의 대소문자와 포트, 목록에 없는 이름은 421 |
| AC8 TLS | 임시 폴더에서 `go run "$(go env GOROOT)/src/crypto/tls/generate_cert.go" -host 127.0.0.1,pulse.test -ca -ecdsa-curve P256`. `PULSE_LISTEN=127.0.0.1:18443`, `allowed_hosts: [pulse.test]`. `curl --cacert cert.pem --resolve pulse.test:18443:127.0.0.1 -u pulse:$P https://pulse.test:18443/`. `evil.test` 로도. 평문 요청. 인증서를 새로 만들고 70초 뒤 | 200, HTTP/1.1. `evil.test` 는 421(`-k` 사용). 평문은 400. 새 인증서로 바뀌고 재시작 없음 |
| AC9 유출 | `PULSE_LOG_LEVEL=debug`, `GODEBUG=http2debug=2` 로 AC4, AC6, AC8. 전체 로그, `-print-config`, 화면, API, DB 파일 | `qa-fake-web-password` 와 `pulse:$P` 의 base64 값이 0회. `-print-config` 에 `[REDACTED]` |
| AC10 종료 | TLS와 SSE 4개가 연결된 상태에서 SIGTERM | 2초 안에 코드 0, `shutdown complete` |
| AC11 되돌리기 | 6a가 쓴 DB를 5단계 바이너리로 연다. `allowed_hosts` 가 든 YAML로도 연다 | 앞은 실행되고 기존 점이 조회됨. 뒤는 코드 2이고 DB가 바뀌지 않음 |
| AC12 컨테이너 | `go test -race -count=1 -run '^TestPoller' -v ./internal/docker`. `dockermock -containers 60` 과 텔레그램 mock으로 `mock-01`~`mock-03` 을 코드 1로 종료하고 3분, 되살리고 3분 | 통과: 25개 상한, 늦게 생긴 이상이 먼저, 예전부터 꺼진 것은 마지막, 10분 경계, 같은 이름의 새 ID. 실행에서는 15초 안에 화면에 `이상 3`, 목록 50개. [경고] 3건은 2분~2분 30초 뒤, 되살린 뒤 [복구] 3건은 2분~2분 30초 뒤. 요청은 모두 `GET` |
| AC13 **[브라우저]** | 비밀번호를 켜고 새 창으로 접속. 차트, 기간 변경, 1분 동안 실시간 갱신. 비밀번호를 바꿔 재시작한 뒤 새로고침. Chrome과 Safari | 한 번만 묻고 차트와 `실시간 연결됨` 이 나옴. 바꾼 뒤 다시 묻고, 새 비밀번호로 열림. CSP 위반 0건 |

**6b 배포**

| AC | 명령·입력 | 기대 결과 |
| --- | --- | --- |
| AC14 배포물 | 작업 트리를 저장소 밖에 복사해 거기서만 커밋하고 태그 `v0.0.1` 을 붙인다. 이것을 서로 다른 두 폴더에 `git clone` 해 각각 `make dist`. `shasum -a 256 -c SHA256SUMS`, `go version -m dist/*`. 파일을 고친 뒤 다시 `make dist`. `bin/pulse-server -version`, `bin/pulse-agent -version` | 두 `SHA256SUMS` 가 같음. 넷 모두 `OK`. `-trimpath=true`, `CGO_ENABLED=0`, `vcs.modified=false`, 버전 `v0.0.1`. 고친 뒤에는 `+dirty` 와 경고. `-version` 은 한 줄, 코드 0이고 잘못된 `PULSE_LISTEN` 이 있어도 동작 |
| AC15 파일 검사 | 유닛 두 개와 3.7의 표를 비교. `grep -E 'ProcSubset\|PrivateNetwork\|ProtectHome=(yes\|true\|tmpfs)\|RestartPreventExitStatus' deploy/*.service`. `sh -n deploy/smoke.sh`. `/etc/pulse` 가 있을 때 멈추는 조건을 소스로 확인. `.dockerignore` 의 첫 규칙이 `*` | 모든 항목이 있음. `grep` 0줄. 코드 0. 예외 줄은 `dist/pulse-server-linux-*`, `deploy/state` 뿐 |

### 5.2 Linux에서 확인

macOS QA는 "미검증" 으로 적는다. 질문 4를 추천안으로 정하면 push 뒤 GitHub Actions가 amd64와 arm64에서 확인하고, 아니면 사용자가 버려도 되는 Linux에서 `sudo deploy/smoke.sh` 를 실행한다. push가 먼저 필요하므로 6b의 커밋은 5.1이 통과하면 하고, **완료 표시는 이 항목까지 통과한 뒤에 한다.**

| AC | 명령·입력 | 기대 결과 |
| --- | --- | --- |
| AC16 기본 | `make generate-check`, `make lint`, `make test`, `make dist` | 모두 코드 0 |
| AC17 유닛 | `smoke.sh`: `systemd-analyze verify`, 서버와 에이전트를 시작하고 40초. `/api/v1/hosts`, 두 호스트의 `/api/v1/status`, `df`, `systemctl show -p MemoryMax` | 경고 0건. 두 호스트 `up`, 모든 수집 항목 `up`. `/` 의 사용률이 `df` 와 2 %p 이내. 네트워크 지표가 있음. DB 0600, 폴더 0700, 프로세스 사용자 `pulse`. 메모리 상한 512M, 96M |
| AC18 재시작 | `smoke.sh`: 서버를 `kill -9` 하고 30초. 잘못된 설정으로 25초 뒤 바로잡고 20초. `systemctl stop` | 다시 `active` 이고 이전 점이 조회됨. 고친 뒤 스스로 `active`. 멈춤은 코드 0, 5초 안 |
| AC19 이미지·Docker | `make image` 뒤 `smoke.sh`: 3.8의 명령으로 실행하고 40초. 유닛의 서버에 `SupplementaryGroups=docker` 와 소켓을 넣고 90초 | 이미지의 서버에서 모든 수집 항목 `up`, 디스크 `/host` 가 있음, 볼륨에 쓸 수 있음, 사용자 65532, `docker stop` 뒤 코드 0. 유닛의 서버에서 `docker` 가 `up` 이고 실행 중인 컨테이너의 메모리 값이 있음 |

### 5.3 사용자 직접 확인

- 실제 서버에 설치해 재부팅 뒤 살아나는지. Debian, Ubuntu 밖의 배포판, SELinux.
- 실제 도메인과 인증서, 프록시를 거친 화면과 1분 넘는 실시간 갱신. 휴대전화 접속.
- 따로 마운트한 디스크가 있는 서버에서 `df` 와 비교. `pulse` 사용자가 지나갈 수 없는 폴더 아래의 마운트는 읽지 못해 `수집 실패` 가 될 수 있다.
- 실제 텔레그램 도착. 5단계에서 남긴 실제 Docker 항목(`docker stats` 비교, 데몬의 CPU).
- 백업에서 복구.

## 6. 리스크와 미확인

| 리스크 | 대응 |
| --- | --- |
| 비밀번호 유출 | 평문 외부 접속 거부, 마스킹, HTTP/1. AC3, AC9. 화면은 읽기 전용이라 서버를 조작할 수는 없다. 다만 호스트, 디스크, 컨테이너 이름이 보인다 |
| 비밀번호 없이 프록시를 연결함 | nginx의 기본값에서는 알아챌 수 없다. README의 프록시 예 바로 앞에 경고한다 |
| Pulse가 뚫리면 소켓으로 호스트를 장악함 | 5단계와 같다. **대시보드를 외부에 열면 이 위험이 커진다.** 외부에 열면서 Docker를 켤 때는 SSH 터널이나 VPN을 권한다고 README에 적는다 |
| 보호 옵션이 수집을 조용히 망가뜨림 | 값까지 `df` 와 비교한다(AC17) |
| 설정 오류로 10초마다 재시작 | 로그가 이어진다. panic 뒤에 살아나는 것을 우선한다 |
| `X-Forwarded-For` 위조 | 클라이언트가 보낸 값을 그대로 넘기는 프록시에서는 시도 제한을 피할 수 있다. 접근 허용에는 쓰지 않는다. 방어는 비밀번호의 길이다 |
| 메모리 상한이 낮음 | 서버의 512M은 16대 시험의 약 3배다. 컨테이너가 없는 6대 이하는 여유가 크다 |

**미확인**

- **Linux 실행 전부.** 유닛의 보호 옵션, gopsutil이 `pulse` 사용자로 읽는 값, 컨테이너에서 읽는 값, 소켓 접근. 3.7과 3.8의 판단은 문서와 소스에서 나온 것이다. AC16~AC19에서 확인한다.
- Go가 `AF_NETLINK` 없이 동작하는지(추정). 막히면 AC17에서 드러난다.
- 이름 있는 볼륨이 이미지 폴더의 소유자를 이어받는지. AC19에서 확인한다.
- `unhealthy` 컨테이너를 Docker가 다시 시작하지 않는다는 문서의 문구. 재시작 정책 문서는 종료만 다룬다.
- 브라우저가 401을 받은 `EventSource` 와 `fetch` 에서 언제 비밀번호를 다시 묻는지. AC13에서 확인한다.
- 바탕 이미지의 갱신 주기와 지원 기간.

## 7. 결정한 질문

2026-12-24에 사용자가 **모두 추천안으로 정했다**.

| # | 질문 | 추천 | 이유 | 다른 안과 그 결과 | 되돌리기 어려움 |
| --- | --- | --- | --- | --- | --- |
| 1 | 대시보드 인증 방식 | **HTTP 기본 인증, 비밀번호 하나** | 브라우저·SSE·`curl` 이 그대로 되고, 세션과 CSRF 처리가 생기지 않는다 | 로그인 화면 + 세션: 로그아웃과 만료가 있고 휴대전화에서 편하다. 하루쯤 더 걸리고 상태를 바꾸는 첫 요청(로그인)이 생긴다 | 아니요 |
| 2 | 외부 접속을 어디까지 지원할지 | **리버스 프록시와 직접 TLS 둘 다. 평문은 거부** | 직접 TLS 코드는 4단계에 이미 있어 옮기기만 하면 된다. 이미 프록시가 있는 사람과 없는 사람 모두 쓸 수 있다 | (가) 프록시만: 외부로 여는 코드가 없어 더 안전하고 T1이 줄지만 프록시가 꼭 필요하다. (나) VPN용 평문 허용: 편하지만 실수로 켜면 비밀번호가 그대로 나간다 | 아니요 |
| 3 | 컨테이너 이미지의 범위 | **서버만, `--network host`** | 에이전트는 격리를 거의 풀어야 해서 이점이 없다. 호스트 네트워크면 루프백 규칙에 예외가 필요 없다 | (가) 에이전트도 지원: 모두 Docker로 쓰는 사람에게 편하지만 디스크 이름이 달라지고 확인할 조합이 두 배가 된다. (나) 이미지 없음: T10이 빠지지만 로드맵의 Dockerfile이 없어진다 | 아니요 |
| 4 | Linux 검증과 릴리스에 GitHub Actions를 쓸지 | **검증만 쓴다. 릴리스는 자동화하지 않는다** | Linux 기기가 없어 6단계까지 한 번도 실행하지 못했다. 공개 저장소는 무료이고 systemd와 Docker가 있는 Linux에서 매번 확인된다. 릴리스는 드물어서 `make dist` 결과를 직접 올리면 된다 | (가) 쓰지 않음: 외부 서비스가 없지만 사용자가 Linux에서 `smoke.sh` 를 직접 돌려야 6b가 끝난다. (나) 태그마다 자동 릴리스: 편하지만 저장소 쓰기 권한이 작업에 필요해진다 | 아니요 |
| 5 | 컨테이너가 50개를 넘을 때 | **이상이 있는 것을 먼저 채운다**(최대 25개) | 꺼진 것을 알리는 것이 이 기능의 목적이다. 상한과 전송 형식이 그대로다 | (가) 상한을 100개로: 대부분의 경우 한계에 닿지 않지만 전송·저장·자원의 상한을 모두 다시 재야 하고 같은 문제가 100개에서 생긴다. (나) 그대로 두고 README에만 적음 | 아니요 |
| 6 | 라이선스와 첫 버전 번호 | **MIT, `v0.6.0`** | 저장소가 공개인데 라이선스 파일이 없다. 지금은 다른 사람이 쓸 권리가 분명하지 않다. MIT는 짧고 조건이 적다. 실제 서버에서 쓰기 전이라 1.0을 붙이지 않는다 | (가) Apache-2.0: 특허 조항이 더해진다. (나) AGPL-3.0: 고쳐서 서비스하는 쪽도 소스를 공개해야 한다. (다) 정하지 않음: 혼자 쓰는 데는 문제가 없지만 바이너리를 공개하기 전에는 정해야 한다. 그때는 포함한 라이브러리의 고지문도 함께 배포한다 | **예.** 공개한 버전의 라이선스는 거둘 수 없다 |

## 8. 근거 링크 (모두 2026-12-24 확인)

- 인증: [RFC 7617](https://www.rfc-editor.org/rfc/rfc7617)(기본 인증, 사용자 이름의 콜론 금지, `charset`, TLS 필요), [Fetch 표준](https://fetch.spec.whatwg.org/)(같은 출처의 요청에 저장한 인증 정보를 붙임, 401의 재질문 조건), [Go 1.25](https://go.dev/doc/go1.25)(`CrossOriginProtection` 은 안전하지 않은 메서드만 막는다. 그런 요청이 없어 쓰지 않는다)
- 프록시: [Caddy reverse_proxy](https://caddyserver.com/docs/caddyfile/directives/reverse_proxy)(Host 유지, `X-Forwarded-*` 위조 방지, SSE 즉시 전송), [nginx proxy_module](https://nginx.org/en/docs/http/ngx_http_proxy_module.html)(Host의 기본값, 버퍼링, `X-Accel-Buffering`, 읽기 60초)
- systemd: [systemd.exec](https://www.freedesktop.org/software/systemd/man/latest/systemd.exec.html)(보호 옵션, `StateDirectory`, `EnvironmentFile` 의 우선순위와 형식, 비밀값 경고), [systemd.service](https://www.freedesktop.org/software/systemd/man/latest/systemd.service.html)(`Type=exec`, `Restart=on-failure` 권장, `TimeoutStopSec` 뒤 SIGKILL), [systemd.resource-control](https://www.freedesktop.org/software/systemd/man/latest/systemd.resource-control.html)(`MemoryMax`). [systemd.unit](https://www.freedesktop.org/software/systemd/man/latest/systemd.unit.html)(`StartLimitIntervalSec=0`). 내용은 `main` 의 원본 XML에서 확인. `ProtectHome` 이 마운트 용량에 주는 영향은 문서 문구로 확인하지 못했다
- Go: [runtime](https://pkg.go.dev/runtime)(panic의 종료 코드 2), [runtime/debug](https://pkg.go.dev/runtime/debug)(`GOMEMLIMIT`), [Go 1.24](https://go.dev/doc/go1.24)(버전 기록, `+dirty`), [재현 가능한 빌드](https://go.dev/blog/rebuild)
- gopsutil v4.26.11: [README](https://pkg.go.dev/github.com/shirou/gopsutil/v4)(`HOST_*`), [disk_linux.go](https://raw.githubusercontent.com/shirou/gopsutil/v4.26.11/disk/disk_linux.go)(`/proc/1` 뒤 `/proc/self`, 가상 파일시스템과 폴더 연결 제외), [disk_unix.go](https://raw.githubusercontent.com/shirou/gopsutil/v4.26.11/disk/disk_unix.go)(경로를 그대로 `statfs`), [net_linux.go](https://raw.githubusercontent.com/shirou/gopsutil/v4.26.11/net/net_linux.go)(`net/dev`)
- Linux: [namespaces(7)](https://man7.org/linux/man-pages/man7/namespaces.7.html), [proc_pid_net(5)](https://man7.org/linux/man-pages/man5/proc_pid_net.5.html)
- Docker: [호스트 네트워크](https://docs.docker.com/engine/network/drivers/host/), [포트 공개](https://docs.docker.com/engine/network/port-publishing/)(기본은 모든 주소), [bind mount](https://docs.docker.com/engine/storage/bind-mounts/)(하위 마운트 포함, 전파), [볼륨](https://docs.docker.com/engine/storage/volumes/)(내용 복사), [docker run](https://docs.docker.com/reference/cli/docker/container/run/)(대기 10초), [재시작 정책](https://docs.docker.com/engine/containers/start-containers-automatically/), [Dockerfile](https://docs.docker.com/reference/dockerfile/)
- distroless: [저장소](https://github.com/GoogleContainerTools/distroless)(`static-debian13`, `nonroot`, amd64·arm64), [포함 내용](https://raw.githubusercontent.com/GoogleContainerTools/distroless/main/base/README.md), [UID 65532](https://raw.githubusercontent.com/GoogleContainerTools/distroless/main/common/variables.bzl)
- GitHub Actions: [실행 환경](https://docs.github.com/en/actions/reference/runners/github-hosted-runners)(공개 저장소 무료, amd64·arm64 라벨)
- bbolt: [v1.5.1 README](https://raw.githubusercontent.com/etcd-io/bbolt/v1.5.1/README.md)(파일 잠금, `Tx.WriteTo`, ext4 fast commit)
- 실측치: [5단계 QA](../qa/stage-5-report.md)(에이전트 RSS 22.4 MB, 버퍼 9,036 KiB, 16대 시험 158.9 MB)
