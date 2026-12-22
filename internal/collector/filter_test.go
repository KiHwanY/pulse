package collector

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestSelectMounts(t *testing.T) {
	many := []Mount{}
	for i := range 20 {
		many = append(many, Mount{fmt.Sprintf("/dev/sd%d", i), fmt.Sprintf("/mnt/%02d", i), "ext4"})
	}
	many = append(many, Mount{"/dev/root", "/", "ext4"})

	tests := []struct {
		name, goos string
		mounts     []Mount
		want       []string
		truncated  bool
	}{
		{"linux", "linux", []Mount{
			{"/dev/sda1", "/", "ext4"}, {"/dev/loop0", "/snap/x", "squashfs"}, {"/dev/sr0", "/cd", "iso9660"},
			{"/dev/sdb1", "/data", "xfs"}, {"/dev/sdc1", "/" + strings.Repeat("a", 255), "ext4"},
			{"/dev/sdd1", "/mnt/\xff\xfe", "ext4"},
		}, []string{"/", "/data"}, false},
		{"same device keeps shortest path", "linux", []Mount{
			{"/dev/sda1", "/var/lib", "btrfs"}, {"/dev/sda1", "/home", "btrfs"}, {"/dev/sda1", "/data", "btrfs"},
		}, []string{"/data"}, false},
		{"darwin", "darwin", []Mount{
			{"d1", "/", "apfs"}, {"d2", "/System/Volumes/Data", "apfs"}, {"d3", "/System/Volumes/VM", "apfs"},
			{"d4", "/Volumes/USB", "hfs"}, {"d5", "/Volumes/NAS", "smbfs"}, {"d6", "/dev", "devfs"},
		}, []string{"/", "/System/Volumes/Data", "/Volumes/USB"}, false},
		{"limit keeps root", "linux", many, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, truncated := selectMounts(tt.goos, tt.mounts)
			paths := []string{}
			for _, m := range got {
				paths = append(paths, m.Path)
			}
			if tt.truncated {
				if !truncated || len(paths) != maxMounts || paths[0] != "/" {
					t.Errorf("got %v, truncated=%v", paths, truncated)
				}
				return
			}
			if truncated || !slices.Equal(paths, tt.want) {
				t.Errorf("got %v, %v; want %v", paths, truncated, tt.want)
			}
		})
	}
}

func TestSelectInterfaces(t *testing.T) {
	for goos, names := range map[string][]string{
		"linux":  {"wlan0", "eth0", "\xff", "lo", "veth1", "docker0", "br-1a", "virbr0", "cni0", "flannel.1", "cali1"},
		"darwin": {"wlan0", "eth0", "lo0", "gif0", "stf0", "awdl0", "llw0", "anpi0", "ap1", "utun3", "bridge0"},
	} {
		counters := []NetCounter{}
		for _, name := range names {
			counters = append(counters, NetCounter{Name: name})
		}
		got, truncated := selectInterfaces(goos, counters)
		if truncated || len(got) != 2 || got[0].Name != "eth0" || got[1].Name != "wlan0" {
			t.Errorf("%s: got %v, %v", goos, got, truncated)
		}
	}
	many := make([]NetCounter, 20)
	for i := range many {
		many[i].Name = fmt.Sprintf("eth%02d", i)
	}
	if got, truncated := selectInterfaces("linux", many); !truncated || len(got) != maxInterfaces {
		t.Errorf("limit: %d, %v", len(got), truncated)
	}
}

func TestEveryMetricHasUnit(t *testing.T) {
	for _, m := range []string{
		MetricCPUUsage, MetricMemUsed, MetricMemTotal, MetricMemPercent, MetricSwapPercent,
		MetricDiskUsed, MetricDiskTotal, MetricDiskPercent, MetricNetReceive, MetricNetTransmit,
	} {
		if unit, ok := Unit(m); !ok || unit == "" {
			t.Errorf("%s has no unit", m)
		}
	}
	if _, ok := Unit("unknown"); ok {
		t.Error("unknown metric has a unit")
	}
}
