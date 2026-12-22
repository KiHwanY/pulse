# Stage 1: 단일 호스트 수집·저장

> 상태: **사용자 승인** (2026-12-22). 7장의 질문 4개는 모두 추천안대로 확정했다.

이 문서의 용량·시간 수치는 "측정"이라고 적지 않은 한 모두 **추정 또는 목표값**이다. 외부 사실은 2026-12-22에 확인했고 링크는 8장에 있다.

## 1. 목표

서버가 자기 자신의 CPU·메모리·디스크·네트워크를 주기적으로 수집해 bbolt에 저장하고, JSON API로 조회한다.

## 2. 범위 / 범위 밖

**범위**: 지표 수집, bbolt 시계열 저장소, 조회 API 3개, Host 헤더 검증(결정 2), 보존 기간이 지난 블록 삭제(결정 1), 개발용 주입 도구

**범위 밖**: 차트·SSE(2단계), 알림(3단계), 원격 에이전트(4단계), Docker·다운샘플링(5단계), 인증(6단계), 디스크 I/O·inode·CPU 코어별 지표, 네트워크 파일시스템의 용량

## 3. 설계

### 3.1 라이브러리

| 항목 | 고정 버전 | 확인한 사실 |
| --- | --- | --- |
| `go.etcd.io/bbolt` | v1.5.1 (2026-12-07) | 최신 릴리스, MIT, Go 1.26 이상 |
| `github.com/shirou/gopsutil/v4` | v4.26.11 (2026-11-29) | BSD-3-Clause(LICENSE 파일), Go 1.26 이상, cgo 없음. 거의 매월 릴리스 |

사용할 gopsutil 함수와 v4.26.11 소스에서 확인한 동작:

| 함수 | Linux | macOS | 설계에 주는 영향 |
| --- | --- | --- | --- |
| `cpu.TimesWithContext(ctx, false)` | `/proc/stat` 읽기. **읽지 못해도 빈 목록과 nil 에러를 반환** | Mach API. `Iowait` 등은 채우지 않음 | 빈 목록은 실패로 처리한다 |
| `mem.VirtualMemoryWithContext` | `/proc/meminfo`. `Used = Total - Available` | `Used = Total - (free + inactive)` | 두 OS의 값은 의미가 달라 비교하지 않는다 |
| `mem.SwapMemoryWithContext` | sysinfo + `/proc/vmstat`. 하나라도 실패하면 에러 | sysctl | 메모리와 분리된 항목으로 수집한다 |
| `disk.PartitionsWithContext(ctx, false)` | mountinfo만 읽음. `nodev` 파일시스템(zfs 제외)과 bind 마운트를 거름 | `getfsstat(MNT_WAIT)`. **`all` 인자를 무시** | macOS는 직접 거른다 |
| `disk.UsageWithContext` | **ctx를 쓰지 않음**(`_ context.Context`). `statfs` 직접 호출 | 같음. APFS는 볼륨 자체 사용량 | 3.4의 격리가 필요하다 |
| `net.IOCountersWithContext(ctx, true)` | `/proc/net/dev`, uint64 | `netstat` 프로세스 실행. ctx로 종료됨 | 파싱 에러 때 일부 결과가 함께 오면 버린다 |

- **ctx 지원의 실체**: 이름에 `WithContext` 가 있어도 Linux에서는 경로를 찾는 데만 쓴다. 파일 읽기와 `statfs` 는 취소되지 않는다. 멈춘 마운트의 `statfs` 는 돌아올 때까지 고루틴과 OS 스레드 하나를 붙잡는다. NFS의 기본인 hard 마운트는 요청을 무한히 재시도한다(nfs(5)).
- `cpu.PercentWithContext(ctx, 0, …)` 는 패키지 전역 상태에 직전 값을 두므로 쓰지 않고 차이를 직접 계산한다.
- gopsutil은 월별 릴리스에 동작 변경이 섞인다(v4.26.11의 APFS `Used` 등). 버전을 고정하고 업그레이드는 별도 커밋으로 한다.

### 3.2 패키지 구조

```text
internal/collector/   collector.go(루프) probe.go(격리·백오프·상태) rate.go(차이 계산)
                      metrics.go(지표 목록·단위) filter.go source.go
internal/storage/     store.go(인터페이스·타입) bolt.go format.go(인코딩) query.go
                      maintain.go writer.go(대기열, 단일 기록 고루틴)
internal/web/         api.go host.go 추가. handler.go server.go 수정
internal/tools/seed/  main.go, 개발·QA용 주입 도구. 배포 바이너리에 넣지 않는다
```

의존 방향: `cmd → collector, storage, web, config`, `collector → storage`(타입만), `web → storage, collector`(타입과 단위만). gopsutil 타입은 `collector` 밖으로, bbolt 타입은 `storage` 밖으로 내보내지 않는다.

### 3.3 지표

| 이름 | 단위 | 라벨 | 계산 |
| --- | --- | --- | --- |
| `cpu.usage_percent` | `percent` | 없음 | 두 시점의 `busy 증가 ÷ total 증가 × 100`, 0~100으로 제한 |
| `mem.used_bytes` | `bytes` | 없음 | `VirtualMemory.Used` |
| `mem.total_bytes` | `bytes` | 없음 | `VirtualMemory.Total` |
| `mem.used_percent` | `percent` | 없음 | `VirtualMemory.UsedPercent` |
| `swap.used_percent` | `percent` | 없음 | `SwapMemory.UsedPercent`. 스왑이 없으면(`Total == 0`) 기록하지 않음 |
| `disk.used_bytes` | `bytes` | 마운트 경로 | `Usage.Used` |
| `disk.total_bytes` | `bytes` | 마운트 경로 | `Usage.Total` |
| `disk.used_percent` | `percent` | 마운트 경로 | `Usage.UsedPercent` = `Used ÷ (Used + 일반 사용자 여유)`. `df` 와 같은 관점이라 `used ÷ total` 과 다를 수 있음 |
| `net.rx_bytes_per_second` | `bytes_per_second` | 인터페이스 | `BytesRecv 증가 ÷ 경과 초` |
| `net.tx_bytes_per_second` | `bytes_per_second` | 인터페이스 | `BytesSent 증가 ÷ 경과 초` |

- CPU `total` = user + nice + system + idle + iowait + irq + softirq + steal. guest는 user에 이미 포함된 것으로 보고 더하지 않는다(gopsutil도 Linux에서 뺀다). `busy` = total − idle − iowait. 커널 문서는 iowait가 줄어들 수 있다고 밝히므로 결과를 0~100으로 제한한다.
- NaN·무한대는 저장하지 않는다.

**누적 카운터의 차이 처리** (CPU, 네트워크)

