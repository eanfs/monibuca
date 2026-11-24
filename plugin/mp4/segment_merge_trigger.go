package plugin_mp4

import (
	"sync"
	"time"

	"gorm.io/gorm"
	"m7s.live/v5"
)

// segment_merge_trigger.go 是录制段合并的触发层：把「录制意图结束但最后一段尚未
// 定稿」的情况登记成待合并条目，由续录看护 Tick 周期重试，直到段数达标或超时。
//
// 为什么不能在 giveUp / StopRecord 现场直接 Enqueue：progressive mp4 的 end_time
// 要等本地 trailer 重写、对象上传、延迟写库全部完成后才落库（collectMergeSegments
// 只认 end_time 非空的行）。意图结束的那一刻最后一段几乎总是还没定稿，立即入队
// 只会合到 n-1 段——首段被替换成「少了最后一段」的内容，最后一段则成为残留。
//
// 待合并条目本身不执行合并，只表示「这个 streamPath 的本次录制还差段」，最多
// 存活 SettleTimeout；真正是否合并仍由 SegmentMergeQueue.Enqueue 自己的
// collect + shouldMerge 决定。

// pendingMerge 是一个待重试的合并请求。
type pendingMerge struct {
	streamPath string
	// since 是本次录制意图的起点（绝对时间），作为段收集窗口的下界。
	since time.Time
	// expected 是期望段数（= resumeIntent.segments，首段计入）。达到该段数说明
	// 本次意图的所有段都已定稿。
	expected int
	// deadline 超过则放弃等待（或按已有段合并），避免条目永久驻留。
	deadline time.Time
	// lastCount 是上一轮收集到的段数，仅在段数变化时记一条 Debug。
	lastCount int
}

// pendingMergeStore 是按 streamPath 索引的待合并表（并发安全、零值可用）。
// 写入来自 HTTP API（StopRecord）与看护 Tick（giveUp），读取/更新只在看护 Tick
// 的 goroutine 上。snapshot 返回值副本，调用方无需持锁决策。
type pendingMergeStore struct {
	mu sync.Mutex
	m  map[string]*pendingMerge
}

func (s *pendingMergeStore) put(e pendingMerge) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = make(map[string]*pendingMerge)
	}
	s.m[e.streamPath] = &e
}

func (s *pendingMergeStore) snapshot() []pendingMerge {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.m) == 0 {
		return nil
	}
	out := make([]pendingMerge, 0, len(s.m))
	for _, e := range s.m {
		out = append(out, *e)
	}
	return out
}

// remove 删除条目并报告是否确实删除。入队前必须先删除成功：删除失败说明条目已
// 被其它路径处理，此时再入队会重复合并同一批段。
func (s *pendingMergeStore) remove(streamPath string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[streamPath]; !ok {
		return false
	}
	delete(s.m, streamPath)
	return true
}

// noteCount 记录本轮收集到的段数，返回上一轮的值；ok=false 表示条目已被删除。
func (s *pendingMergeStore) noteCount(streamPath string, n int) (prev int, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[streamPath]
	if !ok {
		return 0, false
	}
	prev = e.lastCount
	e.lastCount = n
	return prev, true
}

// trackPendingMerge 把已结束的录制意图登记为待合并条目。
//
// 三个登记点（giveUp 两条原因、StopRecord、OnRecordTaskStopped）都走这里；
// nil 意图（没有在飞的意图）与合并关闭时什么都不做。最后一段通常要等 trailer
// 重写 + 上传 + 延迟写库才定稿，所以这里只登记，不直接入队。
func (p *MP4Plugin) trackPendingMerge(it *resumeIntent) {
	if it == nil {
		return
	}
	merge := p.RecordConfig.AutoResume.Merge
	if !merge.Enable {
		return
	}
	if it.since.IsZero() {
		// 零值 since 会让段收集退化成查全表（见 SegmentMergeQueue.Enqueue），
		// 宁可放弃这次合并也不用错误窗口去碰历史段。
		p.Debug("segment merge: skip pending merge, recording start time unknown",
			"streamPath", it.streamPath)
		return
	}
	p.pendingMerges.put(pendingMerge{
		streamPath: it.streamPath,
		since:      it.since,
		expected:   it.segments,
		deadline:   time.Now().Add(merge.SettleTimeout),
	})
	p.Info("segment merge pending: waiting for the last segment to settle",
		"streamPath", it.streamPath, "expected", it.segments, "settleTimeout", merge.SettleTimeout)
}

