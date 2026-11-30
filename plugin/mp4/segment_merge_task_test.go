package plugin_mp4

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	task "github.com/eanfs/gotask"
	"gorm.io/gorm"
	"m7s.live/v5"
)

// SegmentMergeTask 必须只实现 Go：gotask 同时见到 Run(TaskBlock) 与 Go 时会先
// 同步执行 Run 并 Stop，永远走不到 Go（Task 4 fix round 1 修掉的核心缺陷）。
var _ task.TaskGo = (*SegmentMergeTask)(nil)

func TestSegmentMergeTaskImplementsGoOnly(t *testing.T) {
	if _, ok := any(&SegmentMergeTask{}).(task.TaskBlock); ok {
		t.Fatal("SegmentMergeTask must not implement Run()")
	}
}

// mergeQueueHarness 用同步钩子替换真实的入队动作。
//
// Enqueue 本身是同步调用，钩子在调用栈内被触发并记录；测试不启动事件循环、
// 不等待 goroutine、也不读 Work 的内部队列长度，因此不存在时序竞态，-race 与
// -count=N 下结果稳定。
type mergeQueueHarness struct {
	queue        *SegmentMergeQueue
	collectCalls int
	enqueued     []*SegmentMergeTask
	lastStream   string
	lastSince    time.Time
	lastLimit    int
}

func newMergeQueueHarness() *mergeQueueHarness {
	h := &mergeQueueHarness{}
	q := &SegmentMergeQueue{plugin: &MP4Plugin{}}
	q.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	q.addTask = func(t *SegmentMergeTask) {
		h.enqueued = append(h.enqueued, t)
	}
	// 注入的 collect 不查库（plugin.DB 为 nil），未定稿计数同样走注入实现，
	// 默认「窗口内全部已定稿」；需要覆盖未定稿分支的用例自行改写。
	q.unsettled = func(*gorm.DB, string, time.Time, time.Time) (int64, error) { return 0, nil }
	h.queue = q
	return h
}

// collectReturns 让注入的 collect 记录调用次数与入参，并返回固定结果。
func (h *mergeQueueHarness) collectReturns(segs []m7s.RecordStream) {
	h.queue.collect = func(_ *gorm.DB, streamPath string, since, until time.Time, limit int) ([]m7s.RecordStream, error) {
		h.collectCalls++
		h.lastStream = streamPath
		h.lastSince = since
		h.lastLimit = limit
		return segs, nil
	}
}

// mergeableTestSegments 造一组 shouldMerge 为真、路径互不相同的段。
func mergeableTestSegments() []m7s.RecordStream {
	return []m7s.RecordStream{
		{FilePath: "cam/a-001.mp4", StorageType: "s3", Type: "mp4", AudioCodec: "aac", VideoCodec: "h264"},
		{FilePath: "cam/a-002.mp4", StorageType: "s3", Type: "mp4", AudioCodec: "aac", VideoCodec: "h264"},
	}
}

// TestMergeQueueSkipsWithoutDB 未配置 DB 时走默认 collect 会 panic，必须提前拒绝。
func TestMergeQueueSkipsWithoutDB(t *testing.T) {
	h := newMergeQueueHarness()
	// 不注入 collect、plugin.DB 为 nil：默认收集路径不可用。
	h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: time.Now()})

	if len(h.enqueued) != 0 {
		t.Fatalf("enqueued = %d tasks without db, want 0", len(h.enqueued))
	}
}

// TestMergeQueueSkipsInsufficientSegments 段数不足（shouldMerge=false）时不入队。
func TestMergeQueueSkipsInsufficientSegments(t *testing.T) {
	h := newMergeQueueHarness()
	h.collectReturns([]m7s.RecordStream{
		{FilePath: "cam/a-001.mp4", StorageType: "s3", Type: "mp4"},
	})

	h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: time.Now()})

	if h.collectCalls != 1 {
		t.Fatalf("collect calls = %d, want 1", h.collectCalls)
	}
	if len(h.enqueued) != 0 {
		t.Fatalf("enqueued = %d tasks, want 0", len(h.enqueued))
	}
}

