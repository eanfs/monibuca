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
	// expected 是登记时的续录会话数（= max(resumeIntent.segments, 2)，首段计入）。
	// 只用于日志与「超过合并段数上限提前放弃」的判断；是否已收尾由 Enqueue 用
	// “窗口内没有 end_time 为空的段”判定（见 countUnsettledMergeSegments），
	// 不再要求实际段数与之严格相等。
	expected int
	// baseDir 是本次录制意图的输出目录（conf.FilePath 规范化后），作为段归属
	// 守卫的一部分；空或 "." 表示未指定。
	baseDir string
	// retried 是该窗口因「首段已替换但 DB 未提交」重新登记的累计次数（0=首次，
	// 仅 requeueNotCommittedMerge 会增加）。达到 maxMergeRequeueAttempts 后不再
	// 重登记，避免标记损坏/DB 长期故障时无限重试。
	retried int
	// attempts 是该窗口因任何原因重新登记的累计次数。暂时性原因（下载失败、
	// 流又开始录制、段集合变化）不消耗收敛预算 retried，但也要有界：超过
	// maxMergeRequeueTotalAttempts 后放弃。
	attempts int
	// retryAfter 是重登记后的退避到期时刻（零值=无退避）：Tick 在到期前保留条目，
	// 不收集也不入队。若没有退避，3 次预算会在约 3 个 Tick（~15s）内烧完，
	// 持续十几秒以上的写侧故障（磁盘满/写锁）就会被永久放弃。
	retryAfter time.Time
	// renewals 是「录制仍活跃」时刷新 deadline 的累计次数（B1 续期上限）。
	// 没有上限时连续录制数天会让条目永久驻留，只靠单流条数上限淘汰太晚。
	renewals int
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

// maxPendingMergeDeadlineRenewals 限制单条待合并条目因「同流仍在录制」被续期
// deadline 的次数：默认 settle 10 分钟 × 12 ≈ 2 小时。连续录制数天时，条目
// 不能无限续期（否则只能等单流条数上限把它挤掉），超限按放弃处理并记 Warn。
const maxPendingMergeDeadlineRenewals = 12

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

// renewDeadline 把条目的 deadline 推到新的时刻并累加续期次数；代次不符（条目
// 已被删除或被同流另一场替换）时返回 false。用于「录制仍活跃」时保留条目并延长
// 等待（B1）。只改 deadline/renewals，不动 retried/retryAfter。
func (s *pendingMergeStore) renewDeadline(streamPath string, gen uint64, deadline time.Time) (renewals int, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.findLocked(streamPath, gen)
	if i < 0 {
		return 0, false
	}
	e := s.m[streamPath][i]
	e.deadline = deadline
	e.renewals++
	return e.renewals, true
}

// keepPendingMergeWhileRecording 处理「该流仍在录制且 deadline 已到期」时的续期
// （B1）：未达续期上限则把 deadline 推到 now+SettleTimeout 并记 Debug；达到
// maxPendingMergeDeadlineRenewals 后删除条目并 Warn（交给人工），返回 false。
// 调用方只在 deadline 真正到期时调用，因此续期次数与「真正延长的小时数」一致，
// 不会被每 5s 一次的 Tick 快速消耗。
// 返回 true 表示条目仍在表里、调用方应跳过本轮的收集/入队。
func (p *MP4Plugin) keepPendingMergeWhileRecording(e pendingMerge, now time.Time) (kept bool) {
	if e.renewals >= maxPendingMergeDeadlineRenewals {
		if p.pendingMerges.removeIf(e.streamPath, e.gen) {
			p.Warn("segment merge: giving up pending merge after deadline renewal limit",
				"streamPath", e.streamPath, "since", e.since, "until", e.until,
				"renewals", e.renewals, "maxRenewals", maxPendingMergeDeadlineRenewals)
		}
		return false
	}
	settle := p.mergeSettleTimeout()
	deadline := now.Add(settle)
	if renewals, ok := p.pendingMerges.renewDeadline(e.streamPath, e.gen, deadline); ok {
		p.Debug("segment merge: stream still recording, keeping pending entry",
			"streamPath", e.streamPath, "expected", e.expected,
			"newDeadline", deadline, "renewals", renewals)
	}
	return true
}

