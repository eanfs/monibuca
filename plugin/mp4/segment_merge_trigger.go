package plugin_mp4

import (
	"os/exec"
	"slices"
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
// 它们的行与对象（跨会话合并）。上界已经足够隔离会话，因此同一 streamPath 允许
// 并存多个条目：新会话开始时不删除旧条目，否则「时长到期/显式 stop 后立刻开下一
// 场」（其-server 的常态）会把上一场尚未处理的合并静默吞掉。tick 按 until 升序
// 逐条处理；同流并发由合并队列自己的 streamPath 去重兜底。

// pendingMerge 是一个待重试的合并请求。
type pendingMerge struct {
	streamPath string
	// since 是本次录制意图的起点（绝对时间），作为段收集窗口的下界。
	since time.Time
	// until 是本次录制意图被删除的时刻，作为段收集窗口的上界。已知窄场景：
	// 开片时 DB 入库失败、由延迟闭包以 INSERT 补写时，created_at 是补写时刻而非
	// 开片时刻，可能晚于 until，导致该段被自己的窗口排除（仅此场景，且需要
	// 开片入库失败 + 对象存储延迟写库同时发生）。
	until time.Time
	// expected 是期望段数（= max(resumeIntent.segments, 2)，首段计入）。达到该
	// 段数说明本次意图的所有段都已定稿；不足 2 段本身就没有可合并的内容。
	expected int
	// retried 是该窗口因「首段已替换但 DB 未提交」重新登记的累计次数（0=首次，
	// 仅 requeueNotCommittedMerge 会增加）。达到 maxMergeRequeueAttempts 后不再
	// 重登记，避免标记损坏/DB 长期故障时无限重试。
	retried int
	// retryAfter 是重登记后的退避到期时刻（零值=无退避）：Tick 在到期前保留条目，
	// 不收集也不入队。若没有退避，3 次预算会在约 3 个 Tick（~15s）内烧完，
	// 持续十几秒以上的写侧故障（磁盘满/写锁）就会被永久放弃。
	retryAfter time.Time
	// deadline 超过则放弃等待（或按已有段合并），避免条目永久驻留。
	deadline time.Time
	// lastCount 是上一轮收集到的段数，仅在段数变化时记一条 Debug。
	lastCount int
	// gen 是 store 分配的单调递增代次。快照 → 决策 → 删除期间该条目可能已被
	// 删除（同流的其它条目不受影响），删除/更新必须比对代次，否则会后续条目
	// 的段数写坏或误删。
	gen uint64
}

// maxPendingMergesPerStream 限制同一 streamPath 的待合并条目数。正常最多一两场
// （上一场还没处理完、下一场又结束）；达到上限说明 Tick 长期无法处理（DB 持续
// 故障 / 合并队列长期被拒），保留最新的、丢弃最旧的，避免单路流无界堆积。
const maxPendingMergesPerStream = 8

// pendingMergeStore 是按 streamPath 索引的待合并表（并发安全、零值可用）。
// 同一 streamPath 允许并存多个条目：每场录制有各自的 [since, until] 窗口，
// 新会话不得吞掉上一场尚未处理的条目。
// 写入来自 HTTP API（StopRecord）与看护 Tick（giveUp），读取/更新只在看护 Tick
// 的 goroutine 上。snapshot 返回值副本，调用方无需持锁决策；对条目的删除/更新
// 一律带 gen 比对（CompareAndDelete 语义）。
type pendingMergeStore struct {
	mu      sync.Mutex
	m       map[string][]*pendingMerge
	nextGen uint64
}

// put 追加条目并分配代次，返回因超过单流上限被丢弃的最旧条目（可能为 nil）。
// 追加顺序即登记顺序（约等于 until 升序）；tick 会再按 until 显式排序。
func (s *pendingMergeStore) put(e pendingMerge) (dropped *pendingMerge) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = make(map[string][]*pendingMerge)
	}
	list := s.m[e.streamPath]
	if len(list) >= maxPendingMergesPerStream {
		dropped = list[0]
		list = append([]*pendingMerge(nil), list[1:]...)
	}
	s.nextGen++
	e.gen = s.nextGen
	s.m[e.streamPath] = append(list, &e)
	return dropped
}

func (s *pendingMergeStore) snapshot() []pendingMerge {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []pendingMerge
	for _, list := range s.m {
		for _, e := range list {
			out = append(out, *e)
		}
	}
	return out
}

// findLocked 返回该 streamPath 下代次匹配的条目下标，-1 表示不存在。
// 调用方必须持有 s.mu。
func (s *pendingMergeStore) findLocked(streamPath string, gen uint64) int {
	for i, e := range s.m[streamPath] {
		if e.gen == gen {
			return i
		}
	}
	return -1
}

