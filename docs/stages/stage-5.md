# Stage 5: 컨테이너·보존

> 상태: **승인됨** (2026-12-24). 7장의 질문 5개는 모두 추천안으로 정했다. 5a를 먼저 구현한다.

이 문서의 용량·시간 수치는 "측정"이라고 적지 않은 한 모두 **추정 또는 목표값**이다. 외부 사실은 2026-12-24에 확인했고 링크는 8장에 있다. 기존 동작은 HEAD `81d1a0e` 의 코드에서 확인했다. 이번 설계에서 새로 잰 값은 없다.

## 1. 목표

Docker 컨테이너의 상태와 자원 사용량을 호스트별로 보고 이상이 생기면 알리며, 원본이 지워진 뒤에도 1시간 단위의 요약으로 90일까지 추이를 본다.

## 2. 범위 / 범위 밖

두 부분으로 나눠 **5a를 먼저** 구현·검수·QA·커밋하고 5b로 넘어간다(질문 1).

- **5a 보존**: 1시간 롤업, 롤업 보존 기간, 기존 DB 채우기, 쓰지 않는 시계열 이름 정리, 30일·90일 화면
- **5b 컨테이너**: Docker 수집(읽기 전용), 서버와 에이전트의 전송 형식, 컨테이너 표와 차트, 컨테이너 이상 알림, 컨테이너 지표의 임계값 규칙

**범위 밖**

- 컨테이너 시작·중지·재시작·로그·exec. 앞으로도 넣지 않는다(`CLAUDE.md`)
- 이미지·볼륨·네트워크 목록, 블록 I/O, CPU 코어별 값, Compose 프로젝트별 합계, Swarm·Kubernetes
- TCP로 연결하는 Docker, Windows 컨테이너, Podman(3.6)
- 5분 등 여러 단계의 롤업, 원본 압축, DB 파일을 줄이는 명령
- 대시보드 인증, systemd 유닛, Dockerfile(6단계)

## 3. 설계

### 3.1 패키지 구조와 데이터 흐름

```text
internal/docker/     client.go(GET 전용) stats.go(계산) poller.go(주기, 상태)   신규. 표준 라이브러리만 추가로 쓴다
internal/metric/     Container, Containers 추가
internal/collector/  컨테이너 지표 이름과 단위, 배치에 값을 더하는 자리
internal/storage/    rollup.go(만들기, 채우기, 읽기) 추가
internal/tools/dockermock/  개발·QA용 가짜 Docker. 배포 바이너리에 넣지 않는다
```

```text
Docker 소켓 ←GET─ docker.Poller ─ 최근 값 ─→ collector ─ 배치 하나 ─→ (에이전트 버퍼 →) hosts → Writer
                        └─ 컨테이너 상태 ──────────────────────────────→ hosts → alert, web
Writer: recent ─ 1시간 뒤 ─→ chunk(원본 7일) + rollup(요약 90일)   같은 트랜잭션
```

- **Docker 값은 호스트 값과 같은 배치에 넣어야 한다.** 저장 키가 (시각, 호스트)이고 같은 키는 배치 전체를 덮어쓴다(`appender.add`). 따로 저장하면 CPU나 컨테이너 중 한쪽이 사라진다.
- **수집 루프는 Docker를 기다리지 않는다.** `Poller` 는 자기 고루틴에서 수집 주기의 가운데에 시작해 다음 수집 전에 끝낸다. 수집 루프는 그동안 준비된 값을 한 번 꺼내 쓸 뿐이다. 그래서 컨테이너 값의 시각은 실제보다 최대 반 주기 늦다. 준비된 값이 없으면 그 주기는 비운다.
- 새 Go 의존성은 없다. 필요한 요청이 3개뿐이라 `net/http` 로 충분하고, 공식 SDK는 조작 기능까지 함께 들어온다.

```go
// internal/docker
type Options struct {
	Socket   string // 절대 경로
	Interval time.Duration
	Read     func() collector.Reading
	Logger   *slog.Logger
}

func New(o Options) (*Poller, error)             // 연결하지 않는다
func (p *Poller) Run(ctx context.Context)  // ctx가 취소되면 진행 중인 요청도 끊고 끝난다
func (p *Poller) Take() []metric.Sample          // 아직 꺼내지 않은 값. 없으면 nil. 막히지 않는다
func (p *Poller) Status() (collector.ProbeStatus, metric.Containers)

// internal/collector
type Options struct {
	// 기존 항목
	Extra func() []metric.Sample // 배치를 넘기기 직전에 부른다. nil이면 쓰지 않는다
}

// internal/metric
type Container struct {
	Name     string
	State    string // running, paused, restarting, exited, dead
	Health   string // "", starting, healthy, unhealthy
	ExitCode int    // exited일 때만. 모르면 -1
	Looping  bool   // 재시작 반복(3.8)
	Watched  bool   // 이 프로세스가 실행 중인 것을 본 적이 있다
}

type Containers struct {
	List    []Container // 이름순. 최대 50개
	Stopped int         // 목록에 넣지 않은 중지된 컨테이너 수
	Omitted int         // 상한 때문에 뺀 수
}

// internal/storage
type MaintainRequest struct {
	Now             time.Time
	Retention       time.Duration // 원본. 0이면 아무것도 삭제하지 않는다
	RollupRetention time.Duration
}
```

`Store` 의 메서드 목록은 그대로다. 원본과 롤업 중 무엇을 읽을지는 `Range` 안에서 정한다.

### 3.2 롤업 만들기 (5a)

**해상도는 1시간 하나다**(질문 2). 원본 블록이 이미 1시간이므로 **블록 하나가 롤업 점 하나**가 된다.

| 버킷 | 키 (빅엔디언) | 값 |
| --- | --- | --- |
| `rollup` (신규) | 블록 시작 (8 B) + 호스트 ID (4 B) | (시계열 ID 4 B + 개수 2 B + 합 8 B + 최소 8 B + 최대 8 B) × N, 시계열 ID순 |
| `series` | 그대로 | JSON에 `last_day`(마지막으로 값이 온 날, Unix 일)를 더한다 |

- 001의 초안(해상도 + 시계열 ID + 시각, 평균)에서 바꿨다. 시각이 앞이면 항상 끝에 이어 쓰고 앞에서 지운다. 호스트별로 묶으면 키가 적다. 시계열 하나는 값 안에서 이진 탐색으로 찾는다.
- **평균 대신 합과 개수를 저장한다.** 여러 시간을 묶을 때 `합의 합 ÷ 개수의 합` 이 원본으로 계산한 평균과 같다. 시간별 평균을 다시 평균하면 값이 적은 시간이 과하게 반영된다. 개수로 가중하므로 한 시간 안에서 주기를 바꾸면 촘촘한 쪽의 비중이 크다. 지금의 원본 집계와 같은 성질이다.
- 최소와 최대를 따로 남겨 1시간 안의 짧은 급등도 보인다.

**만드는 시점**: `Maintain` 이 `recent` 를 `chunk` 로 옮기는 **같은 트랜잭션**에서, 합쳐진 `chunk` 전체로 다시 계산해 덮어쓴다.

| 상황 | 결과 |
| --- | --- |
| 강제 종료 | `chunk` 와 `rollup` 이 함께 있거나 함께 없다 |
| 같은 블록을 다시 정리 | 더하지 않고 다시 계산하므로 값이 같다(멱등) |
| 늦게 온 배치, 정리된 블록에 다시 보낸 배치 | `recent` 로 들어가 기존 `chunk` 와 합쳐지고(지금과 같다) 롤업도 다시 계산된다 |
| 원본이 이미 지워진 시간의 배치 | **개수가 많은 쪽을 남긴다.** 몇 점으로 1시간의 요약을 덮어쓰면 안 된다. 원본이 있으면 점이 더해지기만 하므로, 다시 계산한 개수가 줄었다면 원본이 지워진 것이다. 시계열마다 비교하며 조회도 같은 규칙을 쓴다. 수신은 2시간보다 오래된 배치를 버리고 원본 보존은 24시간 이상이라, 이 서버의 시계가 하루 넘게 뒤로 간 경우에만 생긴다 |
| 진행 중인 시간 | 롤업이 없다. 조회는 원본을 쓴다 |

