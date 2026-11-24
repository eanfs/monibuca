package plugin_mp4

import (
	"time"

	"gorm.io/gorm"
	"m7s.live/v5"
)

// collectMergeSegments 返回 since 之后、指定流、已定稿（end_time 非空）的 mp4 录像段，按开始时间升序。
// mp4 与 fmp4 都是可合并的 MP4 容器：Type 由 normalizeMP4RecordType 产生，可能是二者之一。
// 时间窗口用 created_at（段结束时入库）而不是 start_time：录制任务启动到登记合并意图之间
// 有时间差，首段 StartTime 可能略早于 since，按 start_time 过滤会静默丢掉开场。
func collectMergeSegments(db *gorm.DB, streamPath string, since time.Time) ([]m7s.RecordStream, error) {
	var segs []m7s.RecordStream
	err := db.Where(
		"stream_path = ? AND type IN ? AND created_at >= ? AND end_time IS NOT NULL",
		streamPath, []string{"mp4", "fmp4"}, since,
	).Order("start_time ASC").Find(&segs).Error
	return segs, err
}

// shouldMerge 判定一组段是否需要合并：>=2 段、storage_type 一致且非空、file_path 非空。
func shouldMerge(segs []m7s.RecordStream) bool {
	if len(segs) < 2 {
		return false
	}
	storageType := segs[0].StorageType
	if storageType == "" {
		return false
	}
	for _, seg := range segs {
		if seg.FilePath == "" || seg.StorageType != storageType {
			return false
		}
	}
	return true
}