// has 报告该代次条目是否仍存在。
func (s *pendingMergeStore) has(streamPath string, gen uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.findLocked(streamPath, gen) >= 0
}

// removeIf 只删除代次相同的条目，返回是否删除。代次不同说明它是另一场录制的
// 条目（可能同 streamPath），调用方不得入队、更不得删除它。
func (s *pendingMergeStore) removeIf(streamPath string, gen uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.m[streamPath]
	i := s.findLocked(streamPath, gen)
	if i < 0 {
		return false
	}
	if len(list) == 1 {
		delete(s.m, streamPath)
	} else {
		s.m[streamPath] = append(list[:i], list[i+1:]...)
	}
	return true
}

// noteCount 记录本轮收集到的段数，返回上一轮的值；ok=false 表示条目已被删除。
func (s *pendingMergeStore) noteCount(streamPath string, gen uint64, n int) (prev int, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.findLocked(streamPath, gen)
	if i < 0 {
		return 0, false
	}
	e := s.m[streamPath][i]
	prev = e.lastCount
	e.lastCount = n
	return prev, true
}

// trackPendingMerge 把已结束的录制意图登记为待合并条目，窗口上界取登记时刻。
//
// 三个登记点（giveUp 两条原因、StopRecord、OnRecordTaskStopped）都走这里；
// nil 意图（没有在飞的意图）与合并关闭时什么都不做。最后一段通常要等 trailer
// 重写 + 上传 + 延迟写库才定稿，所以这里只登记，不直接入队。
func (p *MP4Plugin) trackPendingMerge(it *resumeIntent) {
	p.trackPendingMergeUntil(it, time.Time{})
}

// trackPendingMergeUntil 与 trackPendingMerge 相同，但显式指定窗口上界 until。
//
// until 用于「新录制已开始」的场景（/mp4/api/start 覆盖旧意图）：上界必须是
// 新录制启动之前的时刻，否则旧条目会把新会话已定稿的段一并收集、拼进旧文件并
// 删除它们的行与对象。零值表示「意图结束点」登记（调用方没有新会话要隔离），
// 上界取登记时刻，与 trackPendingMerge 的既有语义一致。
func (p *MP4Plugin) trackPendingMergeUntil(it *resumeIntent, until time.Time) {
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
	if until.IsZero() {
		until = now
	} else {
		// created_at 列可能只到秒级：cutoff 与新会话首段落在同一秒时，
		// created_at <= cutoff 会把新段收进旧窗口。回退 1 秒作为保护边距：
		// 宁可漏掉旧会话最后 1 秒内写入的段（只是少合一段，数据不丢），
		// 也不能收进新会话的段。
		until = until.Add(-time.Second)
		if until.Before(it.since) {
			// 上界早于本场起点：clamp 到 since，得到空窗口（该场跳过合并，
			// 数据完整保留）。绝不能前移到 now——那会把新会话的段重新收进来。
			p.Debug("segment merge: cutoff before recording start, using an empty window",
				"streamPath", it.streamPath, "since", it.since, "cutoff", until)
			until = it.since
		}
	}
	dropped := p.pendingMerges.put(pendingMerge{
		streamPath: it.streamPath,
		since:      it.since,
		until:      until,
		expected:   expected,
		deadline:   now.Add(merge.SettleTimeout),
	})
	if dropped != nil {
		p.Warn("segment merge: too many pending merges for stream, dropped oldest",
			"streamPath", dropped.streamPath, "since", dropped.since, "until", dropped.until,
			"limit", maxPendingMergesPerStream)
	}
	p.Info("segment merge pending: waiting for the last segment to settle",
		"streamPath", it.streamPath, "segments", segments, "expected", expected,
		"settleTimeout", merge.SettleTimeout)
}

