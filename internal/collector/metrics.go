package collector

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
)

// Unit은 지표의 단위를 반환한다. 모르는 지표면 false다.
func Unit(metric string) (string, bool) {
	switch metric {
	case MetricCPUUsage, MetricMemPercent, MetricSwapPercent, MetricDiskPercent:
		return "percent", true
	case MetricMemUsed, MetricMemTotal, MetricDiskUsed, MetricDiskTotal:
		return "bytes", true
	case MetricNetReceive, MetricNetTransmit:
		return "bytes_per_second", true
	default:
		return "", false
	}
}