**`Maintain` 의 순서**: 정리 → 채우기 → 원본 삭제 → 롤업 삭제 → 이름 정리. 지금처럼 저장 한 번에 하나만 한다. 채우기가 끝나기 전에는 원본을 지우지 않는다. 롤업 삭제는 작으므로 한 번에 최대 24시간분이다. 삭제와 이름 정리는 기존 시계 확인(`clockCheck`, 1시간)을 통과한 뒤에만 한다.

### 3.3 기존 DB의 업그레이드와 되돌리기 (5a)

**형식 버전은 1 그대로 둔다.** 4단계의 `checkFormat` 은 필요한 버킷 5개와 버전만 확인하고, 시계열의 JSON은 모르는 항목을 무시한다. 그래서 4단계 바이너리로 되돌려도 열린다. 버전을 올리면 되돌릴 때 7일의 데이터를 버려야 한다.

- **열 때**: `rollup` 버킷이 없으면 만들고, `last_day` 가 없는 시계열에 오늘을 적는다. 트랜잭션 하나이고 시계열이 최대 4,096개라 짧다.
- **채우기**: 롤업이 하나도 없는 가장 오래된 `chunk` 블록을 찾아 저장 한 번에 하나씩 채운다. 7일이면 168개, 10초 주기에서 약 **28분**, 14일이면 56분이다. 그동안 수집·조회·알림은 계속된다. 늘어나는 크기는 시계열 750개, 7일분에 약 6 MB다.
- **진행 표식을 저장하지 않는다.** 열 때마다 빠진 블록을 다시 찾는다. 4단계로 되돌렸다가 다시 올려도 그동안 빠진 롤업이 채워진다. 표식을 두면 이 구간이 영원히 빈다. 다 채운 뒤에는 메모리에만 기억해 매번 찾지 않는다.
- **되돌린 동안의 예외**: 이미 롤업이 있는 시간에 4단계가 늦게 온 배치를 합치면 `chunk` 만 바뀌고 롤업은 옛 값으로 남는다. 롤업이 있는 블록은 채우기의 대상이 아니기 때문이다. 수신은 2시간보다 오래된 배치를 버리므로 되돌린 시점 앞의 최대 약 3시간에만 생긴다. 드문 경우라 자동으로 고치지 않고 README의 되돌리는 방법에 적는다.
- **이미 지워진 데이터는 생기지 않는다.** 업그레이드 직후의 90일 차트에는 최근 7일만 나온다.

**되돌리기**: DB는 그대로 두고, 새로 적은 설정 키와 컨테이너 규칙만 YAML에서 지운다. 4단계는 모르는 키를 코드 2로 거부한다. `rollup` 은 커지지도 줄지도 않고 남는다. 컨테이너 알림의 상태는 규칙이 없는 것으로 보고 `info` 로그만 남기고 지운다(`restore`). 잘못된 [복구]가 없으므로 알림 상태의 버전도 2 그대로다.

### 3.4 조회와 화면의 기간 (5a)

| `step` | 읽는 것 |
| --- | --- |
| 1시간 미만 | 원본만. 원본이 지워진 구간은 `null` |
| 1시간 이상(1시간의 배수만) | 블록마다 롤업, 없으면 원본. `recent` 에 그 시간의 값이 있으면 원본 |

- **경계**: `step` 이 1시간 이상이면 `from` 을 내리고 `to` 를 올려 정시에 맞춘다. 원본과 롤업 중 무엇을 읽어도 같은 값이 나오게 하기 위해서다. 지금은 `from` 이후의 샘플만 첫 구간에 들어간다. 1시간 미만의 동작은 바뀌지 않는다.
- `step=90m` 처럼 1시간을 넘고 배수가 아닌 값은 이제 400이다.
- **자동 `step`**: 후보에 `2h, 3h, 6h, 12h, 24h` 를 더한다. 30일은 1시간(약 721점), 90일은 2시간(약 1,081점), 366일은 12시간이다. `from` 이 `현재 - storage.retention - 2시간` 보다 앞이면 1시간 이상에서 고른다. 여유 2시간이 없으면, 보존 기간과 똑같은 7일 화면이 요청 사이의 몇 초 때문에 10분 간격에서 1시간 간격으로 바뀐다.
- **최대 조회 기간은 7일에서 366일로** 늘린다. 점 2,000개, 동시 조회 4개, 5초 제한은 그대로다. 90일은 값 2,160개, 366일은 8,784개를 읽는다.
- 응답 형식은 같다. 읽기 트랜잭션 하나에서 `recent`, `chunk`, `rollup` 을 함께 읽는다.
- **화면**: 기간에 `30일`, `90일` 을 더한다. 롤업 보존 기간보다 긴 것은 보여주지 않는다. 기존의 7일은 보존 기간이 더 짧아도 지금처럼 보여준다. `app.js` 의 날짜 축과 다시 읽는 조건은 `step` 을 따르므로 그대로 동작한다.

### 3.5 시계열 이름 정리와 용량

**지금은 이름이 영원히 남는다.** 데이터가 모두 지워져도 `series` 의 이름은 남고, 호스트당 256개에 닿으면 새 이름을 계속 거부한다(`seriesID`). 이름이 자주 바뀌는 컨테이너에서는 반드시 문제가 된다.

- `Append` 는 시계열마다 하루에 한 번 `last_day` 를 갱신한다. `Maintain` 은 `last_day` 가 롤업 보존 기간 + 1일보다 오래된 이름을 지운다. 이때 데이터는 이미 모두 지워져 있다. 4단계는 `last_day` 를 갱신하지 않으므로, 되돌렸다가 다시 올린 파일에서는 열 때(`recent`)와 요약을 만들 때(`chunk`) 실제 값의 날짜로 올린다. ID는 재사용하지 않는다.
- **상한을 둘로 나눈다**(5b).

| 상한 | 지금 | 바꿀 값과 이유 |
| --- | --- | --- |
| 호스트 지표의 시계열 | 호스트당 256 | 그대로. `container.` 으로 시작하지 않는 것만 센다. 컨테이너가 늘어도 새 디스크를 막지 못한다 |
| 컨테이너 지표의 시계열 | 없음 | **호스트당 256**(이름 51개). 가득 차면 1시간 넘게 값이 없는 것 중 가장 오래된 이름을 지우고 새 이름을 받는다. **지운 이름의 과거 데이터는 더 볼 수 없다.** 남은 블록은 보존 기간에 따라 사라진다. 모두 최근 것이면 새 이름을 거부한다. 마지막 시각은 메모리에 두고, 재시작한 뒤 1시간은 밀어내지 않는다 |
| 전체 | 4,096 | **8,192** = 16대 × 512. 001의 재검토 신호인 10,000개보다 적다 |

**용량**

| 구성 | 시계열 | 원본 7일 | 롤업 90일 | 롤업 1년 |
| --- | ---: | ---: | ---: | ---: |
| 1대, 컨테이너 20개 | 150 | 약 150 MB | 약 17 MB | 약 67 MB |
| **5대, 각 컨테이너 20개 (기준)** | 750 | **약 760 MB** | **약 83 MB** | 약 340 MB |
| 16대, 각 컨테이너 50개 (최대) | 5,360 | 약 5.4 GB | 약 590 MB | 약 2.4 GB |

- 원본은 1단계의 실측(샘플당 16.7 B, 시계열당 7일 1.0 MB)으로 계산했다. 001의 기준 544 MB보다 크다. 롤업은 점당 30 B에 실측과 같은 낭비 비율 1.7배를 곱했다. Linux의 4 KiB 페이지에서는 재지 않았다.
- **파일은 줄지 않는다.** 원본 보존을 72시간으로 줄이면 새 설치의 기준 구성은 약 325 MB에 머물지만, 이미 커진 파일은 그대로이고 빈 곳만 재사용한다. README에 적는다.
- 1시간분 정리는 호스트 전체를 메모리에 올린다. 기준 구성은 약 4 MB, 최대 구성은 약 31 MB이고 슬라이스가 커지는 동안 두 배까지 늘 수 있다. 시간은 4단계 실측(1,360개에 27~32 ms)을 비례로 늘려 최대 구성에서 약 0.13초다.

