package plugin_mp4

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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

// ffprobePath 由 ffmpeg 可执行路径派生 ffprobe 路径：ffmpeg 走 PATH（空或裸命令名）
// 时 ffprobe 也走 PATH；否则取 ffmpeg 同目录下的 ffprobe。Windows 保持 .exe 后缀。
func ffprobePath(ffmpegPath string) string {
	dir, name := filepath.Split(ffmpegPath)
	probe := "ffprobe"
	if strings.HasSuffix(name, ".exe") {
		probe = "ffprobe.exe"
	}
	if dir == "" {
		// 空路径或裸命令名：交给 PATH 查找。
		return probe
	}
	return filepath.Join(dir, probe)
}

// probeMergeDuration 用 ffprobe 读取合并产物的容器时长（秒）。用于给合并后的
// record_streams.duration 填真实值——录制期间 Event.Duration 会随帧推进
// （毫秒），但那是单段时间轴，不能当作跨断续段的合并时长，必须重新探测。
// 返回错误时调用方退化为段首末时间差，ffprobe 缺失不构成合并失败。
func probeMergeDuration(ctx context.Context, ffmpegPath, file string) (time.Duration, error) {
	cmd := exec.CommandContext(ctx, ffprobePath(ffmpegPath),
		"-v", "error", "-show_entries", "format=duration",
		"-of", "default=nw=1:nk=1", file)
	out, err := cmd.Output()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, ctxErr
		}
		return 0, fmt.Errorf("ffprobe duration: %w", err)
	}
	seconds, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		return 0, fmt.Errorf("ffprobe duration: 解析 %q 失败: %w", string(out), err)
	}
	if seconds <= 0 {
		return 0, fmt.Errorf("ffprobe duration: 非正时长 %v", seconds)
	}
	return time.Duration(seconds * float64(time.Second)), nil
}

// mergeStreamInfo 是 ffprobe 输出里参与一致性比对的字段。sample_rate 在
// ffprobe JSON 里是字符串，保持字符串比较避免不必要的数值解析。
type mergeStreamInfo struct {
	CodecType  string `json:"codec_type"`
	CodecName  string `json:"codec_name"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	SampleRate string `json:"sample_rate"`
	Channels   int    `json:"channels"`
}

// probeMergeStreams 用 ffprobe 读取文件内各流的关键参数（JSON 输出）。
// 用于合并前确认各段编码参数一致。ffprobe 不可用或输出无法解析时返回错误，
// 调用方降级为只比对 record_streams 的编码字段。
func probeMergeStreams(ctx context.Context, ffmpegPath, file string) ([]mergeStreamInfo, error) {
	cmd := exec.CommandContext(ctx, ffprobePath(ffmpegPath),
		"-v", "error",
		"-show_entries", "stream=codec_type,codec_name,width,height,sample_rate,channels",
		"-of", "json", file,
	)
	out, err := cmd.Output()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("ffprobe streams: %w", err)
	}
	var parsed struct {
		Streams []mergeStreamInfo `json:"streams"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return nil, fmt.Errorf("ffprobe streams: decode: %w", err)
	}
	return parsed.Streams, nil
}
