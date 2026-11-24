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
//
// 每个条目的段收集窗口是 [since, until]：since 是意图起点，until 是意图被删除的
// 时刻。没有上界时，旧会话的条目会把新会话已定稿的段一并收集、拼进旧文件并删除
// 它们的行与对象（跨会话合并），所以 registerResumeIntent 还会主动让旧条目失效。

// pendingMerge 是一个待重试的合并请求。
type pendingMerge struct {
	streamPath string
	// since 是本次录制意图的起点（绝对时间），作为段收集窗口的下界。
	since time.Time
	// until 是本次录制意图被删除的时刻，作为段收集窗口的上界。
	until time.Time
	// expected 是期望段数（= max(resumeIntent.segments, 2)，首段计入）。达到该
	// 段数说明本次意图的所有段都已定稿；不足 2 段本身就没有可合并的内容。
	expected int
	// deadline 超过则放弃等待（或按已有段合并），避免条目永久驻留。
	deadline time.Time
	// lastCount 是上一轮收集到的段数，仅在段数变化时记一条 Debug。
	lastCount int
	// gen 是 store 分配的单调递增代次。快照 → 决策 → 删除期间条目可能被同
	// streamPath 的新条目替换，删除/更新必须比对代次，否则会误删新条目或把新
	// 条目的段数写坏。
	gen uint64
}

// pendingMergeStore 是按 streamPath 索引的待合并表（并发安全、零值可用）。
// 写入来自 HTTP API（StopRecord）与看护 Tick（giveUp），读取/更新只在看护 Tick
// 的 goroutine 上。snapshot 返回值副本，调用方无需持锁决策；对条目的删除/更新
// 一律带 gen 比对（CompareAndDelete 语义）。
type pendingMergeStore struct {
	mu      sync.Mutex
	m       map[string]*pendingMerge
	nextGen uint64
}

// put 登记/覆盖条目并分配代次。同 streamPath 的旧条目被新会话取代时，旧代次的
// 决策结果不会删掉新条目（见 removeIf / noteCount）。
func (s *pendingMergeStore) put(e pendingMerge) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = make(map[string]*pendingMerge)
	}
	s.nextGen++
	e.gen = s.nextGen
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

// remove 按 streamPath 删除条目，返回是否确实删除。用于「新会话取代旧会话」
// 这类明确要整体失效的场景；tick 自己必须用 removeIf 比对代次。
func (s *pendingMergeStore) remove(streamPath string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[streamPath]; !ok {
		return false
	}
	delete(s.m, streamPath)
	return true
}

// has 报告该代次条目是否仍是当前条目。
func (s *pendingMergeStore) has(streamPath string, gen uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[streamPath]
	return ok && e.gen == gen
}

// removeIf 只删除代次相同的条目，返回是否删除。代次不同说明条目已被新会话替换，
// 调用方不得入队、更不得删除新条目。
func (s *pendingMergeStore) removeIf(streamPath string, gen uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[streamPath]
	if !ok || e.gen != gen {
		return false
	}
	delete(s.m, streamPath)
	return true
}