### 3.6 Docker 연결 (5b)

**기본은 끔이고, 소켓 경로를 적으면 켜진다**(질문 3). **소켓에 접근할 수 있으면 사실상 root다.** Docker 문서는 `docker` 그룹이 root 수준의 권한을 준다고 경고한다. 소켓에는 읽기 전용 권한이 없고, 파일을 읽기 전용으로 마운트해도 요청은 막지 못한다. Pulse가 GET만 보내도 **Pulse 프로세스가 뚫리면 호스트 전체가 뚫린다.** 그래서 켜는 것은 사용자의 선택이어야 한다.

| 환경 | 소켓 경로 | 지원 |
| --- | --- | --- |
| Linux | `/var/run/docker.sock` | 예. root나 `docker` 그룹이 필요하다 |
| Linux rootless | `$XDG_RUNTIME_DIR/docker.sock`(보통 `/run/user/<UID>/docker.sock`) | 예. 기본 설정에서는 `memory`, `pids` 만 위임되어 일부 값이 없을 수 있다 |
| Docker Desktop (macOS) | `~/.docker/run/docker.sock`. 설정을 켜면 `/var/run/docker.sock` 링크도 생긴다 | 개발용. 비율은 Mac이 아니라 가상 머신 기준이다 |
| Podman | `/run/podman/podman.sock`, `$XDG_RUNTIME_DIR/podman/podman.sock` | **아니요.** 문서의 호환 범위가 Docker API 1.40이라 `one-shot` 이 필요한 최소 버전에 못 미친다. `지원하지 않는 버전` 으로 표시될 것으로 본다 |

`DOCKER_HOST` 는 따르지 않는다. 다른 도구를 위해 적은 값 때문에 권한이 조용히 넓어지면 안 된다.

**요청은 세 가지뿐이다.**

| 요청 | 용도 |
| --- | --- |
| `GET /version` | 버전 확인. 처음과 실패한 뒤 다시 연결할 때. 버전 없는 경로는 이것 하나다 |
| `GET /v{버전}/containers/json?all=1` | 이름, 상태, 헬스체크 |
| `GET /v{버전}/containers/{id}/stats?stream=false&one-shot=1` | 실행 중인 컨테이너마다 하나 |

- **버전**: `min(서버의 ApiVersion, 1.57)` 을 쓴다. 이 값이 **1.41**(Docker 20.10)보다 낮거나 서버의 `MinAPIVersion` 보다 낮으면 `unsupported` 다. Docker 29.0은 최소를 1.44로 올렸다가 29.3에서 1.40으로 내렸다. 고정된 버전 하나를 쓰면 이런 변화에 깨진다. 버전 없는 경로는 폐기 예정이다.
- **`one-shot`** 이 없으면 Docker가 표본 두 개를 모을 때까지 기다린다(문서: 2 cycles). 있으면 하나만 읽고 바로 답한다. 대신 직전 값이 비어 있으므로 차이는 Pulse가 직접 계산한다.
- **`/containers/{id}/json`(inspect)은 부르지 않는다.** 응답에 환경변수가 들어 있어 다른 서비스의 비밀번호와 토큰이 Pulse로 넘어온다. 대신 재시작 횟수, 재시작 정책, 메모리 부족 종료 여부를 직접 알 수 없다(3.8).
- 목록에서는 `Id`, `Names`, `State`, `Status`, `Health` 만 해석한다. 라벨, 명령, 마운트는 저장하거나 보내지 않는다. `Health` 는 1.52부터 있으므로 그 전에는 `Status` 의 `(healthy)`, `(unhealthy)`, `(health: starting)` 를 읽는다. 종료 코드는 `Exited (137) …` 에서 읽고, 모르는 형식이면 -1이다.

**GET만 보내는 것을 코드 구조로 보장한다.**

1. `http.Client` 는 `client.go` 안에서만 만들고 밖으로 내보내지 않는다. 요청을 만드는 함수는 `get(ctx, path, out)` 하나이고 메서드를 인자로 받지 않는다.
2. 그 아래 `RoundTripper` 가 한 번 더 확인한다. GET이 아니거나, 본문이 있거나, 위의 세 경로 형식이 아니면 **소켓에 연결하기 전에** 에러다. 컨테이너 ID는 16진수 64자만 받는다.
3. 리다이렉트를 따르지 않고 프록시 환경변수도 보지 않는다. 항상 설정한 소켓에만 연결한다.
4. AC10이 테스트와 소스로, AC19가 실제 바이너리의 전체 요청 기록으로 확인한다.

**시간과 자원의 상한**

| 대상 | 상한 | 넘으면 |
| --- | --- | --- |
| 한 주기 전체 | `min(주기 × 0.4, 5초)` | 남은 요청을 끊는다. 받은 값만 쓴다 |
| 동시 요청 | 4 | 기다린다 |
| 컨테이너 | 50개. 실행 중인 것부터 이름순 | 나머지는 `Omitted` 로 세고 화면에 적는다. 처음 한 번 `warn` |
| 응답 크기 | 목록 4 MiB, stats 256 KiB | 그 요청만 실패 |
| 소켓 경로 | 103바이트 | 설정 에러. macOS의 유닉스 소켓 한계다 |

- 여러 주기 연속으로 시간이 모자라도 같은 컨테이너만 빠지지 않게 시작 위치를 돌린다.
- 요청은 모두 `ctx` 로 끊긴다. **`CLAUDE.md` 의 고루틴 예외(21개)는 늘리지 않는다.** `probe.go` 의 항목으로 넣으면 22개가 되고, Docker가 멈출 때마다 호스트 배치도 제한 시간까지 늦어진다.

**상태**: 수집 항목 `docker` 하나로 다룬다. 목록을 읽었고 stats가 하나라도 성공했거나 읽을 것이 없으면 `up` 이다. 실패하면 첫 1분은 매 주기 다시 시도하고, 그 뒤에는 기존과 같은 백오프(최대 5분)를 쓴다. 처음부터 간격을 늘리면 40초 멈춤 뒤의 복구가 36초 걸려 AC13을 지키지 못했다. **소켓이 없어도 설정 에러로 끝내지 않는다.** Docker보다 Pulse가 먼저 뜰 수 있다.

| 원인 | 화면 |
| --- | --- |
| `not_found` | `실패: 소켓이 없음` |
| `permission` | `실패: 소켓을 읽을 권한이 없음` |
| `refused` | `실패: Docker가 실행 중이 아님` |
| `timeout` | `실패: 시간 초과` |
| `unsupported` | `실패: 지원하지 않는 버전` |
| `error` | `실패: 읽기 오류` |

5분 이어지면 기존 `수집 실패` 알림이 간다(대상: `Docker`). 이때 모든 컨테이너의 상태는 "값 없음" 으로 보아 다른 알림을 내지 않는다.

### 3.7 컨테이너 지표와 식별 (5b)

| 이름 | 단위 | 계산 |
| --- | --- | --- |
| `container.cpu_percent` | `percent` | `cpu_usage.total_usage 증가 ÷ system_cpu_usage 증가 × 100`. **호스트 전체가 100 %** 다(질문 5) |
| `container.mem_used_bytes` | `bytes` | `usage - 파일 캐시`. 캐시는 v1의 `total_inactive_file`, 없으면 v2의 `inactive_file`. `docker stats` 와 같다 |
| `container.mem_percent` | `percent` | 위의 값 ÷ `limit × 100`. **상한이 없으면 Docker가 호스트 메모리를 `limit` 으로 준다.** 그때는 호스트 대비 비율이다 |
| `container.net_rx_bytes_per_second`, `container.net_tx_bytes_per_second` | `bytes_per_second` | 모든 인터페이스의 합의 증가 ÷ 경과 초. 호스트 네트워크를 쓰는 컨테이너에는 없다 |

