package plugin_mp4

import (
	"context"
	"sync"
	"time"

	task "github.com/eanfs/gotask"
	"gorm.io/gorm"
	"m7s.live/v5"
	"m7s.live/v5/pkg/config"
	"m7s.live/v5/pkg/storage"
)

// segment_merge_task.go 是录制段合并的调度层：按流去重的队列（task.Work）与
// 单个合并任务（task.Task）。实际合并执行（下载→ffmpeg concat→上传覆盖→
// 删除余段→改 DB）在 Task 5 的 mergeAndReplace 中实现。
//
// 触发方（Task 6）在录制意图结束（duration 到期、显式 stop、等流超时）时调用
// Enqueue；是否真的需要合并由段收集结果与 shouldMerge 决定。

// mergeRequest 是一次合并请求。段在 Enqueue 时由 collect 按 streamPath + since
// 查库得到，队列只保存请求标识；执行时再按每个段的 StorageType 自行解析存储
// 后端（同一组段要求 storage_type 一致，见 shouldMerge）。
type mergeRequest struct {
	streamPath string
	// since 是本次录制意图的起点（绝对时间），作为段收集窗口的下界。
	since time.Time
	// until 是本次录制意图被删除的时刻，作为段收集窗口的上界；零值表示无上界。
	// 没有上界时，旧会话的待合并条目会把新会话已定稿的段一并收集、拼进旧文件并
	// 删除它们的行与对象（跨会话合并，数据归属错乱）。已知窄场景：开片入库失败、
	// 由延迟闭包以 INSERT 补写时 created_at 是补写时刻而非开片时刻，可能晚于
	// until，使该段被自己的窗口排除（仅此路径）。
	until time.Time
}

// maxMergeSegmentCount 是单次合并的硬上限（段数）。异常情况下一次合并可能
// 拉起几十次对象下载与一次超长 ffmpeg，必须在入队前拒绝。
const maxMergeSegmentCount = 64

// SegmentMergeQueue 是按 streamPath 去重的 task.Work 队列。
//
// plugin 提供 DB 与日志上下文，runner 是 ffmpeg 执行器；二者在队列注册时注入。
// 去重槽位（inflight）在入队前占用，由任务 Go 退出时的 defer（提前释放）与
// OnDispose（兜底）释放：合并期间同一流不会重复入队，任务无论成功、失败还是
// 提前返回都不会永久占位。
type SegmentMergeQueue struct {
	task.Work

	plugin *MP4Plugin
	runner mergeRunner

	// collect 可注入段收集实现（测试用）；nil 时使用包级 collectMergeSegments。
	// until 为零表示无上界；limit 由队列按 segmentLimit() 传入，实现应只取
	// limit+1 行（0 表示不限）。
	collect func(db *gorm.DB, streamPath string, since, until time.Time, limit int) ([]m7s.RecordStream, error)

	// addTask 可注入入队执行点（测试用）；nil 时走 Work.AddTask。
	// 测试替换它即可同步观测「是否入队」，无需启动事件循环或等待 goroutine。
	addTask func(*SegmentMergeTask)

	// storageResolver 可注入存储解析实现（测试用）；nil 时走
	// plugin.Server.GetStorageForType。生产不需要设置。
	storageResolver func(storageType string) (storage.Storage, error)

	// inflight 记录正在合并的 streamPath → 占用该槽位的任务指针。
	// 值是任务指针而非哨兵：释放时用 CompareAndDelete 比对归属，避免「陈旧释放」
	// 删掉同路径新任务的槽位（见 release）。
	inflight sync.Map
}

