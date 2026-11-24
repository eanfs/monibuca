package plugin_mp4

import (
	"sync"
	"time"

	task "github.com/eanfs/gotask"
	"gorm.io/gorm"
	"m7s.live/v5"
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
}

// maxMergeSegmentCount 是单次合并的硬上限（段数）。异常情况下一次合并可能
// 拉起几十次对象下载与一次超长 ffmpeg，必须在入队前拒绝。
const maxMergeSegmentCount = 64

// SegmentMergeQueue 是按 streamPath 去重的 task.Work 队列。
//
// plugin 提供 DB 与日志上下文，runner 是 ffmpeg 执行器；二者在队列注册时注入。
// 去重槽位（inflight）在入队前占用，由 SegmentMergeTask.Go 退出时的 defer 释放：
// 合并期间同一流不会重复入队，任务无论成功、失败还是提前返回都不会永久占位。
type SegmentMergeQueue struct {
	task.Work

	plugin *MP4Plugin
	runner mergeRunner

	// collect 可注入段收集实现（测试用）；nil 时使用包级 collectMergeSegments。
	collect func(db *gorm.DB, streamPath string, since time.Time) ([]m7s.RecordStream, error)

	// addTask 可注入入队执行点（测试用）；nil 时走 Work.AddTask。
	// 测试替换它即可同步观测「是否入队」，无需启动事件循环或等待 goroutine。
	addTask func(*SegmentMergeTask)

	// inflight 记录正在合并的 streamPath（sync.Map 作为去重集合）。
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
// 只有真正入队后才持有去重槽位，槽位由任务 Go 退出时的 defer 释放。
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
	segs, err := collect(db, req.streamPath, req.since)
	if err != nil {
		q.Warn("segment merge: collect segments failed",
			"streamPath", req.streamPath, "since", req.since, "error", err)
		return
	}
	if limit := q.segmentLimit(); len(segs) > limit {
		q.Warn("segment merge skipped: too many segments",
			"streamPath", req.streamPath, "segments", len(segs), "limit", limit)
		return
	}
	if !shouldMerge(segs) {
		q.Debug("segment merge skipped: insufficient or inconsistent segments",
			"streamPath", req.streamPath, "segments", len(segs))
		return
	}

	// 并发 Enqueue 只有一个能占到槽位；落败方不入队、也不得释放槽位。
	if _, loaded := q.inflight.LoadOrStore(req.streamPath, struct{}{}); loaded {
		q.Warn("segment merge dropped: same stream already merging",
			"streamPath", req.streamPath, "since", req.since)
		return
	}

	q.Info("segment merge queued",
		"streamPath", req.streamPath, "segments", len(segs), "since", req.since)
	q.add(&SegmentMergeTask{
		queue:      q,
		streamPath: req.streamPath,
		since:      req.since,
		segments:   segs,
	})
}

// add 是入队的唯一执行点：生产走 Work.AddTask，测试可替换为同步记录器。
func (q *SegmentMergeQueue) add(t *SegmentMergeTask) {
	if q.addTask != nil {
		q.addTask(t)
		return
	}
	// 队列未运行（尚未 STARTED 或已进入 DISPOSING）时 AddTask 会被拒绝且任务
	// 永远不会执行，Go 里的 release 也就不会发生——必须回收槽位，否则该
	// streamPath 永久残留、再也无法入队。
	//
	// 这里留两道闸：先用 GetState 挡掉明显未启动/正在停止的队列（省一次
	// AddTask；且零值 task.Work 的 Context 为 nil，AddTask 会 panic，不能用
	// IsStopped 判断）；AddTask 返回后再用 AddTaskRejected 兜底——它能区分
	// 「已接纳但父 Job 正在收尾」与「真的被同步拒绝」，覆盖 GetState 检查与
	// AddTask 之间队列刚好停止的窄窗口。
	if st := q.GetState(); st < task.TASK_STATE_STARTED || st >= task.TASK_STATE_DISPOSING {
		q.release(t.streamPath)
		q.Warn("segment merge queue not running, drop request",
			"streamPath", t.streamPath, "state", st)
		return
	}
	child := q.Work.AddTask(t)
	if rejected, reason := m7s.AddTaskRejected(&q.Work, child); rejected {
		q.release(t.streamPath)
		q.Warn("segment merge rejected by queue", "streamPath", t.streamPath, "reason", reason)
	}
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

// release 释放 streamPath 的去重槽位。由 SegmentMergeTask.Go 的 defer 调用，
// 必须覆盖所有退出路径（包括合并失败与 panic），否则该流永远无法再次入队。
// 重复调用安全（sync.Map.Delete 幂等）。
func (q *SegmentMergeQueue) release(streamPath string) {
	q.inflight.Delete(streamPath)
}

// SegmentMergeTask 是单次合并任务。分段与插件/执行器都通过 queue 访问，
// 便于 Task 5 在 Go 中接入 mergeAndReplace。
type SegmentMergeTask struct {
	task.Task

	queue      *SegmentMergeQueue
	streamPath string
	since      time.Time
	segments   []m7s.RecordStream
}

// Go 实现合并任务主体。
//
// 用 Go() 而非 Run()：合并包含 S3 段下载、ffmpeg concat 与上传，是分钟级
// 阻塞操作；Run() 同步跑在队列（Work）的事件循环上，会卡住整个队列。
// Go() 由 gotask 在独立 goroutine 中启动，并有 panic recover。
func (t *SegmentMergeTask) Go() error {
	// 去重槽位必须在任何退出路径释放（含 panic）；放在 defer 里保证不漏。
	defer t.queue.release(t.streamPath)

	// Task 5: 在此调用 mergeAndReplace 执行下载→拼接→上传覆盖→删除余段→改 DB。
	return nil
}
