package plugin_mp4

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"gorm.io/gorm"
	"m7s.live/v5"
	"m7s.live/v5/pkg/storage"
)

// segmentLookbackSlack 是段收集时间下界的回看容差。录制开片时就会写入
// record_streams（CreatedAt = 开片墙钟），而 since 在创建录制任务时捕获，
// 两者可能因 goroutine 调度相差几毫秒，因此回看 30s 兜底，避免首段被丢弃。
// 30s 远小于同路流两次录制之间的间隔，不会混入上一场的段。
const segmentLookbackSlack = 30 * time.Second

// collectMergeSegments 返回 since 之后、指定流、已定稿的 mp4 录像段，按开始时间升序。
// mp4 与 fmp4 都是可合并的 MP4 容器：Type 由 normalizeMP4RecordType 产生，可能是二者之一。
// 时间窗口用 created_at 而不是 start_time：首段 StartTime 可能略早于 since（开片与登记
// 合并意图存在竞态），按 start_time 过滤会静默丢掉开场；created_at 用回看容差兜底。
//
// end_time > start_time 排除「已写 end_time 但未真正定稿」的段：fmp4 开片即写入
// EndTime=StartTime（见 DefaultRecorder.CreateStream），此时分段仍在写入，不能参与
// 合并；progressive 段的 end_time 为 NULL，已被前一个条件排除。
//
// limit > 0 时只取 limit+1 行（多取一行供调用方判断是否超限），避免异常时间窗
// 一次 materialize 上千行；limit <= 0 表示不限制。
func collectMergeSegments(db *gorm.DB, streamPath string, since time.Time, limit int) ([]m7s.RecordStream, error) {
	query := db.Where(
		"stream_path = ? AND type IN ? AND created_at >= ? AND end_time IS NOT NULL AND end_time > start_time",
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

// 磁盘空间安全系数：本地分支只落一份合并产物（1.2 倍段总大小）；对象存储分支
// 需要同时容纳段下载副本与合并产物（2.2 倍）。宁可多算，空间不足时放弃合并。
const (
	localMergeDiskFactor  = 1.2
	objectMergeDiskFactor = 2.2
)

// mergeSettings 是执行合并所需的配置快照。plugin 为空（测试）时全为零值：
// FFmpegPath 空 → 用 PATH 里的 ffmpeg；TempDir 空 → 系统临时目录；Timeout 0 → 不超时。
type mergeSettings struct {
	FFmpegPath   string
	TempDir      string
	Timeout      time.Duration
	KeepSegments bool
}

// settings 读取合并配置。队列/插件未接好时返回零值，不 panic。
func (q *SegmentMergeQueue) settings() mergeSettings {
	if q == nil || q.plugin == nil {
		return mergeSettings{}
	}
	m := q.plugin.RecordConfig.AutoResume.Merge
	return mergeSettings{
		FFmpegPath:   m.FFmpegPath,
		TempDir:      m.TempDir,
		Timeout:      m.Timeout,
		KeepSegments: m.KeepSegments,
	}
}

// resolveStorage 解析段所在的存储后端。生产走 Server.GetStorageForType；
// 测试可经 storageResolver 注入（无需启动完整存储注册表）。
func (q *SegmentMergeQueue) resolveStorage(storageType string) (storage.Storage, error) {
	if q.storageResolver != nil {
		return q.storageResolver(storageType)
	}
	if q.plugin == nil || q.plugin.Server == nil {
		return nil, fmt.Errorf("storage resolver not configured")
	}
	return q.plugin.Server.GetStorageForType(storageType)
}

// mergeAndReplace 执行「下载 → ffmpeg 拼接 → 上传覆盖首段 → DB 事务 → 删除其余段对象」。
//
// 安全边界（本任务最重要的约束）：在合并产物成功替换首段之前，绝不触碰任何原段
// 对象。DB 事务先于删除对象：DB 失败时其余原对象仍在，只是首段已被合并内容替换
// （行上的 end_time/duration 暂时陈旧，但不会指向不存在的文件）；反过来先删对象
// 再改 DB，一旦 DB 失败就是行指向已删除文件，播放直接坏。
//
// 本地分支不用 CreateFile（它会立即 O_TRUNC 目标文件，中途失败就毁掉首段），
// 而是让 ffmpeg 输出到目标目录下的隐藏临时文件，成功后 os.Rename 原子替换；
// 对象存储分支用 CreateFile + TempFileFinalizer/io.Copy 上传，上传失败时远端
// 对象不变。任一步失败都返回错误，由调用方（Go）告警并保留原状。
func (t *SegmentMergeTask) mergeAndReplace(ctx context.Context, segs []m7s.RecordStream) error {
	if t.queue == nil {
		return fmt.Errorf("segment merge: queue not initialized")
	}
	if len(segs) < 2 {
		return fmt.Errorf("segment merge: 至少需要 2 段，实得 %d 段", len(segs))
	}
	db := t.queue.pluginDB()
	if db == nil {
		return fmt.Errorf("segment merge: database not configured")
	}
	cfg := t.queue.settings()
	if cfg.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
	}

	// 先按段解析存储并做能力判定，再读取任何文件大小：能力缺失时整体放弃，
	// 不产生任何存储调用（包括只读的 GetSize）。
	storages := make([]storage.Storage, len(segs))
	for i, seg := range segs {
		st, err := t.queue.resolveStorage(seg.StorageType)
		if err != nil {
			return fmt.Errorf("segment merge: 解析存储 %q 失败: %w", seg.StorageType, err)
		}
		storages[i] = st
	}
	// 分支由首段的存储决定，其余段必须同类型（shouldMerge 已保证 storage_type
	// 一致，这里仍按解析结果复核，防止注入的 resolver 返回混合后端）。对象存储
	// 分支还要求每一段都能下载到本地，否则整体放弃，不产生任何写操作。
	_, useLocal := storages[0].(*storage.LocalStorage)
	for i, st := range storages {
		_, isLocal := st.(*storage.LocalStorage)
		if isLocal != useLocal {
			return fmt.Errorf("segment merge: 段的存储类型不一致，无法合并")
		}
		if !useLocal {
			if _, ok := st.(storage.Downloader); !ok {
				return fmt.Errorf("segment merge: 存储 %q 不支持下载，无法合并", segs[i].StorageType)
			}
		}
	}

	var totalSize int64
	for i, seg := range segs {
		size, err := storages[i].GetSize(ctx, seg.FilePath)
		if err != nil {
			return fmt.Errorf("segment merge: 读取段 %q 大小失败: %w", seg.FilePath, err)
		}
		if size > 0 {
			totalSize += size
		}
	}

	if useLocal {
		return t.mergeLocal(ctx, cfg, segs, storages, totalSize)
	}
	return t.mergeObjectStorage(ctx, cfg, segs, storages, totalSize)
}

// pluginDB 返回插件数据库；插件未接好时返回 nil（mergeAndReplace 据此拒绝合并）。
func (q *SegmentMergeQueue) pluginDB() *gorm.DB {
	if q == nil || q.plugin == nil {
		return nil
	}
	return q.plugin.DB
}

// mergeLocal 在本地存储上执行合并：ffmpeg 直接读原文件（只读），产物写在首段
// 同目录的隐藏临时文件里，成功后 rename 原子替换首段；失败时目标文件全程未被触碰。
func (t *SegmentMergeTask) mergeLocal(ctx context.Context, cfg mergeSettings, segs []m7s.RecordStream, storages []storage.Storage, totalSize int64) error {
	target := storages[0].(*storage.LocalStorage).GetFullPath(segs[0].FilePath, segs[0].StorageLevel)
	inputs := make([]string, len(segs))
	for i, seg := range segs {
		inputs[i] = storages[i].(*storage.LocalStorage).GetFullPath(seg.FilePath, seg.StorageLevel)
	}
	targetDir := filepath.Dir(target)
	if err := t.checkMergeDiskSpace(targetDir, totalSize, localMergeDiskFactor); err != nil {
		return err
	}

	merged, err := createMergeTempFile(targetDir)
	if err != nil {
		return err
	}
	// 未成功 rename 前临时产物都归本任务，必须删除；rename 成功后路径已不存在。
	replaced := false
	defer func() {
		if !replaced {
			if rmErr := os.Remove(merged); rmErr != nil && !os.IsNotExist(rmErr) {
				t.Warn("segment merge: remove temp file failed", "path", merged, "error", rmErr)
			}
		}
	}()

	if err := t.runMerger(ctx, cfg, inputs, merged); err != nil {
		return err
	}
	duration := t.mergedDuration(ctx, cfg, merged, segs)
	if err := os.Rename(merged, target); err != nil {
		return fmt.Errorf("segment merge: 替换首段文件失败: %w", err)
	}
	replaced = true
	return t.applyMergeResult(ctx, cfg, segs, storages, duration)
}

// mergeObjectStorage 在对象存储上执行合并：逐段下载到本次任务独占的临时目录，
// ffmpeg 拼接后上传覆盖首段，最后删除其余段对象。
func (t *SegmentMergeTask) mergeObjectStorage(ctx context.Context, cfg mergeSettings, segs []m7s.RecordStream, storages []storage.Storage, totalSize int64) error {
	tempDir, err := os.MkdirTemp(cfg.TempDir, "m7s-merge-*")
	if err != nil {
		return fmt.Errorf("segment merge: 创建临时目录失败: %w", err)
	}
	// 只删除本任务创建的目录，绝不触碰 s3 的 s3writer_*.tmp 等既有残留。
	defer func() {
		if rmErr := os.RemoveAll(tempDir); rmErr != nil {
			t.Warn("segment merge: remove temp dir failed", "dir", tempDir, "error", rmErr)
		}
	}()
	if err := t.checkMergeDiskSpace(tempDir, totalSize, objectMergeDiskFactor); err != nil {
		return err
	}

	inputs := make([]string, len(segs))
	for i, seg := range segs {
		dst := filepath.Join(tempDir, fmt.Sprintf("seg-%d.mp4", i))
		if err := storages[i].(storage.Downloader).DownloadTo(ctx, seg.FilePath, dst); err != nil {
			return fmt.Errorf("segment merge: 下载段 %q 失败: %w", seg.FilePath, err)
		}
		inputs[i] = dst
	}

	merged := filepath.Join(tempDir, "merged.mp4")
	if err := t.runMerger(ctx, cfg, inputs, merged); err != nil {
		return err
	}
	duration := t.mergedDuration(ctx, cfg, merged, segs)
	if err := uploadMergedFile(ctx, storages[0], segs[0].FilePath, merged); err != nil {
		return err
	}
	return t.applyMergeResult(ctx, cfg, segs, storages, duration)
}

// checkMergeDiskSpace 按段总大小与安全系数检查目标目录可用空间。
// GetDiskFreeBytes 不支持时（Windows）告警后继续，与 upload_manager 同策略：
// 合并本身仍会因写入失败而中止，不会产出损坏的首段。
func (t *SegmentMergeTask) checkMergeDiskSpace(dir string, totalSize int64, factor float64) error {
	if totalSize <= 0 {
		return nil
	}
	need := uint64(float64(totalSize)*factor) + 1
	free, err := storage.GetDiskFreeBytes(dir)
	if err != nil {
		t.Warn("segment merge: disk free check unavailable, continuing", "dir", dir, "error", err)
		return nil
	}
	if free < need {
		return fmt.Errorf("segment merge: 磁盘空间不足，可用 %d 字节 < 需要 %d 字节", free, need)
	}
	return nil
}

// createMergeTempFile 在 dir 下创建一个唯一的隐藏 mp4 临时路径。ffmpeg 会用 -y
// 覆盖这个空文件；先建文件是为了拿到不会与并发任务冲突的名字。
func createMergeTempFile(dir string) (string, error) {
	f, err := os.CreateTemp(dir, ".merge-*.mp4")
	if err != nil {
		return "", fmt.Errorf("segment merge: 创建合并临时文件失败: %w", err)
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		os.Remove(name)
		return "", fmt.Errorf("segment merge: 关闭合并临时文件失败: %w", err)
	}
	return name, nil
}

// runMerger 选择执行器：注入的 runner 优先；生产用 ffmpegRunner（FFmpegPath 为空时
// 回退到 PATH 里的 ffmpeg）。
func (t *SegmentMergeTask) runMerger(ctx context.Context, cfg mergeSettings, inputs []string, output string) error {
	var runner mergeRunner = ffmpegRunner{path: cfg.FFmpegPath}
	if t.queue != nil && t.queue.runner != nil {
		runner = t.queue.runner
	}
	if err := runner.run(ctx, inputs, output); err != nil {
		return fmt.Errorf("segment merge: ffmpeg 合并失败: %w", err)
	}
	return nil
}

// mergedDuration 读取合并产物时长；ffprobe 不可用或解析失败时退化为段首末时间差
// 的秒数。ffprobe 缺失绝不能导致合并失败（模板只配置 ffmpeg，不保证有 ffprobe）。
func (t *SegmentMergeTask) mergedDuration(ctx context.Context, cfg mergeSettings, merged string, segs []m7s.RecordStream) time.Duration {
	d, err := probeMergeDuration(ctx, cfg.FFmpegPath, merged)
	if err == nil {
		return d
	}
	t.Warn("segment merge: probe merged duration failed, using segment timestamps",
		"streamPath", t.streamPath, "error", err)
	d = segs[len(segs)-1].EndTime.Sub(segs[0].StartTime)
	if d < 0 {
		d = 0
	}
	return d
}

// applyMergeResult 先在一个事务里更新首段行、软删其余行，再删除其余段对象。
// 顺序不可颠倒：DB 失败时对象仍在（只是多占空间）；反过来会让行指向已删除的文件。
// 删除对象失败只告警不失败——合并结果已生效，残留对象不影响正确性。
func (t *SegmentMergeTask) applyMergeResult(ctx context.Context, cfg mergeSettings, segs []m7s.RecordStream, storages []storage.Storage, duration time.Duration) error {
	first := segs[0]
	last := segs[len(segs)-1]
	ids := make([]uint, 0, len(segs)-1)
	for _, seg := range segs[1:] {
		ids = append(ids, seg.ID)
	}
	err := t.queue.pluginDB().Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&m7s.RecordStream{}).Where("id = ?", first.ID).Updates(map[string]any{
			"end_time": last.EndTime,
			"duration": durationSeconds(duration),
		}).Error; err != nil {
			return fmt.Errorf("update first segment: %w", err)
		}
		if err := tx.Delete(&m7s.RecordStream{}, ids).Error; err != nil {
			return fmt.Errorf("delete merged segments: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("segment merge: 更新数据库失败: %w", err)
	}

	if cfg.KeepSegments {
		t.Info("segment merge: keeping original segment objects", "streamPath", t.streamPath, "segments", len(ids))
		return nil
	}
	for i := 1; i < len(segs); i++ {
		seg := segs[i]
		if err := deleteSegmentObject(ctx, storages[i], seg); err != nil {
			t.Warn("segment merge: delete original segment failed",
				"streamPath", t.streamPath, "filePath", seg.FilePath, "error", err)
		}
	}
	return nil
}

// deleteSegmentObject 删除单个原段对象。
// 本地存储走带路径校验的入口：绝对路径历史数据用 RemoveWithin（限定在存储根内），
// 相对路径按 storage_level 区分主/备目录；对象存储直接 Delete。
func deleteSegmentObject(ctx context.Context, st storage.Storage, seg m7s.RecordStream) error {
	if local, ok := st.(*storage.LocalStorage); ok {
		if filepath.IsAbs(seg.FilePath) {
			return local.RemoveWithin(seg.FilePath)
		}
		return local.DeleteFromStorageLevel(ctx, seg.FilePath, seg.StorageLevel)
	}
	return st.Delete(ctx, seg.FilePath)
}

// uploadMergedFile 用合并产物覆盖首段对象。
//
// 优先 FinalizeFromTemp（S3/OSS/COS 接管本地文件，省一次全量回拷）；不支持时
// io.Copy + Close。任何失败都只能用 Discarder 收尾：对象存储的 Close 会触发上传，
// 对已 O_TRUNC/空的文件 Close 会用空内容覆盖掉完好的首段对象。
func uploadMergedFile(ctx context.Context, st storage.Storage, objectPath, merged string) error {
	f, err := st.CreateFile(ctx, objectPath)
	if err != nil {
		return fmt.Errorf("segment merge: 打开首段目标失败: %w", err)
	}
	if finalizer, ok := f.(storage.TempFileFinalizer); ok {
		if err := finalizer.FinalizeFromTemp(merged); err != nil {
			discardStorageFile(f)
			return fmt.Errorf("segment merge: 接管合并产物失败: %w", err)
		}
	} else if err := copyFileToStorageFile(merged, f); err != nil {
		discardStorageFile(f)
		return err
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("segment merge: 上传合并产物失败: %w", err)
	}
	return nil
}

// discardStorageFile 尽力丢弃未完成的写入（不上传）；后端不支持 Discarder 时保留
// 句柄不动——宁可泄漏一个句柄，也不能让 Close 把不完整内容传上去。
func discardStorageFile(f storage.File) {
	if d, ok := f.(storage.Discarder); ok {
		_ = d.Discard()
	}
}

// copyFileToStorageFile 把本地文件完整写入 storage.File。
func copyFileToStorageFile(src string, f storage.File) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("segment merge: 打开合并产物失败: %w", err)
	}
	defer in.Close()
	if _, err := io.Copy(f, in); err != nil {
		return fmt.Errorf("segment merge: 写入合并产物失败: %w", err)
	}
	return nil
}

// durationSeconds 把时长转换为 record_streams.duration（秒，uint32）。
// 负数/零归零；超出 uint32 上限时饱和，避免溢出回绕成极小时长。
func durationSeconds(d time.Duration) uint32 {
	if d <= 0 {
		return 0
	}
	seconds := int64(d.Round(time.Second) / time.Second)
	if seconds <= 0 {
		return 0
	}
	const maxUint32 = int64(^uint32(0))
	if seconds > maxUint32 {
		return ^uint32(0)
	}
	return uint32(seconds)
}