// tickPendingMerges 是待合并表的一轮重试；依赖以参数注入，便于单测。
//
// 同一 streamPath 可并存多场录制的条目，按 until 升序处理（先结束的会话先合并，
// 保证合并在时间上连续；并发由队列的 streamPath 去重兜底）。每个条目独立判定，
// 一个条目删除/入队不影响同流的其它条目。
//
// deadline 是每个条目的绝对上限，判断紧跟退避判断之后：到期即按策略入队或放弃并
// 删除，不受「录制仍活跃」或 collect 出错影响——否则该流长期活跃 / DB 持续故障时
// 条目永不过期。retryAfter 是重登记后的退避时刻（见 pendingMerge），到期前条目
// 保留但不处理，也不消耗重登记次数。未到期时：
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
	// snapshot 按 map 遍历返回，顺序不定；显式按窗口上界排序（同 until 时按
	// 代次，保证结果可复现）。
	slices.SortStableFunc(entries, func(a, b pendingMerge) int {
		if c := a.until.Compare(b.until); c != 0 {
			return c
		}
		switch {
		case a.gen < b.gen:
			return -1
		case a.gen > b.gen:
			return 1
		}
		return 0
	})
	limit := p.pendingMergeLimit()
	for _, e := range entries {
		// 重登记后的退避窗口：保留条目，不消耗次数、不 collect、不入队。
		// 有效期 ≈ mergeRequeueBackoff × maxMergeRequeueAttempts，给持续十几秒
		// 以上的写侧故障（磁盘满/写锁）留出恢复时间。
		if !e.retryAfter.IsZero() && now.Before(e.retryAfter) {
			continue
		}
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

// enqueuePendingMerge 按「核对代次 → 队列空闲 → 入队 → 按代次删除」的顺序收尾。
//
// 先核对：条目在 collect 期间可能已被删除（另一条路径已处理/放弃），此时不能再
// 入队。
// 再判队列空闲：同流已有合并在进行时，队列会拒绝本次请求，而入队结果无法回传，
// 删除条目就等于静默丢失这一场合并；此时保留条目，等合并完成后的下一轮再试
// （队列的 inflight 由任务退出 defer / OnDispose 保证释放）。测试注入 enqueue
// 且未注册队列时无此判据，同批多个条目会依次入队（由真实队列的去重兜底）。
// 后删除：入队本身是同步的（Enqueue 内部再收集一次），删除放在其后才不会出现
// 「条目已删、入队失败」。入队被 Enqueue 内部拒绝（超出段数上限 / shouldMerge
// 为假）时不做重试——这些都不是暂时性失败，仅记 Debug。
func (p *MP4Plugin) enqueuePendingMerge(e pendingMerge, count int, enqueue func(mergeRequest)) {
	if !p.pendingMerges.has(e.streamPath, e.gen) {
		p.Debug("segment merge: pending entry removed before enqueue, skipping",
			"streamPath", e.streamPath, "expected", e.expected)
		return
	}
	if p.mergeQueueBusy(e.streamPath) {
		p.Debug("segment merge: same stream still merging, keeping pending entry",
			"streamPath", e.streamPath, "since", e.since, "until", e.until)
		return
	}
	p.Info("segment merge enqueued from pending table",
		"streamPath", e.streamPath, "segments", count, "expected", e.expected,
		"since", e.since, "until", e.until)
	enqueue(mergeRequest{streamPath: e.streamPath, since: e.since, until: e.until, expected: e.expected, retried: e.retried})
	if !p.pendingMerges.removeIf(e.streamPath, e.gen) {
		// 入队期间条目已被删除（例如并发的 StopRecord 路径处理过）：只记 Debug，
		// 同流的其它条目不受影响。
		p.Debug("segment merge: pending entry removed during enqueue",
			"streamPath", e.streamPath)
	}
}

// maxMergeRequeueAttempts 是同一窗口因「首段已替换但 DB 未提交」重新登记的次数
// 上限。超过后放弃并记 Error：首段已被替换而 DB 始终无法提交，继续重试只会每轮
// 重复失败并占用合并名额，必须人工核对标记文件与 DB。
const maxMergeRequeueAttempts = 3

// mergeRequeueBackoff 是两次「DB 未提交」重登记之间的最小间隔。上限 3 次配合
// 1 分钟退避，有效重试窗口约 3 分钟；没有退避时 3 次预算约 15s（3 个看护 Tick）
// 就会烧完，短暂的写侧故障也会被永久放弃。
const mergeRequeueBackoff = time.Minute

// requeueNotCommittedMerge 在「首段已被替换/上传成功但 DB 事务未提交」时，把
// 同一 [since, until] 与 expected 重新放回待合并表，由看护 Tick 重试收敛。
//
// 收敛依据是首段旁的标记文件：首段当前大小与标记的 original_size 不同即说明替换
// 已完成，重试只补 DB 与删段，不会重复拼接。deadline 取 SettleTimeout（最小 1m），
// 超时后条目按常规策略放弃，不会永久驻留。重登记最多 maxMergeRequeueAttempts 次
// （retried 随条目一起传递），每次间隔 mergeRequeueBackoff（retryAfter），
// 超限记 Error 并给出标记路径，交给人工处置。plugin 为空（单测直接构造的任务）
// 时跳过重登记。
func (t *SegmentMergeTask) requeueNotCommittedMerge() {
	if t.queue == nil || t.queue.plugin == nil {
		return
	}
	markerPath := ""
	if len(t.segments) > 0 {
		markerPath = markerPathFor(t.segments[0].FilePath)
	}
	if t.retried >= maxMergeRequeueAttempts {
		t.Error("segment merge: giving up convergence after repeated re-queues, manual action required",
			"streamPath", t.streamPath, "since", t.since, "until", t.until,
			"attempts", t.retried, "markerPath", markerPath)
		return
	}
	settle := t.queue.plugin.RecordConfig.AutoResume.Merge.SettleTimeout
	if settle < time.Minute {
		settle = time.Minute
	}
	deadline := time.Now().Add(settle)
	dropped := t.queue.plugin.pendingMerges.put(pendingMerge{
		streamPath: t.streamPath,
		since:      t.since,
		until:      t.until,
		expected:   t.expected,
		retried:    t.retried + 1,
		retryAfter: time.Now().Add(mergeRequeueBackoff),
		deadline:   deadline,
	})
	if dropped != nil {
		t.Warn("segment merge: too many pending merges for stream, dropped oldest",
			"streamPath", dropped.streamPath, "since", dropped.since, "until", dropped.until,
			"limit", maxPendingMergesPerStream)
	}
	t.Warn("segment merge: first segment replaced but DB not committed, re-queued for convergence",
		"streamPath", t.streamPath, "since", t.since, "until", t.until,
		"attempt", t.retried+1, "maxAttempts", maxMergeRequeueAttempts,
		"retryBy", deadline, "markerPath", markerPath)
}

// mergeQueueBusy 报告合并队列是否已有同一 streamPath 的合并在进行。
// 队列未注册（nil）时按空闲处理：调用方随后会因 enqueue 为 nil 走别的分支。
func (p *MP4Plugin) mergeQueueBusy(streamPath string) bool {
	q := p.mergeQueue.Load()
	if q == nil {
		return false
	}
	_, busy := q.inflight.Load(streamPath)
	return busy
}

// pendingMergeLimit 返回段收集上限，语义与 SegmentMergeQueue.segmentLimit 一致：
// 配置的 MaxSegments（>0）与硬上限取较小值；队列未注册时返回 0（不限）。
func (p *MP4Plugin) pendingMergeLimit() int {
	q := p.mergeQueue.Load()
	if q == nil {
		return 0
	}
	return q.segmentLimit()
}

// startSegmentMergeQueue 在插件 Start 内为本次生命周期注册合并队列。
//
// 每个插件实例一个队列：进程内重启（ErrRestart）会造新插件实例，而 gotask 不会
// 重置已 dispose 任务的 stopOnce，复用包级实例会让新 Start 的 AddTask 被拒绝，
// 之后所有入队静默失效——而待合并条目此时已被删除，合并机会就此丢失。
//
// AddTask 依赖插件自己的 Work 已启动，因此只能在 Start 内调用，且必须在看护 Tick
// （autoResumeTask）注册之前完成：tick 在子任务启动时即刻运行，队列字段要先行
// 可见。字段本身是 atomic.Pointer（见 MP4Plugin.mergeQueue），不依赖注册顺序
// 建立 happens-before，这里排序只是为了首轮 tick 就能看到队列。
// 被拒时不写字段并记 Error，tick 会保留条目到 deadline 再告警，不静默。
func (p *MP4Plugin) startSegmentMergeQueue() {
	merge := p.RecordConfig.AutoResume.Merge
	ffmpegPath := merge.FFmpegPath
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}
	// 合并的全部执行能力都来自 ffmpeg；不可用时直接不注册队列（mergeQueue 保持
	// nil），待合并条目到期后由 tick 放弃并告警一次，录制本身不受影响。
	if _, err := exec.LookPath(ffmpegPath); err != nil {
		p.Warn("segment merge disabled: ffmpeg not found",
			"ffmpegPath", ffmpegPath, "error", err)
		return
	}
	// 全局串行（默认 1）：多路同时下载/拼接/上传会重现 finalize storm 的 IO 形态。
	// 0/负数按 1 处理，配置写错不应退化成「无上限」。
	maxConcurrent := merge.MaxConcurrent
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}
	q := &SegmentMergeQueue{
		plugin: p,
		runner: ffmpegRunner{path: merge.FFmpegPath},
		sem:    make(chan struct{}, maxConcurrent),
	}
	child := p.AddTask(q)
	if rejected, reason := m7s.AddTaskRejected(p, child); rejected {
		p.Error("segment merge queue rejected by plugin", "reason", reason)
		return
	}
	p.mergeQueue.Store(q)
	// 回收上次进程遗留（或上传失败被有意保留）的合并临时目录；一次性任务，
	// 立即完成。注册顺序在队列之后：队列接纳是合并能力可用的前提。
	p.AddTask(&mergeTempDirCleanupTask{root: mergeTempRoot(merge.TempDir)})
}