| 상황 | 처리 |
| --- | --- |
| 첫 주기, 새 인터페이스 | 기준값만 저장하고 샘플은 만들지 않는다. 수집 상태는 `up` |
| 카운터 감소(인터페이스 재생성, 드라이버 리셋) | 해당 인터페이스의 rx·tx 샘플을 모두 버리고 기준값을 바꾼다. 음수나 0으로 채우지 않는다 |
| CPU `total` 증가가 0 이하 | 샘플을 버리고 기준값을 바꾼다 |
| 재부팅 | 프로세스도 새로 시작하므로 첫 주기와 같다 |
| 절전, 시계 변경 | 벽시계 경과가 0 이하이거나 `3 × 주기` 를 넘거나, 벽시계와 단조 시계의 경과 차이가 `주기 ÷ 2` 를 넘으면 버리고 기준값을 바꾼다 |
| 수집 실패로 생긴 간격 | 위의 `3 × 주기` 규칙을 그대로 적용한다. 그 이하면 평균 속도로 기록한다 |

경과 초는 카운터를 읽기 직전에 잰 단조 시계로 계산한다.

**수집 대상 선택**

| 대상 | Linux | macOS (개발용) |
| --- | --- | --- |
| 디스크 | `all=false` 결과에서 `squashfs`, `iso9660`, `erofs` 제외. NFS·CIFS·tmpfs·overlay는 `nodev` 라 이미 빠짐 | `apfs`, `hfs` 중 `/`, `/System/Volumes/Data`, `/Volumes/*` 만 |
| 디스크 중복 | 같은 장치가 여러 번 보이면 경로가 가장 짧은 것(같으면 사전순) 하나 | 같음 |
| 네트워크 제외 | `lo`, `veth*`, `docker*`, `br-*`, `virbr*`, `cni*`, `flannel*`, `cali*` | `lo*`, `gif*`, `stf*`, `awdl*`, `llw*`, `anpi*`, `ap*`, `utun*`, `bridge*` |

- **상한**: 마운트 16개, 인터페이스 16개, 라벨 255바이트. 사전순으로 자르고 `/` 는 항상 포함한다. 초과하면 처음 한 번 `warn` 로그를 남긴다. 호스트당 시계열은 최대 5 + 16×3 + 16×2 = **85개**다.
- 제외 목록은 코드에 고정한다. 설정으로 여는 것은 실제 필요가 생기면 한다.

### 3.4 수집 루프

```go
// internal/collector
type Reading struct {
	Wall time.Time     // UTC
	Mono time.Duration // 프로세스 시작 기준 단조 시계
}

type Source interface { // 운영 구현은 gopsutil, 테스트는 가짜
	CPUTimes(ctx context.Context) (CPUTimes, error)
	Memory(ctx context.Context) (Memory, error)
	Swap(ctx context.Context) (Swap, error)
	Mounts(ctx context.Context) ([]Mount, error)
	DiskUsage(ctx context.Context, path string) (DiskUsage, error)
	NetCounters(ctx context.Context) ([]NetCounter, error)
}

type Sink interface{ Enqueue(b storage.Batch) } // 블록되지 않는다

type Options struct {
	Host     string
	Interval time.Duration
	Source   Source
	Sink     Sink
	Read     func() Reading
	Logger   *slog.Logger
}

func New(o Options) (*Collector, error)
func (c *Collector) Run(ctx context.Context) error // ctx 취소 시 nil. 멈춘 수집을 기다리지 않는다
func (c *Collector) Status() []ProbeStatus         // 복사본. 동시 호출 가능
func Unit(metric string) (string, bool)

type State string // "unknown" | "up" | "down"

type ProbeStatus struct {
	Name                string // cpu, memory, swap, disk, disk:/경로, network
	State               State
	LastAttempt         time.Time
	LastSuccess         time.Time // 없으면 zero
	ConsecutiveFailures int
	Reason              string // "", "timeout", "stuck", "error"
}
```

**주기**: 벽시계의 주기 경계에 맞춰 깨어나고, 배치 시각은 `now.Round(주기)` 다. 시각이 주기의 배수로 고정되어 집계 간격과 어긋나지 않는다. 처리가 늦어 지나간 주기는 건너뛰고 몰아서 실행하지 않는다. 벽시계가 2020년 이전이면 시계가 맞지 않은 것으로 보고 저장하지 않으며 `warn` 을 한 번 남긴다.

**항목별 격리**: cpu, memory, swap, network, disk(마운트 목록), 마운트별 `disk:/경로` 가 각각 독립 항목이다.

1. 항목마다 고루틴 하나에서 실행하고 결과를 크기 1의 버퍼 채널로 받는다.
2. 한 주기의 제한 시간은 `min(주기 ÷ 2, 5초)` 다. 마운트 목록과 사용량이 이 시간을 함께 쓴다.
3. 시간 안에 온 결과만 모아 배치 하나로 넘긴다. 늦은 결과는 버린다. 샘플이 0개면 저장하지 않는다.
4. **제한 시간을 넘긴 호출이 돌아오기 전에는 같은 항목을 다시 시작하지 않는다**(`stuck`). 그래서 항목당 고루틴은 최대 1개, 전체는 5 + 16 = 21개를 넘지 않는다. 사라진 마운트가 멈춘 채 남아도 이 한도에 포함하고, 한도에 닿으면 새 마운트를 시작하지 않는다.
5. 멈춘 호출은 저장소에 접근하지 않으며, 돌아오면 다음 주기에 다시 시도한다. node_exporter도 멈춘 마운트를 표시해 재호출하지 않는 방식을 쓴다.

`statfs` 고루틴은 ctx로 끝낼 수 없어 `CLAUDE.md` 의 고루틴 규칙과 충돌한다(결정 3).

**실패와 백오프**: 연속 실패 n회면 다음 시도는 `min(주기 × 2^(n-1), 5분)` 뒤다. 한 번 성공하거나, 늦게 돌아온 호출이 성공했으면 대기를 없앤다. 늦게 온 결과가 에러면(제한 시간에 끊긴 호출 포함) 대기를 유지한다.

**상태의 의미**

| 상태 | 의미 |
| --- | --- |
| `unknown` | 아직 시도하지 않음. 마운트 목록을 읽지 못해 사용량을 시도하지 못한 `disk:/경로` 도 해당. 이미 `down` 인 마운트는 그대로 둔다 |
| `up` | 마지막 시도가 성공 |
| `down` | 마지막 시도가 실패·시간 초과했거나 멈춘 호출이 남아 있음. **첫 실패부터 `down`** 이다. 일시적 실패인지는 `ConsecutiveFailures` 로 구분하고, 알림의 지속 시간 판단은 3단계가 맡는다 |