- 라벨은 모두 컨테이너 이름이다. 차이 계산에는 1단계의 규칙(첫 값, 감소, 절전, 긴 공백은 버림)을 그대로 쓴다. 직전 값은 이름이 아니라 **ID별**로 기억해 재생성된 컨테이너와 섞이지 않는다.
- 필요한 항목이 없거나 0이면(위임되지 않은 cgroup 등) 0이 아니라 값 없음이다.
- 블록 I/O는 뺀다. 호스트의 디스크 I/O도 수집하지 않아 비교할 값이 없다. 시계열이 40 % 늘어난다.

**식별**: **이름**을 쓴다. ID는 `docker compose up` 으로 재생성될 때마다 바뀌어 차트가 끊기고 시계열이 쌓인다. Compose의 기본 이름은 `프로젝트-서비스-번호` 라 재생성해도 같다. 라벨로 서비스를 식별하는 방법은 Compose를 쓰지 않는 컨테이너에 이름이 따로 필요하고, 다른 정보도 든 라벨까지 해석해야 해서 버린다.

- Docker의 이름은 `[a-zA-Z0-9][a-zA-Z0-9_.-]+` 이고 길이 제한은 소스에서 찾지 못했다. 이 형식이고 255바이트 이하인 것만 받는다. `Names` 의 앞 `/` 를 떼고, `/` 가 더 있는 이름(링크)은 쓰지 않는다.
- **처음 본 뒤 1분이 지난 ID만 값과 상태에 넣는다.** 시작할 때 이미 있던 것은 바로 넣는다. `docker run --rm` 같은 짧은 작업과 재생성 중의 임시 이름이 시계열을 만들지 않는다. 대신 재배포할 때마다 차트가 약 1분 빈다.
- 이름 없이 오래 도는 컨테이너는 임의의 이름이 붙어 새 시계열이 된다. 3.5의 상한과 정리가 막는다.

### 3.8 컨테이너 알림 (5b)

**컨테이너마다 대상 하나(`컨테이너 이상`)를 둔다**(질문 4). 원인이 재시작 반복에서 꺼짐으로 바뀌어도 [경고]를 다시 보내지 않는다. 지속 시간 2분, 쿨다운 4시간이다. 재배포는 알리지 않는다.

| 상태 | 관측 |
| --- | --- |
| 실행 중이고 `unhealthy` | 초과. `헬스체크 실패` |
| 재시작 반복 | 초과. `재시작 반복` |
| `exited`, 종료 코드가 0과 143이 아님, 실행 중인 것을 본 적 있음 | 초과. `꺼짐(종료 코드 1)` |
| 실행 중이고 위에 해당하지 않음 | 정상 |
| `exited` 이고 종료 코드 0(정상 종료)이나 143(SIGTERM), 삭제됨, 일시 중지 | **사라짐.** 의도한 중지로 본다. 새로 알리지 않고, 경고 중이었으면 [종료]를 보낸다 |
| `health: starting`, 종료되었지만 실행 중인 것을 본 적 없음, Docker 수집 실패, 상한 때문에 빠진 것이 있어 확인 불가 | 값 없음 |

- **재시작 반복**: 최근 10분에 재시작의 흔적이 3번 이상일 때다. 흔적은 한 번의 확인에서 `restarting` 이거나, 같은 ID의 CPU 누적값이 줄었거나, 꺼졌다가 다시 실행 중이 된 경우다. Docker는 재시작 간격을 0.1초에서 1분까지 늘리므로 매번 상태만 보면 놓치거나 깜박인다. 10분 안에 세 번 직접 재시작해도 알림이 온다.
- **의도한 중지를 완전히 구별하지는 못한다.** SIGTERM을 무시하는 프로그램은 `docker stop` 을 해도 10초 뒤 SIGKILL로 끝나 137이 된다. 메모리 부족도 137이다. 놓치는 것보다 한 번 더 알리는 쪽을 고르고, 원인에 `꺼짐(종료 코드 137, 강제 종료 또는 메모리 부족)` 을 적는다.
- **예전부터 꺼져 있던 컨테이너는 알리지 않는다.** 처음 켰을 때 `docker ps -a` 에 쌓인 것이 모두 알림이 되면 안 된다. 그 대가로 **Pulse가 꺼져 있던 동안 죽은 컨테이너와, 호스트를 재부팅한 뒤 다시 뜨지 않은 컨테이너는 알리지 못한다.** 화면의 중지 수에만 나온다. 이미 보낸 경고는 재시작해도 이어진다.
- `alerts.mute_containers` 에 적은 이름은 이 알림을 내지 않는다. 모든 호스트에 적용한다. 화면에는 나온다.

**임계값 규칙**: 컨테이너 지표도 기존 규칙에 그대로 쓴다. `label` 은 컨테이너 이름이고, 비우면 컨테이너마다 따로 센다. 기본 규칙은 추가하지 않는다. 값이 없을 때는 `docker` 가 `up` 이고 목록에 없으면 사라짐, 목록에 있으면(꺼짐) 값 없음이다.

```yaml
alerts:
  mute_containers: [backup-job]
  rules:
    - {name: 컨테이너 메모리, metric: container.mem_percent, threshold: 90}
```

```text
[경고] web-1 · 컨테이너 이상
대상: shop-db-1
원인: 꺼짐(종료 코드 1) (2분 지속)
시작: 2026-12-24 14:03:50 KST
```

**상한**: 규칙 20개를 모두 컨테이너에 쓰면 호스트 하나의 이론상 최대가 20 × 50 + 수집 24 + 응답 없음 1 + 컨테이너 50 = 1,075개다. 추적 대상을 **호스트당 400에서 1,100으로** 올린다. 보낼 목록 500은 그대로 둔다. 컨테이너 50개가 한꺼번에 죽어도 50건, 메시지 2개다. 규칙 10개 넘게가 모든 컨테이너에서 함께 넘는 극단적인 설정에서만 버려지고, 버린 수를 메시지에 적는다. Docker가 멈추면 컨테이너별이 아니라 1건이다.

### 3.9 전송 형식과 4단계 상한 (5b)

보고에 선택 항목 두 개를 더한다. 경로는 v1 그대로다.

```json
{"docker": {"collector": {"name": "docker", "state": "up", "consecutive_failures": 0, "reason": ""},
   "containers": [{"name": "shop-web-1", "state": "running", "health": "healthy", "exit_code": 0, "looping": false, "watched": true}],
   "stopped": 3, "omitted": 0},
 "batches": [{"at": 1798002200, "samples": [],
   "container_samples": [{"metric": "container.cpu_percent", "label": "shop-web-1", "value": 1.5}]}]}
```

**기존 항목에 넣으면 안 된다.** 4단계 서버의 코드에서 확인했다.

| 새 에이전트가 이렇게 보내면 | 4단계 서버 |
| --- | --- |
| `collectors` 에 `docker` | 모르는 이름이라 **보고 전체를 400으로 거부**한다. 에이전트는 400이면 버퍼의 배치를 지우므로 호스트 지표까지 모두 잃고 `응답 없음` 이 된다 |
| `samples` 에 컨테이너 값(100개 초과) | 같은 400 |
| `samples` 에 모르는 지표(100개 이하) | 그 샘플만 버린다 |
| **새 JSON 항목** | **무시한다.** 호스트 지표는 정상이고 컨테이너만 보이지 않는다 |

4단계 에이전트와 새 서버도 그대로 동작한다. `docker` 가 없으면 Docker를 켜지 않은 호스트와 똑같이 표시한다(3.10).

