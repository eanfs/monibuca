package plugin_mp4

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	task "github.com/eanfs/gotask"
	"gorm.io/gorm"
	"m7s.live/v5"
	"m7s.live/v5/pkg/config"
	"m7s.live/v5/pkg/storage"
)

// 本文件是终审修复波（FIX-1/2/4/5）的回归钉：全局并发上限、任务可取消与
// Dispose 等待、替换前确认无活跃录制、以及「首段已替换但 DB 未提交」的重登记收敛。

// mergeRunnerFunc 让任意函数满足 mergeRunner，便于注入阻塞/观测实现。
type mergeRunnerFunc func(ctx context.Context, inputs []string, output string) error

func (f mergeRunnerFunc) run(ctx context.Context, inputs []string, output string) error {
	return f(ctx, inputs, output)
}

// raiseMax 以 CAS 把 max 抬到 n，返回更新后的值（无锁记录并发峰值）。
func raiseMax(max *atomic.Int32, n int32) int32 {
	for {
		cur := max.Load()
		if n <= cur || max.CompareAndSwap(cur, n) {
			return max.Load()
		}
	}
}

// gatedRunner 在 run 内置一标记「已进入」，然后阻塞到 release 或 ctx 取消。
// 用 channel 握手观察并发，不依赖 sleep 时序。
type gatedRunner struct {
	entered chan struct{}
	release chan struct{}
	active  atomic.Int32
	max     atomic.Int32
}

