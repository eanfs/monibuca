//go:build !unix

package plugin_mp4

import "os"

// mergeTempDirOwnedByCurrentUser 在非 Unix 平台恒返回 false：这些平台没有可移植
// 的 uid 概念，无法证明目录归属当前进程，因此**不做临时目录清理**（fail-closed，
// 宁可堆积也不越权删除别人的目录）。建议在这些平台把 `merge.tempdir` 配置为进程
// 私有目录，由部署侧负责回收；名称/时间判据仍保留在扫描逻辑里，待将来有可靠的
// 归属判据时再启用。
func mergeTempDirOwnedByCurrentUser(os.FileInfo) bool {
	return false
}