- `down` 은 수집 항목의 상태이지 호스트의 상태가 아니다. 호스트 up/down은 4단계다.
- 목록에서 사라진 마운트는 상태 목록에서도 뺀다. 상태가 바뀔 때만 로그를 남긴다(`down` 은 `warn`, 복구는 `info`).
- 조회는 `GET /api/v1/status` 로 한다. `/healthz` 는 프로세스 생존 확인용이라 바꾸지 않는다.

### 3.5 저장 대기열과 저장 실패

```go
// internal/storage
type WriterOptions struct {
	Retention time.Duration // 0이면 삭제하지 않음
	Read      func() (wall time.Time, mono time.Duration)
	Logger    *slog.Logger
}

func NewWriter(s Store, o WriterOptions) *Writer
func (w *Writer) Enqueue(b Batch)               // 가득 차면 가장 오래된 배치를 버린다
func (w *Writer) Run(ctx context.Context) error // 취소되면 남은 대기열을 1회 저장하고 끝난다
func (w *Writer) Status() WriterStatus          // State, LastSuccess, ConsecutiveFailures, Queued, Dropped, Reason
```

- 저장은 고루틴 하나가 맡는다. 대기열은 **배치 60개**(10초 주기에서 10분)다. 저장이 느려도 수집 루프는 막히지 않는다.
- 밀린 배치는 트랜잭션 하나로 묶어 쓴다. 실패하면 대기열에 그대로 두고 1초에서 60초까지 두 배씩 늘려 재시도한다.
- **디스크 가득 참**: `Append` 가 에러를 반환하고 bbolt가 트랜잭션을 되돌린다. 프로세스는 끝내지 않는다. 조회와 상태 API는 계속 응답하고 상태의 `storage` 가 `down`(`reason: "disk_full"`, 그 외 `"error"`)이 된다. 공간이 생기면 재시도로 복구된다. 10분이 넘으면 오래된 배치부터 버리고 `dropped_batches` 에 센다.
- 메타 페이지의 동기화가 실패하면 커밋 여부를 알 수 없다. 같은 (시각, 호스트) 키를 다시 쓰므로 재시도해도 중복되지 않는다. **커밋 에러 뒤에는 메모리의 시계열 ID 목록을 DB에서 다시 읽은 다음 재시도한다.**
- 저장에 성공할 때마다 `Maintain` 을 한 번 부른다(3.6). `Maintain` 의 실패는 수집·저장을 막지 않는다.

### 3.6 저장소

**확정 인터페이스**

```go
type SeriesKey struct{ Host, Metric, Label string }

type Sample struct {
	Metric, Label string
	Value         float64
}

// Batch는 한 호스트의 한 수집 주기다. At은 UTC이고 초 단위로 저장된다.
type Batch struct {
	Host    string
	At      time.Time
	Samples []Sample
}

type AppendResult struct{ Dropped int } // 시계열 상한 초과, NaN·무한대

type Query struct {
	Key      SeriesKey
	From, To time.Time     // [From, To), UTC
	Step     time.Duration // 0이면 원본, 아니면 1초 이상의 정수 초
}

type Point struct {
	At            time.Time // 구간 시작
	Avg, Min, Max float64
	Count         int
}

type MaintainRequest struct {
	Now       time.Time
	Retention time.Duration // 0이면 삭제하지 않음
}

type Stats struct {
	FileBytes, FreeBytes int64 // FreeBytes는 파일 안의 재사용 가능 공간
	Series               int
}

type Store interface {
	// Append는 배치 전부를 트랜잭션 하나로 저장한다.
	Append(ctx context.Context, batches []Batch) (AppendResult, error)
	// Range는 데이터가 있는 구간만 시각순으로 반환한다. 없는 시계열은 ErrSeriesNotFound.
	Range(ctx context.Context, q Query) ([]Point, error)
	Series(ctx context.Context, host string) ([]SeriesKey, error)
	// Maintain은 블록 정리 또는 삭제를 최대 1개 하고, 남은 일이 있으면 true를 반환한다.
	Maintain(ctx context.Context, r MaintainRequest) (more bool, err error)
	Stats(ctx context.Context) (Stats, error)
	Close() error
}

func OpenBolt(path string) (*Bolt, error)
// ErrSeriesNotFound, ErrLocked, ErrUnsupportedFormat, ErrInvalidBatch
```

bbolt 트랜잭션은 ctx로 끊을 수 없다. ctx는 시작 전과 블록 사이에서 확인한다.

**확정 형식 (버전 1)**: 키의 정수는 모두 빅엔디언이고, 시각은 Unix 초다.

| 버킷 | 키 | 값 |
| --- | --- | --- |
| `meta` | `format_version` | uint32 = 1 |
| `host` | 호스트 ID (4 B) | 호스트 이름 (UTF-8) |
| `series` | 시계열 ID (4 B) | JSON `{"host_id":1,"metric":"disk.used_percent","label":"/"}` |
| `recent` | 시각 (8 B) + 호스트 ID (4 B) | (시계열 ID 4 B + float64 8 B) × N |
| `chunk` | **블록 시작 (8 B) + 시계열 ID (4 B)** | (블록 안의 초 uint16 2 B + float64 8 B) × N, 시각 오름차순 |

- float64는 IEEE 754 비트를 빅엔디언으로 쓴다. 값 길이가 12(또는 10)의 배수가 아니면 손상으로 보고 에러를 반환한다.
- 블록은 UTC 기준 1시간이다. 10초 주기면 360점, 값은 3,600 B다.
- ID는 버킷의 `NextSequence` 로 1부터 발급하고 재사용하지 않는다. uint32를 넘으면 에러다. 이름 → ID 표는 열 때 메모리에 올리고 **커밋이 성공한 뒤에만** 갱신한다.
- 시계열은 전체 4,096개까지다. 넘으면 새 시계열의 샘플만 버리고 기존 시계열은 계속 저장한다.
- 새 파일은 버킷과 버전을 한 트랜잭션으로 만든다. 모르는 버전이면 파일을 고치지 않고 `ErrUnsupportedFormat` 을 반환한다. 손상된 파일을 자동으로 지우거나 새로 만들지 않는다.
- `recent`, `chunk` 는 키가 늘어나는 순서로 들어가므로 쓰기 트랜잭션마다 `FillPercent = 1.0` 을 지정한다. `NoSync`, `NoFreelistSync` 는 쓰지 않는다.

**001 초안과의 차이**