// noteCount 记录本轮收集到的段数，返回上一轮的值；ok=false 表示条目已被删除
// 或已被新条目替换（代次不同）。
func (s *pendingMergeStore) noteCount(streamPath string, gen uint64, n int) (prev int, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[streamPath]
	if !ok || e.gen != gen {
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
	// 首段计入；单段本身没有可合并内容，expected 取 2 让「再来一段就合并」的
	// 判据成立，同时避免记录 0/1 造成「永远达不到」的误读。
	segments := int(it.segments.Load())
	expected := max(segments, 2)
	now := time.Now()
	p.pendingMerges.put(pendingMerge{
		streamPath: it.streamPath,
		since:      it.since,
		until:      now,
		expected:   expected,
		deadline:   now.Add(merge.SettleTimeout),
	})
	p.Info("segment merge pending: waiting for the last segment to settle",
		"streamPath", it.streamPath, "segments", segments, "expected", expected,
		"settleTimeout", merge.SettleTimeout)
}

// tickPendingMerges 是待合并表的一轮重试；依赖以参数注入，便于单测。
//
// deadline 是每个条目的绝对上限，判断放在最前面：到期即按策略入队或放弃并删除，
// 不受「录制仍活跃」或 collect 出错影响——否则该流长期活跃 / DB 持续故障时条目
// 永不过期。未到期时：
//   - 仍有活跃录制 → 保留（trailer/上传期间 Records 已过滤 disposing）；
//   - 收集段（limit 与队列段数上限同语义，队列未注册时为 0）；
//   - 段数 >= 2 且达到期望 → 入队；
//   - 其余保留，段数变化时记一条 Debug。
func (p *MP4Plugin) tickPendingMerges(now time.Time,
	collect func(db *gorm.DB, streamPath string, since, until time.Time, limit int) ([]m7s.RecordStream, error),
	enqueue func(mergeRequest),
) {
	if !p.RecordConfig.AutoResume.Merge.Enable {
		return
	}
	entries := p.pendingMerges.snapshot()
	if len(entries) == 0 {
		return
	}
	limit := p.pendingMergeLimit()
	for _, e := range entries {
		expired := !now.Before(e.deadline)
		if !expired && p.hasActiveRecording(e.streamPath) {
			continue
		}
		if collect == nil || enqueue == nil {
			// 没有数据库或合并队列（gorm 对 nil DB 会 panic；队列注册可能被拒）：
			// 到期前保留，到期后放弃，避免条目无界堆积。
			if expired && p.pendingMerges.removeIf(e.streamPath, e.gen) {
				p.Warn("segment merge: give up pending merge, merge pipeline unavailable",
					"streamPath", e.streamPath, "expected", e.expected,
					"mergeQueue", enqueue != nil, "collector", collect != nil)
			}
			continue
		}
		segs, err := collect(p.DB, e.streamPath, e.since, e.until, limit)
		if err != nil {
			if expired {
				// 不能因 collect 持续失败让条目永驻（S2）。
				if p.pendingMerges.removeIf(e.streamPath, e.gen) {
					p.Warn("segment merge: settle timeout after collect error, giving up",
						"streamPath", e.streamPath, "expected", e.expected, "error", err)
				}
			} else {
				p.Warn("segment merge: collect pending segments failed",
					"streamPath", e.streamPath, "since", e.since, "until", e.until, "error", err)
			}
			continue
		}
		count := len(segs)
		if count >= 2 && count >= e.expected {
			p.enqueuePendingMerge(e, count, enqueue)
			continue
		}
		if expired {
			if count >= 2 {
				p.Warn("segment merge: settle timeout, merging collected segments",
					"streamPath", e.streamPath, "segments", count, "expected", e.expected)
				p.enqueuePendingMerge(e, count, enqueue)
			} else if p.pendingMerges.removeIf(e.streamPath, e.gen) {
				// 单段录制（或最后一段始终没定稿）是常态：到期放弃用 Debug，
				// 不与真正的异常抢告警。
				p.Debug("segment merge: settle timeout, giving up pending merge",
					"streamPath", e.streamPath, "segments", count, "expected", e.expected)
			}
			continue
		}
		if prev, ok := p.pendingMerges.noteCount(e.streamPath, e.gen, count); ok && prev != count {
			p.Debug("segment merge: still waiting for the last segment",
				"streamPath", e.streamPath, "segments", count, "expected", e.expected)
		}
	}
}

// enqueuePendingMerge 按「核对代次 → 入队 → 按代次删除」的顺序收尾。
//
// 先核对：条目在 collect 期间可能已被同 streamPath 的新条目替换，此时旧条目的
// since/until 已失效，不能入队。
// 后删除：入队本身是同步的（Enqueue 内部再收集一次），删除放在其后才不会出现
// 「条目已删、入队失败」。入队被 Enqueue 内部拒绝（同流正在合并 / 超出段数上限 /
// shouldMerge 为假）时不做重试——这些都不是暂时性失败，交给后续会话或 deadline
// 兜底，仅在同代次条目仍存在时记 Debug。
func (p *MP4Plugin) enqueuePendingMerge(e pendingMerge, count int, enqueue func(mergeRequest)) {
	if !p.pendingMerges.has(e.streamPath, e.gen) {
		p.Debug("segment merge: pending entry replaced before enqueue, skipping",
			"streamPath", e.streamPath, "expected", e.expected)
		return
	}
	p.Info("segment merge enqueued from pending table",
		"streamPath", e.streamPath, "segments", count, "expected", e.expected)
	enqueue(mergeRequest{streamPath: e.streamPath, since: e.since, until: e.until})
	if !p.pendingMerges.removeIf(e.streamPath, e.gen) {
		// 入队期间条目被替换：新条目属于新会话，保留它。
		p.Debug("segment merge: pending entry replaced during enqueue, kept new entry",
			"streamPath", e.streamPath)
	}
}

// pendingMergeLimit 返回段收集上限，语义与 SegmentMergeQueue.segmentLimit 一致：
// 配置的 MaxSegments（>0）与硬上限取较小值；队列未注册时返回 0（不限）。
func (p *MP4Plugin) pendingMergeLimit() int {
	if p.mergeQueue == nil {
		return 0
	}
	return p.mergeQueue.segmentLimit()
}

// startSegmentMergeQueue 在插件 Start 内为本次生命周期注册合并队列。
//
// 每个插件实例一个队列：进程内重启（ErrRestart）会造新插件实例，而 gotask 不会
// 重置已 dispose 任务的 stopOnce，复用包级实例会让新 Start 的 AddTask 被拒绝，
// 之后所有入队静默失效——而待合并条目此时已被删除，合并机会就此丢失。
//
// AddTask 依赖插件自己的 Work 已启动，因此只能在 Start 内调用（与 autoResumeTask
// 相同）。被拒时清空字段并记 Error，tick 会保留条目到 deadline 再告警，不静默。
func (p *MP4Plugin) startSegmentMergeQueue() {
	q := &SegmentMergeQueue{
		plugin: p,
		runner: ffmpegRunner{path: p.RecordConfig.AutoResume.Merge.FFmpegPath},
	}
	p.mergeQueue = q
	child := p.AddTask(q)
	if rejected, reason := m7s.AddTaskRejected(p, child); rejected {
		p.mergeQueue = nil
		p.Error("segment merge queue rejected by plugin", "reason", reason)
	}
}
