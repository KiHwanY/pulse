package collector

import (
	"context"
	"errors"
	"fmt"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/mem"
	"github.com/shirou/gopsutil/v4/net"
)

// CPUTimes는 부팅 후 누적된 CPU 시간(초)이다.
type CPUTimes struct {
	Total float64
	Idle  float64 // iowait 포함
}

// Memory는 메모리 사용량이다. Used의 정의는 운영체제마다 다르다.
type Memory struct {
	Used, Total uint64
	Percent     float64
}

// Swap은 스왑 사용량이다. 스왑이 없으면 Total이 0이다.
type Swap struct {
	Total   uint64
	Percent float64
}

// Mount는 마운트된 파일시스템이다.
type Mount struct{ Device, Path, FSType string }

// DiskUsage는 파일시스템 사용량이다. Percent는 df와 같은 관점이다.
type DiskUsage struct {
	Used, Total uint64
	Percent     float64
}

// NetCounter는 인터페이스의 누적 송수신 바이트다.
type NetCounter struct {
	Name               string
	Received, Transmit uint64
}

// Source는 운영체제에서 지표의 원본을 읽는다. ctx가 취소돼도 바로 돌아오지
// 않을 수 있다.
type Source interface {
	CPUTimes(ctx context.Context) (CPUTimes, error)
	Memory(ctx context.Context) (Memory, error)
	Swap(ctx context.Context) (Swap, error)
	Mounts(ctx context.Context) ([]Mount, error)
	DiskUsage(ctx context.Context, path string) (DiskUsage, error)
	NetCounters(ctx context.Context) ([]NetCounter, error)
}

// SystemSource는 gopsutil로 이 컴퓨터의 지표를 읽는다.
type SystemSource struct{}

var _ Source = SystemSource{}

// CPUTimes는 Source를 구현한다.
func (SystemSource) CPUTimes(ctx context.Context) (CPUTimes, error) {
	times, err := cpu.TimesWithContext(ctx, false)
	if err != nil {
		return CPUTimes{}, fmt.Errorf("read cpu times: %w", err)
	}
	// Linux에서는 /proc/stat을 읽지 못해도 에러 없이 빈 목록이 온다.
	if len(times) == 0 {
		return CPUTimes{}, errors.New("read cpu times: no data")
	}
	t := times[0]
	idle := t.Idle + t.Iowait
	// guest 시간은 user에 이미 들어 있어 더하지 않는다.
	return CPUTimes{Total: t.User + t.Nice + t.System + idle + t.Irq + t.Softirq + t.Steal, Idle: idle}, nil
}

// Memory는 Source를 구현한다.
func (SystemSource) Memory(ctx context.Context) (Memory, error) {
	m, err := mem.VirtualMemoryWithContext(ctx)
	if err != nil {
		return Memory{}, fmt.Errorf("read memory: %w", err)
	}
	if m.Total == 0 {
		return Memory{}, errors.New("read memory: no data")
	}
	return Memory{Used: m.Used, Total: m.Total, Percent: m.UsedPercent}, nil
}

// Swap은 Source를 구현한다.
func (SystemSource) Swap(ctx context.Context) (Swap, error) {
	s, err := mem.SwapMemoryWithContext(ctx)
	if err != nil {
		return Swap{}, fmt.Errorf("read swap: %w", err)
	}
	return Swap{Total: s.Total, Percent: s.UsedPercent}, nil
}

// Mounts는 Source를 구현한다.
func (SystemSource) Mounts(ctx context.Context) ([]Mount, error) {
	partitions, err := disk.PartitionsWithContext(ctx, false)
	if err != nil {
		return nil, fmt.Errorf("list mounts: %w", err)
	}
	mounts := make([]Mount, 0, len(partitions))
	for _, p := range partitions {
		mounts = append(mounts, Mount{Device: p.Device, Path: p.Mountpoint, FSType: p.Fstype})
	}
	return mounts, nil
}

// DiskUsage는 Source를 구현한다. statfs는 취소할 수 없어 ctx를 무시한다.
func (SystemSource) DiskUsage(ctx context.Context, path string) (DiskUsage, error) {
	u, err := disk.UsageWithContext(ctx, path)
	if err != nil {
		return DiskUsage{}, fmt.Errorf("read disk usage: %w", err)
	}
	return DiskUsage{Used: u.Used, Total: u.Total, Percent: u.UsedPercent}, nil
}

// NetCounters는 Source를 구현한다. 일부만 읽힌 결과는 버린다.
func (SystemSource) NetCounters(ctx context.Context) ([]NetCounter, error) {
	stats, err := net.IOCountersWithContext(ctx, true)
	if err != nil {
		return nil, fmt.Errorf("read network counters: %w", err)
	}
	counters := make([]NetCounter, 0, len(stats))
	for _, s := range stats {
		counters = append(counters, NetCounter{Name: s.Name, Received: s.BytesRecv, Transmit: s.BytesSent})
	}
	return counters, nil
}
