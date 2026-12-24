package storage

import (
	"encoding/binary"
	"fmt"
	"math"
	"slices"
)

// 파일 형식 버전 1. 정수는 모두 빅엔디언, 시각은 Unix 초다.
//
//	meta    format_version               → uint32
//	host    호스트 ID                    → 이름
//	series  시계열 ID                    → JSON seriesRecord
//	recent  시각 8B + 호스트 ID 4B       → (시계열 ID 4B + float64 8B) × N
//	chunk   블록 시작 8B + 시계열 ID 4B  → (블록 안의 초 2B + float64 8B) × N
//	rollup  블록 시작 8B + 호스트 ID 4B  → (시계열 ID 4B + 개수 2B + 합·최소·최대 8B씩) × N
//	alert   state                        → JSON. 처음 쓸 때 만들며 없어도 된다
//
// rollup과 series의 last_day는 나중에 더해졌다. 없는 파일도 열 때 채우므로
// 버전은 그대로이고, 이전 버전의 프로그램도 이 파일을 열 수 있다.
const (
	formatVersion = 1
	blockSeconds  = 3600
	daySeconds    = 86400

	bucketMeta   = "meta"
	bucketHost   = "host"
	bucketSeries = "series"
	bucketRecent = "recent"
	bucketChunk  = "chunk"
	bucketRollup = "rollup"
	bucketAlert  = "alert"
	keyVersion   = "format_version"
	keyState     = "state"

	recentEntrySize = 12
	chunkEntrySize  = 10
	rollupEntrySize = 30
)

type seriesRecord struct {
	HostID uint32 `json:"host_id"`
	Metric string `json:"metric"`
	Label  string `json:"label"`
	// 마지막으로 값이 온 날(1970년부터 센 UTC 날짜). 오래 쓰지 않은 이름을 지울
	// 때 쓴다. 0은 이전 버전이 만든 기록이다.
	LastDay int64 `json:"last_day,omitempty"`
}

// entry는 recent 값 안의 샘플 하나다.
type entry struct {
	series uint32
	value  float64
}

// rawPoint는 시계열 하나의 원본 점이다.
type rawPoint struct {
	sec   int64
	value float64
}

func idBytes(id uint32) []byte { return binary.BigEndian.AppendUint32(nil, id) }

func parseID(b []byte) (uint32, error) {
	if len(b) != 4 {
		return 0, fmt.Errorf("%w: id length %d", errCorrupt, len(b))
	}
	return binary.BigEndian.Uint32(b), nil
}

// timeKey는 recent와 chunk가 함께 쓰는 "시각 + ID" 키를 만든다. 시각순으로
// 정렬된다. 1970년 이전은 저장될 수 없으므로 0으로 내린다.
func timeKey(sec int64, id uint32) []byte {
	key := binary.BigEndian.AppendUint64(make([]byte, 0, 12), uint64(max(sec, 0)))
	return binary.BigEndian.AppendUint32(key, id)
}

func parseTimeKey(key []byte) (sec int64, id uint32, err error) {
	if len(key) != 12 {
		return 0, 0, fmt.Errorf("%w: key length %d", errCorrupt, len(key))
	}
	raw := binary.BigEndian.Uint64(key)
	if raw > math.MaxInt64 {
		return 0, 0, fmt.Errorf("%w: time out of range", errCorrupt)
	}
	return int64(raw), binary.BigEndian.Uint32(key[8:]), nil
}

func encodeRecent(entries []entry) []byte {
	out := make([]byte, 0, len(entries)*recentEntrySize)
	for _, e := range entries {
		out = binary.BigEndian.AppendUint32(out, e.series)
		out = binary.BigEndian.AppendUint64(out, math.Float64bits(e.value))
	}
	return out
}

func decodeRecent(value []byte) ([]entry, error) {
	if len(value)%recentEntrySize != 0 {
		return nil, fmt.Errorf("%w: recent length %d", errCorrupt, len(value))
	}
	out := make([]entry, 0, len(value)/recentEntrySize)
	for b := range slices.Chunk(value, recentEntrySize) {
		out = append(out, entry{binary.BigEndian.Uint32(b), math.Float64frombits(binary.BigEndian.Uint64(b[4:]))})
	}
	return out, nil
}

// encodeChunk의 points는 모두 block 안에 있어야 한다.
func encodeChunk(block int64, points []rawPoint) ([]byte, error) {
	out := make([]byte, 0, len(points)*chunkEntrySize)
	for _, p := range points {
		offset := p.sec - block
		if offset < 0 || offset >= blockSeconds {
			return nil, fmt.Errorf("point at %d is outside block %d", p.sec, block)
		}
		out = binary.BigEndian.AppendUint16(out, uint16(offset))
		out = binary.BigEndian.AppendUint64(out, math.Float64bits(p.value))
	}
	return out, nil
}

func decodeChunk(block int64, value []byte) ([]rawPoint, error) {
	if len(value)%chunkEntrySize != 0 {
		return nil, fmt.Errorf("%w: chunk length %d", errCorrupt, len(value))
	}
	out := make([]rawPoint, 0, len(value)/chunkEntrySize)
	for b := range slices.Chunk(value, chunkEntrySize) {
		out = append(out, rawPoint{
			sec:   block + int64(binary.BigEndian.Uint16(b)),
			value: math.Float64frombits(binary.BigEndian.Uint64(b[2:])),
		})
	}
	return out, nil
}

// mergePoints는 시각순으로 정렬된 두 목록을 합친다. 같은 초는 newer가 이긴다.
func mergePoints(older, newer []rawPoint) []rawPoint {
	if len(older) == 0 {
		return newer
	}
	if len(newer) == 0 {
		return older
	}
	out := make([]rawPoint, 0, len(older)+len(newer))
	for len(older) > 0 && len(newer) > 0 {
		switch {
		case older[0].sec < newer[0].sec:
			out = append(out, older[0])
			older = older[1:]
		case older[0].sec > newer[0].sec:
			out = append(out, newer[0])
			newer = newer[1:]
		default:
			out = append(out, newer[0])
			older, newer = older[1:], newer[1:]
		}
	}
	return append(append(out, older...), newer...)
}

// floorTo는 음수에서도 아래로 내린다.
func floorTo(sec, step int64) int64 {
	r := sec % step
	if r < 0 {
		r += step
	}
	return sec - r
}
