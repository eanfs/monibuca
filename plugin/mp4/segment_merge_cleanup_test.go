package plugin_mp4

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestMergeTempDirCleanupRemovesOnlyStaleDirs 钉住 FIX-7：队列注册时的一次性
// 清理只删超过 24h 的 m7s-merge-* 目录，不动新目录、其它前缀（如 s3writer_*.tmp）
// 和同名文件。
//
// 删掉 Age 判断 → 新目录也被删，本用例变红；删掉前缀过滤 → other 目录被删，
// 本用例变红。
func TestMergeTempDirCleanupRemovesOnlyStaleDirs(t *testing.T) {
	root := t.TempDir()
	mkdir := func(name string) string {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}
		return dir
	}
	oldDir := mkdir("m7s-merge-old")
	freshDir := mkdir("m7s-merge-fresh")
	otherDir := mkdir("s3writer_keep.tmp")
	oldTime := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(oldDir, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes old dir: %v", err)
	}
	// 同名规则的文件（不是目录）不得被当作临时目录删除。
	file := filepath.Join(root, "m7s-merge-file")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	cleanup := &mergeTempDirCleanupTask{root: root}
	cleanup.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := cleanup.Go(); err != nil {
		t.Fatalf("cleanup Go() = %v, want nil", err)
	}

	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("stale temp dir should be removed, stat err = %v", err)
	}
	for _, keep := range []string{freshDir, otherDir, file} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("%s should be kept, stat err = %v", keep, err)
		}
	}
}

// TestMergeTempDirCleanupMissingRootIsQuiet 钉住临时根不存在（容器内自定义目录
// 尚未创建）时清理任务不报错、不影响插件启动。
func TestMergeTempDirCleanupMissingRootIsQuiet(t *testing.T) {
	cleanup := &mergeTempDirCleanupTask{root: filepath.Join(t.TempDir(), "missing")}
	cleanup.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := cleanup.Go(); err != nil {
		t.Fatalf("cleanup Go() = %v, want nil", err)
	}
}