| 초안 | 확정 | 이유 |
| --- | --- | --- |
| `chunk` 키: 시계열 → 시각 | 시각 → 시계열 | 정리할 때 끝에 이어 쓰고, 보존 삭제가 앞쪽의 연속 범위가 된다. 시계열 하나의 7일 조회는 168번의 키 탐색으로 충분하다 |
| 샘플 12 B | 10 B | 주기가 5초 이상이라 초 단위면 충분하다. 값과 키 2개가 4 KiB 페이지 2개에 들어가 페이지 낭비가 준다 |
| `meta`, `host` 없음 | 추가 | 형식 버전 확인, 호스트 ID 발급 |
| `rollup` | 만들지 않음 | 5단계 |

**블록 정리(recent → chunk)**: 블록이 끝나고 **5분**이 지나면 저장 직후의 `Maintain` 이 오래된 블록부터 1개를 정리한다.

1. 한 트랜잭션에서 그 1시간의 `recent` 를 모두 읽어 시계열별로 모은다.
2. 같은 키의 `chunk` 가 있으면 합친다. 같은 초가 겹치면 `recent` 가 이긴다.
3. `chunk` 를 쓰고 읽은 `recent` 키를 지운 뒤 커밋한다. 중간에 죽으면 전부 이전 상태로 남는다.

늦게 도착한 과거 배치도 `recent` 로 들어가 같은 절차로 합쳐진다. 시작할 때 밀린 블록은 주기마다 1개씩 처리한다.

**시각 규칙**

| 상황 | 처리 |
| --- | --- |
| 같은 호스트, 같은 초 | 나중 배치가 배치 전체를 덮어쓴다 |
| 시계 역행 | 거부하지 않는다. 키 순서로 저장되므로 조회는 항상 시각순이다. 겹친 초는 덮어쓴다 |
| 미래로 갔다가 돌아온 시계 | 미래 시각의 데이터는 그대로 남고, 그 시각이 보존 기간을 지나면 지워진다 |
| 2020년 이전 | `ErrInvalidBatch`. 수집 루프가 먼저 거르고, `Writer.Enqueue` 도 대기열에 넣지 않는다. 잘못된 배치 하나가 묶음 저장 전체를 막지 않게 하기 위해서다 |
| 주기 변경 | 시각을 샘플마다 저장하므로 변환이 필요 없다. 블록 하나는 최대 3,600점 |

**조회와 집계**: 읽기 트랜잭션 하나에서 `chunk` 와 `recent` 를 함께 읽어 정리 중에도 빠지거나 겹치지 않는다. 집계 구간은 Unix 시각을 `Step` 으로 내림한 값으로 정하고, 평균은 샘플의 산술 평균이다. `Step = 0` 이면 Avg = Min = Max, Count = 1이다. 결과를 메모리에 복사하고 트랜잭션을 끝낸 뒤 응답을 쓴다.

**결측**: 저장소는 표식을 남기지 않고 `Range` 도 빈 구간을 반환하지 않는다. API가 `null` 로 채운다. 0이나 직전 값으로 채우지 않는다.

**보존 삭제** (결정 1): 끝난 시각이 `Now - Retention` 이전인 가장 오래된 블록 1시간분을 지운다. `Maintain` 한 번에 정리와 삭제 중 하나만 하고, 정리가 먼저다. 시계가 잘못되어 데이터를 대량으로 지우는 일을 막기 위해, `Writer` 는 **벽시계와 단조 시계의 경과가 1시간 연속으로 맞은 뒤에만**(주기마다 차이 1분 이하) `Retention` 을 넘긴다. 시계가 1시간 넘게 잘못되어 있으면 막지 못한다.

**파일과 잠금**

- 상위 폴더가 없으면 `0700` 으로 만들고 파일은 `0600` 으로 만든다. 기존 파일의 권한이 더 넓으면 바꾸지 않고 `warn` 을 남긴다.
- 잠금 대기는 **1초**다. 이미 실행 중이면 `ErrLocked` 를 반환하고 `storage.path: database is in use by another process` 를 출력한 뒤 코드 1로 끝낸다.
- DB는 포트보다 먼저 연다. 그래서 두 번 실행하면 포트가 달라도 잠금 에러가 난다. `-print-config` 는 DB를 열지 않는다.
- 열기 에러에는 설정 키와 원인(`permission denied` 등)만 담고 경로 값은 넣지 않는다.

### 3.7 용량 추정

4 KiB 페이지에서 값 2개가 페이지 2개를 차지하므로 샘플당 `8,192 ÷ 720 = 11.4 B` 다. 시계열당 하루 98 KB다.

| 시계열 | 하루 | 7일 | 삭제하지 않고 1년 |
| --- | ---: | ---: | ---: |
| 50 (001의 가정) | 4.9 MB | 34 MB | 1.8 GB |
| 85 (호스트 1대 상한) | 8.4 MB | 59 MB | 3.1 GB |
| 250 (4단계, 5대) | 25 MB | 172 MB | 9.0 GB |

`recent`, 브랜치 페이지, 빈 페이지는 뺀 값이다. bbolt는 16 MB를 넘으면 16 MB 여유를 두고 파일을 늘리므로 실제 파일은 더 크다. AC10에서 측정한다.

실측(2026-12-22, macOS arm64, 16 KiB 페이지, 시계열 50개): 1일 8.4 MB, 7일 **50.5 MB**(샘플당 16.7 B). 추정의 약 1.5배지만 AC10 상한 72 MB 안이다. 4 KiB 페이지인 Linux에서는 아직 측정하지 않았다.

### 3.8 조회 API

공통: `GET` 만 허용, `Content-Type: application/json`, `Cache-Control: no-store`, CORS 헤더 없음. 응답 시각은 모두 UTC다.

**`GET /api/v1/query`**

| 파라미터 | 필수 | 규칙 |
| --- | --- | --- |
| `metric` | 예 | 3.3의 이름 |
| `label` | 아니요 | 기본값은 빈 문자열. 255바이트 이하 |
| `host` | 아니요 | 기본값은 이 서버의 호스트 이름 |
| `from`, `to` | 아니요 | RFC 3339(오프셋 허용, UTC로 변환). `to` 기본값은 현재, `from` 기본값은 `to - 1시간`. `from < to`, 기간은 **최대 7일** |
| `step` | 아니요 | Go 기간 문자열(`1m`). 정수 초, 수집 주기 이상 24시간 이하 |

- **자동 step**: `주기, 10s, 30s, 1m, 2m, 5m, 10m, 15m, 30m, 1h` 중 주기 이상이면서 점이 1,100개 이하가 되는 가장 작은 값. 10초 주기면 1시간 → 10s, 24시간 → 2m(약 720점), 7일 → 10m(약 1,008점)이다.
- **최대 점 수는 2,000개**다. `step` 을 지정해 넘기면 400이다.
- 첫 점은 `from` 을 `step` 으로 내린 시각이고, `to` 전까지의 모든 구간을 반환한다. 첫 구간의 집계에는 `from` 이후의 샘플만 들어간다. 데이터가 없으면 `null` 이다.
- 모르는 파라미터와 중복 파라미터는 400이다.