| 상한 | 지금 | 바꿀 값과 이유 |
| --- | --- | --- |
| `collectors` | 32 | 그대로. `docker` 는 따로 받는다 |
| 배치의 `samples` | 100 | 그대로 |
| 배치의 `container_samples` | 없음 | **250** = 50개 × 지표 5개. `container.` 지표만. 값·라벨·중복 검사는 같다 |
| `docker.containers` | 없음 | **50**. 이름 형식, 아는 상태와 원인만 |
| 본문 | 512 KiB | 그대로. 컨테이너 50개면 배치 하나가 약 25 KB라 30개가 들어가지 않는다. 에이전트가 이미 절반씩 줄여 담는다. 1시간 밀린 360개는 약 24번, 30초 안에 보낸다 |
| 에이전트 버퍼 | 360개 | 그대로. 4단계 실측(시계열 85개에 1.7 MiB)을 비례로 늘리면 335개에 **약 6.7 MiB** 다. 힙 10 MB, RSS 40 MB 기준 안이다 |
| 저장 대기열 | 호스트당 60 | 그대로. 저장이 멈춘 16대 최대 구성에서 약 18 MB다 |

컨테이너 20개면 보고 하나가 약 2.9 KB에서 12~13 KB로 커진다. 하루 약 110 MB다.

### 3.10 화면과 조회 API (5b)

```text
컨테이너  실행 18 · 이상 1 · 중지 3                          <- #status 안
이름          상태                     CPU      메모리
shop-db-1     꺼짐(종료 코드 1)         -        -
shop-web-1    실행 중                   1.5 %    120.3 MiB / 512.0 MiB
...
상한(50개)을 넘어 2개는 수집하지 않습니다
```

- **이상이 있는 것이 먼저, 나머지는 이름순**이다. 사용량순은 갱신할 때마다 줄이 바뀐다. 의도한 중지와 예전부터 꺼져 있던 것은 수만 센다. CPU 머리글에 `호스트 전체 대비` 를 적는다.
- 접기(`details`)나 페이지 나누기는 넣지 않는다. `#status` 는 통째로 바뀌므로 펼친 상태와 초점을 잃는다. 최대 50줄이다.
- **조각 크기**: 줄당 약 230바이트라 50줄이면 약 12 KB가 늘어 17 KB 정도다. 주기당 최대 2번이므로 10초에 약 34 KB다. 새 이벤트를 만드는 조건에는 컨테이너 상태의 변화만 더한다. 다른 호스트의 컨테이너는 넣지 않는다.
- **차트**: 기존 폼에 `컨테이너` 선택 하나를 더하고 CPU, 메모리 사용량, 네트워크를 그린다. 기본값은 메모리를 가장 많이 쓰는 것이다. 목록에는 저장된 이름이 나오므로 사라진 컨테이너의 과거도 볼 수 있다. 호스트·기간 링크가 선택을 유지하되 다른 호스트로 갈 때는 비운다.
- `app.js`: 지금은 퍼센트가 아니면 모두 `/s` 를 붙인다. 바이트 단위(`size`)를 더한다. 그 외에는 그대로다.
- **좁은 화면**: 480px 이하에서 메모리의 상한을 숨긴다. 이름은 줄바꿈한다. CSP `default-src 'self'` 와 `style=` 금지는 그대로다.
- Docker를 켜지 않은 호스트에는 표를 그리지 않고, 아래 수집 상태 목록에 `Docker 수집: 꺼짐` 만 적는다. 수집에 실패하면 표 대신 3.6의 원인을 적는다.

| API | 변경 |
| --- | --- |
| `GET /api/v1/containers?host=` (신규) | 3.9의 `docker` 와 같은 내용. 켜지 않았으면 `"enabled": false` |
| `GET /api/v1/status` | `collectors` 에 `docker` 가 더해진다 |
| `GET /api/v1/query`, `/api/v1/series` | 새 지표가 그대로 나온다 |

### 3.11 설정

| 키 | 환경변수 | 기본값 | 검증 규칙 |
| --- | --- | --- | --- |
| `storage.rollup_retention` (5a) | `PULSE_STORAGE_ROLLUP_RETENTION` | `2160h`(90일) | 정수 시간. `storage.retention` 이상 `8784h`(366일) 이하 |
| `docker.socket` (5b) | `PULSE_DOCKER_SOCKET` | 빈 값(끔) | `/` 로 시작하는 경로, 103바이트 이하. `unix://`, `tcp://` 는 거부 |
| `alerts.mute_containers` (5b) | 없음 | 빈 목록 | 100개 이하, 컨테이너 이름 형식, 중복 금지 |

- 에이전트는 `PULSE_DOCKER_SOCKET` 만 더한다. 서버와 따로 켠다. `storage.retention` 의 범위(24~336시간)와 기본값은 그대로다.
- 에러에는 경로를 넣지 않는다. 시작할 때 켜져 있으면 `info` 로그로 `docker monitoring is on` 을 남긴다.
- 롤업 보존 기간을 줄이면 지난 요약이 시작 후 약 1시간 뒤부터 삭제되며 되돌릴 수 없다.
- **종료**: `Poller` 는 수집과 함께 멈춘다. 순서와 제한 시간은 그대로다.

### 3.12 격리

| 장애 | 영향 |
| --- | --- |
| Docker가 응답하지 않음 | 컨테이너 값만 빈다. 호스트 수집·저장·알림·화면은 늦어지지 않는다 |
| 컨테이너 하나의 stats가 느림 | 그 주기의 그 컨테이너만 빈다 |
| 컨테이너 이름이 계속 바뀜 | 컨테이너 몫의 시계열 256개 안에서만 서로 밀어낸다 |
| 컨테이너가 많음 | 50개까지. Docker에 보내는 요청도 주기마다 51개, 동시에 4개다 |
| 롤업을 읽거나 쓰다 실패 | 정리 전체가 되돌려지고 다음 저장 때 다시 시도한다. 저장은 계속된다 |

### 3.13 파일별 변경

| 파일 | 변경 |
| --- | --- |
| `internal/storage/rollup.go`(신규), `format.go`, `maintain.go`, `query.go`, `bolt.go`, `writer.go`, `store.go` | 3.2~3.5. 형식 버전은 1 그대로 |
| `internal/docker/`(신규) | 3.6~3.8의 수집과 상태 |
| `internal/metric`, `internal/collector` | 컨테이너 타입과 지표, `Extra`. `probe.go` 는 바꾸지 않는다 |
| `internal/report`, `internal/hosts`, `internal/agent` | 3.9, 소켓 설정 |
| `internal/alert` | 컨테이너 대상, 사라짐 판단, 상한, `Docker` 이름 |
| `internal/web`, `web/static/app.js`, `app.css` | 3.4, 3.10 |
| `internal/config`, `cmd/pulse-server`, `pulse.example.yaml`, `.env.example`, `README.md` | 3.11, 소켓 권한 경고, 되돌리는 방법, 용량 |
| `internal/tools/seed` | `-days` 를 90까지, `-retention` 과 롤업 만들기 |
| `internal/tools/dockermock`(신규) | 유닉스 소켓의 가짜 Docker. 받은 요청을 한 줄씩 JSON으로 출력하고, 별도의 루프백 포트로 컨테이너 추가·종료·헬스 변경·응답 멈춤을 받는다 |
| `go.mod`, `Makefile`, `.golangci.yml`, CSP | 바꾸지 않는다 |

### 3.14 테스트 전략

**시험은 실제 Docker에 아무 요청도 보내지 않는다.** 테스트는 임시 폴더의 유닉스 소켓에 가짜 API를 띄우고, 바이너리 시험은 `dockermock` 을 쓴다. 소켓 경로는 103바이트까지라 `mktemp -d /tmp/pulse.XXXXXX` 처럼 짧은 폴더를 쓴다. 환경변수 `PULSE_DOCKER_SOCKET` 을 반드시 이 경로로 지정한다.

| 대상 | 방법 |
| --- | --- |
| 롤업 | 실제 bbolt 파일. 원본으로 직접 계산한 값과 비교 |
| 강제 종료 | 기존 `TestCrashRecovery` 의 자식이 정리와 채우기를 반복하게 하고, 매번 롤업을 `chunk` 에서 다시 계산해 비교 |
| 되돌리기 | `git archive 81d1a0e` 를 저장소 밖에 풀어 4단계 바이너리와 `seed` 를 빌드 |
| 계산, 상태 판정, 재시작 반복 | 고정된 응답의 테이블 테스트. cgroup v1·v2, 상한 없음, 값 없음 |
| 주기, 제한 시간, 1분 규칙 | 가짜 전송과 `testing/synctest` |
| 전체 연결 | `dockermock` 과 서버, 에이전트 |

