package plugin_mp4

import (
	"context"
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

func TestFFmpegRunnerConcatenatesSegments(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "src.mp4")
	// 用 lavfi 生成 8 秒源，切两段（各自从 0 计时，模拟独立录制）
	runCmd(t, "ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25",
		"-t", "8", "-c:v", "libx264", "-pix_fmt", "yuv420p", src)
	seg1, seg2 := filepath.Join(dir, "seg1.mp4"), filepath.Join(dir, "seg2.mp4")
	runCmd(t, "ffmpeg", "-v", "error", "-y", "-i", src, "-t", "4", "-c", "copy", "-reset_timestamps", "1", seg1)
	runCmd(t, "ffmpeg", "-v", "error", "-y", "-ss", "4", "-i", src, "-t", "4", "-c", "copy", "-reset_timestamps", "1", seg2)

	out := filepath.Join(dir, "out.mp4")
	if err := (ffmpegRunner{path: "ffmpeg"}).run(context.Background(), []string{seg1, seg2}, out); err != nil {
		t.Fatalf("run: %v", err)
	}
	if d := probeDuration(t, out); d < 7.5 || d > 8.5 {
		t.Fatalf("merged duration = %.3fs, want ~8s (7.5–8.5)", d)
	}
}

func TestFFmpegRunnerRejectsSingleInput(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out.mp4")
	if err := (ffmpegRunner{path: "ffmpeg"}).run(context.Background(),
		[]string{filepath.Join(dir, "only.mp4")}, out); err == nil {
		t.Fatal("expected error for <2 inputs, got nil")
	}
}