```json
{
  "host": "web-1",
  "metric": "cpu.usage_percent",
  "label": "",
  "unit": "percent",
  "from": "2026-12-22T05:00:00Z",
  "to": "2026-12-22T05:00:30Z",
  "step_seconds": 10,
  "t": [1797915600, 1797915610, 1797915620],
  "avg": [12.5, null, 14.1],
  "min": [12.5, null, 14.1],
  "max": [12.5, null, 14.1]
}
```

`t` 는 구간 시작의 Unix 초이고 네 배열의 길이는 같다.

**`GET /api/v1/series`** (`host` 만 선택): 호스트, 지표, 라벨 순으로 정렬한다. 호스트가 없으면 빈 배열이다.

```json
{"series": [{"host": "web-1", "metric": "disk.used_percent", "label": "/", "unit": "percent"}]}
```

**`GET /api/v1/status`** (파라미터 없음): DB가 느려도 응답하도록 파일 크기는 마지막 저장 때 잰 값을 쓴다. 에러 원문과 DB 경로는 넣지 않는다.

```json
{
  "host": "web-1",
  "interval_seconds": 10,
  "collectors": [
    {"name": "cpu", "state": "up", "last_attempt": "2026-12-22T05:00:20Z",
     "last_success": "2026-12-22T05:00:20Z", "consecutive_failures": 0, "reason": ""},
    {"name": "disk:/backup", "state": "down", "last_attempt": "2026-12-22T04:58:00Z",
     "last_success": null, "consecutive_failures": 1, "reason": "stuck"}
  ],
  "storage": {"state": "up", "last_success": "2026-12-22T05:00:20Z", "consecutive_failures": 0,
    "reason": "", "queued_batches": 0, "dropped_batches": 0, "file_bytes": 33554432, "series": 13}
}
```

**오류**: `{"error":{"code":"invalid_parameter","parameter":"from","message":"must be an RFC 3339 time"}}`. 입력한 값은 되돌려 주지 않는다.

| 상태 | code | 경우 |
| --- | --- | --- |
| 400 | `invalid_parameter` | 형식·범위 오류, 모르는 파라미터 |
| 404 | `series_not_found` | 없는 시계열. 시계열은 있고 데이터만 없으면 200과 `null` |
| 503 | `busy` | 동시 조회 4개 초과. `Retry-After: 1` |
| 504 | `query_timeout` | 조회 5초 초과 |
| 500 | `internal` | 그 외. 원인은 로그에만 남긴다 |

없는 경로(404), 다른 메서드(405), Host 거부(421)는 `text/plain` 이다. 동시 조회 제한은 `query` 와 `series` 에만 적용한다.

**Host 헤더 검증**: 0단계 문서는 2단계로 미뤘지만 **1단계로 앞당겼다**(결정 2). DNS rebinding을 쓰면 외부 웹페이지가 같은 출처로 인정받아 응답을 읽을 수 있고, 1단계 API부터 호스트 이름, 마운트 경로, 실제 지표가 나온다.

- 모든 경로에 적용한다. 호스트 부분이 `localhost`(대소문자 무시)이거나 루프백 IP(`127.0.0.0/8`, `[::1]`)일 때만 통과시키고, 그 외와 빈 값은 421이다.
- 포트는 검사하지 않는다. SSH 터널의 로컬 포트가 다를 수 있다.

### 3.9 시작과 종료

**시작**: 설정 → DB 열기 → 포트 열기 → `Writer` → `Collector` → HTTP. 포트를 열지 못하면 DB를 닫고 끝낸다.

**종료**

1. 신호를 받으면 수집을 바로 멈춘다. HTTP는 새 연결을 받지 않고 진행 중인 요청을 `shutdown_timeout` 까지 기다린다. 두 작업은 동시에 진행한다.
2. 수집 루프가 끝난 뒤 `Writer` 의 별도 ctx를 취소한다. 남은 대기열을 최대 5초 동안 한 번 저장한다.
3. HTTP가 끝난 뒤 DB를 닫는다. 최대 5초 기다린다.
4. 모두 성공하면 `shutdown complete` 를 남기고 코드 0, 하나라도 실패하거나 시간을 넘기면 코드 1이다.

`Writer` 가 5초 안에 끝나지 않으면(fsync가 멈춘 경우) `Close` 도 막히므로 부르지 않고 코드 1로 끝낸다. 커밋된 데이터는 보존된다. HTTP 서버가 에러로 끝나도 같은 순서로 정리한다. 최악의 종료 시간은 `shutdown_timeout + 10초` 다.

### 3.10 설정 항목 추가

| 키 | 환경변수 | 기본값 | 검증 규칙 |
| --- | --- | --- | --- |
| `collector.interval` | `PULSE_COLLECT_INTERVAL` | `10s` | `5s`, `6s`, `10s`, `12s`, `15s`, `20s`, `30s`, `60s` 중 하나(60초의 약수). `1m` 처럼 같은 기간도 허용 |
| `collector.host` | `PULSE_HOST_NAME` | 빈 값 | 빈 값이면 `os.Hostname()`. 1~64자의 영문·숫자·`.`·`_`·`-` |
| `storage.path` | `PULSE_STORAGE_PATH` | `data/pulse.db` | 비어 있지 않고 NUL 문자가 없으며 `/` 로 끝나지 않을 것. 상대 경로는 실행 폴더 기준 |
| `storage.retention` | `PULSE_STORAGE_RETENTION` | `168h` | 정수 시간, `24h` 이상 `336h` 이하 |

- 우선순위, 빈 환경변수 처리, 모르는 키 거부, 에러를 모아 반환하고 값을 넣지 않는 규칙은 0단계와 같다. 기간은 `-print-config` 에 문자열로 출력한다.
- `os.Hostname()` 은 `cmd` 에서 부른다. 실패하거나 규칙에 맞지 않으면 `collector.host` 를 지정하라는 설정 에러(코드 2)를 낸다.
- **호스트 이름이 바뀌면 새 시계열이 된다.** macOS는 네트워크에 따라 이름이 바뀔 수 있어 개발 때는 지정하기를 권한다.

### 3.11 기존 코드 변경