// Enqueue 收集该流的段并决定是否入队合并。
//
// 注意：Enqueue 会在**调用方 goroutine 上同步执行一次 gorm 查询**
// （collectMergeSegments），耗时取决于 DB 与索引。不得从插件事件循环内联调用
// （如录制任务的 Run/回调、publisher 钩子），否则会阻塞 mp4 插件的全部任务
// 调度；调用方应通过 Go()/子任务/队列任务间接调用。
//
// 失败语义：
//   - collect 出错：记 Warn、不入队，也不占用去重槽位（下次请求可正常重试）；
//   - 段数超过上限：记 Warn 并跳过（防止异常数据拉起几十次下载/超长 ffmpeg）；
//   - shouldMerge 为假（段不足/存储类型不一致等）：属于正常情况，Debug 级别，
//     不入队，同样不占用槽位；
//   - 同一 streamPath 已在合并中：有意丢弃（同流串行），Warn 级可见。
//
// 只有真正入队后才持有去重槽位；槽位值是该任务指针，由其 Go 退出的 defer
// 与 OnDispose 兜底释放（按指针比对归属）。
func (q *SegmentMergeQueue) Enqueue(req mergeRequest) {
	if req.streamPath == "" {
		q.Debug("segment merge skipped: empty streamPath")
		return
	}
	if req.since.IsZero() {
		// 零值 since 会让 created_at >= since-30s 退化成查全表（几乎匹配所有历史段）。
		q.Warn("segment merge skipped: recording start time is zero", "streamPath", req.streamPath)
		return
	}
	if _, ok := q.inflight.Load(req.streamPath); ok {
		// 已知限制（有意保留）：去重键只用 streamPath，不用 streamPath+since 复合键。
		// 同一路流必须串行合并，否则两条 ffmpeg 会并发读写同一批对象；代价是合并
		// 窗口内到来的第二个录制意图会被丢弃，需等下一次意图结束才有机会合并。
		// 线上默认看不到 Debug，这种情况必须可见，故用 Warn。
		q.Warn("segment merge dropped: same stream already merging",
			"streamPath", req.streamPath, "since", req.since)
		return
	}

	var db *gorm.DB
	if q.plugin != nil {
		db = q.plugin.DB
	}
	collect := q.collect
	if collect == nil {
		if db == nil {
			// 未配置数据库时无法收集段（gorm 对 nil DB 会 panic）。合并依赖
			// record_streams，这是配置前提；显式告警而不是静默失败。
			q.Warn("segment merge skipped: database not configured", "streamPath", req.streamPath)
			return
		}
		collect = collectMergeSegments
	}
	limit := q.segmentLimit()
	segs, err := collect(db, req.streamPath, req.since, req.until, limit)
	if err != nil {
		q.Warn("segment merge: collect segments failed",
			"streamPath", req.streamPath, "since", req.since, "until", req.until, "error", err)
		return
	}
	// 第二道防线：collect 应只返回 limit+1 行（含注入实现），这里仍按实际
	// 长度判断，防止自定义 collect 无视 limit 传入超大切片。
	if len(segs) > limit {
		q.Warn("segment merge skipped: too many segments",
			"streamPath", req.streamPath, "segments", len(segs), "limit", limit)
		return
	}
	if !shouldMerge(segs) {
		q.Debug("segment merge skipped: insufficient or inconsistent segments",
			"streamPath", req.streamPath, "segments", len(segs))
		return
	}

	// 先构造任务，再把「任务指针」作为槽位值存进去：释放时必须能比对归属，
	// 避免陈旧释放误删同路径新任务的槽位（见 release）。
	mergeTask := &SegmentMergeTask{
		queue:      q,
		streamPath: req.streamPath,
		since:      req.since,
		until:      req.until,
		segments:   segs,
	}
	// 并发 Enqueue 只有一个能占到槽位；落败方不入队、也不得释放槽位。
	if _, loaded := q.inflight.LoadOrStore(req.streamPath, mergeTask); loaded {
		q.Warn("segment merge dropped: same stream already merging",
			"streamPath", req.streamPath, "since", req.since)
		return
	}

	if !q.add(mergeTask) {
		return
	}
	// 只在队列真正接纳后记录，避免队列未运行时同一次请求同时出现「queued」与
	// 「not registered/rejected」两条矛盾日志。
	q.Info("segment merge queued",
		"streamPath", req.streamPath, "segments", len(segs), "since", req.since)
}

