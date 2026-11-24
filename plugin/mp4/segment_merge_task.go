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

// SegmentMergeQueue 是按 streamPath 去重的 task.Work 队列。
//
// plugin 提供 DB 与日志上下文，runner 是 ffmpeg 执行器；二者在队列注册时注入。
// 去重槽位（inflight）在入队前占用，由 SegmentMergeTask.Run 的 defer 释放：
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
// 失败语义：
//   - collect 出错：记 Warn、不入队，也不占用去重槽位（下次请求可正常重试）；
//   - shouldMerge 为假（段不足/存储类型不一致等）：属于正常情况，Debug 级别，
//     不入队；
//   - 同一 streamPath 已在合并中：幂等丢弃，避免重复处理同一批对象。
//
// 只有真正入队后才持有去重槽位，槽位由任务 Run 的 defer 释放。
func (q *SegmentMergeQueue) Enqueue(req mergeRequest) {
	if _, ok := q.inflight.Load(req.streamPath); ok {
		q.Debug("segment merge already in flight", "streamPath", req.streamPath)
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
	if !shouldMerge(segs) {
		q.Debug("segment merge skipped: insufficient or inconsistent segments",
			"streamPath", req.streamPath, "segments", len(segs))
		return
	}

	// 并发 Enqueue 只有一个能占到槽位；落败方不入队、也不得释放槽位。
	if _, loaded := q.inflight.LoadOrStore(req.streamPath, struct{}{}); loaded {
		q.Debug("segment merge already in flight", "streamPath", req.streamPath)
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
	q.Work.AddTask(t)
}

// release 释放 streamPath 的去重槽位。由 SegmentMergeTask.Run 的 defer 调用，
// 必须覆盖所有退出路径（包括合并失败），否则该流永远无法再次入队。
// 重复调用安全（sync.Map.Delete 幂等）。
func (q *SegmentMergeQueue) release(streamPath string) {
	q.inflight.Delete(streamPath)
}

// SegmentMergeTask 是单次合并任务。分段与插件/执行器都通过 queue 访问，
// 便于 Task 5 在 Run 中接入 mergeAndReplace。
type SegmentMergeTask struct {
	task.Task

	queue      *SegmentMergeQueue
	streamPath string
	since      time.Time
	segments   []m7s.RecordStream
}

func (t *SegmentMergeTask) Run() error {
	// 去重槽位必须在任何退出路径释放；放在 defer 里保证失败/提前返回也不漏。
	defer t.queue.release(t.streamPath)

	// Task 5: 在此调用 mergeAndReplace 执行下载→拼接→上传覆盖→删除余段→改 DB。
	return task.ErrTaskComplete
}
