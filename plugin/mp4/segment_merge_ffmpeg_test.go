package plugin_mp4

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// runCmd 执行外部命令，失败即 FATAL 并附带命令输出。
func runCmd(t *testing.T, name string, args ...string) {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
}

// requireFFmpeg 要求 ffmpeg 与 ffprobe 均可用，缺任一则跳过。
func requireFFmpeg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
}

// probeDuration 用 ffprobe 读取文件容器时长（秒）。
func probeDuration(t *testing.T, path string) float64 {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration",
		"-of", "default=nw=1:nk=1", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	d, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		t.Fatalf("parse ffprobe duration %q: %v", out, err)
	}
	return d
}

// probeFrameCount 用 ffprobe 数出首个视频流实际解码帧数。
func probeFrameCount(t *testing.T, path string) int {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-count_frames", "-select_streams", "v:0",
		"-show_entries", "stream=nb_read_frames", "-of", "default=nw=1:nk=1", path).Output()
	if err != nil {
		t.Fatalf("ffprobe frames %s: %v", path, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("parse ffprobe frame count %q: %v", out, err)
	}
	return n
}

// assertMerged 断言合并结果同时满足时长 ≈8s 与帧数 200±2（8s @ 25fps）。
// 帧级断言能抓住段重复写入与接缝丢帧这类时长断言测不出的问题。
// 检出不了段序颠倒：夹具两段内容字节相同，任何顺序都产出同样的帧。
func assertMerged(t *testing.T, out string) {
	t.Helper()
	if d := probeDuration(t, out); d < 7.5 || d > 8.5 {
		t.Fatalf("merged duration = %.3fs, want ~8s (7.5–8.5)", d)
	}
	if n := probeFrameCount(t, out); n < 198 || n > 202 {
		t.Fatalf("merged frame count = %d, want 200±2", n)
	}
}

// makeTwoSegments 在 dir 下生成两段各 4 秒、各自从 0 计时的独立片段，模拟断流续录产生的段。
// 不用「8s 源 + -ss/-t copy 切分」：那样切出的第二段带 edit list 前缀包，concat copy 后
// ffprobe 会重复计入被裁掉的包（实测 102+200=302 帧），与真实录制段形态不符。
func makeTwoSegments(t *testing.T, dir string) (seg1, seg2 string) {
	t.Helper()
	seg1, seg2 = filepath.Join(dir, "seg1.mp4"), filepath.Join(dir, "seg2.mp4")
	runCmd(t, "ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25",
		"-t", "4", "-c:v", "libx264", "-pix_fmt", "yuv420p", seg1)
	runCmd(t, "ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25",
		"-t", "4", "-c:v", "libx264", "-pix_fmt", "yuv420p", seg2)
	return seg1, seg2
}

func TestTailBufferKeepsTrailingBytes(t *testing.T) {
	tb := &tailBuffer{n: 8}
	// 恰好写满 n 字节。
	if n, err := tb.Write([]byte("abcdefgh")); n != 8 || err != nil {
		t.Fatalf("Write returned (%d, %v), want (8, nil)", n, err)
	}
	if got := tb.String(); got != "abcdefgh" {
		t.Fatalf("after exact fill = %q, want %q", got, "abcdefgh")
	}
	// 跨多次 Write 滚动，只保留尾部 n 字节。
	tb.Write([]byte("ij"))
	tb.Write([]byte("kl"))
	if got := tb.String(); got != "efghijkl" {
		t.Fatalf("after rolling writes = %q, want %q", got, "efghijkl")
	}
	// 单次写入超过 n 字节时取该次写入的尾部。
	big := &tailBuffer{n: 4}
	if n, _ := big.Write([]byte("0123456789")); n != 10 {
		t.Fatalf("Write returned %d, want 10 (all bytes consumed)", n)
	}
	if got := big.String(); got != "6789" {
		t.Fatalf("after oversized write = %q, want %q", got, "6789")
	}
	// n <= 0 不保留且不 panic。
	for _, n := range []int{0, -1} {
		empty := &tailBuffer{n: n}
		if got, err := empty.Write([]byte("abc")); got != 3 || err != nil {
			t.Fatalf("n=%d Write returned (%d, %v), want (3, nil)", n, got, err)
		}
		if got := empty.String(); got != "" {
			t.Fatalf("n=%d String() = %q, want empty", n, got)
		}
	}
}

func TestFFmpegRunnerConcatenatesSegments(t *testing.T) {
	requireFFmpeg(t)

	dir := t.TempDir()
	seg1, seg2 := makeTwoSegments(t, dir)

	out := filepath.Join(dir, "out.mp4")
	if err := (ffmpegRunner{path: "ffmpeg"}).run(context.Background(), []string{seg1, seg2}, out); err != nil {
		t.Fatalf("run: %v", err)
	}
	assertMerged(t, out)
}

// TestFFmpegRunnerConcatenatesQuotedPath 覆盖 list 文件的引号转义：
// 输入路径同时含单引号与空格，若未按 concat demuxer 语法转义，ffmpeg 找不到文件。
func TestFFmpegRunnerConcatenatesQuotedPath(t *testing.T) {
	requireFFmpeg(t)

	dir := filepath.Join(t.TempDir(), "it's a dir")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	seg1, seg2 := makeTwoSegments(t, dir)

	out := filepath.Join(dir, "out.mp4")
	if err := (ffmpegRunner{path: "ffmpeg"}).run(context.Background(), []string{seg1, seg2}, out); err != nil {
		t.Fatalf("run: %v", err)
	}
	assertMerged(t, out)
}

func TestFFmpegRunnerRejectsSingleInput(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out.mp4")
	if err := (ffmpegRunner{path: "ffmpeg"}).run(context.Background(),
		[]string{filepath.Join(dir, "only.mp4")}, out); err == nil {
		t.Fatal("expected error for <2 inputs, got nil")
	}
}

func TestFFmpegRunnerReturnsContextCanceled(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	out := filepath.Join(dir, "out.mp4")
	err := (ffmpegRunner{path: "ffmpeg"}).run(ctx,
		[]string{filepath.Join(dir, "seg1.mp4"), filepath.Join(dir, "seg2.mp4")}, out)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
