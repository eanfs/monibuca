//go:build unix

package plugin_mp4

import (
	"os"
	"syscall"
)

// mergeTempDirOwnedByCurrentUser 报告目录是否属于当前进程用户。
//
// 只用于「清理本进程 MkdirTemp 遗留」的归属判定：别的用户/别的实例留下的同名
// 目录不归我们处理，宁可留给人看也不越权删除。
func mergeTempDirOwnedByCurrentUser(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		// 取不到平台 stat 时 fail-closed：无法证明归属就不删。
		return false
	}
	return int(st.Uid) == os.Getuid()
}
