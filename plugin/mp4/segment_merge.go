package plugin_mp4

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"
	"m7s.live/v5"
	"m7s.live/v5/pkg/config"
	"m7s.live/v5/pkg/storage"
	mp4pkg "m7s.live/v5/plugin/mp4/pkg"
)

// segmentLookbackSlack 是段收集 created_at 下界的历史回看容差，只作为粗筛保留。
//
// 真正的会话归属由两层结构性守卫保证：
//   - since 取本次录制启动前捕获的 cutoff（auto_resume.go），恒早于本场首段；
//   - collectMergeSegments 要求 end_time > since：上一场会话的段必然在 cutoff
//     之前结束，无论时钟粒度如何都进不了本场窗口（created_at 可能只到秒级，
//     仅靠时间窗会把紧邻上一场的段收进来，混进本场合并集并被删除）。
//
// 因此这里的 2s 只吸收时间列粒度，不再承担「跨会话隔离」职责；不要放宽。
const segmentLookbackSlack = 2 * time.Second

// mergeRecordType 是唯一可合并的录像类型：progressive mp4。
//
// 不合并 fmp4：其 maybeFlushProgress 每 10s 推进 end_time/duration，录制中的行
// 也满足「end_time 非空且大于 start_time」，没有可靠定稿判据；容器形态也与
// ffmpeg concat 产出的 moov-first progressive MP4 不一致。progressive mp4 的
// end_time 只在本地 trailer 重写、对象上传、延迟 DB 写入全部完成后才落库，
// 因此 end_time IS NOT NULL 就是可靠的定稿信号。
const mergeRecordType = "mp4"

// errMergeNotCommitted 表示「首段已被本次合并替换（本地 rename / 对象上传成功），
// 但 DB 事务未完成」。标记文件仍在，用同一窗口重试只会走收敛路径（补 DB、删余段），
// 不会重复拼接；调用方据此把请求重登记到待合并表，其余错误不重试。
var errMergeNotCommitted = errors.New("segment merge: first segment replaced but DB not committed")

// errMergeMarkerCorrupt 表示首段旁的 .merge.json 存在但内容无法解析。它不是
// 存储层错误（文件成功读到了），不能按 stage=download 发存储告警；调用方只记
// Error 并跳过本次合并，交人工核对/删除标记。
var errMergeMarkerCorrupt = errors.New("segment merge: merge marker corrupt")

// mergeStageError 给「存储层/DB 失败」标注发生阶段（download/produce/commit/
// delete）。C1 的告警分类依赖它：只有这些错误才发 AlarmStorageException；
// ffmpeg/ffprobe/标记不匹配等属于内容或配置问题，只记 Error 日志。
type mergeStageError struct {
	stage string
	err   error
}

func (e *mergeStageError) Error() string { return e.stage + ": " + e.err.Error() }
func (e *mergeStageError) Unwrap() error { return e.err }

// mergeStage 把 err 标注为指定阶段；err 为 nil 时返回 nil。
func mergeStage(stage string, err error) error {
	if err == nil {
		return nil
	}
	return &mergeStageError{stage: stage, err: err}
}

// mergeStageOf 返回错误链里的第一个阶段标注。
func mergeStageOf(err error) (string, bool) {
	var se *mergeStageError
	if errors.As(err, &se) {
		return se.stage, true
	}
	return "", false
}

const (
	mergeStageDownload = "download"
	mergeStageProduce  = "produce"
	mergeStageCommit   = "commit"
	mergeStageDelete   = "delete"
)

// collectMergeSegments 返回 [since, until] 窗口内、指定流、已定稿的 progressive
// mp4 段，按开始时间升序。
// 时间窗口用 created_at 而不是 start_time：首段 StartTime 可能略早于 since（开片与登记
// 合并意图存在竞态），按 start_time 过滤会静默丢掉开场；created_at 用回看容差兜底。
// until 是上界（本次录制意图被删除的时刻），零值表示无上界。有上界时用裸值、
// 不加容差：下一场录制在意图结束后立刻开片，加容差就会把新会话的首段并进旧会话
// （跨会话合并会删掉新会话的行与对象）。已知窄场景：开片入库失败、由延迟闭包以
// INSERT 补写时 created_at 是补写时刻而非开片时刻，可能晚于 until，导致该段被
// 自己的窗口排除（需要开片入库失败 + 对象存储延迟写库同时发生）。
// end_time > start_time 排除零时长行（无样本也会写 end_time）：只合 mp4 时该判据
// 是安全的，且能避免把空段送进 ffmpeg。
//
// limit > 0 时只取 limit+1 行（多取一行供调用方判断是否超限），避免异常时间窗
// 一次 materialize 上千行；limit <= 0 表示不限制。
func collectMergeSegments(db *gorm.DB, streamPath string, since, until time.Time, limit int) ([]m7s.RecordStream, error) {
	query := db.Where(
		"stream_path = ? AND type = ? AND created_at >= ? AND end_time IS NOT NULL AND end_time > start_time",
		streamPath, mergeRecordType, since.Add(-segmentLookbackSlack),
	)
	// 会话归属守卫（结构性，抗时间列粒度）：本场所有段都在 since 之后结束，
	// 上一场会话的段必然在 since 之前结束。只有 created_at 窗口时，秒级精度
	// 列会让紧邻上一场的段（以及回看容差窗口内的段）混进来，以旧段为首段合并
	// 并删除新会话的行与对象。
	if !since.IsZero() {
		query = query.Where("end_time > ?", since)
	}
	if !until.IsZero() {
		query = query.Where("created_at <= ?", until)
	}
	if limit > 0 {
		query = query.Limit(limit + 1)
	}
	var segs []m7s.RecordStream
	err := query.Order("start_time ASC, id ASC").Find(&segs).Error
	return segs, err
}

// countUnsettledMergeSegments 返回窗口内尚未定稿（end_time 为空）的段数，
// 窗口与 collectMergeSegments 完全相同（created_at 回看容差 + until 上界）。
//
// 用途：判断这一场的所有段是否都已「落定」。progressive MP4 的行在开片时插入
// （end_time 为空），要等 trailer 重写 + 对象上传成功后的延迟写库才写入
// end_time。窗口内还有这样的行，说明最后一段（或补传中的段）尚未收尾：此时
// 合并会漏掉它，而它随后定稿成一个独立文件，永远不会再参与本场合并。
//
// 只看 end_time 是否为空，不要求 end_time > start_time：零时长段（一帧/空段）
// 已定稿但不可合并，collectMergeSegments 会把它排除；若把它算作未定稿，它会
// 永远阻塞本场合并。type 过滤与 collect 一致（只关心 progressive MP4）。
//
// 返回计数与错误；db 与窗口都由调用方给出，不在此处兜底。
func countUnsettledMergeSegments(db *gorm.DB, streamPath string, since, until time.Time) (int64, error) {
	var n int64
	query := db.Model(&m7s.RecordStream{}).Where(
		"stream_path = ? AND type = ? AND created_at >= ? AND end_time IS NULL",
		streamPath, mergeRecordType, since.Add(-segmentLookbackSlack),
	)
	if !until.IsZero() {
		query = query.Where("created_at <= ?", until)
	}
	err := query.Count(&n).Error
	return n, err
}

