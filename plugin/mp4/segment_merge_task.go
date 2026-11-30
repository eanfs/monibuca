package plugin_mp4

import (
	"context"
	"errors"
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
	// expected 是登记待合并时的续录会话数（0=未知）。它只是**信息量**：既不用于
	// 判断段归属，也不作为入队门槛。
	//
	// 语义漂移说明：expected 按「成功启动的续录会话数」计数，而实际可合并的是
	// 「已定稿的 record_streams 行数」。开片前就结束（一帧未收到）的会话、被
	// record.minduration 整段丢弃的碎片都不会留下行，严格相等会让整场永远无法
	// 满足、settletimeout 后静默放弃。真正的定稿判据是 countUnsettledMergeSegments
	// （窗口内没有 end_time 为空的行），段归属由 [since, until] 窗口 + 目录/编码/
	// 存储/级别守卫保证。
	expected int
	// baseDir 是本次录制意图的输出目录（conf.FilePath 规范化后）。非空且不是 "."
	// 时要求所有段都落在该目录下，作为段归属守卫的一部分。0 值表示未指定。
	baseDir string
	// retried 是本次请求因「首段已替换但 DB 未提交」重新登记的累计次数（0=首次）。
	// 重登记有上限（maxMergeRequeueAttempts）：标记损坏或 DB 长期故障时，无限重试
	// 只会每轮重复 Error 并占用合并名额，必须在超限后交给人工处置。
	retried int
	// attempts 是本次请求因任何原因重新登记的累计次数，上限
	// maxMergeRequeueTotalAttempts。暂时性原因不消耗 retried，但总次数有界，
	// 避免每次重登记刷新 deadline 后条目永不淘汰。
	attempts int
}

// maxMergeSegmentCount 是单次合并的硬上限（段数）。异常情况下一次合并可能
// 拉起几十次对象下载与一次超长 ffmpeg，必须在入队前拒绝。
const maxMergeSegmentCount = 64

// segmentCollector 是段收集函数的签名，供生产实现与测试注入共用。
type segmentCollector func(db *gorm.DB, streamPath string, since, until time.Time, limit int) ([]m7s.RecordStream, error)

// segmentUnsettledCounter 统计窗口内尚未定稿（end_time 为空）的段数。
// 生产实现是 countUnsettledMergeSegments；测试可注入。
type segmentUnsettledCounter func(db *gorm.DB, streamPath string, since, until time.Time) (int64, error)

