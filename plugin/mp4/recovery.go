package plugin_mp4

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	task "github.com/eanfs/gotask"
	"gorm.io/gorm"
	"m7s.live/v5"
	mp4 "m7s.live/v5/plugin/mp4/pkg"
	"m7s.live/v5/plugin/mp4/pkg/box"
)

// RecordRecoveryTask 从录像文件中恢复数据库记录的任务
type RecordRecoveryTask struct {
	task.Task
	DB     *gorm.DB
	plugin *MP4Plugin
}

// RecoveryStats 恢复统计信息。
//
// Scanned 是本次扫描到的待恢复文件数（含最终失败/跳过的）；Recovered/Failed/
// Skipped 是逐文件结果；Errors 按文件包装路径，便于 API 展示与排障。
// Skipped 也包含「扫描后被正常清理」的 sidecar（sidecar 自身 open/rename
// 返回 ENOENT 的竞态）：它们既不算失败也不进 Errors，只作为跳过计数，见
// IndexRecoveryTask.recoverSidecar。媒体/产物的 ENOENT 不算此列，仍计失败。
// BareTmp 是没有伴随索引的 s3writer_*.tmp 数量——Task 7 才处理这类文件，
// 当前只统计并记日志。
type RecoveryStats struct {
	Scanned   int
	Recovered int
	Failed    int
	Skipped   int
	BareTmp   int
	Errors    []error
}

// merge 合并另一轮扫描的统计（DB 补录 + 索引定稿）。
func (s *RecoveryStats) merge(other RecoveryStats) {
	s.Scanned += other.Scanned
	s.Recovered += other.Recovered
	s.Failed += other.Failed
	s.Skipped += other.Skipped
	s.BareTmp += other.BareTmp
	s.Errors = append(s.Errors, other.Errors...)
}

// Start 保留旧行为：仅做 DB 补录扫描。索引定稿由 IndexRecoveryTask 统一驱动。
func (t *RecordRecoveryTask) Start() error {
	_, err := t.RunBackfill()
	return err
}

// recordOutputDirs 返回配置中的录像输出目录：onpub 各规则的文件目录 + 事件
// 录像目录。索引定稿扫描（defaultDirs）与 DB 补录（RunBackfill）必须看到同一
// 组目录，否则两条路径的覆盖范围会静默分叉。
func (p *MP4Plugin) recordOutputDirs() []string {
	if p == nil {
		return nil
	}
	var dirs []string
	if common := p.GetCommonConf(); common != nil {
		for _, conf := range common.OnPub.Record {
			if conf.FilePath != "" {
				dirs = append(dirs, filepath.Dir(conf.FilePath))
			}
		}
	}
	if p.EventRecordFilePath != "" {
		dirs = append(dirs, filepath.Dir(p.EventRecordFilePath))
	}
	return dirs
}

// RunBackfill 从文件系统中恢复数据库记录（不处理 sidecar 定稿）。
// 带伴随索引的 .mp4 由 IndexRecoveryTask 负责：这里的扫描会跳过它们，
// 避免半成品文件被 demux 失败污染统计。
func (t *RecordRecoveryTask) RunBackfill() (RecoveryStats, error) {
	if t.DB == nil {
		t.Info("No database configured, skipping record DB recovery")
		return RecoveryStats{}, nil
	}
	// 获取所有录像目录（与索引定稿扫描共用同一份枚举）
	recordDirs := t.plugin.recordOutputDirs()

	if len(recordDirs) == 0 {
		t.Info("No record directories configured, skipping recovery")
		return RecoveryStats{}, nil
	}

	stats := RecoveryStats{}

	// 遍历所有录像目录，收集所有错误而不是在第一个错误时停止
	for _, dir := range recordDirs {
		dirStats, err := t.scanDirectory(dir)
		stats.merge(dirStats)

		if err != nil {
			stats.Errors = append(stats.Errors, fmt.Errorf("failed to scan directory %s: %w", dir, err))
		}
	}

	// 记录统计信息
	t.Info("Record DB recovery completed",
		"scanned", stats.Scanned,
		"recovered", stats.Recovered,
		"failed", stats.Failed,
		"skipped", stats.Skipped,
		"errors", len(stats.Errors))

	// 如果有错误，返回一个汇总错误
	if len(stats.Errors) > 0 {
		var errorMsgs []string
		for _, err := range stats.Errors {
			errorMsgs = append(errorMsgs, err.Error())
		}
		return stats, fmt.Errorf("recovery completed with %d errors: %s", len(stats.Errors), strings.Join(errorMsgs, "; "))
	}

	return stats, nil
}