| 파일 | 변경 |
| --- | --- |
| `internal/web/handler.go` | `Deps` 에 `Store`(`Range`, `Series` 만 있는 web 쪽 인터페이스), `Status func() StatusData`, `Host string`, `Interval time.Duration` 추가. 모두 필수. `/api/v1/*` 등록, 가장 바깥에 Host 검증 추가(보안 헤더는 421에도 붙인다) |
| `internal/web/server.go` | `shutdown complete` 로그를 `http server stopped` 로 바꾼다. DB를 닫은 뒤 `cmd` 가 `shutdown complete` 를 남긴다 |
| `cmd/pulse-server/main.go` | `serve` 의 조립과 종료를 3.9대로 바꾼다 |
| `internal/config` | `Config`, `rawConfig`, `fileConfig`, 환경변수 목록, 검증에 4개 항목 추가 |
| `pulse.example.yaml` | 새 항목 추가. `.env.example` 에는 토큰만 두므로 바꾸지 않는다. 기본값 일치 테스트(`TestExampleFileMatchesDefaults`)가 확인한다 |
| `internal/web/*_test.go` | `httptest` 의 기본 Host는 `example.com` 이라 421이 된다. 요청 도우미에서 `localhost` 로 지정한다. 종료 로그 문구와 필수 의존성 테스트도 고친다 |
| `cmd/pulse-server/main_test.go` | `run` 이 이제 DB를 만든다. 이미 임시 폴더에서 실행하므로 `port in use` 와 비밀값 테스트는 그대로 두고, 잠금 테스트를 추가한다 |
| `.golangci.yml`, `Makefile` | 바꾸지 않는다. `gosec` 의 정수 변환 지적(G115)은 범위 검사로 해결하고, 안 되면 그 줄에만 이유를 적은 `nolint` 를 단다(실제 지적 여부는 미확인) |

`make build` 는 `./cmd/pulse-server` 만 빌드하므로 주입 도구는 `bin/` 에 들어가지 않는다.

### 3.12 테스트 전략

| 대상 | 방법 |
| --- | --- |
| 수집 루프, 백오프, `stuck` | 가짜 `Source` 와 `testing/synctest` 의 가짜 시계. 실제 대기 없이 주기를 진행한다. 벽시계 점프는 `Read` 를 바꿔 넣는다. 실제 파일 I/O는 가짜 시계와 맞지 않으므로 bbolt는 이 테스트에 넣지 않는다 |
| 차이 계산, 필터, 설정, API 파라미터 | 테이블 테스트 |
| 저장소 | `t.TempDir()` 의 실제 bbolt 파일. 시각은 인자로 준다 |
| 블록 경계 | 59:50, 00:00, 00:10의 샘플을 정리 전, 정리 후, 다시 연 뒤에 조회해 결과가 같은지 비교 |
| 저장 실패 | 에러를 반환하는 가짜 `Store`. `ENOSPC` 를 감싼 에러 포함 |
| 강제 종료 | 테스트 바이너리가 자신을 자식 프로세스로 실행한다. 자식은 저장과 정리를 반복하며 커밋된 순번을 출력하고, 부모는 무작위 시점에 SIGKILL한 뒤 다시 열어 확인한다 |
| 7일 성능·크기 | 주입 도구와 `BenchmarkRange7Days` |

**주입 도구**: `go run ./internal/tools/seed -db <경로> -host <이름> -days 7 -series 50 -interval 10s [-end <RFC 3339>]`

- 파일이 이미 있으면 거부한다. 실제 DB를 덮어쓰지 않기 위해서다.
- 첫 시계열은 `cpu.usage_percent`, 나머지는 라벨이 `/seed/NN` 인 `disk.used_percent` 다. 값은 시각과 시계열 번호로 정해지는 식이라 결과를 검산할 수 있다. `-end` 의 기본값은 현재다.
- 1시간분을 트랜잭션 하나로 넣고 `Maintain` 을 끝까지 돌린다. 끝나면 샘플 수, 소요 시간, 파일 크기, 재사용 가능 공간, 샘플당 바이트를 출력한다.

## 4. 작업 분할

작업마다 반나절 이내이고, 각 작업에 해당 테스트를 포함한다.

| 작업 | 내용 | 의존 |
| --- | --- | --- |
| T1 | 설정 4개 항목, 예시 파일 | 승인 |
| T2 | 저장소 형식, `OpenBolt`, `Append`, `Series`, `Stats` | 승인 |
| T3 | `Range`: chunk·recent 병합, 집계 | T2 |
| T4 | `Maintain`: 블록 정리, 보존 삭제, 강제 종료 테스트 | T3 |
| T5 | `Writer`: 대기열, 재시도, 종료, 시계 확인 | T2 |
| T6 | 주입 도구, 벤치마크, 파일 크기 측정 | T4 |
| T7 | gopsutil `Source`, 필터, 지표 목록, 차이 계산 | 승인 |
| T8 | 수집 루프: 격리, 백오프, 상태 | T2, T7 |
| T9 | Host 검증, 조회 API 3개 | T3, T5, T8 |
| T10 | `cmd` 조립, 시작·종료 순서, 전체 연결 테스트 | T1, T4, T9 |

**T6의 파일 크기가 AC10 기준을 넘으면 T9 전에 형식을 다시 검토한다.**

## 5. 완료 기준

전제: 저장소 루트에서 실행하고 `make tools`, `make build` 를 마쳤다. 서버를 띄우는 항목은 임시 폴더의 DB(`PULSE_STORAGE_PATH`)와 `PULSE_HOST_NAME=qa` 를 쓴다. 수치는 모두 목표값이며 QA가 환경과 함께 실측값을 기록한다. 테스트 이름은 이 표대로 만들고, 출력이 `no tests to run` 이면 실패로 판정한다.

