package transcript

import (
	"os"
	"strings"
)

// readTranscriptSource 读本包源码，供源码守卫使用。
//
// 注意：源码守卫对 `go test -overlay` 免疫（`os.ReadFile` 不认 overlay），
// 所以验证判别力必须**真改文件**再还原。
func readTranscriptSource() (string, error) {
	b, err := os.ReadFile("transcript.go")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func indexOf(s, sub string) int { return strings.Index(s, sub) }

func contains(s, sub string) bool { return strings.Contains(s, sub) }