// TestMergeQueueEnqueuesMergeableSegments 段数足够时入队一次，并透传流路径与 since。
func TestMergeQueueEnqueuesMergeableSegments(t *testing.T) {
	h := newMergeQueueHarness()
	h.collectReturns(mergeableTestSegments())
	since := time.Now().Add(-time.Hour)

	h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: since})

	if h.collectCalls != 1 {
		t.Fatalf("collect calls = %d, want 1", h.collectCalls)
	}
	if len(h.enqueued) != 1 {
		t.Fatalf("enqueued = %d tasks, want 1", len(h.enqueued))
	}
	got := h.enqueued[0]
	if got.streamPath != "cam/a" {
		t.Errorf("task streamPath = %q, want cam/a", got.streamPath)
	}
	if !got.since.Equal(since) {
		t.Errorf("task since = %v, want %v", got.since, since)
	}
	if len(got.segments) != 2 {
		t.Errorf("task segments = %d, want 2", len(got.segments))
	}
	if got.queue != h.queue {
		t.Error("task queue not bound to enqueueing queue")
	}
	if h.lastStream != "cam/a" || !h.lastSince.Equal(since) {
		t.Errorf("collect args = (%q, %v), want (cam/a, %v)", h.lastStream, h.lastSince, since)
	}
}

// TestMergeQueueDeduplicatesByStreamPath 同一 streamPath 连续入队只入队一次；
// 不同 streamPath 各自入队。
func TestMergeQueueDeduplicatesByStreamPath(t *testing.T) {
	h := newMergeQueueHarness()
	h.collectReturns(mergeableTestSegments())
	now := time.Now()

	h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: now})
	h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: now})

	if len(h.enqueued) != 1 {
		t.Fatalf("enqueued = %d tasks for duplicate streamPath, want 1", len(h.enqueued))
	}

	h.queue.Enqueue(mergeRequest{streamPath: "cam/b", since: now})
	if len(h.enqueued) != 2 {
		t.Fatalf("enqueued = %d tasks after different streamPath, want 2", len(h.enqueued))
	}
}

// TestMergeQueueCollectErrorDoesNotHoldSlot collect 失败不占用去重槽位：
// 报错后的下一次合法请求仍能入队。
func TestMergeQueueCollectErrorDoesNotHoldSlot(t *testing.T) {
	h := newMergeQueueHarness()
	calls := 0
	h.queue.collect = func(_ *gorm.DB, _ string, _ time.Time, _ time.Time, _ int) ([]m7s.RecordStream, error) {
		calls++
		h.collectCalls++
		if calls == 1 {
			return nil, errors.New("db unavailable")
		}
		return mergeableTestSegments(), nil
	}

	h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: time.Now()})
	if len(h.enqueued) != 0 {
		t.Fatalf("enqueued = %d tasks after collect error, want 0", len(h.enqueued))
	}

	// 若失败路径占住了 sync.Map 槽位，这次会被当成重复请求丢弃。
	h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: time.Now()})
	if h.collectCalls != 2 {
		t.Fatalf("collect calls = %d, want 2", h.collectCalls)
	}
	if len(h.enqueued) != 1 {
		t.Fatalf("enqueued = %d tasks after retry, want 1", len(h.enqueued))
	}
}

// TestMergeQueueInsufficientSegmentsDoesNotHoldSlot shouldMerge 为假同样不占用
// 去重槽位：同一条流连续两次请求都应各自走到 collect（共 2 次）。
func TestMergeQueueInsufficientSegmentsDoesNotHoldSlot(t *testing.T) {
	h := newMergeQueueHarness()
	h.collectReturns([]m7s.RecordStream{
		{FilePath: "cam/a-001.mp4", StorageType: "s3", Type: "mp4"},
	})

	h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: time.Now()})
	h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: time.Now()})

	if h.collectCalls != 2 {
		t.Fatalf("collect calls = %d, want 2 (第一次不应占住去重槽位)", h.collectCalls)
	}
	if len(h.enqueued) != 0 {
		t.Fatalf("enqueued = %d tasks, want 0", len(h.enqueued))
	}
}

