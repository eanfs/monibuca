package plugin_mp4

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	task "github.com/eanfs/gotask"
)

// segment_merge_cleanup.go 负责回收合并临时目录的历史残留。
//
// 对象存储分支在每次合并时创建 m7s-merge-* 临时目录，正常路径由任务的 defer
// 删除。上传失败且后端已接管产物（FinalizeFromTemp 成功、Close 失败）时目录
// 会被有意保留供补传，此时只有 Error 日志可见；进程崩溃/重启则会留下无人认领
// 的目录。这里在队列注册时做一次性扫描，删除超过 24h 的 m7s-merge-*，把「可见
// 的泄漏」变成「可回收的泄漏」。
//
// 只删本进程命名规则内的目录（前缀 m7s-merge-），绝不触碰 s3 的 s3writer_*.tmp
// 等既有残留。

// mergeTempDirMaxAge 是合并临时目录的保留上限：必须远大于单次合并的最长超时
// （merge.timeout 默认 30m），避免删掉并发进行中的任务目录。
const mergeTempDirMaxAge = 24 * time.Hour

// mergeTempDirCleanupTask 是一次性清理任务：Go 返回即完成（gotask 会以
// ErrTaskComplete 收尾并 dispose），不常驻、不阻塞队列。
type mergeTempDirCleanupTask struct {
	task.Task
	root string
}

// Go 扫描 root 下过期的合并临时目录并删除。失败只记 Debug/Warn，不影响插件启动。
//
// 归属校验（缺一不可，避免把别的程序/别的用户的东西当成自己的残留）：
//   - Lstat 且必须是真实目录（符号链接一律跳过，防止经由链接删到 root 之外）；
//   - 目录名符合 os.MkdirTemp 的产物形态：前缀 + 1..10 位十进制数字
//     （Go 的 nextRandom 是 uint32 的十进制表示、无前导零填充，核对自
//     Go 1.27.3 src/os/tempfile.go）；
//   - 非 Unix 平台跳过属主校验；Unix 上要求目录属主 uid 等于当前进程。
func (t *mergeTempDirCleanupTask) Go() error {
	entries, err := os.ReadDir(t.root)
	if err != nil {
		if !os.IsNotExist(err) {
			t.Debug("segment merge: scan temp root failed", "tempDir", t.root, "error", err)
		}
		return nil
	}
	cutoff := time.Now().Add(-mergeTempDirMaxAge)
	for _, entry := range entries {
		if !isMergeTempDirName(entry.Name()) {
			continue
		}
		dir := filepath.Join(t.root, entry.Name())
		// 不信任 ReadDir 的类型信息：Lstat 确认它不是符号链接且确为目录。
		info, err := os.Lstat(dir)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			// 符号链接/普通文件：不归本任务处理。
			if info.Mode()&os.ModeSymlink != 0 {
				t.Debug("segment merge: skip symlink in temp root", "tempDir", dir)
			}
			continue
		}
		if !mergeTempDirOwnedByCurrentUser(info) {
			t.Debug("segment merge: skip temp dir owned by another user", "tempDir", dir)
			continue
		}
		if !info.ModTime().Before(cutoff) {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Warn("segment merge: remove stale temp dir failed", "tempDir", dir, "error", err)
			continue
		}
		t.Info("segment merge: removed stale temp dir", "tempDir", dir, "age", time.Since(info.ModTime()))
	}
	return nil
}

// isMergeTempDirName 报告 name 是否形如 os.MkdirTemp(dir, "m7s-merge-*") 的产物：
// "m7s-merge-" + 1..10 位十进制数字。
func isMergeTempDirName(name string) bool {
	rest, ok := strings.CutPrefix(name, "m7s-merge-")
	if !ok || len(rest) < 1 || len(rest) > 10 {
		return false
	}
	for i := 0; i < len(rest); i++ {
		if rest[i] < '0' || rest[i] > '9' {
			return false
		}
	}
	return true
}

// mergeTempRoot 返回合并临时目录的根：配置为空时用系统临时目录。
func mergeTempRoot(configured string) string {
	if configured != "" {
		return configured
	}
	return os.TempDir()
}