func (r *gatedRunner) run(ctx context.Context, inputs []string, output string) error {
	raiseMax(&r.max, r.active.Add(1))
	defer r.active.Add(-1)
	r.entered <- struct{}{}
	select {
	case <-r.release:
		return os.WriteFile(output, []byte("merged"), 0o644)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// newGatedMergeQueue 组装一个走 fake 对象存储、runner 可阻塞的合并队列。
// 两条流各有 2 条真实 DB 行（applyMergeResult 需要首段行存在），collect 返回
// 各自的行，供执行前复核比对。
func newGatedMergeQueue(t *testing.T, maxConcurrent int) (*SegmentMergeQueue, []*SegmentMergeTask, *gatedRunner) {
	t.Helper()
	db := newSegmentMergeTestDB(t)
	backend := &fakeMergeBackend{}
	p := &MP4Plugin{Plugin: m7s.Plugin{DB: db}}
	p.RecordConfig.AutoResume.Merge.TempDir = t.TempDir()
	runner := &gatedRunner{entered: make(chan struct{}, 2), release: make(chan struct{})}
	q := &SegmentMergeQueue{
		plugin: p,
		runner: runner,
		sem:    make(chan struct{}, maxConcurrent),
		storageResolver: func(string) (storage.Storage, error) {
			return &fakeDownloadBackend{fakeMergeBackend: backend}, nil
		},
	}

	byStream := make(map[string][]m7s.RecordStream)
	var tasks []*SegmentMergeTask
	for _, sp := range []string{"cam/a", "cam/b"} {
		segs := insertMergeRecords(t, db, sp, "fake", []string{sp + "-1.mp4", sp + "-2.mp4"})
		byStream[sp] = segs
		tasks = append(tasks, &SegmentMergeTask{
			queue: q, streamPath: sp, expected: 2, segments: segs,
			done: make(chan struct{}),
		})
	}
	q.collect = func(_ *gorm.DB, streamPath string, _, _ time.Time, _ int) ([]m7s.RecordStream, error) {
		return byStream[streamPath], nil
	}
	return q, tasks, runner
}

func runMergeTasks(tasks []*SegmentMergeTask) *sync.WaitGroup {
	var wg sync.WaitGroup
	for _, task := range tasks {
		wg.Add(1)
		go func(task *SegmentMergeTask) {
			defer wg.Done()
			_ = task.Go()
		}(task)
	}
	return &wg
}

// TestMergeQueueSerializesByMaxConcurrent 钉住 FIX-1：gotask 为每个子任务各起
// goroutine，全局串行必须由 sem 保证。cap=1 时两个任务不得同时进入 runner；
// cap=2 时必须能同时进入（证明上限是「按配置生效」而不是恒定串行）。
//
// 握手方式：runner 进入即发 entered，主测试每收到一个才释放一个名额（cap=1）；
// cap=2 时等两个 entered 都到齐再统一释放，因此不依赖 sleep 时序。
// 删掉 acquireMergeSlot 的 select/信号量后，cap=1 的用例会观察到 max=2 而变红。
func TestMergeQueueSerializesByMaxConcurrent(t *testing.T) {
	t.Run("maxconcurrent=1 serializes globally", func(t *testing.T) {
		_, tasks, runner := newGatedMergeQueue(t, 1)
		wg := runMergeTasks(tasks)
		for range tasks {
			select {
			case <-runner.entered:
				runner.release <- struct{}{}
			case <-time.After(10 * time.Second):
				t.Fatal("merge task did not reach the runner")
			}
		}
		wg.Wait()
		if got := runner.max.Load(); got != 1 {
			t.Fatalf("concurrent merges = %d, want 1 (merge.maxconcurrent=1 must be global serial)", got)
		}
	})

	t.Run("maxconcurrent=2 allows overlap", func(t *testing.T) {
		_, tasks, runner := newGatedMergeQueue(t, 2)
		wg := runMergeTasks(tasks)
		for range tasks {
			select {
			case <-runner.entered:
			case <-time.After(10 * time.Second):
				t.Fatal("second merge task could not enter with maxconcurrent=2")
			}
		}
		if got := runner.max.Load(); got != 2 {
			t.Fatalf("concurrent merges = %d, want 2 with merge.maxconcurrent=2", got)
		}
		close(runner.release)
		wg.Wait()
	})
}

// TestMergeTaskGoUsesTaskContextAndDisposeWaits 钉住 FIX-2：
//   - Go 用任务自己的 context（而不是 Background），取消后阻塞中的合并立即返回；
//   - Dispose 在 Go 退出前不返回，Go 退出后立即返回。
//
// 删掉 Go 里的 t.Task.Context（退回 context.Background）→ 第二步 5s 超时变红；
// 删掉 Dispose 的 select → 第一步「Dispose 提前返回」变红。
func TestMergeTaskGoUsesTaskContextAndDisposeWaits(t *testing.T) {
	db := newSegmentMergeTestDB(t)
	backend := &fakeMergeBackend{}
	p := &MP4Plugin{Plugin: m7s.Plugin{DB: db}}
	p.RecordConfig.AutoResume.Merge.TempDir = t.TempDir()
	segs := insertMergeRecords(t, db, "cam/obj", "fake", []string{"cam/a.mp4", "cam/b.mp4"})

	entered := make(chan struct{}, 1)
	runner := mergeRunnerFunc(func(ctx context.Context, _ []string, _ string) error {
		entered <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	})
	q := &SegmentMergeQueue{
		plugin: p,
		runner: runner,
		sem:    make(chan struct{}, 1),
		storageResolver: func(string) (storage.Storage, error) {
			return &fakeDownloadBackend{fakeMergeBackend: backend}, nil
		},
	}
	q.collect = collectMergeSegments
	task := &SegmentMergeTask{
		queue: q, streamPath: "cam/obj", expected: 2, segments: segs,
		done: make(chan struct{}),
	}
	task.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancelCause(context.Background())
	task.Task.Context = ctx

	goDone := make(chan error, 1)
	go func() { goDone <- task.Go() }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("merge did not reach the runner")
	}

	disposed := make(chan struct{})
	go func() {
		task.Dispose()
		close(disposed)
	}()
	select {
	case <-disposed:
		t.Fatal("Dispose returned while the merge goroutine was still running")
	case <-time.After(100 * time.Millisecond):
	}

	cancel(errors.New("plugin disposed"))
	select {
	case <-goDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Go did not return after the task context was canceled (context.Background?)")
	}
	select {
	case <-disposed:
	case <-time.After(5 * time.Second):
		t.Fatal("Dispose did not return after Go exited")
	}
}

// TestMergeTaskSkipsWhenStreamRecordingAgain 钉住 FIX-4：合并开始前该流又有了
// 活跃录制时，不得做任何替换（produce/runner 完全不被调用）。
func TestMergeTaskSkipsWhenStreamRecordingAgain(t *testing.T) {
	env := newRecordingTestEnv(t)
	p := env.plugin

	job := p.RecordWithDispose(env.pub, config.Record{FilePath: "active.mp4"}, nil, nil)
	if err := job.WaitStarted(); err != nil {
		t.Fatalf("record job failed to start: %v", err)
	}
	select {
	case <-env.rec.started:
	case <-time.After(time.Second):
		t.Fatal("recorder child did not start")
	}
	// 常驻空任务保证 dispose 时 job 的事件循环仍在运行（gotask v1.0.5 已知竞争）。
	var keeper task.Task
	if err := job.AddTask(&keeper).WaitStarted(); err != nil {
		t.Fatalf("add keeper task: %v", err)
	}
	defer func() {
		job.Stop(task.ErrTaskComplete)
		_ = job.WaitStopped()
	}()

	if !p.hasActiveRecording(env.pub.StreamPath) {
		t.Fatal("test setup: recording job should be active")
	}

	// 真实的 DB 与段行：让「跳过」只能来自活跃录制检查。若检查被删，执行会继续
	// 走到 confirmSegments → mergeAndReplace → storageResolver（计数器变非 0）。
	db := newSegmentMergeTestDB(t)
	p.DB = db
	segs := insertMergeRecords(t, db, env.pub.StreamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})

	var runnerCalls, storageResolves atomic.Int32
	q := &SegmentMergeQueue{
		plugin: p,
		runner: mergeRunnerFunc(func(context.Context, []string, string) error {
			runnerCalls.Add(1)
			return nil
		}),
		storageResolver: func(string) (storage.Storage, error) {
			storageResolves.Add(1)
			return nil, errors.New("must not resolve storage while recording is active")
		},
	}
	q.collect = collectMergeSegments
	task := &SegmentMergeTask{
		queue: q, streamPath: env.pub.StreamPath, expected: 2,
		segments: segs, done: make(chan struct{}),
	}
	if err := task.Go(); err != nil {
		t.Fatalf("Go() = %v, want nil", err)
	}
	if got := runnerCalls.Load(); got != 0 {
		t.Fatalf("merge runner called %d times while recording is active, want 0", got)
	}
	if got := storageResolves.Load(); got != 0 {
		t.Fatalf("storage resolved %d times while recording is active, want 0", got)
	}
	// B2：条目在入队时已被 Tick 删除，跳过必须把同一窗口重新登记，否则这一场
	// 合并静默永久丢失。
	entries := p.pendingMerges.snapshot()
	if len(entries) != 1 {
		t.Fatalf("pending merge entries = %d, want 1 (active-recording skip must re-queue)", len(entries))
	}
	if entries[0].streamPath != env.pub.StreamPath || entries[0].expected != 2 {
		t.Fatalf("re-queued entry = %+v, want streamPath=%q expected=2", entries[0], env.pub.StreamPath)
	}
	// 暂时性原因只累加总次数（attempts），不消耗「首段已替换但 DB 未提交」的收敛
	// 预算（retried）——否则一次活跃录制跳过就会挤掉后续真正需要收敛的重试。
	if entries[0].retried != 0 || entries[0].attempts != 1 || entries[0].retryAfter.IsZero() {
		t.Fatalf("re-queued entry retried=%d attempts=%d retryAfter=%v, want retried=0 attempts=1 with backoff",
			entries[0].retried, entries[0].attempts, entries[0].retryAfter)
	}
}