// TestMergeQueueSkipsZeroSince 零值 since 会让 collect 退化成查全表，必须拒绝，
// 且不调用 collect、不占用槽位。
func TestMergeQueueSkipsZeroSince(t *testing.T) {
	h := newMergeQueueHarness()
	h.collectReturns(mergeableTestSegments())

	h.queue.Enqueue(mergeRequest{streamPath: "cam/a"})

	if h.collectCalls != 0 {
		t.Fatalf("collect calls = %d, want 0 (零值 since 不应查库)", h.collectCalls)
	}
	if len(h.enqueued) != 0 {
		t.Fatalf("enqueued = %d tasks, want 0", len(h.enqueued))
	}
}

// TestMergeQueueSkipsTooManySegments 段数超过硬上限或配置的 MaxSegments 时跳过。
func TestMergeQueueSkipsTooManySegments(t *testing.T) {
	makeSegs := func(n int) []m7s.RecordStream {
		segs := make([]m7s.RecordStream, n)
		for i := range segs {
			segs[i] = m7s.RecordStream{
				FilePath: fmt.Sprintf("cam/a-%03d.mp4", i), StorageType: "s3", Type: "mp4",
				AudioCodec: "aac", VideoCodec: "h264",
			}
		}
		return segs
	}
	since := time.Now()

	t.Run("hard limit", func(t *testing.T) {
		h := newMergeQueueHarness()
		h.collectReturns(makeSegs(maxMergeSegmentCount + 1))
		h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: since})
		if len(h.enqueued) != 0 {
			t.Fatalf("enqueued = %d tasks over hard limit, want 0", len(h.enqueued))
		}
	})

	t.Run("configured limit", func(t *testing.T) {
		h := newMergeQueueHarness()
		h.queue.plugin.RecordConfig.AutoResume.MaxSegments = 2
		h.collectReturns(makeSegs(3))
		h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: since})
		if len(h.enqueued) != 0 {
			t.Fatalf("enqueued = %d tasks over configured limit, want 0", len(h.enqueued))
		}
	})

	t.Run("at configured limit", func(t *testing.T) {
		h := newMergeQueueHarness()
		h.queue.plugin.RecordConfig.AutoResume.MaxSegments = 2
		h.collectReturns(makeSegs(2))
		h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: since})
		if len(h.enqueued) != 1 {
			t.Fatalf("enqueued = %d tasks at configured limit, want 1", len(h.enqueued))
		}
		if h.lastLimit != 2 {
			t.Fatalf("collect limit = %d, want 2 (上限必须下推到查询)", h.lastLimit)
		}
	})
}

// insertMergeTestSegments 写入 n 条已定稿的 cam/a 段（created_at 为当前时间，
// 落在 since 窗口内），供段数上限边界用例使用。
func insertMergeTestSegments(t *testing.T, db *gorm.DB, n int, since time.Time) {
	t.Helper()
	for i := 0; i < n; i++ {
		start := since.Add(time.Duration(i) * time.Minute)
		if err := db.Create(&m7s.RecordStream{
			StreamPath:  "cam/a",
			FilePath:    fmt.Sprintf("cam/a-%03d.mp4", i),
			StorageType: "s3", Type: "mp4",
			AudioCodec: "aac", VideoCodec: "h264",
			StartTime: start, EndTime: start.Add(30 * time.Second),
		}).Error; err != nil {
			t.Fatalf("insert segment %d: %v", i, err)
		}
	}
}

// TestMergeQueueSegmentLimitBoundary 走真实 DB + 真实 collectMergeSegments：段数
// 正好等于 limit 时放行，limit+1 时跳过。同时验证 limit 确实传给了收集函数。
func TestMergeQueueSegmentLimitBoundary(t *testing.T) {
	since := time.Now().Add(-time.Hour)
	cases := []struct {
		name        string
		segments    int
		wantEnqueue int
	}{
		{"at limit", 2, 1},
		{"over limit", 3, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := newSegmentMergeTestDB(t)
			insertMergeTestSegments(t, db, tc.segments, since)

			h := newMergeQueueHarness()
			h.queue.plugin.DB = db
			h.queue.plugin.RecordConfig.AutoResume.MaxSegments = 2
			h.queue.collect = func(db *gorm.DB, streamPath string, since, until time.Time, limit int) ([]m7s.RecordStream, error) {
				h.collectCalls++
				h.lastLimit = limit
				return collectMergeSegments(db, streamPath, since, until, limit)
			}

			h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: since})

			if h.collectCalls != 1 {
				t.Fatalf("collect calls = %d, want 1", h.collectCalls)
			}
			if h.lastLimit != 2 {
				t.Fatalf("collect limit = %d, want 2", h.lastLimit)
			}
			if len(h.enqueued) != tc.wantEnqueue {
				t.Fatalf("enqueued = %d tasks, want %d", len(h.enqueued), tc.wantEnqueue)
			}
		})
	}
}

