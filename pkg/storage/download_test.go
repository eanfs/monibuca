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