## 4. 작업 분할

작업마다 반나절 이내이고, 해당 테스트를 포함한다.

| 작업 | 내용 | 의존 |
| --- | --- | --- |
| **5a** T1 | 롤업 형식, 정리와 같은 트랜잭션에서 만들기, 강제 종료 테스트 | 승인 |
| T2 | 기존 DB 채우기, 롤업 삭제, `Maintain` 순서 | T1 |
| T3 | `last_day` 와 이름 정리 | T2 |
| T4 | `Range` 의 롤업 읽기와 경계 | T1 |
| T5 | 설정, API의 `step` 과 기간, 화면의 30일·90일 | T4 |
| T6 | `seed` 확장, 크기·시간 측정, 되돌리기 확인, README | T2, T3, T5 |
| **5b** T7 | `docker` 클라이언트: GET 전용, 버전, 상한, 원인 분류 | 5a 커밋 |
| T8 | 지표 계산과 상태 판정(재시작 반복, 1분 규칙) | T7 |
| T9 | `Poller` 와 `dockermock` | T8 |
| T10 | 배치에 합치기, 컨테이너 시계열 상한과 밀어내기 | T9 |
| T11 | 전송 형식, `hosts`, 에이전트 | T10 |
| T12 | 설정, `cmd` 연결, 종료 | T11 |
| T13 | 알림 | T11 |
| T14 | API, 표와 차트의 데이터, SSE 조건 | T11 |
| T15 | templ, CSS, `app.js` | T14 |
| T16 | 전체 연결 테스트, 자원 측정, README | T12, T13, T15 |

**T6에서 파일 크기가 AC7의 기준을 넘으면 5b 전에 형식을 다시 검토한다.**

## 5. 완료 기준

전제: 저장소 루트에서 `make tools`, `make build` 를 마쳤다. 서버는 임시 폴더의 DB, `PULSE_HOST_NAME=main`, `PULSE_LISTEN=127.0.0.1:18080`, `PULSE_COLLECT_INTERVAL=5s` 로 띄운다. 5b는 `go run ./internal/tools/dockermock -socket <임시>/d.sock -control 127.0.0.1:18095 -containers 20` 과 `PULSE_DOCKER_SOCKET=<임시>/d.sock` 을 더한다. 에이전트의 설정은 4단계와 같다. `B=http://127.0.0.1:18080`. "4단계 바이너리"는 `git archive 81d1a0e` 를 저장소 밖에 풀어 빌드한 것이다. 테스트 이름은 이 표대로 만들고 `no tests to run` 이면 실패다. **1분을 크게 넘는 AC5, AC6, AC7, AC13, AC17, AC18, AC23은 다른 포트에서 함께 실행한다.** 나머지는 항목마다 1분 안팎이다.

**5a 보존**

| AC | 명령·입력 | 기대 결과 |
| --- | --- | --- |
| AC1 | `make lint`, `make test`, `make generate-check`, `CGO_ENABLED=0 GOOS=linux` 의 amd64·arm64로 두 바이너리 빌드 | 모두 코드 0, 지적·레이스 0건. `git diff go.mod go.sum` 변경 없음. 5b에서 다시 실행한다 |
| AC2 롤업 | `go test -race -count=1 -run '^TestRollup' -v ./internal/storage` | 통과. 합·개수·최소·최대가 원본 계산과 같음, 두 번 정리해도 같음, 늦은 배치와 정리된 블록에 다시 보낸 배치 반영, 원본이 지워진 시간의 롤업을 더 적은 점으로 덮어쓰지 않음, 두 보존 기간의 경계 1초 전후, 채우기 전에는 원본을 지우지 않음 |
| AC3 조회 | `go test -race -count=1 -run '^TestRange' -v ./internal/storage`, `go test -race -count=1 -run '^TestAPI\|^TestAutoStep\|^TestQuery' -v ./internal/web` | 통과. `step=1h`, `2h` 의 결과가 정리 전, 정리 후, 원본 삭제 후에 상대 오차 1e-9 이내로 같음. 개수가 다른 시간의 평균이 원본과 같음. 30일 1시간, 90일 2시간, 보존 기간과 같은 7일은 10분. `90m` 과 366일 초과는 400 |
| AC4 강제 종료 | `go test -count=1 -run '^TestCrashRecovery$' -v ./internal/storage` | 20회 모두 다시 열림. 확인된 배치 유실 0건, `Tx.Check` 에러 0건, 모든 롤업이 `chunk` 에서 다시 계산한 값과 같음 |
| AC5 업그레이드 | 4단계 `seed -days 1 -series 50 -host main` 의 DB를 새 서버로 열고 바로, 그리고 2분 30초 뒤 지난 24시간을 `step=1h`, `step=2m` 으로 조회. 중간에 `kill -9` 후 재시작 1회 | 시작 2초 안에 `/healthz` 200. 두 시점의 값이 같음(진행 중인 양 끝 구간 제외). 24개 블록의 롤업이 모두 생김. `step=2m` 은 4단계 바이너리의 결과와 같음 |
| AC6 되돌리기 | AC5의 DB를 4단계 바이너리로 40초 실행한 뒤 새 바이너리로 다시 실행. `go test -run '^TestRollupBackfill' -v ./internal/storage` | 두 번 모두 실행되고 기존 점이 그대로 조회됨, 잘못된 [복구] 0건. 테스트는 롤업이 없는 블록이 중간에 있어도 채움 |
| AC7 크기·성능 | `seed -days 90 -series 50 -retention 168h` 뒤 서버 실행. `curl -w '%{time_total}'` 로 7일, 30일, 90일을 30회씩 | 주입 120초 이내. 파일 **80 MB 이하**(추정 56 MB). 90일은 `step_seconds` 7200, 임의의 구간 3개가 주입 식과 1e-9 이내. 중앙값 100 ms 이하. 주입 시간, 파일 크기, 재사용 가능 공간 기록 |
| AC8 이름 정리 | `go test -race -count=1 -run '^TestSeries' -v ./internal/storage` | 통과. 보존 기간이 지난 이름만 지워지고 자리가 생김, 쓰는 중인 이름은 남음, 다시 열어도 같음, 시계를 믿기 전에는 지우지 않음 |
| AC9 설정·화면 | `rollup_retention` 에 `100h`(`retention` 168h), `9000h`, `1.5h`, 문자. `curl "$B/?range=30d"`, `90d`, `60d`. `rollup_retention: 720h` 로 다시 실행 | 앞의 넷은 코드 2, 키 이름 포함, 입력값 없음, DB 파일 없음. 200, 200, 400. `720h` 이면 `90일` 링크 없음 |

**5b 컨테이너**