// TestMergeQueueDropsWhenQueueNotRegistered 零值 Work（Context 为 nil，仅测试形态）
// 上 AddTask 会 panic，入队点必须直接回收槽位；槽位没泄漏时第二次请求仍能走到 collect。
func TestMergeQueueDropsWhenQueueNotRegistered(t *testing.T) {
	q := &SegmentMergeQueue{plugin: &MP4Plugin{}}
	q.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	calls := 0
	q.collect = func(_ *gorm.DB, _ string, _ time.Time, _ time.Time, _ int) ([]m7s.RecordStream, error) {
		calls++
		return mergeableTestSegments(), nil
	}

	q.Enqueue(mergeRequest{streamPath: "cam/a", since: time.Now()})
	q.Enqueue(mergeRequest{streamPath: "cam/a", since: time.Now()})

	if calls != 2 {
		t.Fatalf("collect calls = %d, want 2 (拒绝后槽位必须释放，才能再次入队)", calls)
	}
	if _, ok := q.inflight.Load("cam/a"); ok {
		t.Fatal("inflight slot leaked when queue not registered")
	}
}

// TestMergeQueueRejectedByStoppedQueueReleasesSlot 钉住 AddTask 被同步拒绝
// （父 Work 已停止）时的槽位回收：用已取消的 Context 模拟已停止队列，
// AddTask 会在登记子任务前就 Reject，任务永不执行，只有 AddTaskRejected 兜底
// 才能释放槽位。不依赖事件循环、不 dispose 真实 Work（避免已知 gotask -race 缺陷）。
func TestMergeQueueRejectedByStoppedQueueReleasesSlot(t *testing.T) {
	q := &SegmentMergeQueue{plugin: &MP4Plugin{}}
	q.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(errors.New("queue stopped"))
	q.Work.Context = ctx
	calls := 0
	q.collect = func(_ *gorm.DB, _ string, _ time.Time, _ time.Time, _ int) ([]m7s.RecordStream, error) {
		calls++
		return mergeableTestSegments(), nil
	}

	q.Enqueue(mergeRequest{streamPath: "cam/a", since: time.Now()})
	if _, ok := q.inflight.Load("cam/a"); ok {
		t.Fatal("inflight slot leaked when AddTask was rejected")
	}

	// 槽位已释放，同一 streamPath 必须还能再次走到 collect / 入队点。
	q.Enqueue(mergeRequest{streamPath: "cam/a", since: time.Now()})
	if calls != 2 {
		t.Fatalf("collect calls = %d, want 2 (被拒后槽位必须释放)", calls)
	}
}

// TestMergeQueueGoReleasesSlotOnExit 任务退出（Go 返回）必须释放去重槽位，
// 否则该流永远无法再次入队。这里直接调用 Go，验证的是 defer 释放本身，
// 与 Task 5 将来在 Go 里插入的合并逻辑无关。
func TestMergeQueueGoReleasesSlotOnExit(t *testing.T) {
	h := newMergeQueueHarness()
	h.collectReturns(mergeableTestSegments())
	now := time.Now()

	h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: now})
	if len(h.enqueued) != 1 {
		t.Fatalf("enqueued = %d tasks, want 1", len(h.enqueued))
	}
	first := h.enqueued[0]

	if err := first.Go(); err != nil {
		t.Fatalf("Go() = %v, want nil", err)
	}

	h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: now})
	if len(h.enqueued) != 2 {
		t.Fatalf("enqueued = %d tasks after Go exit, want 2 (槽位未释放)", len(h.enqueued))
	}
}