// TestMergeTaskRequeuesWhenDBNotCommitted 钉住 FIX-5：首段已替换但 DB 事务失败时，
// 同一窗口必须被重新放回待合并表（否则标记的收敛逻辑生产不可达）；DB 恢复后
// 下一轮按同一窗口重试走收敛路径，不重复拼接。
//
// 删掉 Go 里的 requeueNotCommittedMerge 调用 → 第一步条目断言变红。
func TestMergeTaskRequeuesWhenDBNotCommitted(t *testing.T) {
	db := newSegmentMergeTestDB(t)
	backend := &fakeMergeBackend{
		sizes:        map[string]int64{"cam/a.mp4": 1, "cam/b.mp4": 1},
		uploadedSize: 999, // 首段上传后大小变化，模拟真实文件被替换
	}
	p := &MP4Plugin{Plugin: m7s.Plugin{DB: db}}
	p.RecordConfig.AutoResume.Enable = true
	p.RecordConfig.AutoResume.Merge.Enable = true
	p.RecordConfig.AutoResume.Merge.TempDir = t.TempDir()
	p.RecordConfig.AutoResume.Merge.SettleTimeout = 10 * time.Minute
	runner := &fakeMergeRunner{backend: backend}
	q := &SegmentMergeQueue{
		plugin: p,
		runner: runner,
		storageResolver: func(string) (storage.Storage, error) {
			return &fakeDownloadBackend{fakeMergeBackend: backend}, nil
		},
	}
	q.collect = collectMergeSegments

	segs := insertMergeRecords(t, db, "cam/obj", "fake", []string{"cam/a.mp4", "cam/b.mp4"})
	since := time.Now().Add(-time.Hour)
	until := time.Now().Add(time.Minute)
	task := &SegmentMergeTask{
		queue: q, streamPath: "cam/obj", since: since, until: until,
		expected: 2, segments: segs, done: make(chan struct{}),
	}
	task.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))

	var failUpdate atomic.Bool
	failUpdate.Store(true)
	if err := db.Callback().Update().Before("gorm:update").Register("test:fail_update_once", func(tx *gorm.DB) {
		if failUpdate.Load() {
			tx.AddError(errors.New("injected update failure"))
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	defer func() {
		if err := db.Callback().Update().Remove("test:fail_update_once"); err != nil {
			t.Fatalf("remove callback: %v", err)
		}
	}()

	if err := task.Go(); err != nil {
		t.Fatalf("Go() = %v, want nil", err)
	}
	entries := p.pendingMerges.snapshot()
	if len(entries) != 1 {
		t.Fatalf("pending merge entries = %d, want 1 (DB-not-committed must be re-queued): %+v", len(entries), entries)
	}
	e := entries[0]
	if e.streamPath != "cam/obj" || !e.since.Equal(since) || !e.until.Equal(until) || e.expected != 2 {
		t.Fatalf("re-queued entry = %+v, want the same window [%v, %v] and expected 2", e, since, until)
	}
	if e.retried != 1 {
		t.Fatalf("re-queued entry retried = %d, want 1", e.retried)
	}
	if !e.deadline.After(time.Now()) {
		t.Fatalf("re-queued deadline = %v, want in the future", e.deadline)
	}

	// DB 恢复：退避到期后下一轮 tick 按同一窗口重新入队，再执行时收敛。
	// （重登记带 1 分钟 retryAfter，退避未到的 tick 只会保留条目。）
	failUpdate.Store(false)
	var reqs []mergeRequest
	p.tickPendingMerges(time.Now().Add(mergeRequeueBackoff+time.Second), collectMergeSegments, func(req mergeRequest) (bool, bool) {
		reqs = append(reqs, req)
		return true, true
	})
	if len(reqs) != 1 {
		t.Fatalf("enqueued = %v, want 1 after DB recovered", reqs)
	}
	retry := &SegmentMergeTask{
		queue: q, streamPath: reqs[0].streamPath, since: reqs[0].since, until: reqs[0].until,
		expected: reqs[0].expected, retried: reqs[0].retried, segments: segs, done: make(chan struct{}),
	}
	retry.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := retry.Go(); err != nil {
		t.Fatalf("retry Go() = %v, want nil", err)
	}
	visible := visibleMergeRecords(t, db, "cam/obj")
	if len(visible) != 1 || visible[0].ID != segs[0].ID {
		t.Fatalf("visible records = %v, want only the first segment after convergence", visible)
	}
	if len(runner.inputs) != 1 {
		t.Fatalf("ffmpeg runs = %d, want exactly 1 (convergence must not repaste)", len(runner.inputs))
	}
	if _, ok := backend.objects[markerPathFor("cam/a.mp4")]; ok {
		t.Fatal("marker must be removed after convergence")
	}
}

// TestMergeTaskSkipsWhenSegmentSetChangedBeforeMerge 钉住 FIX-3 的执行前复核：
// 入队后窗口内新增一行，本次合集的归属已不确定，必须跳过且不产生任何存储
// 调用（不下载、不写标记、不替换、不删段）。
//
// 删掉 confirmSegments 的比对 → backend 会收到 create/delete 等调用，本用例变红。
func TestMergeTaskSkipsWhenSegmentSetChangedBeforeMerge(t *testing.T) {
	backend := &fakeMergeBackend{}
	task, db, runner := newObjectMergeTask(t, backend, nil, false)
	task.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	since := time.Now().Add(-time.Hour)
	segs := insertMergeRecords(t, db, "cam/obj", "fake", []string{"cam/a.mp4", "cam/b.mp4"})
	task.since = since
	task.expected = 2
	task.segments = segs
	task.done = make(chan struct{})
	task.queue.collect = collectMergeSegments

	// 入队后、执行前多出一条同流已定稿段。
	if err := db.Create(&m7s.RecordStream{
		StreamPath: "cam/obj", FilePath: "cam/c.mp4", StorageType: "fake", Type: mergeRecordType,
		StartTime: time.Now().Add(-time.Minute), EndTime: time.Now(),
	}).Error; err != nil {
		t.Fatalf("insert extra segment: %v", err)
	}

	if err := task.Go(); err != nil {
		t.Fatalf("Go() = %v, want nil", err)
	}
	if len(backend.calls) != 0 {
		t.Fatalf("storage calls = %v, want none when the segment set changed", backend.calls)
	}
	if len(runner.inputs) != 0 {
		t.Fatalf("ffmpeg runs = %d, want 0", len(runner.inputs))
	}
	if visible := visibleMergeRecords(t, db, "cam/obj"); len(visible) != 3 {
		t.Fatalf("visible records = %d, want 3 (DB untouched)", len(visible))
	}
	// B2：段集合变化同样要重登记同一窗口，否则该场合并静默丢失。
	entries := task.queue.plugin.pendingMerges.snapshot()
	if len(entries) != 1 {
		t.Fatalf("pending merge entries = %d, want 1 (segment-set change must re-queue)", len(entries))
	}
	if e := entries[0]; !e.since.Equal(since) || e.expected != 2 {
		t.Fatalf("re-queued entry = %+v, want the same window since=%v expected=2", e, since)
	}
}

// TestMergeQueueAcceptsSegmentsBeyondExpected 钉住段数语义：expected 只是登记时
// 的续录会话数（信息量），不是入队门槛。同一会话内 ErrDiscard 原地重录/开片失败
// 重试会留下额外已定稿行（都在本窗口、经目录/编码/存储守卫），必须一并合并；
// 反过来，一帧未收到的会话与被 minduration 丢弃的碎片不留下行，严格相等会让整场
// 永远无法满足。
//
// 把判据改回 len(segs) != expected 即变红。显式分片链由触发层
// （trackPendingMerge 的 Fragment>0 守卫）排除，不靠这里拦。
func TestMergeQueueAcceptsSegmentsBeyondExpected(t *testing.T) {
	threeSegs := func() []m7s.RecordStream {
		segs := mergeableTestSegments()
		return append(segs, m7s.RecordStream{
			FilePath: "cam/a-003.mp4", StorageType: "s3", Type: "mp4",
			AudioCodec: "aac", VideoCodec: "h264",
		})
	}
	now := time.Now()

	t.Run("more settled segments than expected", func(t *testing.T) {
		h := newMergeQueueHarness()
		h.collectReturns(threeSegs())
		if accepted, _ := h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: now, expected: 2}); !accepted {
			t.Fatal("extra settled segments from the same intent must be merged")
		}
		if len(h.enqueued) != 1 {
			t.Fatalf("enqueued = %d, want 1", len(h.enqueued))
		}
	})

	t.Run("fewer settled segments than expected", func(t *testing.T) {
		// 3 个会话只留下 2 行（第三个会话一帧未收到）：没有未定稿行时直接合并，
		// 不再空等到 deadline。
		h := newMergeQueueHarness()
		h.collectReturns(mergeableTestSegments())
		if accepted, _ := h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: now, expected: 3}); !accepted {
			t.Fatal("settled segments must be merged even if the intent counted a session that left no row")
		}
	})

	t.Run("unknown expected still accepted", func(t *testing.T) {
		h := newMergeQueueHarness()
		h.collectReturns(threeSegs())
		if accepted, _ := h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: now}); !accepted {
			t.Fatal("expected=0 (unknown) must not block a settled segment set")
		}
		if len(h.enqueued) != 1 {
			t.Fatalf("enqueued = %d, want 1 when expected is unknown", len(h.enqueued))
		}
	})
}

