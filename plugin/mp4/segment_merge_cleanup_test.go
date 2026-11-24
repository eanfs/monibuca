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
// 清理只删「名称符合 MkdirTemp 产物形态 + 超过 24h」的 m7s-merge-* 目录，
// 不动新目录、名称不符合形态的目录、其它前缀（如 s3writer_*.tmp）和同名文件。
//
// 删掉 Age 判断 → 新目录也被删，本用例变红；删掉名称过滤 → names-not-tempdir
// 被删，本用例变红。
func TestMergeTempDirCleanupRemovesOnlyStaleDirs(t *testing.T) {
	root := t.TempDir()
	mkdir := func(name string) string {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}
		return dir
	}
	oldDir := mkdir("m7s-merge-1234567890")
	freshDir := mkdir("m7s-merge-9876543210")
	otherDir := mkdir("s3writer_keep.tmp")
	// 名称不符合 MkdirTemp 产物形态（非纯数字）：不是本任务创建的目录，不能删。
	notTempDir := mkdir("m7s-merge-old")
	oldTime := time.Now().Add(-48 * time.Hour)
	for _, dir := range []string{oldDir, notTempDir} {
		if err := os.Chtimes(dir, oldTime, oldTime); err != nil {
			t.Fatalf("chtimes %s: %v", dir, err)
		}
	}
	// 名称符合规则的文件（不是目录）不得被当作临时目录删除。
	file := filepath.Join(root, "m7s-merge-12345")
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
	for _, keep := range []string{freshDir, otherDir, notTempDir, file} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("%s should be kept, stat err = %v", keep, err)
		}
	}
}

// TestMergeTempDirCleanupSkipsSymlinks 钉住「清理不跟随符号链接」：root 内一个
// 名称符合规则、指向 root 外旧目录的符号链接，不得被当作临时目录删除。
//
// 把 Lstat 换成 Stat（跟随链接）→ 链接会被 RemoveAll 掉，本用例变红。
func TestMergeTempDirCleanupSkipsSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "target")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	oldTime := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(outside, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes target: %v", err)
	}
	link := filepath.Join(root, "m7s-merge-2468135790")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	cleanup := &mergeTempDirCleanupTask{root: root}
	cleanup.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := cleanup.Go(); err != nil {
		t.Fatalf("cleanup Go() = %v, want nil", err)
	}

	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink should be kept, lstat info=%v err=%v", info, err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("symlink target should be untouched, stat err = %v", err)
	}
}

// TestIsMergeTempDirName 钉住名称形态判定：MkdirTemp 的随机后缀是 uint32 的
// 十进制表示（1..10 位数字，无前导零填充，核对自 Go 1.27.3 src/os/tempfile.go）。
func TestIsMergeTempDirName(t *testing.T) {
	cases := map[string]bool{
		"m7s-merge-1":           true,
		"m7s-merge-1234567890":  true,
		"m7s-merge-":            false,
		"m7s-merge-12345678901": false,
		"m7s-merge-12a":         false,
		"m7s-merge-１２３":         false, // 全角数字
		"m7s-merge-old":         false,
		"s3writer-123":          false,
	}
	for name, want := range cases {
		if got := isMergeTempDirName(name); got != want {
			t.Errorf("isMergeTempDirName(%q) = %v, want %v", name, got, want)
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
