package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestLocalStorageDownloadToFromStorageLevel 钉住 E8：主备两级部署里位于备用
// 目录（storage_level=2）的段必须从备用目录下载；DownloadTo 等价于 level 1。
//
// 把实现退回 selectStoragePath（恒主目录）→ level=2 用例变红。
func TestLocalStorageDownloadToFromStorageLevel(t *testing.T) {
	primary := t.TempDir()
	backup := t.TempDir()
	if err := os.WriteFile(filepath.Join(backup, "b.mp4"), []byte("backup-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := NewLocalStorage(map[string]any{"path": primary, "backuppath": backup})
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "copy.mp4")
	if err := st.DownloadToFromStorageLevel(context.Background(), "b.mp4", dst, 2); err != nil {
		t.Fatalf("DownloadToFromStorageLevel(level=2): %v", err)
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "backup-content" {
		t.Fatalf("downloaded content = %q err=%v", got, err)
	}
	if err := st.DownloadTo(context.Background(), "b.mp4", filepath.Join(t.TempDir(), "copy.mp4")); err == nil {
		t.Fatal("DownloadTo (level=1) must not see a file that only exists in the backup dir")
	}
}

// TestNewLocalStorageEmptyPathDefaultsToCwd 钉住 E7：空 path 按 "." 处理而不是
// 创建失败（registry 未配置 storage.local 时的历史默认）。
func TestNewLocalStorageEmptyPathDefaultsToCwd(t *testing.T) {
	st, err := NewLocalStorage(map[string]any{})
	if err != nil {
		t.Fatalf("NewLocalStorage(empty path): %v", err)
	}
	if got := st.GetStoragePath(1); got != "." {
		t.Fatalf("GetStoragePath(1) = %q, want \".\"", got)
	}
}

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

// TestObjectRelPathRejectsWindowsNormalization 钉住 Win32 归一化绕过：
// Win32 会裁掉路径段末尾的空格与点，".. " / ".. ." 在词法上不是 ".."，
// 内核解析时却等同父目录。纯词法校验必须按同样规则复核。
func TestObjectRelPathRejectsWindowsNormalization(t *testing.T) {
	for _, path := range []string{".. ", ".. .", ".. /x", ".. ./x", `.. \x`, "a/.. /x", ".", ".."} {
		if _, err := objectRelPath(path); !errors.Is(err, ErrInvalidObjectPath) {
			t.Errorf("objectRelPath(%q) err = %v, want ErrInvalidObjectPath", path, err)
		}
	}
	// 正常文件名（含点、含子目录）不受影响。
	for _, path := range []string{"a.mp4", "sub/a.mp4", "a.b/c.mp4"} {
		if _, err := objectRelPath(path); err != nil {
			t.Errorf("objectRelPath(%q) err = %v, want nil", path, err)
		}
	}
}

// TestLocalStorageDownloadToRejectsSymlinkEscape 钉住符号链接逃逸：
// basePath 内指向外部的链接必须被拒绝（os.Root 在内核侧兜底），
// 而不是把链接目标的内容复制出来。
func TestLocalStorageDownloadToRejectsSymlinkEscape(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.mp4")
	if err := os.WriteFile(secret, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(dir, "link.mp4")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	st, err := NewLocalStorage(map[string]any{"path": dir})
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "copy.mp4")
	if err := st.DownloadTo(context.Background(), "link.mp4", dst); err == nil {
		t.Fatalf("DownloadTo followed a symlink outside the storage root")
	}
	if _, statErr := os.Stat(dst); !os.IsNotExist(statErr) {
		t.Fatalf("dst should not be created, stat err = %v", statErr)
	}
}

// TestLocalStorageDeleteRejectsEscapingPath 钉住 Delete 的越界拒绝：
// 多段合并用它清理原段，路径来自 DB，不能删到 basePath 之外。
func TestLocalStorageDeleteRejectsEscapingPath(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	keep := filepath.Join(outside, "keep.mp4")
	if err := os.WriteFile(keep, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := NewLocalStorage(map[string]any{"path": dir})
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	if err := st.Delete(context.Background(), "../"+filepath.Base(outside)+"/keep.mp4"); !errors.Is(err, ErrInvalidObjectPath) {
		t.Fatalf("Delete escaping path err = %v, want ErrInvalidObjectPath", err)
	}
	if _, statErr := os.Stat(keep); statErr != nil {
		t.Fatalf("file outside basePath must survive, stat err = %v", statErr)
	}
}

// TestLocalStorageRemoveWithinConfinesAbsolutePaths 钉住删除录像 API 的历史
// 绝对路径分支：只允许删除落在已配置存储目录内的文件，DB 被污染时不能
// 变成任意文件删除。
func TestLocalStorageRemoveWithinConfinesAbsolutePaths(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	inside := filepath.Join(dir, "rec", "a.mp4")
	if err := os.MkdirAll(filepath.Dir(inside), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(outside, "keep.mp4")
	if err := os.WriteFile(keep, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := NewLocalStorage(map[string]any{"path": dir})
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}

	if err := st.RemoveWithin(keep); !errors.Is(err, ErrInvalidObjectPath) {
		t.Fatalf("RemoveWithin(outside) err = %v, want ErrInvalidObjectPath", err)
	}
	if _, statErr := os.Stat(keep); statErr != nil {
		t.Fatalf("file outside storage dir must survive, stat err = %v", statErr)
	}
	if err := st.RemoveWithin(inside); err != nil {
		t.Fatalf("RemoveWithin(inside): %v", err)
	}
	if _, statErr := os.Stat(inside); !os.IsNotExist(statErr) {
		t.Fatalf("file inside storage dir should be deleted, stat err = %v", statErr)
	}
}

// TestLocalStorageDeleteUsesPrimaryLevel 钉住 E1：Delete 等价于
// DeleteFromStorageLevel(..., 1)，主备两级部署下也只删主存储目录的同一对象。
//
// 把委托的 level 改成 2 → 主目录文件不会被删除、调用返回 file not found。
func TestLocalStorageDeleteUsesPrimaryLevel(t *testing.T) {
	primary := t.TempDir()
	backup := t.TempDir()
	obj := filepath.Join(primary, "a.mp4")
	if err := os.WriteFile(obj, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := NewLocalStorage(map[string]any{"path": primary, "backuppath": backup})
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	if err := st.Delete(context.Background(), "a.mp4"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, statErr := os.Stat(obj); !os.IsNotExist(statErr) {
		t.Fatalf("primary object should be deleted, stat err = %v", statErr)
	}
}

// TestLocalStorageDeleteFromStorageLevel 钉住按存储级别删除：备存储目录的
// 对象走 level=2 能正确删除，越界路径仍被拒绝。
func TestLocalStorageDeleteFromStorageLevel(t *testing.T) {
	dir := t.TempDir()
	backup := t.TempDir()
	obj := filepath.Join(backup, "b.mp4")
	if err := os.WriteFile(obj, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := NewLocalStorage(map[string]any{"path": dir, "backuppath": backup})
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	if err := st.DeleteFromStorageLevel(context.Background(), "b.mp4", 2); err != nil {
		t.Fatalf("DeleteFromStorageLevel(level=2): %v", err)
	}
	if _, statErr := os.Stat(obj); !os.IsNotExist(statErr) {
		t.Fatalf("backup object should be deleted, stat err = %v", statErr)
	}
	if err := st.DeleteFromStorageLevel(context.Background(), "../escape.mp4", 1); !errors.Is(err, ErrInvalidObjectPath) {
		t.Fatalf("DeleteFromStorageLevel escaping err = %v, want ErrInvalidObjectPath", err)
	}
}

// TestLocalStorageRemoveWithinRejectsSiblingPrefix 钉住前缀判断不能用字符串
// 前缀：存储根 /x/rec 与兄弟目录 /x/rec2 共享前缀，但后者不在根内。
func TestLocalStorageRemoveWithinRejectsSiblingPrefix(t *testing.T) {
	parent := t.TempDir()
	base := filepath.Join(parent, "rec")
	sibling := filepath.Join(parent, "rec2")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(sibling, "x.mp4")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := NewLocalStorage(map[string]any{"path": base})
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	if err := st.RemoveWithin(target); !errors.Is(err, ErrInvalidObjectPath) {
		t.Fatalf("RemoveWithin(sibling) err = %v, want ErrInvalidObjectPath", err)
	}
	if _, statErr := os.Stat(target); statErr != nil {
		t.Fatalf("sibling file must survive, stat err = %v", statErr)
	}
}

// TestLocalStorageDeleteWithCwdRoot 钉住 FIX-6：cwd 作为存储根时，普通相对路径的
// 删除必须成功（否则 registry 隐式注入 "." 的默认部署里 /api/record/delete 全失败）；
// 但指向存储根本身的 ""/"." 与文件系统根仍必须拒绝。
//
// 用 t.Chdir 把进程 cwd 切到临时目录，避免在仓库目录里造/删文件。
func TestLocalStorageDeleteWithCwdRoot(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	st, err := NewLocalStorage(map[string]any{"path": "."})
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "rec"), 0o755); err != nil {
		t.Fatal(err)
	}
	obj := filepath.Join(dir, "rec", "a.mp4")
	if err := os.WriteFile(obj, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := st.Delete(context.Background(), "rec/a.mp4"); err != nil {
		t.Fatalf("Delete(valid relative) with cwd root err = %v, want nil", err)
	}
	if _, statErr := os.Stat(obj); !os.IsNotExist(statErr) {
		t.Fatalf("object should be deleted, stat err = %v", statErr)
	}

	for _, target := range []string{"", ".", "./"} {
		if err := st.Delete(context.Background(), target); !errors.Is(err, ErrInvalidObjectPath) {
			t.Fatalf("Delete(%q) err = %v, want ErrInvalidObjectPath", target, err)
		}
		if err := st.DeleteFromStorageLevel(context.Background(), target, 1); !errors.Is(err, ErrInvalidObjectPath) {
			t.Fatalf("DeleteFromStorageLevel(%q) err = %v, want ErrInvalidObjectPath", target, err)
		}
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if err := st.RemoveWithin(wd); !errors.Is(err, ErrInvalidObjectPath) {
		t.Fatalf("RemoveWithin(storage root itself) err = %v, want ErrInvalidObjectPath", err)
	}

	rootStore, err := NewLocalStorage(map[string]any{"path": string(filepath.Separator)})
	if err != nil {
		t.Skipf("cannot construct filesystem-root store: %v", err)
	}
	if err := rootStore.Delete(context.Background(), "etc/passwd"); !errors.Is(err, ErrInvalidObjectPath) {
		t.Fatalf("Delete with filesystem root err = %v, want ErrInvalidObjectPath", err)
	}
}

// TestLocalStorageMigrateFileRejectsEscapingPath 钉住主备迁移不能把任意文件
// 搬进/搬出存储目录：sources 来自 DB，绝对路径必须在主存储根内，相对路径
// 不得含 ".."。
func TestLocalStorageMigrateFileRejectsEscapingPath(t *testing.T) {
	dir := t.TempDir()
	backup := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.mp4")
	if err := os.WriteFile(secret, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := NewLocalStorage(map[string]any{"path": dir, "backuppath": backup})
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	if err := st.migrateFile(&RecordFile{FilePath: secret}); !errors.Is(err, ErrInvalidObjectPath) {
		t.Fatalf("migrateFile(abs outside) err = %v, want ErrInvalidObjectPath", err)
	}
	if _, statErr := os.Stat(secret); statErr != nil {
		t.Fatalf("file outside storage dir must survive, stat err = %v", statErr)
	}
	if err := st.migrateFile(&RecordFile{FilePath: "../escape.mp4"}); !errors.Is(err, ErrInvalidObjectPath) {
		t.Fatalf("migrateFile(relative escape) err = %v, want ErrInvalidObjectPath", err)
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

// locateFullPath 把 LocateWithin 的 (base, rel) 拼成绝对路径，供需要断言
// 规范化结果的用例使用（生产代码不再提供该薄封装）。
func locateFullPath(st *LocalStorage, path string, level int) (string, error) {
	base, rel, err := st.LocateWithin(path, level)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, rel), nil
}

// TestLocalStorageLocateWithin 钉住多段合并写入路径的存储根校验：相对路径按
// 存储级别解析，绝对路径只允许落在对应根内；".." 与符号链接逃逸必须拒绝。
func TestLocalStorageLocateWithin(t *testing.T) {
	dir := t.TempDir()
	backup := t.TempDir()
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(dir, "sub", "a.mp4")
	if err := os.WriteFile(inside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	backupObj := filepath.Join(backup, "b.mp4")
	if err := os.WriteFile(backupObj, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideObj := filepath.Join(outside, "secret.mp4")
	if err := os.WriteFile(outsideObj, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := NewLocalStorage(map[string]any{"path": dir, "backuppath": backup})
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}

	// 相对路径：主存储与备用存储分别解析到对应根。
	if got, err := locateFullPath(st, "sub/a.mp4", 1); err != nil || got != inside {
		t.Fatalf("LocateWithin(relative, level=1) = %q, %v; want %q", got, err, inside)
	}
	if got, err := locateFullPath(st, "b.mp4", 2); err != nil || got != backupObj {
		t.Fatalf("LocateWithin(relative, level=2) = %q, %v; want %q", got, err, backupObj)
	}
	// 绝对路径在根内：返回规范化形式。
	if got, err := locateFullPath(st, inside, 1); err != nil || got != inside {
		t.Fatalf("LocateWithin(abs inside) = %q, %v; want %q", got, err, inside)
	}
	// 绝对路径在根外：拒绝。
	if _, err := locateFullPath(st, outsideObj, 1); !errors.Is(err, ErrInvalidObjectPath) {
		t.Fatalf("LocateWithin(abs outside) err = %v, want ErrInvalidObjectPath", err)
	}
	// 相对路径越界：拒绝。
	for _, path := range []string{"../escape.mp4", "sub/../../escape.mp4", "/etc/passwd"} {
		if _, err := locateFullPath(st, path, 1); !errors.Is(err, ErrInvalidObjectPath) {
			t.Fatalf("LocateWithin(%q) err = %v, want ErrInvalidObjectPath", path, err)
		}
	}

	// 符号链接逃逸：内核侧 os.Root 兜底拒绝。
	if err := os.Symlink(outsideObj, filepath.Join(dir, "link.mp4")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, err := locateFullPath(st, "link.mp4", 1); !errors.Is(err, ErrInvalidObjectPath) {
		t.Fatalf("LocateWithin(symlink escape) err = %v, want ErrInvalidObjectPath", err)
	}
}

// TestLocalStorageLocateWithinRejectsDotDot 钉住 F1：绝对路径的原始输入含
// ".." 段时一律拒绝（包括仍落在根内的写法）。词法 relativeWithin 与内核解析
// 在符号链接下可能给出不同结果，只接受不需要 ".." 的规范 DB 路径是最稳的策略。
func TestLocalStorageLocateWithinRejectsDotDot(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "a.mp4"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := NewLocalStorage(map[string]any{"path": dir})
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}

	sep := string(filepath.Separator)
	// 注意不能先用 filepath.Join 构造：Join 会 Clean 掉 ".."，原始输入就消失了。
	paths := []string{
		dir + sep + "sub" + sep + ".." + sep + ".." + sep + "escape.mp4", // 逃出根
		dir + sep + "sub" + sep + ".." + sep + "a.mp4",                   // 仍在根内也拒绝：有意的严格策略
		"/tmp/x/../y.mp4",
	}
	for _, path := range paths {
		if got, err := locateFullPath(st, path, 1); !errors.Is(err, ErrInvalidObjectPath) {
			t.Fatalf("LocateWithin(%q) = %q, %v; want ErrInvalidObjectPath", path, got, err)
		}
		if _, _, err := st.LocateWithin(path, 1); !errors.Is(err, ErrInvalidObjectPath) {
			t.Fatalf("LocateWithin(%q) err = %v, want ErrInvalidObjectPath", path, err)
		}
	}

	// 不含 ".." 的规范绝对路径仍可解析。
	want := filepath.Join(dir, "sub", "a.mp4")
	base, rel, err := st.LocateWithin(want, 1)
	if err != nil || base != dir || rel != filepath.Join("sub", "a.mp4") {
		t.Fatalf("LocateWithin(canonical) = %q, %q, %v; want %q, %q", base, rel, err, dir, filepath.Join("sub", "a.mp4"))
	}
}

// TestLocalStorageLocateWithinDoesNotLeakFD 钉住 F3：校验「文件尚不存在」的
// 路径不得留下未关闭的目录句柄（旧实现用 OpenRoot 校验父目录，拿到句柄后既没
// 关闭也没使用）。
func TestLocalStorageLocateWithinDoesNotLeakFD(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("fd 计数依赖 /proc/self/fd")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := NewLocalStorage(map[string]any{"path": dir})
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	target := filepath.Join(dir, "sub", "new.mp4")
	// 预热一次后再取基线，排除一次性资源（如首次打开存储根）的干扰。
	if _, _, err := st.LocateWithin(target, 1); err != nil {
		t.Fatalf("LocateWithin(new file) err = %v, want nil", err)
	}
	before := countOpenFDs(t)
	for i := 0; i < 3; i++ {
		if _, _, err := st.LocateWithin(target, 1); err != nil {
			t.Fatalf("LocateWithin(new file) call %d err = %v, want nil", i, err)
		}
	}
	if after := countOpenFDs(t); after > before {
		t.Fatalf("open fd count grew from %d to %d after validating a non-existent path", before, after)
	}
}

func countOpenFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("read /proc/self/fd: %v", err)
	}
	return len(entries)
}

// TestLocalStorageLocateWithinCwdRoot 钉住 FIX-6：cwd 允许作为存储根（registry
// 未配置 storage.local 时的隐式默认），合法相对路径必须能解析；但指向存储根本身
// 的 ""/"." 仍须拒绝，文件系统根也仍拒绝。
func TestLocalStorageLocateWithinCwdRoot(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	st, err := NewLocalStorage(map[string]any{"path": "."})
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "cam"), 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "cam", "a.mp4")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	base, rel, err := st.LocateWithin("cam/a.mp4", 1)
	if err != nil {
		t.Fatalf("LocateWithin(valid relative) with cwd root err = %v, want nil", err)
	}
	resolved, err := filepath.Abs(filepath.Join(base, rel))
	if err != nil {
		t.Fatalf("abs resolved path: %v", err)
	}
	if resolved != target {
		t.Fatalf("LocateWithin = (%q, %q) -> %q, want %q", base, rel, resolved, target)
	}
	for _, bad := range []string{"", ".", "./"} {
		if _, _, err := st.LocateWithin(bad, 1); !errors.Is(err, ErrInvalidObjectPath) {
			t.Fatalf("LocateWithin(%q) err = %v, want ErrInvalidObjectPath", bad, err)
		}
	}

	rootStore, err := NewLocalStorage(map[string]any{"path": string(filepath.Separator)})
	if err != nil {
		t.Skipf("cannot construct filesystem-root store: %v", err)
	}
	if _, _, err := rootStore.LocateWithin("etc/passwd", 1); !errors.Is(err, ErrInvalidObjectPath) {
		t.Fatalf("LocateWithin with filesystem root err = %v, want ErrInvalidObjectPath", err)
	}
}

// TestLocalStorageLocateWithinParentMissingIsNotFound 钉住 N-3 的错误分类：
// 父目录不存在是「找不到」，不是「路径逃逸」；后者只用于 os.Root 的越界错误。
func TestLocalStorageLocateWithinParentMissingIsNotFound(t *testing.T) {
	dir := t.TempDir()
	st, err := NewLocalStorage(map[string]any{"path": dir})
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	if _, _, err := st.LocateWithin(filepath.Join(dir, "missing", "a.mp4"), 1); !errors.Is(err, ErrFileNotFound) {
		t.Fatalf("LocateWithin(parent missing) err = %v, want ErrFileNotFound", err)
	}
}

// TestLocalStorageLocateWithinPermissionErrorIsNotEscape 钉住 N-3：EACCES 等
// 非逃逸错误必须原样包装返回，不得伪装成 ErrInvalidObjectPath。
// 以 root 运行（或平台不强制权限）时 Stat 会成功，此时跳过。
func TestLocalStorageLocateWithinPermissionErrorIsNotEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("目录权限语义与 Unix 不同")
	}
	dir := t.TempDir()
	locked := filepath.Join(dir, "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "a.mp4"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	st, err := NewLocalStorage(map[string]any{"path": dir})
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	_, _, locErr := st.LocateWithin("locked/a.mp4", 1)
	if locErr == nil {
		t.Skip("permission not enforced (running as root?)")
	}
	if errors.Is(locErr, ErrInvalidObjectPath) || errors.Is(locErr, ErrFileNotFound) {
		t.Fatalf("LocateWithin(permission denied) err = %v, want wrapped non-classified error", locErr)
	}
}

// TestLocalStorageDownloadToRejectsFilesystemRoot 钉住安全评审：存储根为文件系统
// 根时 DownloadTo 必须拒绝（ErrInvalidObjectPath），与 DeleteFromStorageLevel /
// LocateWithin 的根校验一致，且不得创建目标文件。
func TestLocalStorageDownloadToRejectsFilesystemRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("filesystem root semantics differ on Windows")
	}
	st, err := NewLocalStorage(map[string]any{"path": "/"})
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "copy.mp4")
	err = st.DownloadTo(context.Background(), "etc/hosts", dst)
	if !errors.Is(err, ErrInvalidObjectPath) {
		t.Fatalf("DownloadTo with filesystem root = %v, want ErrInvalidObjectPath", err)
	}
	if _, statErr := os.Stat(dst); !os.IsNotExist(statErr) {
		t.Fatalf("destination must not be created (err = %v)", statErr)
	}
}