// add 是入队的唯一执行点：生产走 Work.AddTask，测试可替换为同步记录器。
// 返回任务是否真的被队列接纳；只有接纳后才算「已入队」（日志与槽位归属一致）。
func (q *SegmentMergeQueue) add(t *SegmentMergeTask) bool {
	// 槽位释放挂到 OnDispose，且必须在 AddTask 之前注册：dispose 监听器与
	// afterStartListeners 同为 append-only 切片，任务启动后再注册既可能永远
	// 不被消费，也与会事件循环 goroutine 读切片构成数据竞争。
	//
	// OnDispose 覆盖「任务被接纳但从未真正跑 Go」（例如父 Job 在事件循环处理
	// 该子任务前停止）的情况；正常路径由 Go 的 defer 提前释放。释放按任务指针
	// 比对归属（CompareAndDelete），两条路径重复触发或陈旧的 OnDispose 迟到都
	// 不会误删同路径新任务的槽位。
	t.OnDispose(func() { q.release(t) })

	if q.addTask != nil {
		q.addTask(t)
		return true
	}
	// 零值/未注册的 Work（Context 为 nil）上 AddTask 会 panic：这种形态只应
	// 出现在测试，直接回收槽位。已停止但注册过的队列交给 AddTaskRejected 识别。
	// 不读 Task.state —— 它由事件循环 goroutine 无锁写入，跨 goroutine 读会
	// 触发 -race（见 plugin.go 中 AddTaskRejected 的说明）。
	//
	// 这里读 q.Work.Context 也是跨 goroutine 读 Task 字段，安全性依赖：队列在
	// AddTask 注册时一次性写入 Context，且本类型没有 Start()/不会触发 reset()，
	// 注册后该字段不再改写。若将来给队列加 Start()，需改用其他判据。
	if q.Work.Context == nil {
		q.release(t)
		q.Warn("segment merge queue not registered", "streamPath", t.streamPath)
		return false
	}
	// AddTask 返回 *task.Task 而不返回 error；被同步拒绝（父 Job 已停止/键冲突/
	// 通道满）时任务永远不会执行，Go 里的 defer release 也不会发生。AddTaskRejected
	// 只依赖 context 状态与子任务表成员关系，能区分「已接纳但父 Job 正在收尾」与
	// 「真的被拒」，在这里兜底回收槽位。
	child := q.Work.AddTask(t)
	if rejected, reason := m7s.AddTaskRejected(&q.Work, child); rejected {
		q.release(t)
		q.Warn("segment merge rejected by queue", "streamPath", t.streamPath, "reason", reason)
		return false
	}
	return true
}

// segmentLimit 返回单次合并允许的最大段数：配置的 MaxSegments（>0）与硬上限
// 取较小值；plugin 为空（测试）时只用硬上限。
func (q *SegmentMergeQueue) segmentLimit() int {
	limit := maxMergeSegmentCount
	if q.plugin != nil {
		if configured := q.plugin.RecordConfig.AutoResume.MaxSegments; configured > 0 && configured < limit {
			limit = configured
		}
	}
	return limit
}

// release 释放 t 占用的去重槽位。由 SegmentMergeTask.Go 的 defer 与 OnDispose
// 调用，必须覆盖所有退出路径（包括合并失败与 panic），否则该流永远无法再次入队。
//
// 用 CompareAndDelete 按任务指针比对归属，而不是无条件 Delete(streamPath)：
// 任务 A 已释放槽位、同路径的新任务 B 又占用了它之后，A 迟到的 OnDispose 只能
// 删掉属于自己的槽位，绝不能删掉 B 的——否则第三次 Enqueue 会再拿到槽位，导致
// 两条合并任务并发处理同一路流。重复释放安全（无匹配即 no-op）。
func (q *SegmentMergeQueue) release(t *SegmentMergeTask) {
	if t == nil {
		return
	}
	q.inflight.CompareAndDelete(t.streamPath, t)
}

// SegmentMergeTask 是单次合并任务。分段与插件/执行器都通过 queue 访问，
// 便于 Task 5 在 Go 中接入 mergeAndReplace。
type SegmentMergeTask struct {
	task.Task

	queue      *SegmentMergeQueue
	streamPath string
	since      time.Time
	// until 是段收集窗口上界（与入队请求一致），仅用于日志/排障。
	until    time.Time
	segments []m7s.RecordStream
}

// Go 实现合并任务主体。
//
// 用 Go() 而非 Run()：合并包含 S3 段下载、ffmpeg concat 与上传，是分钟级
// 阻塞操作；Run() 同步跑在队列（Work）的事件循环上，会卡住整个队列。
// Go() 由 gotask 在独立 goroutine 中启动，并有 panic recover。
//
// 合并是尽力而为：失败只记录 Error + 上传告警，绝不返回错误。返回错误会
// 牵动 gotask 的重试与再次 dispose 语义，而重试并不安全（首段可能已被替换）。
func (t *SegmentMergeTask) Go() error {
	// 去重槽位必须在任何退出路径释放（含 panic）；按任务指针比对归属，不会
	// 误删之后同路径新任务占用的槽位。
	defer t.queue.release(t)

	if err := t.mergeAndReplace(context.Background(), t.segments); err != nil {
		filePath := ""
		if len(t.segments) > 0 {
			filePath = t.segments[0].FilePath
		}
		t.Error("segment merge failed",
			"streamPath", t.streamPath, "segments", len(t.segments),
			"since", t.since, "until", t.until, "error", err)
		m7s.RaiseUploadAlarm(t.queue.pluginDB(), config.AlarmStorageException,
			"segment merge failed", t.streamPath, filePath, err.Error())
	}
	return nil
}