// TestMergeQueueWaitsForUnsettledSegments 钉住收尾判据：窗口内还有 end_time 为空的
// 行（最后一段仍在上传/trailer 重写）时不得入队——现在合并会漏掉它，它随后定稿
// 成独立文件且永远不再参与本场合并。必须按暂时性拒绝、保留待合并条目。
//
// 去掉 Enqueue 里的 unsettled 检查 → 本用例变红（提前入队）。
func TestMergeQueueWaitsForUnsettledSegments(t *testing.T) {
	h := newMergeQueueHarness()
	h.collectReturns(mergeableTestSegments())
	calls := 0
	h.queue.unsettled = func(*gorm.DB, string, time.Time, time.Time) (int64, error) {
		calls++
		return 1, nil
	}
	accepted, retryable := h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: time.Now(), expected: 2})
	if accepted {
		t.Fatal("must not enqueue while the last segment is still settling")
	}
	if !retryable {
		t.Fatal("unsettled segment is a temporary condition")
	}
	if calls != 1 {
		t.Fatalf("unsettled checks = %d, want 1", calls)
	}
	if len(h.enqueued) != 0 {
		t.Fatalf("enqueued = %d, want 0", len(h.enqueued))
	}
	if _, ok := h.queue.inflight.Load("cam/a"); ok {
		t.Fatal("inflight slot leaked by the unsettled guard")
	}

	// 定稿后同一请求必须能入队。
	h.queue.unsettled = func(*gorm.DB, string, time.Time, time.Time) (int64, error) { return 0, nil }
	if accepted, _ := h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: time.Now(), expected: 2}); !accepted {
		t.Fatal("request must be accepted once all segments settled")
	}
}

// logCapture 收集 slog 记录，供断言「有 Error 级信号」。
type logCapture struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *logCapture) Enabled(context.Context, slog.Level) bool { return true }

func (h *logCapture) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.records = append(h.records, r.Clone())
	h.mu.Unlock()
	return nil
}

func (h *logCapture) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *logCapture) WithGroup(string) slog.Handler      { return h }

// find 返回第一条「级别为 level 且消息含 substr」的记录。
func (h *logCapture) find(level slog.Level, substr string) (slog.Record, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.records {
		if r.Level == level && strings.Contains(r.Message, substr) {
			return r, true
		}
	}
	return slog.Record{}, false
}

// attr 返回记录里指定键的字符串值。
func attrString(r slog.Record, key string) (string, bool) {
	var out string
	found := false
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == key {
			out, found = a.Value.String(), true
			return false
		}
		return true
	})
	return out, found
}

