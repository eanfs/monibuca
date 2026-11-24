package plugin_mp4

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// mergeRunner 抽象 ffmpeg 调用，便于单测注入。
type mergeRunner interface {
	run(ctx context.Context, inputs []string, output string) error
}

// ffmpegRunner 用 ffmpeg concat demuxer 把多段 mp4 以 stream copy 方式合并成单文件。
// 纯执行层：不负责段收集、下载与上传。
type ffmpegRunner struct{ path string }

// run 把 inputs 按顺序 concat copy 到 output。
//
// list 文件写在 output 同目录下的临时文件，便于清理与排障；每个输入路径按
// concat demuxer 语法用单引号包裹，并把路径内的单引号按该语法转义。
func (r ffmpegRunner) run(ctx context.Context, inputs []string, output string) error {
	if len(inputs) < 2 {
		return fmt.Errorf("ffmpeg concat: 至少需要 2 段输入，实得 %d 段", len(inputs))
	}

	dir := filepath.Dir(output)
	if dir == "" {
		dir = "."
	}
	listFile, err := os.CreateTemp(dir, ".concat-*.txt")
	if err != nil {
		return fmt.Errorf("ffmpeg concat: 创建 list 文件失败: %w", err)
	}
	listPath := listFile.Name()
	defer os.Remove(listPath)

	var list strings.Builder
	for _, input := range inputs {
		abs, err := filepath.Abs(input)
		if err != nil {
			listFile.Close()
			return fmt.Errorf("ffmpeg concat: 解析输入路径 %q 失败: %w", input, err)
		}
		list.WriteString("file '")
		list.WriteString(strings.ReplaceAll(abs, "'", `'\''`))
		list.WriteString("'\n")
	}
	if _, err := listFile.WriteString(list.String()); err != nil {
		listFile.Close()
		return fmt.Errorf("ffmpeg concat: 写 list 文件失败: %w", err)
	}
	if err := listFile.Close(); err != nil {
		return fmt.Errorf("ffmpeg concat: 关闭 list 文件失败: %w", err)
	}

	path := r.path
	if path == "" {
		path = "ffmpeg"
	}
	cmd := exec.CommandContext(ctx, path,
		"-v", "error", "-y",
		"-f", "concat", "-safe", "0", "-i", listPath,
		"-c", "copy", "-movflags", "+faststart", output,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		// 取消/超时优先原样向上返回，便于调用方区分超时与 ffmpeg 自身失败。
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("ffmpeg concat: %w: %s", err, tailString(stderr.String(), 512))
	}
	return nil
}

// tailString 返回 s 的尾部最多 n 字节；超长时从合法 UTF-8 边界截断并加前缀标记。
func tailString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := s[len(s)-n:]
	// 避免从 UTF-8 续字节中间开始。
	for len(cut) > 0 && cut[0]&0xC0 == 0x80 {
		cut = cut[1:]
	}
	return "..." + cut
}
