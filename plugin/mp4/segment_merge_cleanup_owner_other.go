//go:build !unix

package plugin_mp4

import "os"

// mergeTempDirOwnedByCurrentUser 在非 Unix 平台不做属主校验（Windows 等没有
// 可移植的 uid 概念）；名称与时间判据仍然生效。
func mergeTempDirOwnedByCurrentUser(os.FileInfo) bool {
	return true
}