// TestMergeRequeueIsBounded 钉住验收补丁：因「首段已替换但 DB 未提交」重登记
// 最多 maxMergeRequeueAttempts 次（retried 随条目递增），超限不再重登记，并记
// 带 streamPath/since/until 与标记路径的 Error 交给人工处置。
//
// 删掉 retried 上限判断 → 第 4 次仍会产生条目，本用例变红（且没有 Error 信号）。
func TestMergeRequeueIsBounded(t *testing.T) {
	p := newPendingMergeTestPlugin()
	capture := &logCapture{}
	first := m7s.RecordStream{FilePath: "cam/a.mp4", StorageType: "fake", Type: mergeRecordType}
	now := time.Now()
	task := &SegmentMergeTask{
		queue:      &SegmentMergeQueue{plugin: p},
		streamPath: "cam/obj",
		since:      now.Add(-time.Hour),
		until:      now.Add(-time.Minute),
		expected:   2,
		segments:   []m7s.RecordStream{first},
	}
	task.Logger = slog.New(capture)

	// retried = 0,1,2：仍会重登记，计数 +1，窗口原样带回，且带 1 分钟退避。
	for i := 0; i < maxMergeRequeueAttempts; i++ {
		before := time.Now()
		task.retried = i
		task.requeueNotCommittedMerge()
		entries := p.pendingMerges.snapshot()
		if len(entries) != 1 {
			t.Fatalf("attempt %d: pending entries = %d, want 1", i, len(entries))
		}
		e := entries[0]
		if e.retried != i+1 || e.expected != 2 || !e.since.Equal(task.since) || !e.until.Equal(task.until) {
			t.Fatalf("attempt %d: entry = %+v, want retried=%d with the same window", i, e, i+1)
		}
		if e.retryAfter.Before(before.Add(mergeRequeueBackoff)) {
			t.Fatalf("attempt %d: retryAfter = %v, want >= %v (now + %v)", i, e.retryAfter, before.Add(mergeRequeueBackoff), mergeRequeueBackoff)
		}
		// 模拟 Tick 取走条目后再失败，避免同窗口多条并存干扰计数。
		if !p.pendingMerges.removeIf(e.streamPath, e.gen) {
			t.Fatalf("attempt %d: entry not removed", i)
		}
	}

	// retried = 3：超限，不再重登记，条目消失，且有 Error 信号。
	task.retried = maxMergeRequeueAttempts
	task.requeueNotCommittedMerge()
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("pending entries after %d requeues = %d, want 0 (bounded retry)", maxMergeRequeueAttempts, n)
	}
	rec, ok := capture.find(slog.LevelError, "giving up convergence")
	if !ok {
		t.Fatal("no Error-level log when the requeue limit is exceeded")
	}
	if got, ok := attrString(rec, "streamPath"); !ok || got != "cam/obj" {
		t.Fatalf("Error log streamPath = %q, want cam/obj", got)
	}
	if got, ok := attrString(rec, "markerPath"); !ok || got != markerPathFor(first.FilePath) {
		t.Fatalf("Error log markerPath = %q, want %q", got, markerPathFor(first.FilePath))
	}
}

// TestRequeueTemporaryReasonsDoNotConsumeConvergenceBudget 钉住重登记预算分离：
// 下载失败、流又开始录制、段集合变化属于暂时性条件，不能消耗「首段已替换但
// DB 未提交」的 3 次收敛预算——否则几次 S3 503 就会让真正需要收敛的场次无
// 重登记名额。但所有原因共用总次数上限，避免每次重登记刷新 deadline 后条目
// 永不淘汰。
//
// 把 nextRetried 改回无条件 +1 → 第一条断言变红；删掉总次数上限 → 第二条变红。
func TestRequeueTemporaryReasonsDoNotConsumeConvergenceBudget(t *testing.T) {
	p := newPendingMergeTestPlugin()
	first := m7s.RecordStream{FilePath: "cam/a.mp4", StorageType: "fake", Type: mergeRecordType}
	now := time.Now()
	task := &SegmentMergeTask{
		queue:      &SegmentMergeQueue{plugin: p},
		streamPath: "cam/obj",
		since:      now.Add(-time.Hour),
		until:      now.Add(-time.Minute),
		expected:   2,
		retried:    maxMergeRequeueAttempts - 1,
		segments:   []m7s.RecordStream{first},
	}
	task.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))

	task.requeueMerge(mergeRequeueReasonDownloadFailed)
	e := assertPendingMerge(t, p)
	if e.retried != maxMergeRequeueAttempts-1 {
		t.Fatalf("retried = %d, want %d (temporary reason must not consume convergence budget)",
			e.retried, maxMergeRequeueAttempts-1)
	}
	if e.attempts != 1 {
		t.Fatalf("attempts = %d, want 1", e.attempts)
	}
	if !p.pendingMerges.removeIf(e.streamPath, e.gen) {
		t.Fatal("remove entry")
	}

	// 总次数上限：暂时性原因也不能无限重登记。
	task.attempts = maxMergeRequeueTotalAttempts
	task.retried = 0
	task.requeueMerge(mergeRequeueReasonDownloadFailed)
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("pending entries after %d total requeues = %d, want 0", maxMergeRequeueTotalAttempts, n)
	}

	// 收敛原因仍按自己的 3 次上限独立计数。
	task.attempts = 0
	task.retried = 0
	task.requeueNotCommittedMerge()
	e = assertPendingMerge(t, p)
	if e.retried != 1 || e.attempts != 1 {
		t.Fatalf("entry = %+v, want retried=1 attempts=1", e)
	}
}