// TestMergeQueueRealWorkReleasesSlotOnDispose 用真实启动的 Work 走完整生命周期：
// AddTask 接纳 → Go 执行 → 子任务 dispose（add 注册的 OnDispose 也会释放）。
// 子任务 dispose 信号用 OnDescendantsDispose 通道等待（带超时），不 sleep、不轮询。
//
// 不停止 Work：会命中 gotask v1.0.5 Job dispose 路径的上游 -race 缺陷
// （CLAUDE.md / 既有恢复测试已记录），测试进程退出回收即可。
func TestMergeQueueRealWorkReleasesSlotOnDispose(t *testing.T) {
	var root task.RootManager[uint32, *task.Work]
	root.Init()

	q := &SegmentMergeQueue{plugin: &MP4Plugin{}}
	q.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := root.AddTask(q).WaitStarted(); err != nil {
		t.Fatalf("start merge queue: %v", err)
	}
	disposed := make(chan struct{}, 1)
	q.Work.OnDescendantsDispose(func(task.ITask) { disposed <- struct{}{} })
	// calls 是原子量：collect 会被 Enqueue（测试 goroutine）与执行前复核（任务
	// 自己的 goroutine）各调用一次。
	var calls atomic.Int32
	q.collect = func(_ *gorm.DB, _ string, _ time.Time, _ time.Time, _ int) ([]m7s.RecordStream, error) {
		calls.Add(1)
		return mergeableTestSegments(), nil
	}

	q.Enqueue(mergeRequest{streamPath: "cam/a", since: time.Now()})
	// Enqueue 至少采集一次（真实队列会在此同步 collect）。任务随后在自己的
	// goroutine 里还会由 confirmSegments 再采集一次，因此这里只能断言 >= 1：
	// 断言 == 1 会随调度时序假红（-count=3 下必现）。
	if got := calls.Load(); got < 1 {
		t.Fatalf("collect calls = %d, want >= 1 (队列已启动，任务必须被接纳)", got)
	}
	select {
	case <-disposed:
	case <-time.After(5 * time.Second):
		t.Fatal("merge task did not dispose within 5s")
	}
	if _, ok := q.inflight.Load("cam/a"); ok {
		t.Fatal("inflight slot not released after dispose")
	}
	// Go 的 defer 与 OnDispose 都会释放；重复释放必须幂等且不 panic。
	// 用一个已不持有槽位的任务指针模拟迟到监听器，不得影响当前状态。
	q.release(nil)
	q.release(&SegmentMergeTask{queue: q, streamPath: "cam/a"})
}

// TestMergeQueueStaleReleaseKeepsNewOwner 钉住「陈旧释放不得删掉新任务的槽位」：
// 任务 A 释放后同路径任务 B 拿到槽位，A 迟到的 OnDispose 再释放时必须无效。
//
// 这正是一次调度级窗口下的真实顺序：A 的 Go defer 释放 → 新意图 Enqueue 得到 B
// → A 的 OnDispose 迟到。若 release 从 CompareAndDelete 退回无条件 Delete，
// 本用例在第 3 步断言处必 FAIL，随后第三次 Enqueue 会拿到槽位导致并发合并。
func TestMergeQueueStaleReleaseKeepsNewOwner(t *testing.T) {
	q := &SegmentMergeQueue{plugin: &MP4Plugin{}}
	q.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	a := &SegmentMergeTask{queue: q, streamPath: "cam/a"}
	b := &SegmentMergeTask{queue: q, streamPath: "cam/a"}

	// 1. A 占槽。2. A 的 Go defer 释放。
	q.inflight.Store("cam/a", a)
	q.release(a)
	if _, ok := q.inflight.Load("cam/a"); ok {
		t.Fatal("release(a) did not free A's slot")
	}

	// 3. 新任务 B 占同一路径。4. A 的 OnDispose 迟到。
	if _, loaded := q.inflight.LoadOrStore("cam/a", b); loaded {
		t.Fatal("B could not acquire the slot")
	}
	q.release(a)
	owner, ok := q.inflight.Load("cam/a")
	if !ok {
		t.Fatal("stale release deleted B's slot")
	}
	if owner != b {
		t.Fatalf("slot owner = %v, want B", owner)
	}

	// 反向断言：B 自己释放时必须真正删掉槽位。
	q.release(b)
	if _, ok := q.inflight.Load("cam/a"); ok {
		t.Fatal("release(b) did not delete B's slot")
	}
}