// normalizeMergeFilePath 把段路径规范化为去重用的键。DB 里可能同时存在
// "cam/a.mp4" 与 "./cam/a.mp4"（或分隔符写法不同）这类历史数据；只按原始字符串
// 去重会让删除「其余段」删掉刚被合并产物替换的首段文件。删除/校验侧最终会经
// objectRelPath/LocateWithin 归一化，这里用同一套词法规则做前置去重。
func normalizeMergeFilePath(path string) string {
	return filepath.ToSlash(filepath.Clean(strings.ReplaceAll(path, `\`, "/")))
}

// normalizeMergeBaseDir 规范化录制输出目录；"."（未指定目录）归一为空串。
func normalizeMergeBaseDir(dir string) string {
	n := normalizeMergeFilePath(dir)
	if n == "." {
		return ""
	}
	return n
}

// shouldMerge 判定一组段是否需要合并：>=2 段、全部是 progressive mp4、
// storage_type 非空且一致、file_path 非空且（规范化后）互不相同、目录一致，
// 且编码字段逐段与首段一致。
//
// file_path 去重是安全前提：两条记录指向同一路径时，删除「其余段」会删掉刚被
// 合并产物替换的首段文件，导致 DB 有行而文件消失。
//
// 段归属守卫（宁可不合，不可错合）：high 级事件录像绝不参与合并/删除；所有段必须
// 在同一目录（续录每段写同一目录，跨目录说明窗口里混进了不属于本场的段）；
// 编码字段必须一致（不同编码无法 concat copy，且说明段来自不同会话/设备）。
//
// 编码守卫允许某一侧为空（现场大量摄像头是纯视频，AudioCodec 为空），但要求：
//   - 所有段两侧都为空 → 不可验证，跳过（Enqueue 会升为 Warn，见 segment_merge_task.go）；
//   - 其余情况逐段与首段全等：某段有 audio codec、另一段为空即视为不一致。
func shouldMerge(segs []m7s.RecordStream) bool {
	if len(segs) < 2 {
		return false
	}
	storageType := segs[0].StorageType
	if storageType == "" {
		return false
	}
	first := segs[0]
	if first.AudioCodec == "" && first.VideoCodec == "" {
		// 编码字段全空：记录来自未填充编码的路径（恢复/旧数据），无法确认
		// 各段一致，不能冒险拼接并删除。
		return false
	}
	dir := path.Dir(normalizeMergeFilePath(first.FilePath))
	seen := make(map[string]struct{}, len(segs))
	for _, seg := range segs {
		if seg.Type != mergeRecordType || seg.FilePath == "" || seg.StorageType != storageType {
			return false
		}
		// high 级（重要事件）录像无法自动删除，合并会删除余段行与对象。
		if seg.RecordLevel == config.EventLevelHigh {
			return false
		}
		// 每个非空字段必须与首段全等；一侧有值另一侧为空同样是不一致。
		if seg.AudioCodec != first.AudioCodec || seg.VideoCodec != first.VideoCodec {
			return false
		}
		key := normalizeMergeFilePath(seg.FilePath)
		if _, dup := seen[key]; dup {
			return false
		}
		seen[key] = struct{}{}
		if path.Dir(key) != dir {
			return false
		}
	}
	return true
}

// mergeCodecFieldsUnverifiable 报告是否所有段的 audio/video 编码字段都为空：
// 这种记录无法验证一致性，shouldMerge 会跳过，调用方用它把跳过原因说清楚。
func mergeCodecFieldsUnverifiable(segs []m7s.RecordStream) bool {
	if len(segs) == 0 {
		return false
	}
	for _, seg := range segs {
		if seg.AudioCodec != "" || seg.VideoCodec != "" {
			return false
		}
	}
	return true
}

// shouldMergeInBaseDir 在 shouldMerge 之上追加「所有段落在本次录制的输出目录下」
// 的守卫。baseDir 来自录制意图的 conf.FilePath（规范化后）；空或 "." 表示未指定
// 目录，只依赖 shouldMerge 的同类目录判据。
func shouldMergeInBaseDir(segs []m7s.RecordStream, baseDir string) bool {
	if !shouldMerge(segs) {
		return false
	}
	return segmentsWithinBaseDir(segs, baseDir)
}

// segmentsWithinBaseDir 报告所有段的 file_path 是否落在 baseDir 下。baseDir 为空
// 或 "." 时不做限制（录制未指定输出目录）。
func segmentsWithinBaseDir(segs []m7s.RecordStream, baseDir string) bool {
	base := normalizeMergeFilePath(baseDir)
	if base == "" || base == "." {
		return true
	}
	for _, seg := range segs {
		p := normalizeMergeFilePath(seg.FilePath)
		if p != base && !strings.HasPrefix(p, base+"/") {
			return false
		}
	}
	return true
}

// sameMergeFilePath 比较两个 file_path 是否指向同一路径（规范化后）。
func sameMergeFilePath(a, b string) bool {
	return normalizeMergeFilePath(a) == normalizeMergeFilePath(b)
}

// 磁盘空间安全系数：本地分支只落一份合并产物（1.2 倍段总大小）；对象存储分支
// 需要同时容纳段下载副本与合并产物（2.2 倍）。宁可多算，空间不足时放弃合并。
const (
	localMergeDiskFactor  = 1.2
	objectMergeDiskFactor = 2.2
)

// mergeMarkerSuffix 是合并标记文件的后缀，与首段同存储、同 StorageLevel。
// 标记在替换首段前写入（记录 original_size 与参与合并的段身份），DB 事务成功且
// 余段删除后才删除。它让「上传/rename 成功但 DB 事务失败或进程崩溃」的残留可在
// 下一次合并时收敛：首段当前大小 != 标记里的 original_size 即说明首段已被替换，
// 只需补 DB 与删段。
const mergeMarkerSuffix = ".merge.json"

// markerPathFor 返回首段对应的合并标记路径（与首段同存储、同 StorageLevel）。
// 标记路径在合并执行与「重登记超限」的日志提示里共用，必须放在生产文件：只写在
// _test.go 里会让非测试构建（go build ./...）因未定义而断裂。
func markerPathFor(filePath string) string { return filePath + mergeMarkerSuffix }

// mergeMarkerSegment 是标记里记录的单个段身份（顺序与合并顺序一致，首元素是首段）。
// 收敛时必须逐段核对：若上次收敛失败后同一窗口又冒出新段，新段并未被合并进首段，
// 绝不能连同旧段一起删除（数据销毁）。
type mergeMarkerSegment struct {
	ID       uint      `json:"id"`
	FilePath string    `json:"file_path"`
	EndTime  time.Time `json:"end_time"`
}

// segmentMergeMarker 是合并标记的内容（v2）。OriginalSize 是替换前首段的字节数，
// Segments 是参与合并的段身份（首元素是首段），ExpectedDuration 是各段时长之和
// （秒），收敛时直接写回 DB 的 duration。
// 旧格式（只有 segment_ids）解码后 Segments 为空，视为「无法核对身份」。
type segmentMergeMarker struct {
	OriginalSize     int64                `json:"original_size"`
	Segments         []mergeMarkerSegment `json:"segments"`
	ExpectedDuration float64              `json:"expected_duration"`
	// AudioCodec 是合并产物的音频编码（仅在发生了转码时写入，如 G.711 →
	// AAC）。收敛路径据此修正 record_streams.audio_codec；旧标记无此字段时
	// 保持原值。
	AudioCodec string `json:"audio_codec,omitempty"`
}

// markerCoversFirstSegment 报告标记是否覆盖当前集合的首段。旧格式标记（无段身份）
// 一律返回 false：无法核对身份时只能保守处理，不得据 size 差异推断「已替换」。
// 身份必须同时核对 id、file_path 与 end_time：只比 id 时，行被复用/改写的场景
// 会让一个标记覆盖到从未参与合并的段。
func markerCoversFirstSegment(marker *segmentMergeMarker, first m7s.RecordStream) bool {
	if marker == nil || len(marker.Segments) == 0 {
		return false
	}
	ms := marker.Segments[0]
	return ms.ID == first.ID && sameMergeFilePath(ms.FilePath, first.FilePath) && ms.EndTime.Equal(first.EndTime)
}

// markerSegments 把段集合转换为标记里的身份列表。
func markerSegments(segs []m7s.RecordStream) []mergeMarkerSegment {
	out := make([]mergeMarkerSegment, len(segs))
	for i, seg := range segs {
		out[i] = mergeMarkerSegment{ID: seg.ID, FilePath: seg.FilePath, EndTime: seg.EndTime}
	}
	return out
}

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

// diskFreeBytes 返回目录可用空间；测试可注入 diskFree 替换真实的 statfs
// （D1 需要覆盖「空间不足」分支，且 Windows 上 GetDiskFreeBytes 恒返回错误）。
func (q *SegmentMergeQueue) diskFreeBytes(dir string) (uint64, error) {
	if q != nil && q.diskFree != nil {
		return q.diskFree(dir)
	}
	return storage.GetDiskFreeBytes(dir)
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

// pluginDB 返回插件数据库；插件未接好时返回 nil（mergeAndReplace 据此拒绝合并）。
func (q *SegmentMergeQueue) pluginDB() *gorm.DB {
	if q == nil || q.plugin == nil {
		return nil
	}
	return q.plugin.DB
}

// mergeAndReplace 执行「下载 → ffmpeg 拼接 → 上传覆盖首段 → DB 事务 → 删除其余段对象」。
//
// ctx 的取消与超时由调用方（Go，按 Merge.Timeout）约束；本函数不再自行套超时。
//
// 安全边界（本任务最重要的约束）：在合并产物成功替换首段之前，绝不触碰任何原段
// 对象。DB 事务先于删除对象：DB 失败时其余原对象仍在，只是首段已被合并内容替换
// （行上的 end_time/duration 暂时陈旧，但不会指向不存在的文件）；反过来先删对象
// 再改 DB，一旦 DB 失败就是行指向已删除文件，播放直接坏。
//
// 本地分支不用 CreateFile（它会立即 O_TRUNC 目标文件，中途失败就毁掉首段），
// 而是让 ffmpeg 输出到目标目录下的隐藏临时文件，成功后 os.Rename 原子替换；
// 对象存储分支用 CreateFile + TempFileFinalizer 上传，上传失败时远端对象不变。
//
// 返回 nil 也可能是「有意跳过」（能力缺失、已合并收敛）；只有真正的合并/上传/
// DB 失败才返回错误，由调用方（Go）告警。
func (t *SegmentMergeTask) mergeAndReplace(ctx context.Context, segs []m7s.RecordStream) error {
	if t.queue == nil {
		return fmt.Errorf("segment merge: queue not initialized")
	}
	if t.queue.pluginDB() == nil {
		return fmt.Errorf("segment merge: database not configured")
	}
	cfg := t.queue.settings()

	// 复核段集合前提（M7）：排序副本 + 与 Enqueue 同一套 shouldMerge 判据。
	// 触发方或注入的 collect 若给出乱序/重复/混类型/跨目录的段，这里直接拒绝，
	// 避免把错误的 end_time/duration 写进 DB 或删错对象。
	segs = append([]m7s.RecordStream(nil), segs...)
	sort.SliceStable(segs, func(i, j int) bool {
		if !segs[i].StartTime.Equal(segs[j].StartTime) {
			return segs[i].StartTime.Before(segs[j].StartTime)
		}
		return segs[i].ID < segs[j].ID
	})
	if len(segs) < 2 {
		return fmt.Errorf("segment merge: 至少需要 2 段，实得 %d 段", len(segs))
	}
	if !shouldMerge(segs) {
		if mergeCodecFieldsUnverifiable(segs) {
			return fmt.Errorf("segment merge: 所有段的 audio/video 编码字段均为空，无法验证一致性")
		}
		return fmt.Errorf("segment merge: 段集合不满足合并前提（类型/存储/路径/编码/目录/去重）")
	}
	// 目标目录守卫：本次录制意图若指定了输出目录，所有段必须落在该目录下。
	if !segmentsWithinBaseDir(segs, t.baseDir) {
		return fmt.Errorf("segment merge: 段集合超出本次录制目录 %q", t.baseDir)
	}

	// 先按段解析存储并做能力判定，再读取任何文件大小：能力缺失时整体放弃，
	// 不产生任何存储调用（包括只读的 GetSize）。
	storages := make([]storage.Storage, len(segs))
	for i, seg := range segs {
		st, err := t.queue.resolveStorage(seg.StorageType)
		if err != nil {
			return mergeStage(mergeStageDownload, fmt.Errorf("segment merge: 解析存储 %q 失败: %w", seg.StorageType, err))
		}
		storages[i] = st
	}
	_, useLocal := storages[0].(*storage.LocalStorage)
	for i, st := range storages {
		_, isLocal := st.(*storage.LocalStorage)
		if isLocal != useLocal {
			return fmt.Errorf("segment merge: 段的存储类型不一致，无法合并")
		}
		if !useLocal {
			if _, ok := st.(storage.Downloader); !ok {
				// 能力缺失属配置限制（如 oss/cos 未实现 Downloader），不是异常：
				// Warn + 放弃，不产生存储异常告警风暴。
				t.Warn("segment merge skipped: storage does not support download",
					"streamPath", t.streamPath, "storageType", segs[i].StorageType)
				return nil
			}
		}
	}

	// 先只测首段：判空、读标记、收敛判定都只需要首段。确定要继续合并后再测
	// 余段（E6）——收敛路径不应为一批用不到的段做存储 IO。
	inputs := make([]string, len(segs))
	sizes := make([]int64, len(segs))
	firstInput, firstSize, err := t.measureSegment(ctx, segs[0], storages[0], useLocal)
	if err != nil {
		return err
	}
	inputs[0], sizes[0] = firstInput, firstSize
	first := segs[0]

	// 首段为空（0 字节）时合并必然产不出可用内容，直接放弃。此判据必须在标记
	// 收敛之前：original_size=0 会让「相等 ⇒ 重做」与「不等 ⇒ 已替换」都失去意义。
	if firstSize == 0 {
		t.Warn("segment merge skipped: first segment is empty",
			"streamPath", t.streamPath, "filePath", first.FilePath)
		return nil
	}

	// 本地分支先解析首段的存储根内坐标（纯路径校验，不落盘）：收敛路径要用它
	// 清理 sidecar，正常路径要用它做磁盘检查与替换。
	var localBase, localRel, localTarget string
	if useLocal {
		// 首段的替换必须经由 os.Root：LocateWithin 的校验与真正 rename 之间，
		// 路径上的符号链接可能被替换（TOCTOU）。这里只解析，句柄在 produceLocal
		// 内打开并在单次替换期间持有。
		base, rel, locErr := storages[0].(*storage.LocalStorage).LocateWithin(first.FilePath, first.StorageLevel)
		if locErr != nil {
			return fmt.Errorf("segment merge: 首段 %q 路径不在存储根内: %w", first.FilePath, locErr)
		}
		localBase, localRel = base, rel
		localTarget = filepath.Join(localBase, localRel)
	}

	// 收敛判定必须在磁盘空间检查与临时目录创建之前：补 DB 是零存储成本的，
	// 不能因磁盘紧张或临时目录不可用而被拒绝。
	marker, err := t.readMergeMarker(ctx, storages[0], first)
	if err != nil {
		if errors.Is(err, errMergeMarkerCorrupt) {
			// 标记损坏不是存储故障（读取成功、解析失败），不能进存储告警；
			// 只记 Error 并跳过，等待人工处置标记文件后再合并。
			t.Error("segment merge: merge marker corrupt, skipping merge",
				"streamPath", t.streamPath, "filePath", first.FilePath, "error", err)
			return nil
		}
		return fmt.Errorf("segment merge: 读取合并标记失败: %w", mergeStage(mergeStageDownload, err))
	}
	if marker != nil {
		if !markerCoversFirstSegment(marker, first) {
			// 无法核对标记覆盖的段集合（旧格式或首段已换人）：什么都不动。
			// 收敛依赖「标记里的段已被合并进首段」这一事实，核对不上时任何删除
			// 都可能销毁从未参与合并的内容。
			t.Error("segment merge: marker does not match current segment set",
				"streamPath", t.streamPath, "firstID", first.ID,
				"markerSegments", len(marker.Segments))
			return nil
		}
		if marker.OriginalSize != firstSize {
			// 首段当前大小与标记里的原始大小不同 → 上一次已替换成功（上传/rename
			// 完成），只是 DB 事务没提交。跳过 ffmpeg 与上传，只补 DB 与删段。
			return t.convergeMerge(ctx, cfg, segs, storages, marker, firstSize, useLocal, localBase, localRel)
		}
		// 标记存在但首段大小未变：上次崩在替换之前。删旧标记，按全新流程重做。
		if err := t.removeMergeMarker(ctx, storages[0], first, true); err != nil {
			return fmt.Errorf("segment merge: 清理旧合并标记失败: %w", mergeStage(mergeStageDelete, err))
		}
	}

	// 确定要继续合并：补齐余段的大小/本地路径。
	for i := 1; i < len(segs); i++ {
		input, size, err := t.measureSegment(ctx, segs[i], storages[i], useLocal)
		if err != nil {
			return err
		}
		inputs[i], sizes[i] = input, size
	}
	totalSize := sumSizes(sizes)

	// 合并产物的音频编码可能改变：ffmpeg 的 MP4 muxer 不能承载 G.711
	// （pcm_alaw/pcm_mulaw），runMerger 会把这类音频转成 AAC。实际编码由
	// produce 路径返回（对象存储下首段此刻还没下载到本地，无法提前探测），
	// 拿到后再写入 DB 与合并标记。
	var mergedAudioCodec string
	// 编码参数校验：ffprobe 可用时逐段比对实际容器参数；不可用时降级为
	// shouldMerge 已做过的编码字段比对（Debug 说明退化）。
	if useLocal {
		if err := t.verifyMergeCodecParams(ctx, cfg, inputs); err != nil {
			return err
		}
	}

	// 正常路径保持原顺序：空间不足时不改写任何东西。
	var tempDir string
	keepTemp := false
	if useLocal {
		if err := t.checkMergeDiskSpace(filepath.Dir(localTarget), totalSize, localMergeDiskFactor); err != nil {
			return err
		}
	} else {
		tempDir, err = os.MkdirTemp(cfg.TempDir, "m7s-merge-*")
		if err != nil {
			return fmt.Errorf("segment merge: 创建临时目录失败: %w", err)
		}
		// FinalizeFromTemp 成功后 merged 归存储后端所有：上传失败时后端可能有意保留
		// 它供补传，此时跳过 RemoveAll（宁可见地泄漏磁盘，也不删掉后端保留的副本）。
		defer func() {
			if keepTemp {
				// 上传失败但后端已接管产物：有意保留临时目录供补传。这是可见的
				// 磁盘泄漏，必须用 Error 让巡检发现；注册队列时的一次性清理会
				// 回收超过 24h 的 m7s-merge-* 残留。
				t.Error("segment merge: keeping temp dir after upload failure",
					"tempDir", tempDir, "streamPath", t.streamPath)
				return
			}
			// 只删除本任务创建的目录，绝不触碰 s3 的 s3writer_*.tmp 等既有残留。
			if rmErr := os.RemoveAll(tempDir); rmErr != nil {
				t.Warn("segment merge: remove temp dir failed", "dir", tempDir, "error", rmErr)
			}
		}()
		if err := t.checkMergeDiskSpace(tempDir, totalSize, objectMergeDiskFactor); err != nil {
			return err
		}
	}

	// firstReplaced 标记本次是否已改动首段。只有「未改动首段」的失败才允许清理
	// 标记；上传成功后 DB 失败必须保留标记作为下次收敛的依据。
	firstReplaced := false
	fail := func(err error) error {
		if !firstReplaced {
			_ = t.removeMergeMarker(ctx, storages[0], first, false)
		}
		return err
	}

	markerData := segmentMergeMarker{
		OriginalSize:     sizes[0],
		Segments:         markerSegments(segs),
		ExpectedDuration: expectedMergedDuration(segs).Seconds(),
		AudioCodec:       mergedAudioCodec,
	}
	if err := t.writeMergeMarker(ctx, storages[0], first, markerData); err != nil {
		return fail(fmt.Errorf("segment merge: 写合并标记失败: %w", mergeStage(mergeStageProduce, err)))
	}

	var duration time.Duration
	if useLocal {
		duration, mergedAudioCodec, err = t.produceLocal(ctx, cfg, segs, inputs, localBase, localRel, totalSize, sizes[0])
	} else {
		var finalized bool
		duration, finalized, mergedAudioCodec, err = t.produceObject(ctx, cfg, segs, storages, tempDir, totalSize, sizes[0])
		if err != nil && finalized {
			keepTemp = true
			// FinalizeFromTemp 已成功、Close 失败：对象可能已在服务端替换完成
			// （CompleteMultipartUpload 的响应可能丢失）。此时删除标记会让下一轮
			// 把「已含全部内容的首段」再与余段拼接，产生重复内容；而只保留标记
			// 又不重试，标记会成为孤儿，下次同路径录制会以「标记与段集合不一致」
			// 永久拒绝合并。
			//
			// 因此按「首段可能已被替换但未提交」处理：保留标记并走同一套收敛
			// 重登记（最多 3 次 × 1 分钟）。下一轮读标记：首段大小已变 → 只补 DB
			// 与删段；未变（上传确实失败）→ 删标记重做。不调用 fail(err)，它会删标记。
			return fmt.Errorf("%w: %w", errMergeNotCommitted, err)
		}
	}
	if err != nil {
		return fail(err)
	}
	firstReplaced = true

	// 标记先于 produce 写入（崩溃收敛需要它），而音频编码要等 produce 阶段
	// 探测到本地副本才能确定，这里补写。失败只告警：首段已被替换，不能让
	// 标记问题把已生效的合并变成失败。
	if mergedAudioCodec != "" && markerData.AudioCodec != mergedAudioCodec {
		markerData.AudioCodec = mergedAudioCodec
		if mErr := t.writeMergeMarker(ctx, storages[0], first, markerData); mErr != nil {
			t.Warn("segment merge: update merge marker audio codec failed",
				"streamPath", t.streamPath, "error", mErr)
		}
	}

	if err := t.applyMergeResult(ctx, cfg, segs[0], segs[1:], storages[1:], segs[len(segs)-1].EndTime, duration, mergedAudioCodec); err != nil {
		// 首段已替换、DB 未提交：保留标记，下次合并据此收敛；该错误可安全重登记。
		// 用 %w 保留阶段标注（C1 告警需要识别 commit）。
		return fmt.Errorf("%w: %w", errMergeNotCommitted, mergeStage(mergeStageCommit, err))
	}
	// strict=false 只告警（合并结果已生效），返回值恒为 nil，不需要错误分支。
	t.removeMergeMarker(ctx, storages[0], first, false)
	if useLocal {
		t.removeSegmentSidecars(localBase, localRel)
		// 余段的对象与 DB 行已在上一步处理（keepsegments=true 时保留对象），
		// 其恢复 sidecar 不在 record_streams 里，必须按段各自解析路径清理，
		// 否则启动恢复会按旧索引为已删除的路径重新插行（收敛路径已这样做）。
		// 保留原段对象排障时同样保留其 sidecar：否则被保留的对象失去恢复索引。
		if !cfg.KeepSegments {
			t.removeDeletedSegmentSidecars(storages[0].(*storage.LocalStorage), segs[1:])
		}
	}
	return nil
}

// convergeMerge 处理「首段已被上一次合并替换、DB 事务未提交」的残留标记：
// 只补 DB、只删除标记覆盖的段，绝不触碰当前集合里标记之外的段（它们是合并
// 之后新产生的段，内容与首段不重叠）。
func (t *SegmentMergeTask) convergeMerge(ctx context.Context, cfg mergeSettings, segs []m7s.RecordStream, storages []storage.Storage, marker *segmentMergeMarker, currentSize int64, useLocal bool, localBase, localRel string) error {
	// 标记身份必须同时核对 id/file_path/end_time（A4）：只按 id 匹配时，
	// 行被复用/改写后会把从未参与合并的段当成「已被合并」删掉。
	covered := make(map[uint]mergeMarkerSegment, len(marker.Segments)-1)
	for _, ms := range marker.Segments[1:] {
		covered[ms.ID] = ms
	}
	toDelete := make([]m7s.RecordStream, 0, len(covered))
	deleteStorages := make([]storage.Storage, 0, len(covered))
	for i := 1; i < len(segs); i++ {
		ms, ok := covered[segs[i].ID]
		if !ok {
			continue
		}
		if !sameMergeFilePath(ms.FilePath, segs[i].FilePath) || !ms.EndTime.Equal(segs[i].EndTime) {
			// 同一 id 但路径/结束时间已变化：当前行已不是标记覆盖的那一段，
			// 绝不能删。宁可少删（残留对象无害），不可错删。
			t.Warn("segment merge: marker segment identity changed, skipping deletion",
				"streamPath", t.streamPath, "id", segs[i].ID,
				"markerFilePath", ms.FilePath, "filePath", segs[i].FilePath)
			continue
		}
		toDelete = append(toDelete, segs[i])
		deleteStorages = append(deleteStorages, storages[i])
	}

	last := marker.Segments[len(marker.Segments)-1]
	duration := time.Duration(marker.ExpectedDuration * float64(time.Second))
	if duration <= 0 {
		// 旧标记没有 expected_duration：用各段自身时长之和，不用含断流空洞的
		// 首末时间差。
		duration = expectedMergedDuration(segs)
	}
	t.Warn("segment merge: detected previous merge marker; repairing DB",
		"streamPath", t.streamPath, "markerOriginalSize", marker.OriginalSize,
		"currentSize", currentSize, "matchedSegments", len(toDelete),
		"untouchedSegments", len(segs)-1-len(toDelete))
	if err := t.applyMergeResult(ctx, cfg, segs[0], toDelete, deleteStorages, last.EndTime, duration, marker.AudioCodec); err != nil {
		// 保留标记：DB 仍是陈旧状态，下次合并继续收敛（同样可安全重登记）。
		return fmt.Errorf("%w: %w", errMergeNotCommitted, mergeStage(mergeStageCommit, err))
	}
	// strict=false 只告警（合并结果已生效），返回值恒为 nil。
	t.removeMergeMarker(ctx, storages[0], segs[0], false)
	if useLocal {
		local := storages[0].(*storage.LocalStorage)
		t.removeSegmentSidecars(localBase, localRel)
		// keepsegments=true 时余段对象被保留，其恢复索引也必须保留。
		if !cfg.KeepSegments {
			t.removeDeletedSegmentSidecars(local, toDelete)
		}
	}
	return nil
}

// openLocalRoot 解析 path 到存储根内的相对名，并打开该根的 os.Root 句柄；
// 调用方负责 Close。标记文件与本地产物的所有读写/删除都走这里：os.Root 让
// 校验点与使用点使用同一个根，避免字符串路径在校验之后被替换成指向根外的
// 符号链接（TOCTOU）。
func openLocalRoot(local *storage.LocalStorage, path string, storageLevel int) (*os.Root, string, error) {
	base, rel, err := local.LocateWithin(path, storageLevel)
	if err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, "", storage.ErrFileNotFound
		}
		return nil, "", fmt.Errorf("failed to open storage root: %w", err)
	}
	return root, rel, nil
}

// readMergeMarker 读取首段的合并标记；标记不存在返回 (nil, nil)。
// 除「不存在」外的任何读取/解码错误都返回错误——标记损坏时不得盲合并。
func (t *SegmentMergeTask) readMergeMarker(ctx context.Context, st storage.Storage, seg m7s.RecordStream) (*segmentMergeMarker, error) {
	path := markerPathFor(seg.FilePath)
	var data []byte
	if local, ok := st.(*storage.LocalStorage); ok {
		root, rel, err := openLocalRoot(local, path, seg.StorageLevel)
		if err != nil {
			return nil, err
		}
		data, err = root.ReadFile(rel)
		closeErr := root.Close()
		if os.IsNotExist(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
	} else {
		f, err := st.OpenFile(ctx, path)
		if errors.Is(err, storage.ErrFileNotFound) || os.IsNotExist(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		// S3File 的 OpenFile 是惰性的：对象不存在要到 Read 才返回 ErrFileNotFound。
		data, err = io.ReadAll(f)
		closeErr := f.Close()
		if errors.Is(err, storage.ErrFileNotFound) || os.IsNotExist(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
	}
	var marker segmentMergeMarker
	if err := json.Unmarshal(data, &marker); err != nil {
		return nil, fmt.Errorf("%w: decode merge marker: %w", errMergeMarkerCorrupt, err)
	}
	return &marker, nil
}

// writeMergeMarker 把标记写到与首段相同的存储与 StorageLevel。
func (t *SegmentMergeTask) writeMergeMarker(ctx context.Context, st storage.Storage, seg m7s.RecordStream, marker segmentMergeMarker) error {
	data, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	path := markerPathFor(seg.FilePath)
	if local, ok := st.(*storage.LocalStorage); ok {
		root, rel, err := openLocalRoot(local, path, seg.StorageLevel)
		if err != nil {
			return err
		}
		writeErr := root.WriteFile(rel, data, 0o644)
		return errors.Join(writeErr, root.Close())
	}
	f, err := st.CreateFile(ctx, path)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		// 部分写入的内容不能经 Close 上传成一个坏标记。
		return errors.Join(err, discardStorageFile(f))
	}
	return f.Close()
}

// removeMergeMarker 删除标记。strict=false 时失败只 Warn——此时合并结果已生效，
// 残留标记最坏只会让下一轮多做一次无害的「相等→重做」；strict=true 用于前置
// 清理旧标记，失败必须中止，避免在未知状态下继续替换首段。
func (t *SegmentMergeTask) removeMergeMarker(ctx context.Context, st storage.Storage, seg m7s.RecordStream, strict bool) error {
	path := markerPathFor(seg.FilePath)
	var err error
	if local, ok := st.(*storage.LocalStorage); ok {
		root, rel, locErr := openLocalRoot(local, path, seg.StorageLevel)
		if locErr != nil {
			err = locErr
		} else {
			if rmErr := root.Remove(rel); rmErr != nil && !os.IsNotExist(rmErr) {
				err = rmErr
			}
			if closeErr := root.Close(); closeErr != nil && err == nil {
				err = closeErr
			}
		}
	} else {
		err = st.Delete(ctx, path)
		if errors.Is(err, storage.ErrFileNotFound) || os.IsNotExist(err) {
			err = nil
		}
	}
	if err == nil {
		return nil
	}
	if strict {
		return err
	}
	t.Warn("segment merge: remove merge marker failed", "path", path, "error", err)
	return nil
}

// measureSegment 读取单段大小，并为本地产物准备经过存储根校验的绝对路径。
//
// 本地分支必须用 os.Stat（而不是 st.GetSize）：GetSize 恒按主存储目录解析、
// 忽略 StorageLevel，迁移到备用目录（level=2）的段会被误判为不存在。对象分支
// 没有本地路径，用 GetSize。所有失败都标注 download 阶段（存储层读取）。
func (t *SegmentMergeTask) measureSegment(ctx context.Context, seg m7s.RecordStream, st storage.Storage, useLocal bool) (string, int64, error) {
	if !useLocal {
		size, err := st.GetSize(ctx, seg.FilePath)
		if err != nil {
			return "", 0, mergeStage(mergeStageDownload,
				fmt.Errorf("segment merge: 读取段 %q 大小失败: %w", seg.FilePath, err))
		}
		if size < 0 {
			size = 0
		}
		return "", size, nil
	}

	local := st.(*storage.LocalStorage)
	root, rel, err := openLocalRoot(local, seg.FilePath, seg.StorageLevel)
	if err != nil {
		return "", 0, mergeStage(mergeStageDownload,
			fmt.Errorf("segment merge: 段 %q 路径不在存储根内: %w", seg.FilePath, err))
	}
	info, statErr := root.Stat(rel)
	closeErr := root.Close()
	if statErr != nil {
		return "", 0, mergeStage(mergeStageDownload,
			fmt.Errorf("segment merge: 读取段 %q 大小失败: %w", seg.FilePath, statErr))
	}
	if closeErr != nil {
		return "", 0, mergeStage(mergeStageDownload,
			fmt.Errorf("segment merge: 关闭存储根失败: %w", closeErr))
	}
	size := info.Size()
	if size < 0 {
		size = 0
	}
	return filepath.Join(root.Name(), rel), size, nil
}

// produceLocal 在本地存储上生成合并产物并原子替换首段：ffmpeg 直接读原文件
// （只读），产物写在首段同目录的隐藏临时文件里，成功后 rename 替换；失败时
// 目标文件全程未被触碰。
//
// base/rel 来自 LocateWithin。替换既有文件必须走同一个 os.Root 句柄：
// 校验与使用之间路径上的符号链接可能被替换（TOCTOU），用字符串重新拼接后再
// os.Rename 会让替换落到存储根之外。临时文件是本任务新建的，创建可用字符串
// 路径；chmod/rename/删除都必须在 root 内完成。
func (t *SegmentMergeTask) produceLocal(ctx context.Context, cfg mergeSettings, segs []m7s.RecordStream, inputs []string, base, rel string, totalSize, expectedFirstSize int64) (time.Duration, string, error) {
	root, err := os.OpenRoot(base)
	if err != nil {
		return 0, "", mergeStage(mergeStageProduce, fmt.Errorf("segment merge: 打开存储根失败: %w", err))
	}
	defer root.Close()

	merged, err := createMergeTempFile(filepath.Join(base, filepath.Dir(rel)))
	if err != nil {
		return 0, "", mergeStage(mergeStageProduce, err)
	}
	tmpRel, err := filepath.Rel(base, merged)
	if err != nil || tmpRel == ".." || strings.HasPrefix(tmpRel, ".."+string(filepath.Separator)) {
		_ = os.Remove(merged)
		return 0, "", fmt.Errorf("segment merge: 合并临时文件不在存储根内: %q", merged)
	}
	// 未成功 rename 前临时产物都归本任务，必须删除；rename 成功后路径已不存在。
	replaced := false
	defer func() {
		if !replaced {
			if rmErr := root.Remove(tmpRel); rmErr != nil && !os.IsNotExist(rmErr) {
				t.Warn("segment merge: remove temp file failed", "path", merged, "error", rmErr)
			}
		}
	}()

	audioCodec, err := t.runMerger(ctx, cfg, inputs, merged)
	if err != nil {
		return 0, "", err
	}
	duration, err := t.validatedMergedDuration(ctx, cfg, merged, segs, totalSize)
	if err != nil {
		return 0, "", err
	}
	// CreateTemp 建的文件是 0600；恢复录制文件的常规权限，避免共享目录/外部工具读不到。
	// Root.Chmod 在 Unix 上对「目标被换成符号链接」有竞态，但 tmpRel 是本任务刚创建
	// 的文件，接受该残差；Rename 的目标必须走 root。
	if err := root.Chmod(tmpRel, 0o644); err != nil {
		return 0, "", mergeStage(mergeStageProduce, fmt.Errorf("segment merge: 设置合并产物权限失败: %w", err))
	}
	// 替换前最后一刻复核归属（C1）：ffmpeg 期间该流可能已重新开始录制，同 fileName
	// 会复用同一路径；首段也可能被录制方重写（trailer/O_TRUNC）。此时 rename 会
	// 覆盖新会话正在写的文件，录制方持有的 inode 被 unlink，新会话数据在 Close
	// 时丢失。未替换任何内容，按可重登记错误返回（fail() 会清掉标记）。
	//
	// 这里复用已打开的同一个 root 句柄，校验点与使用点一致，不做字符串重拼接。
	if t.queue != nil && t.queue.plugin != nil && t.queue.plugin.hasActiveRecording(t.streamPath) {
		return 0, "", mergeStage(mergeStageDownload,
			fmt.Errorf("segment merge: stream is recording again, refusing to replace the first segment"))
	}
	if info, statErr := root.Stat(rel); statErr != nil {
		return 0, "", mergeStage(mergeStageDownload,
			fmt.Errorf("segment merge: re-stat first segment %q: %w", segs[0].FilePath, statErr))
	} else if info.Size() != expectedFirstSize {
		return 0, "", mergeStage(mergeStageDownload,
			fmt.Errorf("segment merge: first segment changed while merging (size %d != %d), refusing to replace",
				info.Size(), expectedFirstSize))
	}
	if err := root.Rename(tmpRel, rel); err != nil {
		return 0, "", mergeStage(mergeStageProduce, fmt.Errorf("segment merge: 替换首段文件失败: %w", err))
	}
	replaced = true
	return duration, audioCodec, nil
}

// produceObject 在对象存储上生成合并产物并上传覆盖首段：逐段下载到本次任务
// 独占的临时目录，ffmpeg 拼接后校验并上传。
//
// 返回值 finalized 表示 FinalizeFromTemp 是否已成功（merged 所有权是否已移交
// 存储后端）；调用方据此决定上传失败时是否保留临时目录。
func (t *SegmentMergeTask) produceObject(ctx context.Context, cfg mergeSettings, segs []m7s.RecordStream, storages []storage.Storage, tempDir string, totalSize, expectedFirstSize int64) (time.Duration, bool, string, error) {
	merged := filepath.Join(tempDir, "merged.mp4")
	inputs := make([]string, len(segs))
	for i, seg := range segs {
		dst := filepath.Join(tempDir, fmt.Sprintf("seg-%d.mp4", i))
		if err := storages[i].(storage.Downloader).DownloadTo(ctx, seg.FilePath, dst); err != nil {
			return 0, false, "", mergeStage(mergeStageDownload,
				fmt.Errorf("segment merge: 下载段 %q 失败: %w", seg.FilePath, err))
		}
		inputs[i] = dst
	}

	// 下载副本已在本地：先用 ffprobe 逐段比对实际容器参数，不一致则不拼接、
	// 不上传（原对象与 DB 全部保持原样）。
	if err := t.verifyMergeCodecParams(ctx, cfg, inputs); err != nil {
		return 0, false, "", err
	}

	audioCodec, err := t.runMerger(ctx, cfg, inputs, merged)
	if err != nil {
		return 0, false, "", err
	}
	duration, err := t.validatedMergedDuration(ctx, cfg, merged, segs, totalSize)
	if err != nil {
		return 0, false, "", err
	}
	// 上传覆盖前最后一刻复核归属（C1）：见 produceLocal 的同类检查。上传本会
	// 覆盖同一 object key，新会话 finalize 后再覆盖一次会导致合并内容丢失。
	if err := t.firstSegmentStillOwned(ctx, segs[0], storages[0], expectedFirstSize); err != nil {
		return 0, false, "", mergeStage(mergeStageDownload, err)
	}
	finalized, err := uploadMergedFile(ctx, storages[0], segs[0].FilePath, merged)
	if err != nil {
		return 0, finalized, "", mergeStage(mergeStageProduce, err)
	}
	return duration, finalized, audioCodec, nil
}

// firstSegmentStillOwned 在替换首段（本地 rename / 对象上传）之前做最后一次
// 归属校验：合并窗口是分钟级，起点检查通过后该流仍可能重新开始录制（同一
// fileName 会复用同一路径），或录制方已重写首段。两种情况下替换都会毁掉新
// 会话的数据。
//
// 检查项：① 该流当前没有活跃录制；② 首段大小与本次采集时一致（新录制
// O_TRUNC、trailer 重写都会改变大小）。plugin 为空（单测直接构造）时跳过
// ①，仍然执行 ②。
func (t *SegmentMergeTask) firstSegmentStillOwned(ctx context.Context, first m7s.RecordStream, st storage.Storage, expectedSize int64) error {
	if t.queue != nil && t.queue.plugin != nil && t.queue.plugin.hasActiveRecording(t.streamPath) {
		return fmt.Errorf("segment merge: stream is recording again, refusing to replace the first segment")
	}
	if st == nil {
		return fmt.Errorf("segment merge: storage for first segment is not resolved")
	}
	var size int64
	if local, ok := st.(*storage.LocalStorage); ok {
		root, rel, err := openLocalRoot(local, first.FilePath, first.StorageLevel)
		if err != nil {
			return fmt.Errorf("segment merge: re-stat first segment %q: %w", first.FilePath, err)
		}
		info, statErr := root.Stat(rel)
		closeErr := root.Close()
		if statErr != nil {
			return fmt.Errorf("segment merge: re-stat first segment %q: %w", first.FilePath, statErr)
		}
		if closeErr != nil {
			return fmt.Errorf("segment merge: close storage root: %w", closeErr)
		}
		size = info.Size()
	} else {
		var err error
		size, err = st.GetSize(ctx, first.FilePath)
		if err != nil {
			return fmt.Errorf("segment merge: re-stat first segment %q: %w", first.FilePath, err)
		}
	}
	if size != expectedSize {
		return fmt.Errorf("segment merge: first segment changed while merging (size %d != %d), refusing to replace", size, expectedSize)
	}
	return nil
}

// checkMergeDiskSpace 按段总大小与安全系数检查目标目录可用空间。
// GetDiskFreeBytes 不支持时（Windows）告警后继续，与 upload_manager 同策略：
// 合并本身仍会因写入失败而中止，不会产出损坏的首段。
func (t *SegmentMergeTask) checkMergeDiskSpace(dir string, totalSize int64, factor float64) error {
	if totalSize <= 0 {
		return nil
	}
	need := uint64(float64(totalSize)*factor) + 1
	free, err := t.queue.diskFreeBytes(dir)
	if err != nil {
		t.Warn("segment merge: disk free check unavailable, continuing", "dir", dir, "error", err)
		return nil
	}
	if free < need {
		return mergeStage(mergeStageProduce,
			fmt.Errorf("segment merge: 磁盘空间不足，可用 %d 字节 < 需要 %d 字节", free, need))
	}
	return nil
}

func sumSizes(sizes []int64) int64 {
	var total int64
	for _, size := range sizes {
		total += size
	}
	return total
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
// 返回合并产物的音频编码：仅当首段音频不是 MP4 兼容编码（如 G.711）时非空
// （值为转码后的 aac），供调用方更新 record_streams.audio_codec。
func (t *SegmentMergeTask) runMerger(ctx context.Context, cfg mergeSettings, inputs []string, output string) (string, error) {
	audioCodec := ""
	if len(inputs) > 0 {
		if codec, probeErr := probeFirstAudioCodec(ctx, cfg.FFmpegPath, inputs[0]); probeErr != nil {
			t.Debug("segment merge: audio codec probe failed, keeping recorded codec",
				"streamPath", t.streamPath, "error", probeErr)
		} else if codec != "" && !mp4AudioCodecSupported(codec) {
			audioCodec = "aac"
		}
	}
	var runner mergeRunner = ffmpegRunner{path: cfg.FFmpegPath}
	if t.queue != nil && t.queue.runner != nil {
		runner = t.queue.runner
	}
	if err := runner.run(ctx, inputs, output); err != nil {
		return "", fmt.Errorf("segment merge: ffmpeg 合并失败: %w", err)
	}
	return audioCodec, nil
}

// expectedMergedDuration 是各段自身时长之和（不含断流空洞）。用于校验合并产物：
// 退化值 last.EndTime-first.StartTime 会把断流等待时间算进去，不能作为期望值。
func expectedMergedDuration(segs []m7s.RecordStream) time.Duration {
	var total time.Duration
	for _, seg := range segs {
		if d := seg.EndTime.Sub(seg.StartTime); d > 0 {
			total += d
		}
	}
	return total
}

// segmentTimestampSpan 不再用作时长兜底：它包含断流空洞、会高估合并产物时长。
// 保留注释只为记录这一决定；旧标记缺 expected_duration 时改用各段时长之和。
// validatedMergedDuration 在替换首段之前校验合并产物，并返回要写入 DB 的时长。
//
// 校验规则：产物必须非空；ffprobe 可用时要求 |probed - 各段时长之和| 不超过
// max(2s, 5%)；ffprobe 不可用（或产物无法解析）时退化为「产物大小至少是段
// 总大小的一半」，时长直接取各段时长之和（不取含空洞的首末时间差）。
// 任一不满足即放弃合并，原段不受影响。
func (t *SegmentMergeTask) validatedMergedDuration(ctx context.Context, cfg mergeSettings, merged string, segs []m7s.RecordStream, totalSize int64) (time.Duration, error) {
	info, err := os.Stat(merged)
	if err != nil {
		return 0, fmt.Errorf("segment merge: 校验合并产物失败: %w", err)
	}
	if info.Size() <= 0 {
		return 0, fmt.Errorf("segment merge: 合并产物为空")
	}
	expected := expectedMergedDuration(segs)
	if d, err := probeMergeDuration(ctx, cfg.FFmpegPath, merged); err == nil {
		tolerance := expected / 20 // 5%
		if tolerance < 2*time.Second {
			tolerance = 2 * time.Second
		}
		diff := d - expected
		if diff < 0 {
			diff = -diff
		}
		if diff > tolerance {
			return 0, fmt.Errorf("segment merge: 合并产物时长 %s 与期望 %s 相差超过 %s", d, expected, tolerance)
		}
		return d, nil
	}
	if totalSize > 0 && info.Size()*2 < totalSize {
		return 0, fmt.Errorf("segment merge: 合并产物大小 %d 小于段总大小 %d 的一半", info.Size(), totalSize)
	}
	return expected, nil
}

// applyMergeResult 先在一个事务里更新首段行、软删 toDelete 中的行，再删除这些行
// 的对象。toDelete 与 storages 一一对应；收敛路径只传「当前集合 ∩ 标记覆盖的段」，
// 因此当前集合里标记之外的新段既不会被软删，也不会被删对象。
// 顺序不可颠倒：DB 失败时对象仍在（只是多占空间）；反过来会让行指向已删除的文件。
// 删除对象失败只告警不失败——合并结果已生效，残留对象不影响正确性。
func (t *SegmentMergeTask) applyMergeResult(ctx context.Context, cfg mergeSettings, first m7s.RecordStream, toDelete []m7s.RecordStream, storages []storage.Storage, endTime time.Time, duration time.Duration, audioCodec string) error {
	ids := make([]uint, 0, len(toDelete))
	for _, seg := range toDelete {
		ids = append(ids, seg.ID)
	}
	// 事务带 ctx（A7）：插件 dispose/合并超时必须能中止等待锁的事务。
	err := t.queue.pluginDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// A6：不用 RowsAffected（MySQL 在「值未变化」时返回 0，会误判行消失），
		// 改为同事务内按 id 确认行仍存在（未被并发软删）。
		var count int64
		if err := tx.Model(&m7s.RecordStream{}).Where("id = ?", first.ID).Count(&count).Error; err != nil {
			return fmt.Errorf("check first segment: %w", err)
		}
		if count == 0 {
			// 首段行在收集后被并发软删：继续删余段/删对象会让整场录像从列表
			// 消失，且合并内容写到无 DB 行的路径。回滚，交由上层告警。
			t.Warn("segment merge: first segment row missing, rolling back",
				"streamPath", t.streamPath, "id", first.ID, "filePath", first.FilePath)
			return fmt.Errorf("first segment row %d is no longer writable", first.ID)
		}
		updates := map[string]any{
			"end_time": endTime,
			"duration": durationMillis(duration),
		}
		// 音频被转码（G.711 → AAC）时元数据必须跟着变，否则 API 列表仍报旧
		// 编码，播放端会按错误的 codec 选择解码器。
		if audioCodec != "" && audioCodec != first.AudioCodec {
			updates["audio_codec"] = audioCodec
		}
		if err := tx.Model(&m7s.RecordStream{}).Where("id = ?", first.ID).Updates(updates).Error; err != nil {
			return fmt.Errorf("update first segment: %w", err)
		}
		if len(ids) > 0 {
			if err := tx.Delete(&m7s.RecordStream{}, ids).Error; err != nil {
				return fmt.Errorf("delete merged segments: %w", err)
			}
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
	for i, seg := range toDelete {
		if err := deleteSegmentObject(ctx, storages[i], seg); err != nil {
			// 删除失败只告警不失败（DB 已提交），但它是存储层错误，按 C1 发告警。
			t.Warn("segment merge: delete original segment failed",
				"streamPath", t.streamPath, "filePath", seg.FilePath, "error", err)
			m7s.RaiseUploadAlarm(t.queue.pluginDB(), config.AlarmStorageException,
				"segment merge failed", t.streamPath, seg.FilePath, "stage=delete: "+err.Error())
		}
	}
	return nil
}

// mergeSidecarSuffixes 是合并后需要清理的恢复 sidecar 后缀，复用 pkg 层常量，
// 避免两侧后缀定义漂移。
func mergeSidecarSuffixes() []string {
	return []string{
		mp4pkg.IndexExtension,
		mp4pkg.IndexExtension + mp4pkg.IndexRecoveringSuffix,
		mp4pkg.IndexExtension + mp4pkg.IndexFailedSuffix,
	}
}

// removeSegmentSidecars 尽力删除指定段在本地存储上的恢复 sidecar。合并把段文件
// 替换/删除了，旧 sidecar 若残留，启动恢复会按旧索引为同一路径再插一行。
// 删除走 os.Root：sidecar 是既有文件，字符串路径在校验后可能被替换。
func (t *SegmentMergeTask) removeSegmentSidecars(base, rel string) {
	root, err := os.OpenRoot(base)
	if err != nil {
		t.Warn("segment merge: open storage root for sidecar cleanup failed",
			"base", base, "error", err)
		return
	}
	defer root.Close()
	for _, suffix := range mergeSidecarSuffixes() {
		p := rel + suffix
		if err := root.Remove(p); err != nil && !os.IsNotExist(err) {
			t.Warn("segment merge: remove stale sidecar failed",
				"path", filepath.Join(base, p), "error", err)
		}
	}
}

// removeDeletedSegmentSidecars 删除被合并的余段（本地存储）遗留的 sidecar。
// 每个段按自己的 StorageLevel 解析存储根；解析失败只 Debug（sidecar 是可选清理）。
func (t *SegmentMergeTask) removeDeletedSegmentSidecars(local *storage.LocalStorage, segs []m7s.RecordStream) {
	if local == nil {
		return
	}
	for _, seg := range segs {
		base, rel, err := local.LocateWithin(seg.FilePath, seg.StorageLevel)
		if err != nil {
			t.Debug("segment merge: skip sidecar cleanup for unresolvable segment",
				"filePath", seg.FilePath, "error", err)
			continue
		}
		t.removeSegmentSidecars(base, rel)
	}
}

// deleteSegmentObject 删除单个原段对象。
// 本地存储统一走 DeleteObject：绝对路径历史数据用 RemoveWithin（限定在存储根内），
// 相对路径按 storage_level 区分主/备目录；对象存储直接 Delete。
func deleteSegmentObject(ctx context.Context, st storage.Storage, seg m7s.RecordStream) error {
	if local, ok := st.(*storage.LocalStorage); ok {
		return local.DeleteObject(ctx, seg.FilePath, seg.StorageLevel)
	}
	return st.Delete(ctx, seg.FilePath)
}

// uploadMergedFile 用合并产物覆盖首段对象。
//
// 所有内置后端都实现 TempFileFinalizer（S3/OSS/COS 接管本地文件，省一次全量
// 回拷）；不支持时直接报错并 Discard，不再保留 io.Copy 回退路径——record.go
// 已因「异步失败恢复会误删唯一副本」删除该路径。
//
// 返回值 finalized 表示 FinalizeFromTemp 是否成功：成功后 merged 的所有权归
// 存储后端，调用方不得再删除它（上传失败时后端可能有意保留供补传）。
func uploadMergedFile(ctx context.Context, st storage.Storage, objectPath, merged string) (bool, error) {
	f, err := st.CreateFile(ctx, objectPath)
	if err != nil {
		return false, fmt.Errorf("segment merge: 打开首段目标失败: %w", err)
	}
	finalizer, ok := f.(storage.TempFileFinalizer)
	if !ok {
		err := fmt.Errorf("segment merge: storage file %T does not implement TempFileFinalizer", f)
		return false, errors.Join(err, discardStorageFile(f))
	}
	if err := finalizer.FinalizeFromTemp(merged); err != nil {
		// FinalizeFromTemp 失败时所有权仍在我们手中；Discard 收尾，绝不 Close
		// （对象存储的 Close 会触发上传，用空/不完整内容覆盖完好的首段）。
		return false, errors.Join(fmt.Errorf("segment merge: 接管合并产物失败: %w", err), discardStorageFile(f))
	}
	if err := f.Close(); err != nil {
		return true, fmt.Errorf("segment merge: 上传合并产物失败: %w", err)
	}
	return true, nil
}

// discardStorageFile 丢弃未完成的写入并把 Discard 的错误透传给调用方：
// Discarder 契约要求删除/关闭失败必须可观测，否则暂存文件会静默残留。
func discardStorageFile(f storage.File) error {
	d, ok := f.(storage.Discarder)
	if !ok {
		return fmt.Errorf("segment merge: storage file %T does not implement Discarder", f)
	}
	if err := d.Discard(); err != nil {
		return fmt.Errorf("segment merge: discard storage file: %w", err)
	}
	return nil
}

// verifyMergeCodecParams 用 ffprobe 逐段比对实际容器参数（A3）：video 的
// codec_name/width/height、audio 的 codec_name/sample_rate/channels。任一不一致
// 即返回错误，调用方在替换首段之前中止——不删除、不替换任何原段。
//
// ffprobe 不可用（缺失或输入无法解析）时降级：只保留 shouldMerge 已做过的
// 编码字段比对，并记 Debug 说明退化。降级不是失败，不能因此阻断合并。
func (t *SegmentMergeTask) verifyMergeCodecParams(ctx context.Context, cfg mergeSettings, inputs []string) error {
	if len(inputs) < 2 {
		return nil
	}
	probe := t.queue.probeStreams
	if probe == nil {
		probe = probeMergeStreams
	}
	var ref []mergeStreamInfo
	for i, input := range inputs {
		streams, err := probe(ctx, cfg.FFmpegPath, input)
		if err != nil {
			t.Debug("segment merge: codec parameter check degraded (ffprobe unavailable)",
				"streamPath", t.streamPath, "file", input, "error", err)
			return nil
		}
		if i == 0 {
			ref = streams
			continue
		}
		if err := compareMergeStreams(ref, streams); err != nil {
			t.Warn("segment merge skipped: codec parameters differ between segments",
				"streamPath", t.streamPath, "segment", i, "error", err)
			return fmt.Errorf("segment merge: 段 %d 编码参数与首段不一致: %w", i, err)
		}
	}
	return nil
}

// compareMergeStreams 比对一个媒体文件与参考文件的视频/音频参数。
func compareMergeStreams(ref, cur []mergeStreamInfo) error {
	refV, refA := splitMergeStreams(ref)
	curV, curA := splitMergeStreams(cur)
	if (refV == nil) != (curV == nil) {
		return fmt.Errorf("video track presence differs")
	}
	if refV != nil {
		if refV.CodecName != curV.CodecName || refV.Width != curV.Width || refV.Height != curV.Height {
			return fmt.Errorf("video %s/%dx%d != %s/%dx%d",
				curV.CodecName, curV.Width, curV.Height, refV.CodecName, refV.Width, refV.Height)
		}
	}
	if (refA == nil) != (curA == nil) {
		return fmt.Errorf("audio track presence differs")
	}
	if refA != nil {
		if refA.CodecName != curA.CodecName || refA.SampleRate != curA.SampleRate || refA.Channels != curA.Channels {
			return fmt.Errorf("audio %s/%sHz/%dch != %s/%sHz/%dch",
				curA.CodecName, curA.SampleRate, curA.Channels,
				refA.CodecName, refA.SampleRate, refA.Channels)
		}
	}
	return nil
}

func splitMergeStreams(streams []mergeStreamInfo) (video, audio *mergeStreamInfo) {
	for i := range streams {
		switch streams[i].CodecType {
		case "video":
			if video == nil {
				video = &streams[i]
			}
		case "audio":
			if audio == nil {
				audio = &streams[i]
			}
		}
	}
	return video, audio
}

// durationMillis 把时长转换为 record_streams.duration（毫秒，uint32）。
// 列的语义是毫秒（录制路径直接写 AbsTime 的毫秒值，恢复路径按
// duration * time.Millisecond 反推），写成秒会让列表时长缩小 1000 倍。
// 按整毫秒截断；负数/零归零；超出上限时饱和。
func durationMillis(d time.Duration) uint32 {
	if d <= 0 {
		return 0
	}
	millis := int64(d / time.Millisecond)
	if millis <= 0 {
		return 0
	}
	const maxUint32 = int64(^uint32(0))
	if millis > maxUint32 {
		return ^uint32(0)
	}
	return uint32(millis)
}
