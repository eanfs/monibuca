package plugin_mp4

import (
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	task "github.com/eanfs/gotask"
	"gorm.io/gorm"
	"m7s.live/v5"
)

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
}

func newMergeQueueHarness() *mergeQueueHarness {
	h := &mergeQueueHarness{}
	q := &SegmentMergeQueue{plugin: &MP4Plugin{}}
	q.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	q.addTask = func(t *SegmentMergeTask) {
		h.enqueued = append(h.enqueued, t)
	}
	h.queue = q
	return h
}

// collectReturns 让注入的 collect 记录调用次数与入参，并返回固定结果。
func (h *mergeQueueHarness) collectReturns(segs []m7s.RecordStream) {
	h.queue.collect = func(_ *gorm.DB, streamPath string, since time.Time) ([]m7s.RecordStream, error) {
		h.collectCalls++
		h.lastStream = streamPath
		h.lastSince = since
		return segs, nil
	}
}

// mergeableTestSegments 造一组 shouldMerge 为真、路径互不相同的段。
func mergeableTestSegments() []m7s.RecordStream {
	return []m7s.RecordStream{
		{FilePath: "cam/a-001.mp4", StorageType: "s3", Type: "mp4"},
		{FilePath: "cam/a-002.mp4", StorageType: "s3", Type: "mp4"},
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
	h.queue.collect = func(_ *gorm.DB, _ string, _ time.Time) ([]m7s.RecordStream, error) {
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

// TestMergeQueueRunReleasesSlotOnExit 任务退出（Run 返回）必须释放去重槽位，
// 否则该流永远无法再次入队。这里直接调用 Run，验证的是 defer 释放本身，
// 与 Task 5 将来在 Run 里插入的合并逻辑无关。
func TestMergeQueueRunReleasesSlotOnExit(t *testing.T) {
	h := newMergeQueueHarness()
	h.collectReturns(mergeableTestSegments())
	now := time.Now()

	h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: now})
	if len(h.enqueued) != 1 {
		t.Fatalf("enqueued = %d tasks, want 1", len(h.enqueued))
	}
	first := h.enqueued[0]

	if err := first.Run(); !errors.Is(err, task.ErrTaskComplete) {
		t.Fatalf("Run() = %v, want ErrTaskComplete", err)
	}

	h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: now})
	if len(h.enqueued) != 2 {
		t.Fatalf("enqueued = %d tasks after Run exit, want 2 (槽位未释放)", len(h.enqueued))
	}
}