| AC | 명령·입력 | 기대 결과 |
| --- | --- | --- |
| AC10 GET만 | `go test -race -count=1 -run '^TestReadOnly' -v ./internal/docker`. `grep -rnE 'http\.NewRequest\|http\.Method\|\.Post\(' internal/docker --include='*.go' --exclude='*_test.go'` | 통과: POST·PUT·DELETE·HEAD, 본문 있는 GET, 다른 경로(`/containers/{id}/json`, `/exec`, `/images/json`), 64자가 아닌 ID, 리다이렉트를 모두 연결 전에 거부하거나 따르지 않음. `grep` 은 요청을 만드는 줄 하나와 전송 계층의 확인 줄뿐이고 메서드는 `http.MethodGet` 만 나옴 |
| AC11 계산·버전 | `go test -race -count=1 -run '^TestStats\|^TestVersion\|^TestList' -v ./internal/docker` | 통과. cgroup v1·v2, 캐시가 사용량보다 큼, 상한 없음, 빈 메모리, 첫 값·감소·긴 공백, 재생성된 ID. API 1.40 거부, 1.41·1.44·1.57·1.60 허용, 서버의 최소가 1.58이면 거부. `Status` 의 건강 상태와 종료 코드, 모르는 형식은 -1 |
| AC12 수집 | 40초 실행. `$B/api/v1/containers`, `container.cpu_percent`, `container.mem_percent` 조회 | 20개가 모두 있고 점 5개 이상, `dockermock` 의 값과 일치. 같은 시각에 호스트 지표의 점도 있음 |
| AC13 Docker 멈춤 | `dockermock` 을 응답 멈춤으로 40초, 풀고 15초. 이어서 소켓 없음, 권한 없음(`chmod 000`), 연결 거부, 버전 1.40으로 각각 15초 실행 | 멈춘 동안 `cpu.usage_percent` 의 `null` 0개, 배치 시각과 저장 시각의 차이 2초 이내, 화면 200. 풀면 `up`. 나머지는 3.6의 문구, 프로세스 유지, 로그 1줄, 경로 없음 |
| AC14 상한·이름 | `-containers 60` 으로 30초. `go test -race -count=1 -run '^TestPoller' -v ./internal/docker`, `go test -race -count=1 -run '^TestContainerSeries' -v ./internal/storage` | 50개만 값이 있고 화면에 10개를 뺐다고 표시. 동시 요청 4 이하. 통과: 1분 규칙, 같은 이름·새 ID는 같은 시계열, 이름을 1,000번 바꿔도 컨테이너 시계열 256개 이하이고 호스트 지표의 새 시계열은 계속 저장, 취소하면 고루틴이 남지 않음 |
| AC15 전송 | `go test -race -count=1 -run '^TestReport\|^TestDecode' -v ./internal/report`, `go test -race -count=1 -run '^TestBuffer\|^TestSender' -v ./internal/agent` | 통과. 251개 샘플, 51개 컨테이너, 모르는 상태, 잘못된 이름, `container_samples` 의 호스트 지표는 400. 시계열 335개로 가득 찬 버퍼의 힙 증가 10 MB 이하, 모든 보고 512 KiB 이하 |
| AC16 버전 섞기 | (가) 새 에이전트(Docker 켬) + 4단계 서버 (나) 4단계 에이전트 + 새 서버. 각각 30초 | 둘 다 호스트가 `up` 이고 `mem.used_percent` 의 점이 빠지지 않음. 에이전트에 `rejected` 로그 0줄. (나)의 화면에 `Docker 수집: 꺼짐` |
| AC17 알림 | 3단계의 텔레그램 mock. 컨테이너 넷을 종료 코드 1, 0, `unhealthy`, 재시작 반복으로 바꾸고 3분, 되돌리고 3분. 시작 전부터 코드 1로 꺼진 것도 하나 둔다 | [경고]는 코드 1, `unhealthy`, 재시작 반복 각 1건. 2분~2분 30초 뒤(재시작 반복은 조건이 된 때부터). 코드 0과 예전에 꺼진 것 0건. 되돌리면 코드 1과 `unhealthy` 의 [복구] 각 1건 |
| AC18 알림 폭주 | 20개를 동시에 코드 1로 종료. 따로 `dockermock` 을 종료한 채 5분 30초 | 앞은 20건이 메시지 1~2개. 뒤는 `수집 실패`(대상: Docker) 1건뿐, 컨테이너별 알림 0건 |
| AC19 조작 요청 0건 | AC12~AC18의 `dockermock` 기록 전체 | 메서드는 모두 `GET`, 경로는 3.6의 세 가지뿐. 다른 요청 **0건** |
| AC20 규칙 | `go test -race -count=1 -run '^TestManager\|^TestSaved' -v ./internal/alert` | 통과. 3.8의 표 전부, 재시작 반복의 10분 경계, 원인이 바뀌어도 [경고] 1건, `mute_containers`, 삭제되면 [종료], Docker 실패 중 정지, 대상 1,075개에 무시 0건, 4단계의 상태를 이어받음 |
| AC21 화면 | `go test -race -count=1 -run '^TestDashboard\|^TestEvents\|^TestAPI' -v ./internal/web`. 컨테이너 50개에서 `$B/fragments/status` 의 크기, SSE 30초 | 통과. 조각 25 KB 이하, 이벤트는 주기당 최대 2개. CSP가 정확히 `default-src 'self'`, `style=` 0개. Docker를 끄면 표 없음 |
| AC22 종료·유출 | `dockermock` 이 멈춘 상태에서 서버와 에이전트에 SIGTERM. `dockermock` 의 라벨과 명령에 `qa-fake-secret` 을 넣고 `debug` 로 30초 | 서버 2초, 에이전트 1초 안에 코드 0. 로그·화면·API·DB·보고 본문에 `qa-fake-secret` 0회 |
| AC23 자원 | 10초 주기, 컨테이너 50개, 빈 DB. 서버와 에이전트를 각각 `/usr/bin/time -l` 로 5분 실행 후 SIGINT | 모두 CPU 1% 미만(코어 1개 기준, mock 제외). 최대 RSS 서버 60 MB, 에이전트 40 MB 이하 |
| AC24 **[브라우저]** | 컨테이너 50개, 이상 3개. 컨테이너·기간·호스트 변경, 90일, 폭 360px, 다크 모드, 키보드 | 선택이 유지됨. 메모리 축에 `/s` 가 없음. 가로 스크롤 없음. 상태가 글자로 구별됨. 콘솔 오류 0건 |

기록만 하는 항목: 바이너리 크기, 보고 하나의 크기(컨테이너 20·50개), 16대 × 335개의 저장·정리 시간과 최대 RSS, 블록 하나를 채우는 시간.

**사용자 직접 확인**(QA는 "미검증" 으로 적는다)

- 실제 Docker에서 켜기: `docker stats --no-stream` 과 비교. 메모리는 비슷하고 CPU는 `docker stats` 의 값 ÷ CPU 수와 비슷해야 한다.
- **켜기 전후 Docker 데몬(`dockerd`, `containerd`)의 CPU 사용량.** Pulse의 요청 때문에 데몬이 쓰는 자원은 AC23에 잡히지 않는다.
- 직접 쓰는 컨테이너의 재배포와 중지에서 알림이 기대대로인지. Linux, rootless, Docker Desktop.

## 6. 리스크와 미확인

| 리스크 | 대응 |
| --- | --- |
| **Pulse가 뚫리면 소켓으로 호스트를 장악함** | 기본은 끔, README에 경고. 대시보드는 루프백, 수신 서버는 Docker에 닿지 않는다. GET 제한은 실수를 막을 뿐 침입자를 막지 못한다 |
| 조작 요청이 섞임 | 메서드를 받지 않는 함수와 전송 계층의 이중 확인. AC10, AC19 |
| 다른 서비스의 비밀값 수집 | inspect를 부르지 않고 라벨·명령을 해석하지 않는다. AC22. 컨테이너 이름은 텔레그램으로 전송된다 |
| Docker 데몬에 부담 | 동시 4개, 주기당 최대 51개, 백오프. 실제 부담은 미확인이라 사용자 확인 항목에 둔다. 크면 수집 주기를 늘린다 |
| 롤업의 버그로 90일의 요약이 틀림 | 원본이 있는 동안은 다시 만들 수 있다. 원본과 비교하는 시험을 AC2~AC4에 둔다 |
| 시계가 크게 앞으로 틀린 채 1시간 넘게 유지됨 | 1단계부터 있던 한계다. 이제 원본뿐 아니라 요약과 이름도 지워진다. 서버의 시각 동기화를 켠다 |
| 읽을 수 없는 원본 블록 | 채우기는 경고를 남기고 그 시간을 건너뛴다. 건너뛴 시간의 요약은 만들지 않는다. 그 시간에 늦은 배치까지 오면 정리가 계속 실패하고 이후의 정리와 삭제도 멈춘다. 로그에 경고가 이어진다 |
| 의도한 중지를 알림 | 0과 143 제외, 2분 지속, `mute_containers`. 137은 알린다 |
| 서버를 에이전트보다 늦게 갱신 | 새 항목만 더해 호스트 지표는 유지된다. AC16 |
| 디스크 사용량 증가 | 5대가 컨테이너 없이 약 250 MB에서 각 20개를 더하면 약 840 MB가 된다. 대부분 컨테이너의 원본이다. 화면의 저장 크기로 확인하고 `storage.retention` 을 줄인다 |

