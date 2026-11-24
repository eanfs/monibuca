package plugin_mp4

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// mergeRunner 抽象 ffmpeg 调用，便于单测注入。
type mergeRunner interface {
	run(ctx context.Context, inputs []string, output string) error
}

// tailBuffer 只保留最后 n 字节；其余字节照样消费后丢弃，避免子进程因管道写满阻塞。
// ffmpeg 遇到损坏输入时可能对每个坏帧刷一行错误，无上限的缓冲区会持续膨胀。
type tailBuffer struct {
	buf []byte
	n   int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	if t.n <= 0 {
		return len(p), nil
	}
	if len(p) >= t.n {
		t.buf = append(t.buf[:0], p[len(p)-t.n:]...)
		return len(p), nil
	}
	if over := len(t.buf) + len(p) - t.n; over > 0 {
		t.buf = t.buf[over:]
	}
	t.buf = append(t.buf, p...)
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.buf) }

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
	var stderr tailBuffer
	stderr.n = 512
	cmd.Stderr = &stderr
	// ctx 取消后 kill 子进程，但残留未读完的管道可能让 Wait 长挂；5s 后强制关闭。
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		// 取消/超时优先原样向上返回，便于调用方区分超时与 ffmpeg 自身失败。
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("ffmpeg concat: %w: %s", err, stderr.String())
	}
	return nil
}