// scanDirectory 扫描目录中的MP4文件
func (t *RecordRecoveryTask) scanDirectory(dir string) (RecoveryStats, error) {
	t.Info("Scanning directory for MP4 files", "directory", dir)

	stats := RecoveryStats{}

	// 递归遍历目录
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			t.Error("Error accessing path", "path", path, "error", err)
			stats.Errors = append(stats.Errors, fmt.Errorf("failed to access path %s: %w", path, err))
			return nil // 继续遍历
		}

		// 跳过目录
		if info.IsDir() {
			// 合并临时目录（m7s-merge-*）里是下载副本与拼接中间产物，不是录像；
			// 崩溃残留不得被恢复扫描登记成录像（B7）。
			if isMergeTempDirName(info.Name()) {
				return filepath.SkipDir
			}
			return nil
		}

		// 合并临时产物（createMergeTempFile 的 ".merge-*.mp4"）不是录像：
		// 「ffmpeg 已完成、rename 前」崩溃会留下完整 mp4，恢复扫描不得为它登记
		// 新录像（否则同一场会出现重复行）。同时回收超过 mergeTempDirMaxAge 的
		// 残留，避免崩溃产物在录像目录里无界堆积（路径来自 Walk 的 Lstat，
		// 只删普通文件，不跟随符号链接）。
		if strings.HasPrefix(info.Name(), ".merge-") {
			if strings.HasSuffix(info.Name(), ".mp4") && info.Mode().IsRegular() &&
				time.Since(info.ModTime()) > mergeTempDirMaxAge {
				if err := os.Remove(path); err != nil {
					t.Warn("segment merge: remove stale merge artifact failed", "path", path, "error", err)
				} else {
					t.Info("segment merge: removed stale merge artifact",
						"path", path, "age", time.Since(info.ModTime()))
				}
			}
			stats.Skipped++
			return nil
		}

		// 只处理MP4文件
		if !strings.HasSuffix(strings.ToLower(path), ".mp4") {
			return nil
		}

		stats.Scanned++

		// 带伴随索引的文件由 IndexRecoveryTask 定稿；此时 mp4 还没有 moov，
		// demux 必然失败，跳过它避免把正常恢复流程记成失败。
		if hasIndexSidecar(path) {
			stats.Skipped++
			return nil
		}

		// 检查文件是否已经有记录
		var count int64
		if err := t.DB.Model(&m7s.RecordStream{}).Where("file_path = ?", path).Count(&count).Error; err != nil {
			t.Error("Failed to check existing record", "file", path, "error", err)
			stats.Failed++
			stats.Errors = append(stats.Errors, fmt.Errorf("failed to check existing record for %s: %w", path, err))
			return nil
		}

		if count > 0 {
			// 已有记录，跳过
			stats.Skipped++
			return nil
		}

		// 解析MP4文件并创建记录
		if err := t.recoverRecordFromFile(path); err != nil {
			stats.Failed++
			stats.Errors = append(stats.Errors, fmt.Errorf("failed to recover record from %s: %w", path, err))
		} else {
			stats.Recovered++
		}
		return nil
	})

	if err != nil {
		t.Error("Error walking directory", "directory", dir, "error", err)
		return stats, fmt.Errorf("failed to walk directory %s: %w", dir, err)
	}

	return stats, nil
}

