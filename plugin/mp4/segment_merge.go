package plugin_mp4

import (
	"time"

	"gorm.io/gorm"
	"m7s.live/v5"
)

// segmentLookbackSlack 是段收集时间下界的回看容差。录制开片时就会写入
// record_streams（CreatedAt = 开片墙钟），而 since 在创建录制任务时捕获，
// 两者可能因 goroutine 调度相差几毫秒，因此回看 30s 兜底，避免首段被丢弃。
// 30s 远小于同路流两次录制之间的间隔，不会混入上一场的段。
const segmentLookbackSlack = 30 * time.Second

// collectMergeSegments 返回 since 之后、指定流、已定稿（end_time 非空）的 mp4 录像段，按开始时间升序。
// mp4 与 fmp4 都是可合并的 MP4 容器：Type 由 normalizeMP4RecordType 产生，可能是二者之一。
// 时间窗口用 created_at 而不是 start_time：首段 StartTime 可能略早于 since（开片与登记
// 合并意图存在竞态），按 start_time 过滤会静默丢掉开场；created_at 用回看容差兜底。
//
// limit > 0 时只取 limit+1 行（多取一行供调用方判断是否超限），避免异常时间窗
// 一次 materialize 上千行；limit <= 0 表示不限制。
func collectMergeSegments(db *gorm.DB, streamPath string, since time.Time, limit int) ([]m7s.RecordStream, error) {
	query := db.Where(
		"stream_path = ? AND type IN ? AND created_at >= ? AND end_time IS NOT NULL",
		streamPath, []string{"mp4", "fmp4"}, since.Add(-segmentLookbackSlack),
	).Order("start_time ASC")
	if limit > 0 {
		query = query.Limit(limit + 1)
	}
	var segs []m7s.RecordStream
	err := query.Find(&segs).Error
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