// TestPendingMergeRequeueBackoff 钉住验收补丁：重登记后的条目在 retryAfter 之前
// 不被 Tick 处理（保留、不消耗计数、不收集、不入队），到期后才正常入队。
//
// 删掉 tick 里的 retryAfter 判断 → 第一次 Tick 就入队，本用例变红。
func TestPendingMergeRequeueBackoff(t *testing.T) {
	p := newPendingMergeTestPlugin()
	now := time.Now()
	p.pendingMerges.put(pendingMerge{
		streamPath: "cam/obj", since: now.Add(-time.Hour), until: now.Add(-time.Minute),
		expected: 2, retried: 1,
		retryAfter: now.Add(mergeRequeueBackoff),
		deadline:   now.Add(10 * time.Minute),
	})
	collect := func(*gorm.DB, string, time.Time, time.Time, int) ([]m7s.RecordStream, error) {
		return emptySegments(2), nil
	}
	var reqs []mergeRequest
	enqueue := func(r mergeRequest) (bool, bool) { reqs = append(reqs, r); return true, true }

	// 退避未到：条目保留且计数不变，不产生任何入队。
	p.tickPendingMerges(now, collect, enqueue)
	if len(reqs) != 0 {
		t.Fatalf("enqueued %d requests before retryAfter, want 0", len(reqs))
	}
	e := assertPendingMerge(t, p)
	if e.retried != 1 {
		t.Fatalf("retried changed to %d during backoff, want 1 (backoff must not consume attempts)", e.retried)
	}

	// 退避到期（仍在 deadline 内）：正常入队并删除条目。
	p.tickPendingMerges(now.Add(mergeRequeueBackoff+time.Second), collect, enqueue)
	if len(reqs) != 1 {
		t.Fatalf("enqueued %d requests after retryAfter, want 1", len(reqs))
	}
	if reqs[0].retried != 1 || reqs[0].expected != 2 {
		t.Fatalf("enqueued request = %+v, want retried=1 expected=2", reqs[0])
	}
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("pending entries after enqueue = %d, want 0", n)
	}
}

// TestAcquireMergeSlotRejectsCanceledContext 钉住验收补丁：ctx 已取消时不得拿到
// 名额（即使名额空闲），也不得把名额留在占用状态。
//
// select 在「名额就绪」与「ctx.Done」同时成立时随机选择，因此这里重复 100 次：
// 删掉入口/取得后的 ctx 检查 → 至少一次拿到名额（概率上必然发生）而变红。
func TestAcquireMergeSlotRejectsCanceledContext(t *testing.T) {
	q := &SegmentMergeQueue{sem: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for i := 0; i < 100; i++ {
		if _, ok := q.acquireMergeSlot(ctx); ok {
			t.Fatalf("acquireMergeSlot returned a slot for a canceled context (attempt %d)", i)
		}
		if n := len(q.sem); n != 0 {
			t.Fatalf("canceled acquire left the slot occupied (attempt %d, len=%d)", i, n)
		}
	}
	// nil sem（单测直接构造的队列）同样不得在已取消的 ctx 上「拿到名额」。
	if _, ok := (&SegmentMergeQueue{}).acquireMergeSlot(ctx); ok {
		t.Fatal("acquireMergeSlot returned a slot for a canceled context with nil sem")
	}
	// 正常 ctx 仍可取得并释放名额。
	release, ok := q.acquireMergeSlot(context.Background())
	if !ok {
		t.Fatal("acquireMergeSlot refused a live context")
	}
	if n := len(q.sem); n != 1 {
		t.Fatalf("slot not held after successful acquire: len=%d", n)
	}
	release()
	if n := len(q.sem); n != 0 {
		t.Fatalf("slot not released: len=%d", n)
	}
}

// 编译期确认：FIX-3 引入的收集函数类型可被生产实现与注入实现共用。
var _ segmentCollector = collectMergeSegments

// TestTrackPendingMergeSkipsFragmentedRecording 钉住第二轮三轴 I1：fragment>0
// 产生的段是用户显式配置的分片链，不得登记待合并——分片链会被拼成单文件并删除
// 分片行与对象。该守卫是显式排除，不依赖任何段数判据。
//
// 删掉 trackPendingMergeUntil 里的 Fragment 守卫 → 本用例第一步变红。
func TestTrackPendingMergeSkipsFragmentedRecording(t *testing.T) {
	p := newPendingMergeTestPlugin()
	fragmented := newTestResumeIntent("live/frag", time.Now().Add(-time.Minute), 2)
	fragmented.conf = config.Record{Fragment: time.Minute, Duration: time.Hour, FilePath: "cam"}
	p.trackPendingMerge(fragmented)
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("pending merges for a fragmented recording = %d, want 0", n)
	}

	// 同一路径未配置分片时必须照常登记：守卫只认 Fragment，不误伤普通续录。
	plain := newTestResumeIntent("live/frag", time.Now().Add(-time.Minute), 2)
	plain.conf = config.Record{Duration: time.Hour, FilePath: "cam"}
	p.trackPendingMerge(plain)
	if n := len(p.pendingMerges.snapshot()); n != 1 {
		t.Fatalf("pending merges for a plain recording = %d, want 1", n)
	}
}

// TestTrackPendingMergeSkipsExpectedBeyondLimit 钉住第二轮三轴效率项：续录会话数
// 超过收集/合并上限时本场注定无法合并（Enqueue 会以 too many segments 永久
// 拒绝），登记它只会 5s 一轮空转到 deadline。应直接跳过并告警。
func TestTrackPendingMergeSkipsExpectedBeyondLimit(t *testing.T) {
	p := newPendingMergeTestPlugin()
	p.RecordConfig.AutoResume.MaxSegments = 2
	it := newTestResumeIntent("live/limit", time.Now().Add(-time.Minute), 3)
	it.conf = config.Record{Duration: time.Hour, FilePath: "cam"}
	p.trackPendingMerge(it)
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("pending merges with expected beyond limit = %d, want 0", n)
	}
}