// recoverRecordFromFile 从MP4文件中恢复记录
func (t *RecordRecoveryTask) recoverRecordFromFile(filePath string) error {
	t.Info("Recovering record from file", "file", filePath)

	// 打开文件
	file, err := os.Open(filePath)
	if err != nil {
		t.Error("Failed to open MP4 file", "file", filePath, "error", err)
		return fmt.Errorf("failed to open MP4 file %s: %w", filePath, err)
	}
	defer file.Close()

	// 创建解析器
	demuxer := mp4.NewDemuxer(file)
	err = demuxer.Demux()
	if err != nil {
		t.Error("Failed to demux MP4 file", "file", filePath, "error", err)
		return fmt.Errorf("failed to demux MP4 file %s: %w", filePath, err)
	}

	// 提取文件信息
	fileInfo, err := file.Stat()
	if err != nil {
		t.Error("Failed to get file info", "file", filePath, "error", err)
		return fmt.Errorf("failed to get file info for %s: %w", filePath, err)
	}

	// 尝试从MP4文件中提取流路径，如果没有则从文件名和路径推断
	streamPath := extractStreamPathFromMP4(demuxer)
	if streamPath == "" {
		streamPath = inferStreamPathFromFilePath(filePath)
	}

	// 创建记录
	record := m7s.RecordStream{
		FilePath:   filePath,
		StreamPath: streamPath,
		Type:       "mp4",
	}

	// 设置开始和结束时间
	record.StartTime = fileInfo.ModTime().Add(-estimateDurationFromFile(demuxer))
	record.EndTime = fileInfo.ModTime()

	// 提取编解码器信息
	for _, track := range demuxer.Tracks {
		forcc := box.GetCodecNameWithCodecId(track.Cid)
		if track.Cid.IsAudio() {
			record.AudioCodec = string(forcc[:])
		} else if track.Cid.IsVideo() {
			record.VideoCodec = string(forcc[:])
		}
	}

	// 保存记录到数据库
	err = t.DB.Create(&record).Error
	if err != nil {
		t.Error("Failed to save record to database", "file", filePath, "error", err)
		return fmt.Errorf("failed to save record to database for %s: %w", filePath, err)
	}

	t.Info("Successfully recovered record", "file", filePath, "streamPath", streamPath)
	return nil
}

// extractStreamPathFromMP4 从MP4文件中提取流路径
func extractStreamPathFromMP4(demuxer *mp4.Demuxer) string {
	// 尝试从MP4文件的用户数据中提取流路径
	moov := demuxer.GetMoovBox()
	if moov != nil && moov.UDTA != nil {
		for _, entry := range moov.UDTA.Entries {
			if entry.Type() == box.TypeALB {
				return entry.(*box.TextDataBox).Text
			}
		}
	}
	return ""
}

// inferStreamPathFromFilePath 从文件路径推断流路径
func inferStreamPathFromFilePath(filePath string) string {
	// 从文件路径中提取可能的流路径
	// 这里使用简单的启发式方法，实际应用中可能需要更复杂的逻辑
	base := filepath.Base(filePath)
	ext := filepath.Ext(base)
	name := strings.TrimSuffix(base, ext)

	// 如果文件名是时间戳，尝试从父目录获取流名称
	if _, err := time.Parse("20060102150405", name); err == nil || isNumeric(name) {
		dir := filepath.Base(filepath.Dir(filePath))
		if dir != "" && dir != "." {
			return dir
		}
	}

	return name
}

// isNumeric 检查字符串是否为数字
func isNumeric(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return len(s) > 0
}

// estimateDurationFromFile 估计文件的持续时间
func estimateDurationFromFile(demuxer *mp4.Demuxer) time.Duration {
	var maxDuration uint32

	for _, track := range demuxer.Tracks {
		if len(track.Samplelist) > 0 {
			lastSample := track.Samplelist[len(track.Samplelist)-1]
			durationMs := lastSample.Timestamp * 1000 / uint32(track.Timescale)
			if durationMs > maxDuration {
				maxDuration = durationMs
			}
		}
	}

	return time.Duration(maxDuration) * time.Millisecond
}