| AC | 명령·입력 | 기대 결과 |
| --- | --- | --- |
| AC1 | `make lint`, `make test`, `make generate-check` | 모두 종료 코드 0, 지적 0건, 레이스 0건 |
| AC2 | `CGO_ENABLED=0 GOOS=linux` 로 `amd64`, `arm64` 빌드 | 둘 다 종료 코드 0 |
| AC3 수집 | 서버를 35초 실행 후 `/api/v1/series`, `/api/v1/status`, `cpu.usage_percent` 와 `/` 의 `disk.used_percent` 조회 | cpu·mem·disk·net 지표가 모두 있음. `cpu`, `memory`, `disk`, `network` 가 `up`. 조회에 `null` 이 아닌 점 2개 이상, percent 값은 0~100. `/` 사용률이 같은 시점의 `df` 와 2%p 이내(Linux만. macOS는 기록만) |
| AC4 차이 계산 | `go test -race -count=1 -run 'TestRate' -v ./internal/collector` | 통과. 첫 주기, 카운터 감소, 새 인터페이스, 절전 간격, 벽시계 역행 포함. 음수와 비정상 급등 0건 |
| AC5 실패 격리 | `go test -race -count=1 -run '^TestProbe' -v ./internal/collector` | 통과(`TestProbeBlocked`, `TestProbeBackoff`). 디스크 하나가 영원히 멈춘 채 100주기를 진행해도 cpu·mem·net은 100주기 모두 저장되고, 멈춘 호출은 정확히 1개. 풀리면 다음 주기에 `up`. 백오프 간격이 3.4의 식과 일치하고 5분을 넘지 않음 |
| AC6 실제 실패 | macOS: `PATH=/nonexistent` 로 서버를 절대 경로로 실행(`netstat` 없음). Linux: `HOST_PROC=/nonexistent` | macOS는 `network` 만 `down`, 나머지는 계속 저장. Linux는 `cpu`, `memory` 등이 `down`. 두 경우 모두 `/healthz` 200, 프로세스 유지 |
| AC7 저장 실패 | `go test -race -count=1 -run 'TestWriter' -v ./internal/storage` | 통과. `ENOSPC` 중 `Enqueue` 가 막히지 않고, 대기열은 60개를 넘지 않으며, 복구 뒤 남은 배치가 빠짐·중복 없이 저장됨 |
| AC8 블록·시각 | `go test -race -count=1 -run '^TestTimeline' -v ./internal/storage` | 통과(`TestTimelineBlock`, `TestTimelineClock`, `TestTimelineInterval`, `TestTimelineRetention`). 블록 경계, 정리 전후 결과 동일, 같은 초, 역행, 주기 변경, 늦은 배치, 보존 경계(1초 전후), 시계 점프 때 삭제 보류 |
| AC9 강제 종료 | `go test -count=1 -run TestCrashRecovery -v ./internal/storage`. 따로 실제 서버를 5초 주기로 30초 실행해 `kill -9` 후 재시작 | 테스트는 20회 반복해 매번 다시 열리고, 커밋이 확인된 배치 유실 0건, 중복 0건, `Tx.Check` 에러 0건. 서버는 2초 안에 `/healthz` 200, 종료 전 `cpu.usage_percent` 점이 그대로 조회됨 |
| AC10 24시간·7일 주입과 크기 | 주입 도구로 `-host qa -days 1 -series 50`, `-host qa -days 7 -series 50` (서로 다른 새 파일) | 샘플 수 432,000 / 3,024,000. 7일 주입 60초 이내. **7일 파일 72 MB 이하**(001의 추정 36 MB와 그 2배 상한). 3.7의 추정(34 MB, 11.4 B/샘플), 001의 추정과 실측을 비교해 기록 |
| AC11 7일 조회 | AC10의 7일 DB로 주입 직후 서버 실행(`PULSE_HOST_NAME=qa`). `curl -w '%{time_total}'` 로 `cpu.usage_percent` 7일을 50회, 24시간을 50회 조회 | 모두 200. 7일은 `step_seconds` 600, 점 1,008~1,009개. 중앙값 100 ms 이하, 최대 500 ms 이하. 임의의 완전한 구간 3개의 avg가 주입 식의 계산값과 상대 오차 1e-9 이내 |
| AC12 CPU | 빈 DB로 5분 실행 후 SIGINT. macOS `/usr/bin/time -l`, Linux `/usr/bin/time -v` 로 감싼다(`netstat` 같은 자식 프로세스 포함) | (user + sys) ÷ 실행 시간 < **1%** (CPU 코어 1개 기준) |
| AC13 메모리 | AC12의 최대 RSS. 따로 AC11을 마친 직후의 RSS | 평상시 **50 MB 이하**. 7일 DB 조회 후 **150 MB 이하**(bbolt가 mmap한 파일 페이지 포함) |
| AC14 API 오류 | 잘못된 `from`, `from ≥ to`, 7일 초과, `step=1s`, 2,000점 초과, 모르는 파라미터, 없는 지표, `POST` | 순서대로 400 여섯 번, 404 `series_not_found`, 405. 400의 본문에 입력값 없음. 결측 구간은 `null`(자동 테스트) |
| AC15 Host 검증 | `curl -H 'Host: evil.example'` 로 `/`, `/healthz`, `/api/v1/status`. `localhost:9999`, `127.0.0.1`, `[::1]:8080` 도 확인 | 앞의 셋은 421이고 지표 없음. 뒤의 셋은 200 |
| AC16 종료 | 실행 중 SIGINT, SIGTERM 각각 | 2초 안에 종료 코드 0. 로그 순서가 `shutdown started` → `shutdown complete`. 재시작하면 바로 열리고 이전 데이터가 조회됨 |
| AC17 중복 실행·권한 | 같은 DB, 다른 포트로 두 번째 서버 실행. `ls -l` 로 새 DB와 폴더 확인 | 3초 안에 종료 코드 1, `in use by another process` 출력. 첫 서버는 정상. 파일 `0600`, 폴더 `0700` |
| AC18 설정 | 새 항목 4개에 각각 잘못된 값 | 종료 코드 2, 키 이름 포함, 입력값 없음, DB 파일이 생기지 않음 |

기록만 하는 항목: 바이너리 크기, `Append` 1회의 시간(fsync 포함), `BenchmarkRange7Days` 결과.

## 6. 리스크·보안

| 리스크 | 대응 |
| --- | --- |
| 멈춘 디스크 때문에 수집이 멈추거나 스레드가 쌓임 | 항목당 호출 1개, 전체 21개 상한(3.4). 네트워크 파일시스템은 수집하지 않음 |
| 외부 웹페이지가 로컬 API를 읽음 | Host 검증, CORS 헤더 없음, 루프백 바인딩 |
| 조회가 자원을 독점함 | 7일, 2,000점, 동시 4개, 5초 상한 |
| 저장 장치 부담 | 주기마다 커밋 1회, fdatasync 2회. 저속 장치의 지연은 미확인이며 `Append` 시간을 기록해 판단한다 |
| Linux의 ext4 fast commit 버그로 DB 손상 | bbolt README가 경고한다. 수정된 커널은 5.10.94 이상, 5.15.27 이상, 5.17 이상이다. 6단계 README에 적는다 |
| SIGKILL 테스트는 전원 차단을 재현하지 못함 | 페이지 캐시가 남기 때문이다. 전원 차단은 bbolt의 fsync 순서에 의존하고, 직접 검증하지 않았다고 기록한다 |
| 잘린(손상된) DB 파일을 열면 프로세스가 메모리 접근 오류로 끝날 수 있음 | bbolt가 파일을 mmap하기 때문이며 `recover` 로 막을 수 없다. 백업에서 복원하거나 파일을 옮기고 새로 시작한다. 6단계 README에 적는다 |
| 파일이 줄어들지 않음 | 지운 공간은 재사용된다. 보존 삭제로 크기가 일정해지게 한다 |
| 마운트 경로와 호스트 이름이 노출됨 | 로컬 전용으로만 제공하고 정상 로그에는 지표 값을 남기지 않는다 |

