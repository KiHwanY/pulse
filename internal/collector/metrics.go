package collector

import (
	"strconv"

	"github.com/KiHwanY/pulse/internal/metric"
)

// ProbeDocker는 컨테이너 수집의 상태 이름이다. 켰을 때만 상태 목록에 있다.
const ProbeDocker = "docker"

// 수집하는 지표 이름이다.
const (
	MetricCPUUsage    = "cpu.usage_percent"
	MetricMemUsed     = "mem.used_bytes"
	MetricMemTotal    = "mem.total_bytes"
	MetricMemPercent  = "mem.used_percent"
	MetricSwapPercent = "swap.used_percent"
	MetricDiskUsed    = "disk.used_bytes"
	MetricDiskTotal   = "disk.total_bytes"
	MetricDiskPercent = "disk.used_percent"
	MetricNetReceive  = "net.rx_bytes_per_second"
	MetricNetTransmit = "net.tx_bytes_per_second"

	// 컨테이너 지표다. 라벨은 컨테이너 이름이고, CPU는 호스트 전체가 100 %다.
	MetricContainerCPU         = "container.cpu_percent"
	MetricContainerMemUsed     = "container.mem_used_bytes"
	MetricContainerMemPercent  = "container.mem_percent"
	MetricContainerNetReceive  = "container.net_rx_bytes_per_second"
	MetricContainerNetTransmit = "container.net_tx_bytes_per_second"
)

// Unit은 지표의 단위를 반환한다. 모르는 지표면 false다.
func Unit(name string) (string, bool) {
	switch name {
	case MetricCPUUsage, MetricMemPercent, MetricSwapPercent, MetricDiskPercent, MetricContainerCPU, MetricContainerMemPercent:
		return "percent", true
	case MetricMemUsed, MetricMemTotal, MetricDiskUsed, MetricDiskTotal, MetricContainerMemUsed:
		return "bytes", true
	case MetricNetReceive, MetricNetTransmit, MetricContainerNetReceive, MetricContainerNetTransmit:
		return "bytes_per_second", true
	default:
		return "", false
	}
}

// HasLabel은 마운트, 인터페이스, 컨테이너처럼 라벨로 나뉘는 지표인지 알려준다.
func HasLabel(name string) bool {
	switch name {
	case MetricDiskUsed, MetricDiskTotal, MetricDiskPercent, MetricNetReceive, MetricNetTransmit:
		return true
	default:
		return metric.IsContainer(name)
	}
}

// FormatValue는 값을 지표의 단위로 표시한다.
func FormatValue(name string, v float64) string {
	switch unit, _ := Unit(name); unit {
	case "percent":
		return FormatPercent(v)
	case "bytes_per_second":
		return FormatBytes(v) + "/s"
	default:
		return FormatBytes(v)
	}
}

// FormatPercent는 소수 첫째 자리까지 표시한다.
func FormatPercent(v float64) string { return strconv.FormatFloat(v, 'f', 1, 64) + " %" }

// FormatBytes는 1,024 단위로 표시한다.
func FormatBytes(v float64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	i := 0
	for v >= 1023.95 && i < len(units)-1 { // 반올림해서 1024.0이 되지 않게 한다
		v /= 1024
		i++
	}
	if i == 0 {
		return strconv.FormatFloat(v, 'f', 0, 64) + " B"
	}
	return strconv.FormatFloat(v, 'f', 1, 64) + " " + units[i]
}