// SegmentMergeQueue 是 task.Work 队列。
//
// 队列本身不是串行执行器：gotask 为每个子任务各自起 goroutine。全局并发由 sem
// 限制（按 Merge.MaxConcurrent 建，默认 1 = 全局串行），同一 streamPath 的去重
// 由 inflight 叠加保证。
//
// plugin 提供 DB 与日志上下文，runner 是 ffmpeg 执行器；二者在队列注册时注入。
// 去重槽位（inflight）在入队前占用，由任务 Go 退出时的 defer（提前释放）与
// OnDispose（兜底）释放：合并期间同一流不会重复入队，任务无论成功、失败还是
// 提前返回都不会永久占位。
type SegmentMergeQueue struct {
	task.Work

	plugin *MP4Plugin
	runner mergeRunner

	// sem 是全局合并名额。容量在注册队列时按 max(1, Merge.MaxConcurrent) 确定，
	// 默认 1：多路同时下载/拼接/上传会重现 finalize storm 的 IO 形态。nil 只出现
	// 在单测直接构造的队列上（未走注册），按不限并发处理。
	sem chan struct{}

	// collect 可注入段收集实现（测试用）；nil 时使用包级 collectMergeSegments。
	// until 为零表示无上界；limit 由队列按 segmentLimit() 传入，实现应只取
	// limit+1 行（0 表示不限）。
	collect segmentCollector

	// unsettled 可注入未定稿段计数（测试用）；nil 时使用包级
	// countUnsettledMergeSegments。合并只处理「窗口内所有段都已定稿」的集合：
	// 还有 end_time 为空的行时，最后一段的 trailer/上传可能仍在进行，现在合并
	// 会漏掉它并留下一个永远不参与合并的残段。
	unsettled segmentUnsettledCounter

	// addTask 可注入入队执行点（测试用）；nil 时走 Work.AddTask。
	// 测试替换它即可同步观测「是否入队」，无需启动事件循环或等待 goroutine。
	addTask func(*SegmentMergeTask)

	// storageResolver 可注入存储解析实现（测试用）；nil 时走
	// plugin.Server.GetStorageForType。生产不需要设置。
	storageResolver func(storageType string) (storage.Storage, error)

	// diskFree 可注入磁盘可用空间查询（测试用）；nil 时走
	// storage.GetDiskFreeBytes。生产不需要设置。
	diskFree func(dir string) (uint64, error)

	// probeStreams 可注入 ffprobe 参数读取（测试用）；nil 时走 probeMergeStreams。
	// 用于在不依赖真实 ffprobe 的情况下覆盖「编码参数不一致」分支。
	probeStreams func(ctx context.Context, ffmpegPath, file string) ([]mergeStreamInfo, error)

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
//   - 窗口内仍有未定稿的段（end_time 为空）：Debug 级暂时性拒绝。最后一段的
//     trailer 重写/上传可能仍在进行，现在合并会漏掉它；
//   - 段数超过上限：记 Warn 并跳过（防止异常数据拉起几十次下载/超长 ffmpeg）；
//   - shouldMerge 为假（段不足/存储类型不一致/编码不一致等）：属于正常情况，
//     Debug 级别，不入队，同样不占用槽位；例外是「所有段两侧编码字段都为空」
//     这种确定性不可验证，会升 Warn 便于现场发现。
//   - 同一 streamPath 已在合并中：本次丢弃（同流串行），Warn 级可见；触发层的
//     待合并条目会保留到下一轮 Tick 重试。
//
// 返回值 (accepted, retryable) 的含义：
//   - accepted=true：已占用去重槽位并注册任务。
//   - accepted=false, retryable=true：暂时性拒绝（同流合并竞态、collect 瞬时失败、
//     段集合正在变化、队列未就绪）。调用方必须保留待合并条目，下一轮 Tick 重试，
//     最迟到条目 deadline 放弃。
//   - accepted=false, retryable=false：确定性拒绝（参数非法、无 DB、段数超上限、
//     存储类型/编码/目录不一致、编码字段全空）。同样的输入下一轮会得到同样的结果，
//     调用方应立即删除条目并 Warn——否则条目会每 5s 空转 2 次 DB 查询直到进程退出，
//     还会占满单流 8 条上限，挤掉后续合法的合并机会。
//
// 只有真正入队后才持有去重槽位；槽位值是该任务指针，由其 Go 退出的 defer
// 与 OnDispose 兜底释放（按指针比对归属）。
func (q *SegmentMergeQueue) Enqueue(req mergeRequest) (accepted, retryable bool) {
	if req.streamPath == "" {
		q.Debug("segment merge skipped: empty streamPath")
		return false, false
	}
	if req.since.IsZero() {
		// 零值 since 会让 created_at >= since-2s 退化成查全表（几乎匹配所有历史段）。
		q.Warn("segment merge skipped: recording start time is zero", "streamPath", req.streamPath)
		return false, false
	}
	if _, ok := q.inflight.Load(req.streamPath); ok {
		// 已知限制（有意保留）：去重键只用 streamPath，不用 streamPath+since 复合键。
		// 同一路流必须串行合并，否则两条 ffmpeg 会并发读写同一批对象。触发层的
		// 待合并表在同一 streamPath 下允许多场条目并存：本次被丢弃后条目仍在，
		// 合并结束（槽位释放）后的下一轮 Tick 会重新入队。
		// 线上默认看不到 Debug，这种情况必须可见，故用 Warn。
		q.Warn("segment merge dropped: same stream already merging",
			"streamPath", req.streamPath, "since", req.since)
		return false, true
	}

	collect, db, ok := q.segmentSource()
	if !ok {
		// 既没有注入的 collect 也没有数据库（gorm 对 nil DB 会 panic）。合并依赖
		// record_streams，这是配置前提；显式告警而不是静默失败。
		q.Warn("segment merge skipped: database not configured", "streamPath", req.streamPath)
		return false, false
	}
	limit := q.segmentLimit()
	segs, err := collect(db, req.streamPath, req.since, req.until, limit)
	if err != nil {
		q.Warn("segment merge: collect segments failed",
			"streamPath", req.streamPath, "since", req.since, "until", req.until, "error", err)
		return false, true
	}
	// 第二道防线：collect 应只返回 limit+1 行（含注入实现），这里仍按实际
	// 长度判断，防止自定义 collect 无视 limit 传入超大切片。
	if len(segs) > limit {
		q.Warn("segment merge skipped: too many segments",
			"streamPath", req.streamPath, "segments", len(segs), "limit", limit)
		return false, false
	}
	// 段数只作为信息量（expected 见 mergeRequest 注释）；入队门槛是「窗口内
	// 没有未定稿的段」：end_time 为空的行对应仍在 trailer 重写/上传中的最后一段，
	// 现在合并会漏掉它，留下一个永远不参与合并的残段。比此前的「段数严格等于
	// 续录会话数」更贴近真实数据——一帧未收到的会话、被 minduration 丢弃的碎片
	// 都不会留下行，严格相等会让整场永远无法满足。
	unsettled, err := q.unsettledCount(db, req.streamPath, req.since, req.until)
	if err != nil {
		q.Warn("segment merge: count unsettled segments failed",
			"streamPath", req.streamPath, "since", req.since, "until", req.until, "error", err)
		return false, true
	}
	if unsettled > 0 {
		// 每 5s 一轮都会走到这里（trailer/上传可能持续数分钟），默认级别必须
		// 安静；段数变化由 Tick 的 Debug 日志记录。
		q.Debug("segment merge waiting: segments still settling",
			"streamPath", req.streamPath, "unsettled", unsettled, "expected", req.expected)
		return false, true
	}
	if len(segs) != req.expected && req.expected > 0 {
		// 不再拦截：多出的段是同一会话内 ErrDiscard 原地重录/开片失败的残留
		// （均在本窗口内、经目录/编码/存储守卫），缺少的段是没留下行的会话。
		// 记录实际与期望的差异，便于现场核对；合并集仍由 collect 的窗口决定。
		q.Info("segment merge: segment count differs from recording intent, merging settled segments",
			"streamPath", req.streamPath, "segments", len(segs), "expected", req.expected)
	}
	if !shouldMergeInBaseDir(segs, req.baseDir) {
		if mergeCodecFieldsUnverifiable(segs) {
			// 所有段两侧编码都为空：确定性永不合并（无法验证一致性），
			// 默认日志级别必须可见，不能埋进 Debug。
			q.Warn("segment merge skipped: audio/video codec fields are all empty, cannot verify consistency",
				"streamPath", req.streamPath, "segments", len(segs), "baseDir", req.baseDir)
			return false, false
		}
		q.Debug("segment merge skipped: insufficient or inconsistent segments",
			"streamPath", req.streamPath, "segments", len(segs), "baseDir", req.baseDir)
		// 段不足（最后一段尚未定稿）是暂时性的；存储类型/编码/目录/事件级别
		// 不一致是确定性的。
		return false, len(segs) < 2
	}

	// 先构造任务，再把「任务指针」作为槽位值存进去：释放时必须能比对归属，
	// 避免陈旧释放误删同路径新任务的槽位（见 release）。
	mergeTask := &SegmentMergeTask{
		queue:      q,
		streamPath: req.streamPath,
		since:      req.since,
		until:      req.until,
		expected:   req.expected,
		baseDir:    req.baseDir,
		retried:    req.retried,
		attempts:   req.attempts,
		segments:   segs,
		done:       make(chan struct{}),
	}
	// 并发 Enqueue 只有一个能占到槽位；落败方不入队、也不得释放槽位。
	if _, loaded := q.inflight.LoadOrStore(req.streamPath, mergeTask); loaded {
		q.Warn("segment merge dropped: same stream already merging",
			"streamPath", req.streamPath, "since", req.since)
		return false, true
	}

	if !q.add(mergeTask) {
		// 队列未运行/未注册（插件 Start 前或 dispose 后）：暂时性，等下一轮。
		return false, true
	}
	// 只在队列真正接纳后记录，避免队列未运行时同一次请求同时出现「queued」与
	// 「not registered/rejected」两条矛盾日志。
	q.Info("segment merge queued",
		"streamPath", req.streamPath, "segments", len(segs), "since", req.since)
	return true, true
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

// segmentSource 返回段收集实现与其 DB 句柄。ok=false 表示既没有注入的 collect
// 也没有可用 DB——合并依赖 record_streams，这是配置前提。Enqueue 与执行前复核
// 共用本函数，保证两处用同一窗口/limit 看同一份数据。
func (q *SegmentMergeQueue) segmentSource() (collect segmentCollector, db *gorm.DB, ok bool) {
	if q.collect != nil {
		return q.collect, q.pluginDB(), true
	}
	if q.plugin == nil || q.plugin.DB == nil {
		return nil, nil, false
	}
	return collectMergeSegments, q.plugin.DB, true
}

// unsettledCount 统计窗口内尚未定稿（end_time 为空）的段数。注入实现（测试）
// 优先；否则查 record_streams。
func (q *SegmentMergeQueue) unsettledCount(db *gorm.DB, streamPath string, since, until time.Time) (int64, error) {
	if q.unsettled != nil {
		return q.unsettled(db, streamPath, since, until)
	}
	if db == nil {
		// 只有「注入了 collect 但没注入计数」的单测会走到这里：生产路径
		// （segmentSource ok=true）必然带 DB。按「全部已定稿」处理，不 panic。
		return 0, nil
	}
	return countUnsettledMergeSegments(db, streamPath, since, until)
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

// mergeDisposeWait 是 Dispose 等待合并 goroutine 退出的上限。超时后记 Error 并
// 继续收尾：插件事件循环不能被一个卡死的合并无限阻塞。
const mergeDisposeWait = 30 * time.Second

// SegmentMergeTask 是单次合并任务。分段与插件/执行器都通过 queue 访问。
type SegmentMergeTask struct {
	task.Task

	queue      *SegmentMergeQueue
	streamPath string
	since      time.Time
	// until 是段收集窗口上界（与入队请求一致），执行前复核与失败重登记都用它。
	until time.Time
	// expected 是入队时记录的期望段数，重登记收敛时原样带回。
	expected int
	// baseDir 是本次录制意图的输出目录，执行前按它复核每段归属。
	baseDir string
	// retried 是已因「首段已替换但 DB 未提交」重新登记的累计次数，重登记时 +1
	// 并原样带回，达到 maxMergeRequeueAttempts 后放弃（见 requeueNotCommittedMerge）。
	retried int
	// attempts 是因任何原因重新登记的总次数，重登记时 +1 并原样带回，
	// 达到 maxMergeRequeueTotalAttempts 后放弃。
	attempts int
	segments []m7s.RecordStream
	// done 在 Go 退出时关闭，供 Dispose 等待。由 Enqueue 建任务时创建；单测直接
	// 构造的任务可以为 nil（Dispose 直接返回，Go 不 close）。
	done chan struct{}
}

// acquireMergeSlot 取得一个全局合并名额。sem 为 nil（单测直接构造的队列）时
// 视为不限并发。返回的 release 必须由调用方 defer 调用；ok=false 表示等待期间
// 任务被停止（插件 dispose / 显式 stop），此时不得产生任何 IO。
//
// ctx 已取消时必须直接拒绝，不能靠 select 的随机选择：名额空闲且 ctx 同时就绪时，
// select 可能选中「拿到名额」分支，让已在 dispose 的任务继续跑完整个合并。因此
// 入口先做一次非阻塞检查，拿到名额后再复核一次，已取消就把名额还回去。
func (q *SegmentMergeQueue) acquireMergeSlot(ctx context.Context) (release func(), ok bool) {
	if err := ctx.Err(); err != nil {
		return nil, false
	}
	if q == nil || q.sem == nil {
		return func() {}, true
	}
	select {
	case q.sem <- struct{}{}:
		// 取得名额与 ctx 取消可能同时发生：再检查一次，已取消立即归还名额。
		if ctx.Err() != nil {
			<-q.sem
			return nil, false
		}
		return func() { <-q.sem }, true
	case <-ctx.Done():
		return nil, false
	}
}

// sameSegmentIDs 报告两组段的有序 ID 是否完全一致。
func sameSegmentIDs(a, b []m7s.RecordStream) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID {
			return false
		}
	}
	return true
}

// confirmSegments 在执行前用与入队完全相同的窗口与 limit 重新收集段，要求有序
// 段 ID 与入队时一致。
//
// 期间新增段（显式 fragment 分片、下一场会话、并发写库）或删除段都意味着「本次
// 合并覆盖哪些文件」已不确定；此时放弃本次合并：不下载、不替换、不删任何对象，
// 并把同一窗口重新登记，由下一轮按最新集合重试（B2）。
func (t *SegmentMergeTask) confirmSegments() bool {
	collect, db, ok := t.queue.segmentSource()
	if !ok {
		// 没有可用的收集途径（仅单测直接构造的任务）：没有权威来源可比对。
		return true
	}
	segs, err := collect(db, t.streamPath, t.since, t.until, t.queue.segmentLimit())
	if err != nil {
		t.Warn("segment merge skipped: re-collect before merge failed",
			"streamPath", t.streamPath, "since", t.since, "until", t.until, "error", err)
		return false
	}
	if !sameSegmentIDs(segs, t.segments) {
		t.Warn("segment merge skipped: segment set changed before merge",
			"streamPath", t.streamPath, "enqueued", len(t.segments), "current", len(segs))
		return false
	}
	return true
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
	// 去重槽位与 done 必须在任何退出路径收尾（含 panic）；按任务指针比对归属，
	// 不会误删之后同路径新任务占用的槽位。
	defer t.queue.release(t)
	if t.done != nil {
		defer close(t.done)
	}

	// 用任务自己的 context：插件 dispose（/api/restart、进程退出）会取消它，
	// 使下载/ffmpeg/DB 调用随之中止，不会在 DB/registry 关闭后继续写存储。
	ctx := t.Task.Context
	if ctx == nil {
		ctx = context.Background()
	}
	// 全局名额必须在任何 IO（含磁盘空间检查）之前取得：检查与使用必须在同一
	// 串行域，否则 N 路流可以先后通过检查再一起压垮磁盘。
	release, ok := t.queue.acquireMergeSlot(ctx)
	if !ok {
		t.Debug("segment merge canceled while waiting for a merge slot",
			"streamPath", t.streamPath)
		return nil
	}
	defer release()
	cfg := t.queue.settings()
	if cfg.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
	}

	// 替换首段前确认该流当前没有再录：新一段正在写入时合并会与录制抢同一批
	// 文件（首段被改名覆盖），且新段内容不在本次窗口内。plugin 为空（单测直接
	// 构造的任务）时跳过该检查。
	//
	// 跳过时必须把同一窗口重新放回待合并表（B2）：条目在入队时已被 Tick 删除，
	// 不重登记就会让这一场的合并静默永久丢失。重登记与「DB 未提交」共用同一
	// helper（retried/retryAfter 上限与超限 Error）。
	if t.queue.plugin != nil && t.queue.plugin.hasActiveRecording(t.streamPath) {
		t.Warn("segment merge skipped: stream is recording again, re-queued",
			"streamPath", t.streamPath, "since", t.since, "until", t.until)
		t.requeueMerge(mergeRequeueReasonRecording)
		return nil
	}
	if !t.confirmSegments() {
		// 段集合在入队后变化：本次合集的归属已不确定，跳过（不下载、不替换、
		// 不删对象），并把同一窗口重新登记供下一轮按最新集合重试（B2）。
		t.requeueMerge(mergeRequeueReasonSetChanged)
		return nil
	}

	if err := t.mergeAndReplace(ctx, t.segments); err != nil {
		filePath := ""
		if len(t.segments) > 0 {
			filePath = t.segments[0].FilePath
		}
		t.Error("segment merge failed",
			"streamPath", t.streamPath, "segments", len(t.segments),
			"since", t.since, "until", t.until, "error", err)
		if errors.Is(err, errMergeNotCommitted) {
			// 首段已被合并产物替换（本地 rename / 对象上传成功），只是 DB 事务
			// 没提交。标记文件仍在，消费同一窗口重试即可收敛、不会重复拼接；
			// 其它失败不重登记（重试不安全）。
			t.requeueNotCommittedMerge()
		} else if stage, staged := mergeStageOf(err); staged && stage == mergeStageDownload {
			// 下载阶段失败通常是暂时性的（对象尚未可见、网络抖动）：此时还没
			// 替换/删除任何段，重登记是安全的。若对象确实已不存在，重试也会在
			// 上限内放弃，数据保留多段。
			t.requeueMerge(mergeRequeueReasonDownloadFailed)
		}
		// C1：只有存储层/DB 错误才发存储告警（description 带阶段）；
		// ffmpeg/ffprobe/编码参数/标记不匹配等只保留上面的 Error 日志。
		if stage, ok := mergeStageOf(err); ok {
			m7s.RaiseUploadAlarm(t.queue.pluginDB(), config.AlarmStorageException,
				"segment merge failed", t.streamPath, filePath, "stage="+stage+": "+err.Error())
		}
	}
	return nil
}

// Dispose 等待合并 goroutine 退出后再返回，避免插件 dispose 关闭 DB/registry
// 之后后台仍在写存储（首段已替换而 DB 事务必然失败的窗口）。
//
// gotask v1.0.5 的 Task.dispose() 先调用 handler.Dispose()，随后才执行
// stopOnce/resources/afterDisposeListeners，本类型没有需要显式调用的基类
// Dispose；因此这里只等待，不会跳过任何基类清理。等待有 30s 上限。
func (t *SegmentMergeTask) Dispose() {
	if t.done == nil {
		return
	}
	select {
	case <-t.done:
	case <-time.After(mergeDisposeWait):
		t.Error("segment merge: task still running at dispose timeout",
			"streamPath", t.streamPath, "wait", mergeDisposeWait)
	}
}