// keepPendingMergeForPendingUpload 处理「段数已达标、但对象尚未上传成功」时的保留。
//
// 未到期直接跳过（下一轮 Tick 重查 upload_tasks，不续期、不计数）；deadline 到期
// 才按 maxPendingMergeDeadlineRenewals 续期，把补传调度（默认 5 分钟一轮）的窗口
// 覆盖进来。续期超限则放弃并 Warn：数据完整保留多段，绝不删任何段。
func (p *MP4Plugin) keepPendingMergeForPendingUpload(e pendingMerge, now time.Time, expired bool) {
	if !expired {
		p.Debug("segment merge: waiting for pending segment uploads",
			"streamPath", e.streamPath, "expected", e.expected)
		return
	}
	if e.renewals >= maxPendingMergeDeadlineRenewals {
		if p.pendingMerges.removeIf(e.streamPath, e.gen) {
			p.Warn("segment merge: giving up pending merge, segment uploads still pending after deadline renewals",
				"streamPath", e.streamPath, "since", e.since, "until", e.until,
				"renewals", e.renewals, "maxRenewals", maxPendingMergeDeadlineRenewals)
		}
		return
	}
	deadline := now.Add(p.mergeSettleTimeout())
	if renewals, ok := p.pendingMerges.renewDeadline(e.streamPath, e.gen, deadline); ok {
		p.Debug("segment merge: segment uploads still pending, extending pending merge",
			"streamPath", e.streamPath, "expected", e.expected,
			"newDeadline", deadline, "renewals", renewals)
	}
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
	// 合并管线未注册（ffmpeg 缺失 / 队列被拒）：登记条目只会在 10 分钟后被
	// 放弃并留一条日志。没有合并能力时直接跳过（B5）。
	if p.mergeQueue.Load() == nil {
		p.Debug("segment merge: skip pending merge, merge pipeline unavailable",
			"streamPath", it.streamPath)
		return
	}
	merge := p.RecordConfig.AutoResume.Merge
	if !merge.Enable {
		return
	}
	// 显式分片（fragment>0）产生的段属于用户配置的分片链，不是断流续录的多段：
	// 一律不登记合并（由本守卫显式排除，不依赖段数判据），否则分片链会被拼成
	// 单文件并删除用户显式配置的分片行与对象。续录任务沿用首会话的 Fragment，
	// 因此任一意图结束点都会命中本守卫。
	if it.conf.Fragment > 0 {
		p.Debug("segment merge: skip fragmented recording",
			"streamPath", it.streamPath, "fragment", it.conf.Fragment)
		return
	}
	if it.since.IsZero() {
		// 零值 since 会让段收集退化成查全表（见 SegmentMergeQueue.Enqueue），
		// 宁可放弃这次合并也不用错误窗口去碰历史段。
		p.Debug("segment merge: skip pending merge, recording start time unknown",
			"streamPath", it.streamPath)
		return
	}
	// 首段计入；单段本身没有可合并内容，expected 取 2 让日志读起来是「再来一段
	// 就合并」，同时避免记录 0/1 造成误读。
	segments := int(it.segments.Load())
	expected := max(segments, 2)
	// 会话数超过合并段数上限时本场注定无法合并（Enqueue 会以 too many segments
	// 永久拒绝）：不登记，避免条目每 5s 空转到 deadline 才放弃。
	if limit := p.pendingMergeLimit(); limit > 0 && expected > limit {
		p.Warn("segment merge: skip pending merge, expected segments exceed the merge limit",
			"streamPath", it.streamPath, "expected", expected, "limit", limit)
		return
	}
	now := time.Now()
	if until.IsZero() {
		until = now
	}
	// 两条路径都要回退 1 秒：created_at 列可能只到秒级，新会话首段与上界落在
	// 同一秒时，created_at <= until 会把新段收进旧窗口（零 cutoff 的 stop 路径
	// 同样会与紧接着的新会话撞秒）。宁可漏掉旧会话最后 1 秒内写入的段（只是少合
	// 一段，数据完整保留），也不能收进新会话的段。
	until = until.Add(-time.Second)
	if until.Before(it.since) {
		// 上界早于本场起点：取「since - 回看容差 - 1ns」得到真正空的窗口
		// （收集条件是 created_at >= since-容差 且 <= until）。只 clamp 到
		// since 仍会收进 [since-2s, since) 的段；绝不能前移到 now——那会把
		// 新会话的段重新收进来。该场跳过合并，数据完整保留。
		p.Debug("segment merge: cutoff before recording start, using an empty window",
			"streamPath", it.streamPath, "since", it.since, "cutoff", until)
		until = it.since.Add(-segmentLookbackSlack - time.Nanosecond)
	}
	dropped := p.pendingMerges.put(pendingMerge{
		streamPath: it.streamPath,
		since:      it.since,
		until:      until,
		expected:   expected,
		baseDir:    normalizeMergeBaseDir(it.conf.FilePath),
		deadline:   now.Add(p.mergeSettleTimeout()),
	})
	if dropped != nil {
		p.Warn("segment merge: too many pending merges for stream, dropped oldest",
			"streamPath", dropped.streamPath, "since", dropped.since, "until", dropped.until,
			"limit", maxPendingMergesPerStream)
	}
	p.Info("segment merge pending: waiting for the last segment to settle",
		"streamPath", it.streamPath, "segments", segments, "expected", expected,
		"settleTimeout", p.mergeSettleTimeout())
}