**미확인**

- **실제 Docker에 보낸 요청이 없다.** stats 한 번의 시간과 데몬의 비용, 응답의 실제 크기, Docker Desktop의 값. 설계의 제한 시간 안에 50개가 끝나는지도 확인하지 못했다.
- rootless에서 빠지는 항목과 cgroup v1 호스트의 실제 응답. 문서와 소스로만 확인했다.
- 같은 컨테이너를 다시 시작하면 CPU 누적값이 0부터라는 것. cgroup이 새로 만들어진다는 이해에 근거하며 문서의 문구는 찾지 못했다.
- Compose가 재생성할 때 쓰는 임시 이름의 형식. 소스를 찾지 못했다. 1분 규칙은 형식과 관계없이 동작한다.
- Podman의 실제 응답.
- 롤업의 실제 크기, 채우기와 90일 조회의 시간, 최대 구성의 정리 시간과 메모리. AC5, AC7과 기록 항목에서 잰다.
- Linux에서의 실행 전부. 지금까지의 단계와 같다.

## 7. 결정한 질문

2026-12-24에 모두 추천안으로 정했다.

| # | 질문 | 추천 | 이유 | 다른 안과 그 결과 | 되돌리기 어려움 |
| --- | --- | --- | --- | --- | --- |
| 1 | 한 번에 할지, 둘로 나눌지 | **나눈다. 5a(보존) → 5b(컨테이너)** | 작업이 16개로 하루 이틀의 범위를 넘고 서로 다른 위험(저장 형식, 외부 시스템)을 다룬다. 컨테이너가 시계열을 늘리기 전에 이름 정리가 있어야 하고, 컨테이너 값도 처음부터 요약이 쌓인다. 이 문서 하나로 승인하고 커밋과 QA를 두 번 한다 | (가) 컨테이너 먼저: 눈에 보이는 기능이 빨리 나오지만 이름 정리를 앞당겨야 한다. (나) 한 번에: 검수할 변경이 커지고 문제의 원인을 가르기 어렵다 | 아니요 |
| 2 | 요약의 해상도와 보존 기간 | **1시간 하나, 90일.** 최대 366일 | 원본 블록과 1:1이라 만들기·다시 만들기가 단순하고, 30일·90일 차트의 간격(1~2시간)과 맞는다. 원본의 약 11 %만 더 쓴다 | 5분·30일을 추가: 몇 주 전의 하루를 자세히 볼 수 있지만 기준 구성에서 약 330 MB가 늘고 정리 단계가 하나 더 생긴다. 원본을 14일로 늘리는 방법도 있다(이미 가능, 용량 2배) | **예.** 나중에 5분 요약을 더해도 원본이 지워진 기간은 만들 수 없다 |
| 3 | Docker 수집의 기본값 | **끔. 소켓 경로를 적으면 켬** | 소켓은 사실상 root 권한이고 대부분의 설치에서 그룹 추가가 필요하다. 권한이 넓어지는 일은 직접 선택해야 한다 | 소켓이 있으면 자동으로 켬: 설정이 필요 없지만 권한을 쓰는지 모른 채 쓰게 되고, Docker를 쓰지 않으려던 사람에게도 실패 표시와 알림이 생긴다 | 아니요 |
| 4 | 컨테이너 알림의 기준 | **켠 호스트는 기본으로 알림. 종료 코드 0·143은 의도한 중지로 보고, `mute_containers` 로 뺀다** | 설정 없이도 죽은 컨테이너를 안다. inspect 없이 판단한다 | (가) 지켜볼 이름을 적는 방식: 잘못된 알림이 거의 없고 재부팅 뒤 뜨지 않은 것도 알 수 있지만, 적지 않은 것은 알리지 않는다. (나) inspect 사용: 메모리 부족과 재시작 정책까지 알 수 있지만 다른 서비스의 환경변수가 Pulse를 거친다 | 아니요 |
| 5 | 컨테이너 CPU의 기준 | **호스트 전체가 100 %** | 호스트 CPU 차트와 같은 축에서 비교되고, 규칙의 0~100 제한과 맞는다 | `docker stats` 방식(코어 하나가 100 %): 익숙한 값이지만 8코어에서 800 %까지 올라가 축, 막대, 규칙 검증을 따로 만들어야 한다 | **약간.** 바꾸면 저장된 값과 의미가 달라진다 |

## 8. 근거 링크 (모두 2026-12-24 확인)

- Docker Engine API: [버전 표와 협상](https://docs.docker.com/reference/api/engine/)(29.10이 1.57, 최소 1.40. 20.10이 1.41), [v1.57](https://docs.docker.com/reference/api/engine/version/v1.57/)(버전 없는 경로는 폐기 예정), [변경 기록](https://docs.docker.com/reference/api/engine/version-history/)(1.41의 `one-shot`), [v1.52 명세](https://raw.githubusercontent.com/moby/moby/master/api/docs/v1.52.yaml)(`Health` 추가, CPU·메모리 계산식, cgroup v2에 없는 항목), [v1.41 명세](https://raw.githubusercontent.com/moby/moby/master/api/docs/v1.41.yaml)
- Docker 29: [릴리스 노트](https://docs.docker.com/engine/release-notes/29/)(최신 29.10.2, 29.0의 최소 1.44와 29.3의 최소 1.40, cgroup v1은 2029년 5월까지 지원), [폐기 예정 기능](https://docs.docker.com/engine/deprecated/)
- moby 소스(`master`): [stats.go](https://raw.githubusercontent.com/moby/moby/master/daemon/stats.go)(`one-shot`, 중지된 컨테이너의 빈 응답), [stats_unix.go](https://raw.githubusercontent.com/moby/moby/master/daemon/stats_unix.go)(상한이 없으면 호스트 메모리, `/proc/stat`), [state.go](https://raw.githubusercontent.com/moby/moby/master/daemon/container/state.go)·[health.go](https://raw.githubusercontent.com/moby/moby/master/daemon/container/health.go)(`Status` 문자열), [restartmanager.go](https://raw.githubusercontent.com/moby/moby/master/daemon/internal/restartmanager/restartmanager.go)(0.1초~1분, 10초 넘게 실행되면 초기화), [names.go](https://raw.githubusercontent.com/moby/moby/master/daemon/names/names.go)(이름 형식)
- `docker stats` 의 계산: [CLI 문서](https://docs.docker.com/reference/cli/docker/container/stats/), [stats_helpers.go](https://raw.githubusercontent.com/docker/cli/master/cli/command/container/stats_helpers.go). v1의 캐시는 API 명세(`cache`)와 CLI(`total_inactive_file`)가 달라 CLI를 따랐다
- 권한과 소켓: [Linux 설치 후 설정](https://docs.docker.com/engine/install/linux-postinstall/)(`docker` 그룹 경고), [소켓 보호](https://docs.docker.com/engine/security/protect-access/), [rootless](https://docs.docker.com/engine/security/rootless/tips/), [Docker Desktop](https://docs.docker.com/desktop/setup/install/mac-permission-requirements/), [Podman](https://docs.podman.io/en/latest/markdown/podman-system-service.1.html)
- 중지와 재시작: [docker stop](https://docs.docker.com/reference/cli/docker/container/stop/)(SIGTERM, 10초 뒤 SIGKILL), [재시작 정책](https://docs.docker.com/engine/containers/start-containers-automatically/)
- bbolt: [v1.5.1 README](https://raw.githubusercontent.com/etcd-io/bbolt/v1.5.1/README.md)(파일이 줄지 않음, 긴 읽기 트랜잭션)
- 실측치: [1단계 QA](../qa/stage-1-report.md)(7일 50.5 MB), [4단계 QA](../qa/stage-4-report.md)(버퍼 1,747 KiB, 정리 26.5~31.5 ms, 보고 2.9 KB, 조각 5.3 KB)