**미확인**

- 멈춘 NFS·블록 장치에서의 실제 동작. 자동 테스트는 가짜 수집원으로만 재현한다.
- 멈춘 `statfs` 가 있을 때 프로세스가 바로 끝나는지. nfs(5)에서 SIGKILL 관련 설명을 찾지 못했다.
- guest 시간이 user에 포함된다는 man page·커널 문서의 명시적 문구. gopsutil의 계산 방식을 근거로 삼았다.
- 실제 파일 크기, 조회 시간, CPU·메모리 사용량. AC10~AC13에서 측정한다.
- 페이지가 16 KiB·64 KiB인 arm64 Linux에서의 파일 크기. macOS arm64(16 KiB)의 측정값을 참고로 쓴다.

## 7. 결정 사항 (2026-12-22 사용자 확정)

| # | 질문 | 결정 | 근거 |
| --- | --- | --- | --- |
| 1 | 보존 정리를 1단계로 앞당길지 | **단순 삭제만 앞당긴다**(기본 7일). 다운샘플링은 5단계에 둔다 | 용량만 보면 급하지 않다(50개 시계열로 1년 1.8 GB). 그러나 상한이 없고, bbolt 파일은 나중에 지워도 줄지 않으며, 보존 기간이 지난 데이터를 자동 삭제한다는 `CLAUDE.md` 규칙이 있다. 키가 시각순이라 추가 코드도 작다. 미루면 `storage.retention` 과 관련 테스트를 빼고 `Retention: 0` 으로 둔다. **7일이 지난 원본은 복구할 수 없다** |
| 2 | Host 헤더 검증을 1단계로 앞당길지 | **앞당긴다** | 1단계 API부터 실제 지표가 나온다. 미들웨어 하나이고, 6단계에서 외부 공개를 할 때 허용 목록을 설정으로 넓히면 된다 |
| 3 | ctx로 끝낼 수 없는 `statfs` 고루틴을 `CLAUDE.md` 규칙의 예외로 둘지 | **예외로 인정한다.** `probe.go` 한 곳, 전체 21개 상한, 저장소 접근 금지를 조건으로 한다. 승인하면 `CLAUDE.md` 에 예외를 적는다 | 시스템 호출은 Go에서 취소할 수 없다. 자식 프로세스로 분리하면 강제로 끝낼 수 있지만 주기마다 프로세스를 만들어야 하고 더 복잡하다 |
| 4 | 네트워크 파일시스템(NFS·CIFS) 용량도 수집할지 | **1단계에서는 제외** | 멈춤의 주된 원인이고 원격 서버의 용량은 그 서버에서 재는 편이 맞다. 필요하면 나중에 설정으로 연다 |

## 8. 근거 링크 (모두 2026-12-22 확인)

- gopsutil v4.26.11: [버전 목록](https://pkg.go.dev/github.com/shirou/gopsutil/v4?tab=versions), [릴리스](https://github.com/shirou/gopsutil/releases), [LICENSE](https://raw.githubusercontent.com/shirou/gopsutil/v4.26.11/LICENSE), [README](https://raw.githubusercontent.com/shirou/gopsutil/v4.26.11/README.md), [go.mod](https://raw.githubusercontent.com/shirou/gopsutil/v4.26.11/go.mod)
- gopsutil 소스: [disk_unix.go](https://raw.githubusercontent.com/shirou/gopsutil/v4.26.11/disk/disk_unix.go), [disk_linux.go](https://raw.githubusercontent.com/shirou/gopsutil/v4.26.11/disk/disk_linux.go), [disk_darwin.go](https://raw.githubusercontent.com/shirou/gopsutil/v4.26.11/disk/disk_darwin.go), [cpu.go](https://raw.githubusercontent.com/shirou/gopsutil/v4.26.11/cpu/cpu.go), [cpu_linux.go](https://raw.githubusercontent.com/shirou/gopsutil/v4.26.11/cpu/cpu_linux.go), [cpu_darwin.go](https://raw.githubusercontent.com/shirou/gopsutil/v4.26.11/cpu/cpu_darwin.go), [mem_linux.go](https://raw.githubusercontent.com/shirou/gopsutil/v4.26.11/mem/mem_linux.go), [mem_darwin.go](https://raw.githubusercontent.com/shirou/gopsutil/v4.26.11/mem/mem_darwin.go), [net_linux.go](https://raw.githubusercontent.com/shirou/gopsutil/v4.26.11/net/net_linux.go), [net_darwin.go](https://raw.githubusercontent.com/shirou/gopsutil/v4.26.11/net/net_darwin.go), [common.go](https://raw.githubusercontent.com/shirou/gopsutil/v4.26.11/internal/common/common.go)
- bbolt v1.5.1: [릴리스](https://github.com/etcd-io/bbolt/releases), [패키지 문서](https://pkg.go.dev/go.etcd.io/bbolt), [README](https://raw.githubusercontent.com/etcd-io/bbolt/v1.5.1/README.md), [db.go](https://raw.githubusercontent.com/etcd-io/bbolt/v1.5.1/db.go), [tx.go](https://raw.githubusercontent.com/etcd-io/bbolt/v1.5.1/tx.go), [node.go](https://raw.githubusercontent.com/etcd-io/bbolt/v1.5.1/node.go), [types.go](https://raw.githubusercontent.com/etcd-io/bbolt/v1.5.1/internal/common/types.go), [page.go](https://raw.githubusercontent.com/etcd-io/bbolt/v1.5.1/internal/common/page.go), [go.mod](https://raw.githubusercontent.com/etcd-io/bbolt/v1.5.1/go.mod)
- Linux: [nfs(5)](https://man7.org/linux/man-pages/man5/nfs.5.html), [커널 /proc 문서](https://docs.kernel.org/filesystems/proc.html), [proc_stat(5)](https://man7.org/linux/man-pages/man5/proc_stat.5.html)
- 멈춘 마운트 처리 사례: [node_exporter filesystem_linux.go](https://raw.githubusercontent.com/prometheus/node_exporter/master/collector/filesystem_linux.go)
- Host 검증: [NCC Group, Preventing DNS Rebinding Attacks](https://github.com/nccgroup/singularity/wiki/Preventing-DNS-Rebinding-Attacks)
- 가짜 시계: [testing/synctest](https://pkg.go.dev/testing/synctest)
