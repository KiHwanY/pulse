// Package storage는 시계열 저장소 인터페이스와 bbolt 구현을 담는다.
package storage

import (
	"context"
	"errors"
	"time"

	"github.com/KiHwanY/pulse/internal/metric"
)

var (
	// ErrSeriesNotFound는 저장된 적 없는 시계열을 조회했을 때 반환한다.
	ErrSeriesNotFound = errors.New("series not found")
	// ErrLocked는 다른 프로세스가 데이터베이스를 쓰고 있을 때 반환한다.
	ErrLocked = errors.New("database is in use by another process")
	// ErrUnsupportedFormat은 이 버전이 모르는 형식의 파일일 때 반환한다.
	ErrUnsupportedFormat = errors.New("unsupported database format")
	// ErrInvalidBatch는 저장할 수 없는 시각이나 이름이 담긴 배치에 반환한다.
	ErrInvalidBatch = errors.New("invalid batch")

	errCorrupt = errors.New("corrupt database value")
)

// SeriesKey는 시계열 하나를 가리킨다.
type SeriesKey struct{ Host, Metric, Label string }

// 배치 타입은 에이전트와 함께 쓰므로 metric에 있다.
type (
	Sample = metric.Sample
	Batch  = metric.Batch
	State  = metric.State
)

// 상태도 metric의 것을 그대로 쓴다.
const (
	StateUnknown = metric.StateUnknown
	StateUp      = metric.StateUp
	StateDown    = metric.StateDown
)

// AppendResult는 저장 결과다.
type AppendResult struct {
	Dropped map[string]int // 호스트별로, 시계열 상한을 넘거나 NaN·무한대라서 버린 샘플 수
}

// Query는 시계열 하나의 [From, To) 구간 조회다.
type Query struct {
	Key      SeriesKey
	From, To time.Time
	// 0이면 원본, 아니면 1초 이상의 정수 초다. 1시간 이상이면 1시간의 배수여야
	// 하고, From과 To를 바깥쪽 정시로 넓히며 원본이 지워진 시간은 요약을 읽는다.
	Step time.Duration
}

// Point는 집계 구간 하나다.
type Point struct {
	At            time.Time // 구간 시작, UTC
	Avg, Min, Max float64
	Count         int
}

// MaintainRequest는 정리 작업의 기준이다.
type MaintainRequest struct {
	Now             time.Time
	Retention       time.Duration // 원본. 0이면 삭제하지 않는다
	RollupRetention time.Duration // 요약과 쓰지 않는 이름. 0이면 삭제하지 않는다
}

// Stats는 저장소의 크기 정보다.
type Stats struct {
	FileBytes int64
	FreeBytes int64 // 파일 안의 재사용 가능 공간
	Series    int
}

// Store는 시계열 저장소다. 모든 메서드는 동시에 불러도 된다.
type Store interface {
	// Append는 배치 전부를 트랜잭션 하나로 저장한다. 같은 호스트의 같은 초는
	// 나중 배치가 덮어쓴다.
	Append(ctx context.Context, batches []Batch) (AppendResult, error)
	// Range는 데이터가 있는 구간만 시각순으로 반환한다. 없는 시계열이면
	// ErrSeriesNotFound를 반환한다.
	Range(ctx context.Context, q Query) ([]Point, error)
	// Series는 호스트의 시계열을 이름순으로 반환한다. host가 비어 있으면 전부다.
	Series(ctx context.Context, host string) ([]SeriesKey, error)
	// Maintain은 블록 정리, 요약, 삭제 중 하나만 하고, 남은 일이 있으면 true를
	// 반환한다.
	Maintain(ctx context.Context, r MaintainRequest) (more bool, err error)
	Stats(ctx context.Context) (Stats, error)
	// PutAlertState는 알림 상태를 통째로 바꾼다. 내용은 해석하지 않는다.
	PutAlertState(ctx context.Context, state []byte) error
	Close() error
}