// TestAutoResumeGiveUpKeepsReplacedIntent 钉住第二轮三轴 I2：看护 Tick 用快照
// 决策，期间 /mp4/api/start 可能已替换意图；旧快照的 giveUp 不得按 streamPath
// 删除新意图，也不得为新意图登记旧窗口的合并。
//
// 把 removeIf 改回 remove(it.streamPath) → 本用例第一条断言变红。
func TestAutoResumeGiveUpKeepsReplacedIntent(t *testing.T) {
	now := time.Now()
	p := newPendingMergeTestPlugin()
	p.RecordConfig.AutoResume.MaxWait = 5 * time.Minute
	old := newTestResumeIntent("live/a", now.Add(-time.Minute), 1)
	old.waitingSince = now.Add(-10 * time.Minute)
	p.resumeStore.put(old)
	replacement := newTestResumeIntent("live/a", now, 1)

	p.autoResumeTickWith(
		func(string) bool {
			// snapshot 之后、giveUp 之前替换意图，复现并发 /mp4/api/start。
			p.resumeStore.put(replacement)
			return false
		},
		func(string) bool { return false },
		func(*resumeIntent) { t.Fatal("give-up intent must not be resumed") },
		now,
	)

	if !p.resumeStore.isCurrent(replacement) {
		t.Fatal("stale give-up removed the replacement intent")
	}
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("stale give-up registered %d pending merges for the new intent, want 0", n)
	}
}

// TestResumeStoreConditionalRemoval 钉住指针比对的删除语义：removeIf/takeIf
// 只能作用于当前意图；被替换后的旧指针不得删掉新意图。
func TestResumeStoreConditionalRemoval(t *testing.T) {
	var s autoResumeStore
	old := newTestResumeIntent("live/a", time.Now(), 1)
	cur := newTestResumeIntent("live/a", time.Now(), 1)
	s.put(old)
	s.put(cur)

	if s.removeIf(old) {
		t.Fatal("removeIf removed an intent that was no longer current")
	}
	if oldIt, ok := s.takeIf(old); ok || oldIt != nil {
		t.Fatal("takeIf took an intent that was no longer current")
	}
	if !s.isCurrent(cur) {
		t.Fatal("conditional removal evicted the current intent")
	}
	if got, ok := s.takeIf(cur); !ok || got != cur {
		t.Fatalf("takeIf(current) = %v, %v; want the current intent", got, ok)
	}
	if s.isCurrent(cur) {
		t.Fatal("takeIf(current) left the intent behind")
	}
}

// TestTickPendingMergesWaitsForPendingUploads 钉住第二轮三轴 I3：段已定稿但对象
// 尚未上传成功（上传失败 + 延迟入库）时不得入队——现在合并会在下载阶段 404、
// 条目已被消费，补传成功后也不会再合并。补传成功后必须恢复入队。
//
// 删掉 tick 里的 pendingUploadBlocked 判断 → 第一步就入队，本用例变红。
func TestTickPendingMergesWaitsForPendingUploads(t *testing.T) {
	now := time.Now()
	p := newPendingMergeTestPlugin()
	db := newSegmentMergeTestDB(t)
	p.DB = db
	upload := &m7s.UploadTask{StreamPath: "live/a", ObjectKey: "cam/a.mp4", Status: m7s.UploadStatusFailed, MaxRetries: 10}
	if err := db.Create(upload).Error; err != nil {
		t.Fatalf("create upload task: %v", err)
	}
	p.pendingMerges.put(pendingMerge{
		streamPath: "live/a", since: now.Add(-time.Hour), until: now.Add(-time.Minute),
		expected: 2, deadline: now.Add(10 * time.Minute),
	})
	var enqueued []mergeRequest
	collect := func(*gorm.DB, string, time.Time, time.Time, int) ([]m7s.RecordStream, error) {
		segs := emptySegments(2)
		segs[0].FilePath, segs[1].FilePath = "cam/a.mp4", "cam/a-2.mp4"
		return segs, nil
	}
	enqueue := func(r mergeRequest) (bool, bool) { enqueued = append(enqueued, r); return true, true }

	p.tickPendingMerges(now, collect, enqueue)
	if len(enqueued) != 0 {
		t.Fatalf("enqueued %d merges while an upload is still pending, want 0", len(enqueued))
	}
	if n := len(p.pendingMerges.snapshot()); n != 1 {
		t.Fatalf("pending entries after blocked tick = %d, want 1 (must be kept)", n)
	}

	// 补传成功：同一轮 Tick 必须恢复入队并删除条目。
	if err := db.Model(upload).Update("status", m7s.UploadStatusSuccess).Error; err != nil {
		t.Fatalf("mark upload success: %v", err)
	}
	p.tickPendingMerges(now.Add(time.Second), collect, enqueue)
	if len(enqueued) != 1 {
		t.Fatalf("enqueued %d merges after the upload succeeded, want 1", len(enqueued))
	}
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("pending entries after successful enqueue = %d, want 0", n)
	}
}

// failingDownloadBackend 让下载阶段失败，用于验证 download 错误会重登记。
type failingDownloadBackend struct{ *fakeMergeBackend }

func (b *failingDownloadBackend) DownloadTo(ctx context.Context, path, localPath string) error {
	b.record("download:" + path)
	return errors.New("object not found")
}

var _ storage.Downloader = (*failingDownloadBackend)(nil)

