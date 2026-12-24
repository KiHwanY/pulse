package setting

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

// Version은 go build가 git 태그나 커밋으로 적은 버전이다. 커밋하지 않은 변경이
// 있으면 +dirty가 붙는다.
func Version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	return info.Main.Version
}

// VersionLine은 -version이 출력하는 한 줄이다.
func VersionLine(program string) string {
	return fmt.Sprintf("%s %s %s/%s %s", program, Version(), runtime.GOOS, runtime.GOARCH, runtime.Version())
}