// tickPendingMerges 是待合并表的一轮重试；依赖以参数注入，便于单测。
//
// 同一 streamPath 可并存多场录制的条目，按 until 升序处理（先结束的会话先合并，
// 保证合并在时间上连续；并发由队列的 streamPath 去重兜底）。每个条目独立判定，
// 一个条目删除/入队不影响同流的其它条目。
//
// deadline 是每个条目的绝对上限（会随活跃录制刷新，见下）。retryAfter 是重登记
// 后的退避时刻（见 pendingMerge），到期前条目保留但不处理，也不消耗重登记次数。
//
// 判定顺序（B1）：退避 → 活跃录制 → deadline → 收集 → 入队。该流仍在录制时
// **保留条目**：deadline 未到期直接跳过（不续期、不计数）；deadline 已到期才把
// 它刷新到 now+SettleTimeout 并累加续期次数（记 Debug，不消耗 retried）。续期
// 次数达到 maxPendingMergeDeadlineRenewals 后放弃条目并记 Warn。到期与活跃同时
// 成立也保留——录制中途合并会与写侧抢同一批文件。不再有「settle 到期时即使在录
// 也入队」的抢跑分支。
// 未到期、不活跃时：
//   - 收集段（limit 与队列段数上限同语义，队列未注册时为 0）；
//   - 段数 >= 2 即交给入队：Enqueue 用「窗口内没有未定稿的段」判定是否已收尾
//     （见 countUnsettledMergeSegments），不再要求段数与续录会话数严格相等；
//   - 其余保留，段数变化时记一条 Debug；到期仍不足两段则放弃（数据完整保留）。
func (p *MP4Plugin) tickPendingMerges(now time.Time,
	collect func(db *gorm.DB, streamPath string, since, until time.Time, limit int) ([]m7s.RecordStream, error),
	enqueue func(mergeRequest) (accepted, retryable bool),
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
		// B1：该流仍在录制时保留条目。deadline 未到期 → 直接跳过，**不续期、
		// 不计数**（每个 Tick 都续期会让计数在 1 分钟内耗尽）；deadline 已到期
		// 才续期一次并计数，超限放弃并告警，交给人工。
		if p.hasActiveRecording(e.streamPath) {
			if now.Before(e.deadline) {
				continue
			}
			p.keepPendingMergeWhileRecording(e, now)
			continue
		}
		expired := !now.Before(e.deadline)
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
		// 定稿判据不再看段数是否严格等于续录会话数（expected 只是信息量，见
		// mergeRequest）：一帧未收到的会话、被 minduration 丢弃的碎片都不留下行，
		// 严格相等会让整场永远无法满足。这里只做便宜的「至少两段」预判，
		// 「窗口内是否还有未定稿的段」由 Enqueue 用 countUnsettledMergeSegments
		// 权威判定（未定稿说明最后一段仍在上传/重写，必须继续等）。
		if count >= 2 {
			// 段已定稿但对象还没上传成功（上传失败 + 延迟入库）：现在合并会在
			// 下载阶段 404 并永久丢掉这一场。保留条目，等补传调度完成。
			if p.pendingUploadBlocked(e.streamPath, segs) {
				p.keepPendingMergeForPendingUpload(e, now, expired)
				continue
			}
			p.enqueuePendingMerge(e, count, expired, enqueue)
			continue
		}
		if expired {
			// 到期仍不足两段（单段录制，或最后一段始终没有定稿）是常态：放弃用
			// Debug，不与真正的异常抢告警。数据完整保留（多段）。
			if p.pendingMerges.removeIf(e.streamPath, e.gen) {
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
// 再判队列空闲：同流已有合并在进行时队列必然拒绝（inflight 去重），属于暂时性，
// 保留条目等合并结束后下一轮再试（队列的 inflight 由任务退出 defer / OnDispose
// 保证释放）。测试注入 enqueue 且未注册队列时无此判据，同批多个条目会依次入队
// （由真实队列的去重兜底）。
// 后删除：入队本身是同步的（Enqueue 内部再收集一次），删除放在成功接纳之后，
// 才不会出现「条目已删、入队失败」。
//
// 拒绝分两类处理（见 Enqueue 文档）：retryable=true 保留到下一轮；retryable=false
// 是确定性拒绝（编码/存储类型/目录不一致、编码字段全空、参数非法），同样的输入
// 下一轮必然再次失败——此时必须立即删除条目并 Warn，否则它会每 5s 空转两次 DB
// 查询直到进程退出，并占满单流 8 条上限。expired=true 且仍是暂时性拒绝时同样
// 放弃（宁可不合，不可永驻），数据保留多段。
func (p *MP4Plugin) enqueuePendingMerge(e pendingMerge, count int, expired bool, enqueue func(mergeRequest) (bool, bool)) {
	if !p.pendingMerges.has(e.streamPath, e.gen) {
		p.Debug("segment merge: pending entry removed before enqueue, skipping",
			"streamPath", e.streamPath, "expected", e.expected)
		return
	}
	if p.mergeQueueBusy(e.streamPath) {
		p.keepOrDropPendingMerge(e, expired, "same stream still merging")
		return
	}
	accepted, retryable := enqueue(mergeRequest{streamPath: e.streamPath, since: e.since, until: e.until, expected: e.expected, baseDir: e.baseDir, retried: e.retried, attempts: e.attempts})
	if !accepted {
		if !retryable {
			if p.pendingMerges.removeIf(e.streamPath, e.gen) {
				p.Warn("segment merge: pending merge dropped, request permanently rejected",
					"streamPath", e.streamPath, "expected", e.expected,
					"since", e.since, "until", e.until)
			}
			return
		}
		p.keepOrDropPendingMerge(e, expired, "queue did not accept request")
		return
	}
	p.Info("segment merge enqueued from pending table",
		"streamPath", e.streamPath, "segments", count, "expected", e.expected,
		"since", e.since, "until", e.until)
	if !p.pendingMerges.removeIf(e.streamPath, e.gen) {
		// 入队期间条目已被删除（例如并发的 StopRecord 路径处理过）：只记 Debug，
		// 同流的其它条目不受影响。
		p.Debug("segment merge: pending entry removed during enqueue",
			"streamPath", e.streamPath)
	}
}

// keepOrDropPendingMerge 处理「暂时性拒绝」：未到期则保留到下一轮，到期则删除并
// Warn。理由见 enqueuePendingMerge 文档。
func (p *MP4Plugin) keepOrDropPendingMerge(e pendingMerge, expired bool, reason string) {
	if !expired {
		p.Debug("segment merge: queue did not accept request, keeping pending entry",
			"streamPath", e.streamPath, "expected", e.expected, "reason", reason)
		return
	}
	if p.pendingMerges.removeIf(e.streamPath, e.gen) {
		p.Warn("segment merge: settle timeout, pending merge never accepted, giving up",
			"streamPath", e.streamPath, "expected", e.expected,
			"since", e.since, "until", e.until, "reason", reason)
	}
}

// maxMergeRequeueAttempts 是同一窗口因「首段已替换但 DB 未提交」重新登记的次数
// 上限。超过后放弃并记 Error：首段已被替换而 DB 始终无法提交，继续重试只会每轮
// 重复失败并占用合并名额，必须人工核对标记文件与 DB。
const maxMergeRequeueAttempts = 3

// maxMergeRequeueTotalAttempts 是同一窗口因任何原因重新登记的总次数上限。
// 下载失败、流又开始录制、段集合变化属于暂时性条件，不消耗收敛预算（否则几次
// S3 503 就会把「首段已替换但 DB 未提交」的收敛名额烧光）；但没有上限时每次
// 重登记都会把 deadline 推后 SettleTimeout，条目可能永不淘汰。12 次 × 1 分钟
// 退避与「录制活跃续期上限」保持一致。
const maxMergeRequeueTotalAttempts = 12

// mergeRequeueBackoff 是两次「DB 未提交」重登记之间的最小间隔。上限 3 次配合
// 1 分钟退避，有效重试窗口约 3 分钟；没有退避时 3 次预算约 15s（3 个看护 Tick）
// 就会烧完，短暂的写侧故障也会被永久放弃。
const mergeRequeueBackoff = time.Minute

// mergeRequeueReason* 是任务侧跳过后重登记的原因。共用同一套上限/退避逻辑。
const (
	mergeRequeueReasonNotCommitted = "convergence"
	mergeRequeueReasonRecording    = "pending merge (stream recording again)"
	mergeRequeueReasonSetChanged   = "pending merge (segment set changed)"
	// mergeRequeueReasonDownloadFailed 表示下载段失败（暂时性存储问题）。
	// 此时尚未替换/删除任何段，重登记安全。
	mergeRequeueReasonDownloadFailed = "download failed (storage temporarily unavailable)"
)

// requeueNotCommittedMerge 在「首段已被替换/上传成功但 DB 事务未提交」时，把
// 同一 [since, until] 与 expected 重新放回待合并表，由看护 Tick 重试收敛。
//
// 收敛依据是首段旁的标记文件：首段当前大小与标记的 original_size 不同即说明替换
// 已完成，重试只补 DB 与删段，不会重复拼接。重登记最多 maxMergeRequeueAttempts 次
// （retried 随条目一起传递），每次间隔 mergeRequeueBackoff（retryAfter），
// 超限记 Error 并给出标记路径，交给人工处置。plugin 为空（单测直接构造的任务）
// 时跳过重登记。
func (t *SegmentMergeTask) requeueNotCommittedMerge() {
	t.requeueMerge(mergeRequeueReasonNotCommitted)
}

// requeueMerge 把当前窗口放回待合并表，供任务侧「因暂时性原因跳过」时使用
// （B2：条目在入队时已被 Tick 删除，不重登记就会静默丢失这一场合并）。
//
// 三种原因共用：DB 未提交（收敛路径）、流又开始录制、执行前复核发现段集合变化。
// 都走 retried/retryAfter 上限：连续失败到上限后记 Error 交人工。
func (t *SegmentMergeTask) requeueMerge(reason string) {
	if t.queue == nil || t.queue.plugin == nil {
		return
	}
	markerPath := ""
	if len(t.segments) > 0 {
		markerPath = markerPathFor(t.segments[0].FilePath)
	}
	if reason == mergeRequeueReasonNotCommitted && t.retried >= maxMergeRequeueAttempts {
		t.Error("segment merge: giving up "+reason+" after repeated re-queues, manual action required",
			"streamPath", t.streamPath, "since", t.since, "until", t.until,
			"reason", reason, "attempts", t.attempts, "convergenceAttempts", t.retried,
			"markerPath", markerPath)
		return
	}
	if t.attempts >= maxMergeRequeueTotalAttempts {
		t.Error("segment merge: giving up "+reason+" after repeated re-queues, manual action required",
			"streamPath", t.streamPath, "since", t.since, "until", t.until,
			"reason", reason, "attempts", t.attempts,
			"maxAttempts", maxMergeRequeueTotalAttempts, "markerPath", markerPath)
		return
	}
	// 只有收敛原因消耗 retried 预算；暂时性原因只累加总次数。
	nextRetried := t.retried
	maxAttempts := maxMergeRequeueTotalAttempts
	if reason == mergeRequeueReasonNotCommitted {
		nextRetried++
		maxAttempts = maxMergeRequeueAttempts
	}
	settle := t.queue.plugin.mergeSettleTimeout()
	deadline := time.Now().Add(settle)
	dropped := t.queue.plugin.pendingMerges.put(pendingMerge{
		streamPath: t.streamPath,
		since:      t.since,
		until:      t.until,
		expected:   t.expected,
		baseDir:    t.baseDir,
		retried:    nextRetried,
		attempts:   t.attempts + 1,
		retryAfter: time.Now().Add(mergeRequeueBackoff),
		deadline:   deadline,
	})
	if dropped != nil {
		t.Warn("segment merge: too many pending merges for stream, dropped oldest",
			"streamPath", dropped.streamPath, "since", dropped.since, "until", dropped.until,
			"limit", maxPendingMergesPerStream)
	}
	t.Warn("segment merge: merge re-queued for retry",
		"streamPath", t.streamPath, "since", t.since, "until", t.until,
		"reason", reason, "attempt", t.attempts+1, "maxAttempts", maxAttempts,
		"convergenceAttempts", nextRetried, "retryBy", deadline, "markerPath", markerPath)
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

// mergeSettleTimeout 返回待合并条目的结算窗口，统一各处对 0/负值的兜底。
//
// 配置为 0 或负值时回落到 1 分钟：deadline 必须晚于登记时刻，否则条目会立刻
// 到期（track 的即时入队语义与 requeue 的退避语义就分裂成两套行为）。
func (p *MP4Plugin) mergeSettleTimeout() time.Duration {
	settle := p.RecordConfig.AutoResume.Merge.SettleTimeout
	if settle <= 0 {
		return time.Minute
	}
	return settle
}

// pendingUploadBlocked 报告该流是否还有段的上传尚未成功。
//
// 上传失败但已延迟入库的段在 record_streams 里已有 end_time/duration，看起来
// 已经「定稿」，但对象还不在存储上。此时合并会在下载阶段 404、条目已被消费，
// 即使补传随后成功也不会再合并——正好落在本功能最想覆盖的「网络抖动/IO 风暴
// 导致上传失败」场景。命中时保留待合并条目，等补传调度完成。
//
// 只统计「本次窗口内的段、仍会自动重试」的任务：
//   - 用 object_key 精确匹配本次收集到的段（与 record_streams.file_path 同源）。
//     只按 stream_path + created_at 下界过滤会让同流下一场刚产生的失败行
//     （created_at 晚于本场 until）永久推迟本场合并；而 created_at 上界又不能
//     取 until——最后一段的上传失败行天然产生于意图结束之后。按段对象键匹配
//     同时解决两个方向；
//   - upload_tasks 行成功后不删除，失败行在补传耗尽后也永久保留（status=3），
//     因此必须加 status 与 retry_count < max_retries 过滤。
//
// 查询失败按「无待传」处理（与没有该守卫时行为一致），不能因一次 DB 抖动
// 永久卡住合并。
func (p *MP4Plugin) pendingUploadBlocked(streamPath string, segs []m7s.RecordStream) bool {
	if p.DB == nil || streamPath == "" || len(segs) == 0 {
		return false
	}
	keys := make([]string, 0, len(segs))
	for _, seg := range segs {
		if seg.FilePath != "" {
			keys = append(keys, seg.FilePath)
		}
	}
	if len(keys) == 0 {
		return false
	}
	var n int64
	err := p.DB.Model(&m7s.UploadTask{}).
		Where("stream_path = ? AND status <> ? AND retry_count < max_retries AND object_key IN ?",
			streamPath, m7s.UploadStatusSuccess, keys).
		Count(&n).Error
	if err != nil {
		p.Debug("segment merge: query pending uploads failed, assuming none",
			"streamPath", streamPath, "error", err)
		return false
	}
	return n > 0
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
	// ffprobe 只用于合并产物的时长校验与编码参数比对，缺失时合并降级但继续
	// （B6）：启动时 Warn 一次，避免现场误以为参数校验生效。
	probePath := ffprobePath(merge.FFmpegPath)
	if _, err := exec.LookPath(probePath); err != nil {
		p.Warn("segment merge degraded: ffprobe not found, duration/parameter checks fall back to codec fields",
			"ffprobePath", probePath, "error", err)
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