// tickPendingMerges 是待合并表的一轮重试；依赖以参数注入，便于单测。
//
// 每个条目：
//   - 仍有活跃录制 → 保留（trailer/上传期间 Records 已过滤 disposing，这里不会
//     把收尾中的任务当活跃）；
//   - 收集段（limit 与 SegmentMergeQueue 的段数上限同语义，队列未注册时为 0）；
//   - 段数 >= 2 且达到期望 → 入队并删除条目；
//   - 未达标但已到 deadline → 有 >= 2 段就 Warn 后照常入队，否则 Warn 放弃；
//   - 其余保留，段数变化时记一条 Debug。
func (p *MP4Plugin) tickPendingMerges(now time.Time,
	collect func(db *gorm.DB, streamPath string, since time.Time, limit int) ([]m7s.RecordStream, error),
	enqueue func(mergeRequest),
) {
	if !p.RecordConfig.AutoResume.Merge.Enable {
		return
	}
	if enqueue == nil {
		return
	}
	entries := p.pendingMerges.snapshot()
	if len(entries) == 0 {
		return
	}
	limit := p.pendingMergeLimit()
	for _, e := range entries {
		if p.hasActiveRecording(e.streamPath) {
			continue
		}
		if collect == nil {
			// 没有数据库（gorm 对 nil DB 会 panic）无从判断段数：保留到 deadline
			// 后放弃，避免条目无界堆积。
			if !now.Before(e.deadline) && p.pendingMerges.remove(e.streamPath) {
				p.Warn("segment merge: give up pending merge, segment collection unavailable",
					"streamPath", e.streamPath, "expected", e.expected)
			}
			continue
		}
		segs, err := collect(p.DB, e.streamPath, e.since, limit)
		if err != nil {
			p.Warn("segment merge: collect pending segments failed",
				"streamPath", e.streamPath, "since", e.since, "error", err)
			continue
		}
		count := len(segs)
		if count >= 2 && count >= e.expected {
			p.enqueuePendingMerge(e, count, enqueue)
			continue
		}
		if !now.Before(e.deadline) {
			if count >= 2 {
				p.Warn("segment merge: settle timeout, merging collected segments",
					"streamPath", e.streamPath, "segments", count, "expected", e.expected)
				p.enqueuePendingMerge(e, count, enqueue)
			} else if p.pendingMerges.remove(e.streamPath) {
				p.Warn("segment merge: settle timeout, giving up pending merge",
					"streamPath", e.streamPath, "segments", count, "expected", e.expected)
			}
			continue
		}
		if prev, ok := p.pendingMerges.noteCount(e.streamPath, count); ok && prev != count {
			p.Debug("segment merge: still waiting for the last segment",
				"streamPath", e.streamPath, "segments", count, "expected", e.expected)
		}
	}
}

// enqueuePendingMerge 删除条目后入队：先删除保证同一批段只入队一次。
func (p *MP4Plugin) enqueuePendingMerge(e pendingMerge, count int, enqueue func(mergeRequest)) {
	if !p.pendingMerges.remove(e.streamPath) {
		return
	}
	p.Info("segment merge enqueued from pending table",
		"streamPath", e.streamPath, "segments", count, "expected", e.expected)
	enqueue(mergeRequest{streamPath: e.streamPath, since: e.since})
}

// pendingMergeLimit 返回段收集上限，语义与 SegmentMergeQueue.segmentLimit 一致：
// 配置的 MaxSegments（>0）与硬上限取较小值；队列尚未注册时返回 0（不限）。
func (p *MP4Plugin) pendingMergeLimit() int {
	if segmentMergeQueue.plugin == nil {
		return 0
	}
	return segmentMergeQueue.segmentLimit()
}

// startSegmentMergeQueue 在插件 Start 内注册合并队列。
//
// 必须写包级变量本身而不是新造一个实例：看护 Tick 用 segmentMergeQueue.Enqueue
// 入队，注册到别的零值实例上会让入队全部落到「未注册队列」分支。AddTask 依赖
// 插件自己的 Work 已启动，因此只能在 Start 内调用（与 autoResumeTask 相同）。
func (p *MP4Plugin) startSegmentMergeQueue() {
	segmentMergeQueue.plugin = p
	segmentMergeQueue.runner = ffmpegRunner{path: p.RecordConfig.AutoResume.Merge.FFmpegPath}
	p.AddTask(&segmentMergeQueue)
}
