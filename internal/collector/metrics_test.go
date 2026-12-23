package collector

import "testing"

func TestFormatBytes(t *testing.T) {
	for v, want := range map[float64]string{
		0: "0 B", 1023: "1023 B", 1023.96: "1.0 KiB", 1024: "1.0 KiB", 1536: "1.5 KiB",
		1024*1024 - 1: "1.0 MiB", 1 << 30: "1.0 GiB", 1 << 40: "1.0 TiB", 5000 << 40: "4.9 PiB",
	} {
		if got := FormatBytes(v); got != want {
			t.Errorf("FormatBytes(%v) = %q, want %q", v, got, want)
		}
	}
}

func TestFormatValue(t *testing.T) {
	for metric, want := range map[string]string{
		MetricCPUUsage: "50.0 %", MetricDiskUsed: "50 B", MetricNetReceive: "50 B/s",
	} {
		if got := FormatValue(metric, 50); got != want {
			t.Errorf("%s: %q, want %q", metric, got, want)
		}
	}
}