// TestMergeTaskRequeuesOnDownloadFailure 钉住第二轮三轴 I3 的补充路径：下载阶段
// 失败时尚未替换/删除任何段，必须把同一窗口重新登记（暂时性存储故障可自愈）。
//
// 删掉 Go 里 mergeStageDownload 的重登记分支 → 条目数为 0，本用例变红。
func TestMergeTaskRequeuesOnDownloadFailure(t *testing.T) {
	db := newSegmentMergeTestDB(t)
	backend := &fakeMergeBackend{sizes: map[string]int64{"cam/a.mp4": 1, "cam/b.mp4": 1}}
	p := &MP4Plugin{Plugin: m7s.Plugin{DB: db}}
	p.RecordConfig.AutoResume.Enable = true
	p.RecordConfig.AutoResume.Merge.Enable = true
	p.RecordConfig.AutoResume.Merge.TempDir = t.TempDir()
	p.RecordConfig.AutoResume.Merge.SettleTimeout = 10 * time.Minute
	q := &SegmentMergeQueue{
		plugin: p,
		storageResolver: func(string) (storage.Storage, error) {
			return &failingDownloadBackend{fakeMergeBackend: backend}, nil
		},
	}
	q.collect = collectMergeSegments

	segs := insertMergeRecords(t, db, "cam/obj", "fake", []string{"cam/a.mp4", "cam/b.mp4"})
	since := time.Now().Add(-time.Hour)
	until := time.Now().Add(time.Minute)
	task := &SegmentMergeTask{
		queue: q, streamPath: "cam/obj", since: since, until: until,
		expected: 2, segments: segs, done: make(chan struct{}),
	}
	task.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))

	if err := task.Go(); err != nil {
		t.Fatalf("Go() = %v, want nil", err)
	}
	entries := p.pendingMerges.snapshot()
	if len(entries) != 1 {
		t.Fatalf("pending merge entries = %d, want 1 (download failure must be re-queued)", len(entries))
	}
	e := entries[0]
	// 下载失败属于暂时性原因：累加 attempts，不消耗收敛预算 retried。
	if e.streamPath != "cam/obj" || !e.since.Equal(since) || !e.until.Equal(until) || e.expected != 2 ||
		e.retried != 0 || e.attempts != 1 {
		t.Fatalf("re-queued entry = %+v, want the same window with retried=0 attempts=1", e)
	}
}

// TestResumeRecordingExpiredTakesIntentByPointer 钉住第二轮三轴 I2 的第二个
// 删除点：resumeRecording 在剩余时长 <=0 时按指针取走意图并登记待合并。快照里
// 的旧意图若已被新 start 替换，不得取走/消费新意图。
//
// 把 takeIf 改回 forgetResumeIntent(it.streamPath) → 第一条断言变红。
func TestResumeRecordingExpiredTakesIntentByPointer(t *testing.T) {
	p := newPendingMergeTestPlugin()
	p.Server = &m7s.Server{}

	stale := newTestResumeIntent("live/a", time.Now().Add(-time.Hour), 1)
	stale.deadline = time.Now().Add(-time.Second)
	replacement := newTestResumeIntent("live/a", time.Now(), 1)
	p.resumeStore.put(stale)
	p.resumeStore.put(replacement)
	p.resumeRecording(stale)
	if !p.resumeStore.isCurrent(replacement) {
		t.Fatal("resumeRecording with a stale intent removed the replacement intent")
	}
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("stale intent registered %d pending merges, want 0", n)
	}

	// 当前意图到期：必须取走并登记待合并。
	current := newTestResumeIntent("live/b", time.Now().Add(-time.Hour), 1)
	current.deadline = time.Now().Add(-time.Second)
	p.resumeStore.put(current)
	p.resumeRecording(current)
	if p.resumeStore.isCurrent(current) {
		t.Fatal("expired current intent was not taken")
	}
	entries := p.pendingMerges.snapshot()
	if len(entries) != 1 || entries[0].streamPath != "live/b" {
		t.Fatalf("pending merges = %+v, want one entry for live/b", entries)
	}
}

// TestMergeTaskRequeuesWhenUploadOutcomeUnknown 钉住「FinalizeFromTemp 成功、
// Close 失败」的处理：对象可能已在服务端替换完成，不能删除标记，也不能就此放弃
// ——必须按「首段已替换但 DB 未提交」重登记，下一轮靠首段大小决定收敛还是重做。
//
// 把返回改成 fail(err)（删标记）或直接 return err（不重登记）→ 条目数不为 1，
// 本用例变红。
func TestMergeTaskRequeuesWhenUploadOutcomeUnknown(t *testing.T) {
	db := newSegmentMergeTestDB(t)
	backend := &fakeMergeBackend{
		sizes:        map[string]int64{"cam/a.mp4": 1, "cam/b.mp4": 1},
		closeErrPath: "cam/a.mp4",
		closeErr:     errors.New("connection reset after CompleteMultipartUpload"),
	}
	p := &MP4Plugin{Plugin: m7s.Plugin{DB: db}}
	p.RecordConfig.AutoResume.Enable = true
	p.RecordConfig.AutoResume.Merge.Enable = true
	p.RecordConfig.AutoResume.Merge.TempDir = t.TempDir()
	p.RecordConfig.AutoResume.Merge.SettleTimeout = 10 * time.Minute
	q := &SegmentMergeQueue{
		plugin: p,
		runner: &fakeMergeRunner{backend: backend},
		storageResolver: func(string) (storage.Storage, error) {
			return &fakeDownloadBackend{fakeMergeBackend: backend}, nil
		},
	}
	q.collect = collectMergeSegments

	segs := insertMergeRecords(t, db, "cam/obj", "fake", []string{"cam/a.mp4", "cam/b.mp4"})
	since := time.Now().Add(-time.Hour)
	until := time.Now().Add(time.Minute)
	task := &SegmentMergeTask{
		queue: q, streamPath: "cam/obj", since: since, until: until,
		expected: 2, segments: segs, done: make(chan struct{}),
	}
	task.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))

	if err := task.Go(); err != nil {
		t.Fatalf("Go() = %v, want nil (errors are reported through the pending entry)", err)
	}
	entries := p.pendingMerges.snapshot()
	if len(entries) != 1 {
		t.Fatalf("pending merge entries = %d, want 1 (unknown upload outcome must be re-queued)", len(entries))
	}
	e := entries[0]
	if e.streamPath != "cam/obj" || !e.since.Equal(since) || !e.until.Equal(until) || e.expected != 2 || e.retried != 1 {
		t.Fatalf("re-queued entry = %+v, want the same window and retried=1", e)
	}
	if _, ok := backend.objects[markerPathFor("cam/a.mp4")]; !ok {
		t.Fatal("merge marker must be kept so the next round can converge")
	}
}
