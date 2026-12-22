// Package assets는 바이너리에 포함할 정적 파일을 제공한다.
package assets

import (
	"embed"
	"fmt"
	"io/fs"
)

//go:embed static/*.js static/*.css static/*.svg static/*.txt
var files embed.FS

// Static은 static 폴더를 루트로 하는 파일 시스템을 반환한다.
func Static() (fs.FS, error) {
	static, err := fs.Sub(files, "static")
	if err != nil {
		return nil, fmt.Errorf("open embedded static files: %w", err)
	}
	return static, nil
}
