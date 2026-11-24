package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestLocalStorageDownloadTo 验证 local 存储的 DownloadTo 把对象内容复制到
// 调用方指定的本地路径（后续多段合并用它把片段准备到 ffmpeg 可读的位置）。
func TestLocalStorageDownloadTo(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "a.mp4")
	if err := os.WriteFile(src, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := NewLocalStorage(map[string]any{"path": dir})
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "copy.mp4")
	if err := st.DownloadTo(context.Background(), "a.mp4", dst); err != nil {
		t.Fatalf("DownloadTo: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read dst: %v", err)
	}
	if string(got) != "hello" {
		t.Fatalf("content = %q", got)
	}
}

// TestLocalStorageDownloadToRejectsEscapingPath 钉住 DownloadTo 的路径包含校验：
// path 来自 DB/API，可被用户影响，含 ".." 或绝对路径时必须返回
// ErrInvalidObjectPath（不是 ErrFileNotFound），且不得留下目标文件。
func TestLocalStorageDownloadToRejectsEscapingPath(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "a.mp4"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := NewLocalStorage(map[string]any{"path": dir})
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	dstDir := t.TempDir()

	for _, path := range []string{"../escape.mp4", "../../etc/passwd", "/etc/passwd", `a\..\..\b`, "a/../../b"} {
		t.Run(path, func(t *testing.T) {
			dst := filepath.Join(dstDir, "copy.mp4")
			err := st.DownloadTo(context.Background(), path, dst)
			if !errors.Is(err, ErrInvalidObjectPath) {
				t.Fatalf("DownloadTo(%q) error = %v, want ErrInvalidObjectPath", path, err)
			}
			if _, statErr := os.Stat(dst); !os.IsNotExist(statErr) {
				t.Fatalf("dst should not be created, stat err = %v", statErr)
			}
		})
	}

	// 合法相对路径（含子目录）不受影响。
	dst := filepath.Join(dstDir, "sub-copy.mp4")
	if err := st.DownloadTo(context.Background(), "sub/a.mp4", dst); err != nil {
		t.Fatalf("DownloadTo legal path: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read dst: %v", err)
	}
	if string(got) != "ok" {
		t.Fatalf("content = %q", got)
	}
}

// TestLocalStorageDownloadToNotFound 源对象不存在时必须映射为 ErrFileNotFound，
// 且不得留下空的目标文件。
func TestLocalStorageDownloadToNotFound(t *testing.T) {
	st, err := NewLocalStorage(map[string]any{"path": t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "copy.mp4")
	err = st.DownloadTo(context.Background(), "missing.mp4", dst)
	if !errors.Is(err, ErrFileNotFound) {
		t.Fatalf("DownloadTo error = %v, want ErrFileNotFound", err)
	}
	if _, statErr := os.Stat(dst); !os.IsNotExist(statErr) {
		t.Fatalf("half-written dst should not exist, stat err = %v", statErr)
	}
}
