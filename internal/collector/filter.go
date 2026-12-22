package collector

import (
	"cmp"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	maxMounts      = 16
	maxInterfaces  = 16
	maxLabelLength = 255
)

// selectMounts는 수집할 마운트를 경로순으로 고른다. 같은 장치는 경로가 가장
// 짧은 것 하나만 남긴다. 경로순이라 "/"는 항상 남는다. truncated는 상한을
// 넘어 잘랐다는 뜻이다.
func selectMounts(goos string, mounts []Mount) (selected []Mount, truncated bool) {
	byDevice := map[string]Mount{}
	for _, m := range mounts {
		if !keepMount(goos, m) {
			continue
		}
		current, seen := byDevice[m.Device]
		if !seen || cmp.Or(cmp.Compare(len(m.Path), len(current.Path)), cmp.Compare(m.Path, current.Path)) < 0 {
			byDevice[m.Device] = m
		}
	}
	for _, m := range byDevice {
		selected = append(selected, m)
	}
	slices.SortFunc(selected, func(a, b Mount) int { return cmp.Compare(a.Path, b.Path) })
	if len(selected) > maxMounts {
		return selected[:maxMounts], true
	}
	return selected, false
}

// validLabel은 저장할 수 있는 이름인지 확인한다. UTF-8이 아닌 이름은 JSON으로
// 저장하면 바뀌므로 수집하지 않는다.
func validLabel(name string) bool {
	return name != "" && len(name) <= maxLabelLength && utf8.ValidString(name)
}

func keepMount(goos string, m Mount) bool {
	if !validLabel(m.Path) {
		return false
	}
	if goos == "darwin" {
		if m.FSType != "apfs" && m.FSType != "hfs" {
			return false
		}
		return m.Path == "/" || m.Path == "/System/Volumes/Data" || strings.HasPrefix(m.Path, "/Volumes/")
	}
	// 네트워크·가상 파일시스템은 Source가 이미 걸렀다. 읽기 전용 이미지만 뺀다.
	switch m.FSType {
	case "squashfs", "iso9660", "erofs":
		return false
	default:
		return true
	}
}

// selectInterfaces는 수집할 인터페이스를 이름순으로 고른다.
func selectInterfaces(goos string, counters []NetCounter) (selected []NetCounter, truncated bool) {
	for _, c := range counters {
		if keepInterface(goos, c.Name) {
			selected = append(selected, c)
		}
	}
	slices.SortFunc(selected, func(a, b NetCounter) int { return cmp.Compare(a.Name, b.Name) })
	if len(selected) > maxInterfaces {
		return selected[:maxInterfaces], true
	}
	return selected, false
}

func keepInterface(goos, name string) bool {
	if !validLabel(name) {
		return false
	}
	prefixes := []string{"veth", "docker", "br-", "virbr", "cni", "flannel", "cali"}
	if goos == "darwin" {
		prefixes = []string{"lo", "gif", "stf", "awdl", "llw", "anpi", "ap", "utun", "bridge"}
	} else if name == "lo" {
		return false
	}
	return !slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(name, p) })
}
