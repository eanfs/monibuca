package plugin_mp4

import (
	"testing"
	"time"

	"gorm.io/gorm"
	"m7s.live/v5"
)

// TestCollectMergeSegmentsExcludesSegmentEndedBeforeSince 钉住跨会话守卫：
// 窗口下界是本次录制启动前捕获的 since，上一场会话的段必然在 since 之前结束，
// 即使 created_at 落在 2s 回看容差内也不得收进本场窗口。
//
// 场景：A 场只录了 1.5s 就结束，B 场紧接着开始。A 的段 created_at 距 B 的 since
// 不足 2s，只按 created_at 窗口会被收进来；配合 expected=max(segments,2) 的严格
// 相等判据，A+B 恰好 2 段 → 以 A 为首段合并并删除 B 的行与对象（B 的录像从列表
// 消失）。删掉 `end_time > since` 守卫 → 本用例变红。
func TestCollectMergeSegmentsExcludesSegmentEndedBeforeSince(t *testing.T) {
	db := newSegmentMergeTestDB(t)
	since := time.Now()
	insert := func(fp string, start, end, createdAt time.Time) {
		if err := db.Create(&m7s.RecordStream{
			StreamPath: "cam/a", FilePath: fp, StorageType: "s3", Type: "mp4",
			StartTime: start, EndTime: end, CreatedAt: createdAt,
		}).Error; err != nil {
			t.Fatalf("insert %s: %v", fp, err)
		}
	}
	// 上一场会话的段：created_at 在回看容差内，但在 since 之前结束。
	insert("a/previous.mp4", since.Add(-2500*time.Millisecond), since.Add(-1500*time.Millisecond), since.Add(-time.Second))
	// 本场首段：since 之前开片（normal），在 since 之后结束。
	insert("a/first.mp4", since.Add(-200*time.Millisecond), since.Add(time.Minute), since.Add(-200*time.Millisecond))
	// 本场后续段。
	insert("a/second.mp4", since.Add(2*time.Minute), since.Add(3*time.Minute), since.Add(2*time.Minute))

	segs, err := collectMergeSegments(db, "cam/a", since, time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 2 {
		t.Fatalf("segs = %v, want only this session's two segments", segs)
	}
	if segs[0].FilePath != "a/first.mp4" || segs[1].FilePath != "a/second.mp4" {
		t.Fatalf("order = %v, want [a/first.mp4 a/second.mp4]", segs)
	}
}

// TestCountUnsettledMergeSegmentsOnlyCountsOpenRows 钉住收尾判据的数据面：
// progressive MP4 的行在开片时插入（end_time 为空），定稿后才写入 end_time。
// 只有窗口内「本流、mp4、end_time 为空」的行才算未定稿——它们对应仍在
// trailer 重写/上传中的最后一段，此时合并会漏掉它。
//
// 零时长已定稿行（end_time == start_time）不算未定稿：它已收尾但不可合并，
// 若计入会永久阻塞本场；窗口外（created_at > until）、其它流、其它类型的行
// 也与本场无关。把 end_time IS NULL 改成「有行即算」或去掉窗口 → 用例变红。
func TestCountUnsettledMergeSegmentsOnlyCountsOpenRows(t *testing.T) {
	db := newSegmentMergeTestDB(t)
	since := time.Now()
	until := since.Add(10 * time.Minute)
	insert := func(sp, fp, typ string, start, end, createdAt time.Time) {
		if err := db.Create(&m7s.RecordStream{
			StreamPath: sp, FilePath: fp, StorageType: "s3", Type: typ,
			StartTime: start, EndTime: end, CreatedAt: createdAt,
		}).Error; err != nil {
			t.Fatalf("insert %s: %v", fp, err)
		}
	}
	// 已定稿段：不计。
	insert("cam/a", "a/first.mp4", "mp4", since, since.Add(time.Minute), since.Add(time.Second))
	// 零时长但已定稿（end_time == start_time）：已收尾、只是不可合并，不计。
	insert("cam/a", "a/empty.mp4", "mp4", since.Add(time.Minute), since.Add(time.Minute), since.Add(2*time.Minute))
	// 正在进行中的最后一段：计。
	insert("cam/a", "a/last.mp4", "mp4", since.Add(2*time.Minute), time.Time{}, since.Add(3*time.Minute))
	// 窗口外的新会话段：不计。
	insert("cam/a", "a/new.mp4", "mp4", until.Add(time.Minute), time.Time{}, until.Add(time.Minute))
	// 其它流、其它类型的未定稿行：不计。
	insert("cam/b", "b/last.mp4", "mp4", since, time.Time{}, since.Add(time.Second))
	insert("cam/a", "a/fmp4.mp4", "fmp4", since, time.Time{}, since.Add(time.Second))

	n, err := countUnsettledMergeSegments(db, "cam/a", since, until)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("unsettled = %d, want 1 (only a/last.mp4)", n)
	}
}

// TestPendingUploadBlockedMatchesOnlyThisWindowsSegments 钉住待上传守卫的过滤：
// upload_tasks 行成功后不删除、补传耗尽后也永久保留（status=3）、同流下一场
// 的失败行与本次无关。守卫必须只认「本次收集到的段」且仍在自动重试的任务。
//
// 只按 stream_path+status 统计（或只加 created_at 下界）→ 同流旧会话/新会话的
// 失败行会把本场合并永久推迟；去掉 retry_count<max_retries → 耗尽行用例变红。
func TestPendingUploadBlockedMatchesOnlyThisWindowsSegments(t *testing.T) {
	db := newSegmentMergeTestDB(t)
	p := newPendingMergeTestPlugin()
	p.DB = db
	since := time.Now().Add(-10 * time.Minute)

	insert := func(objectKey string, status m7s.UploadStatus, retry, max int, createdAt time.Time) {
		if err := db.Create(&m7s.UploadTask{
			LocalPath: "/pending/" + objectKey, ObjectKey: objectKey, StorageType: "s3",
			StreamPath: "cam/a", Status: status, RetryCount: retry, MaxRetries: max,
			CreatedAt: createdAt,
		}).Error; err != nil {
			t.Fatalf("insert upload task %s: %v", objectKey, err)
		}
	}
	segs := func(paths ...string) []m7s.RecordStream {
		out := make([]m7s.RecordStream, len(paths))
		for i, path := range paths {
			out[i] = m7s.RecordStream{FilePath: path}
		}
		return out
	}
	windowSegs := segs("a/first.mp4", "a/second.mp4")

	// 同一流的旧会话段（本次窗口外）：即使仍在重试，也不得阻塞本场。
	insert("a/old.mp4", m7s.UploadStatusFailed, 1, 10, since.Add(-time.Hour))
	// 本次段但补传已耗尽：不会再被处理，等它只会拖到续期上限。
	insert("a/second.mp4", m7s.UploadStatusFailed, 10, 10, since.Add(time.Minute))
	// 本次段但已成功：成功后行不删除，不得阻塞。
	insert("a/first.mp4", m7s.UploadStatusSuccess, 0, 10, since.Add(time.Minute))
	if p.pendingUploadBlocked("cam/a", windowSegs) {
		t.Fatal("stale/exhausted/successful upload tasks must not block the merge")
	}

	// 本次段、仍在自动重试 → 必须继续等待补传。
	insert("a/first.mp4", m7s.UploadStatusFailed, 2, 10, since.Add(2*time.Minute))
	if !p.pendingUploadBlocked("cam/a", windowSegs) {
		t.Fatal("a retryable upload task for this window's segment must block the merge")
	}
	// 空段集合不做无意义查询（tick 只在 count>=2 时调用；这里防回归）。
	if p.pendingUploadBlocked("cam/a", nil) {
		t.Fatal("empty segment set must not report a blocked upload")
	}
}

// TestTickKeepsPendingEntryWhenQueueDoesNotAccept 钉住入队接纳语义：
// Enqueue 因同流合并竞态 / 内部 collect 瞬时失败而拒绝时，待合并条目必须保留，
// 否则这一场合并永久丢失（tick 自己的 collect 成功并不代表 Enqueue 也会成功）。
//
// 删掉 enqueuePendingMerge 里的 `if !enqueue(...) { return }` → 本用例变红。
func TestTickKeepsPendingEntryWhenQueueDoesNotAccept(t *testing.T) {
	p := newPendingMergeTestPlugin()
	now := time.Now()
	since := now.Add(-time.Minute)
	p.pendingMerges.put(pendingMerge{
		streamPath: "cam/a", since: since, until: now,
		expected: 2, deadline: now.Add(10 * time.Minute),
	})
	collect := func(*gorm.DB, string, time.Time, time.Time, int) ([]m7s.RecordStream, error) {
		segs := emptySegments(2)
		segs[0].FilePath, segs[1].FilePath = "cam/a-1.mp4", "cam/a-2.mp4"
		segs[0].StorageType, segs[1].StorageType = "s3", "s3"
		segs[0].Type, segs[1].Type = "mp4", "mp4"
		segs[0].AudioCodec, segs[1].AudioCodec = "aac", "aac"
		segs[0].VideoCodec, segs[1].VideoCodec = "h264", "h264"
		segs[0].StartTime, segs[0].EndTime = since, now
		segs[1].StartTime, segs[1].EndTime = now.Add(time.Second), now.Add(2*time.Second)
		return segs, nil
	}
	attempts := 0
	reject := func(mergeRequest) (bool, bool) { attempts++; return false, true }
	p.tickPendingMerges(now, collect, reject)
	if attempts != 1 {
		t.Fatalf("enqueue attempts = %d, want 1", attempts)
	}
	if n := len(p.pendingMerges.snapshot()); n != 1 {
		t.Fatalf("pending entries = %d, want 1 (retryable rejection must keep the entry)", n)
	}

	// 队列恢复接纳后同一轮重试必须删除条目。
	accept := func(mergeRequest) (bool, bool) { attempts++; return true, true }
	p.tickPendingMerges(now, collect, accept)
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("pending entries = %d, want 0 after acceptance", n)
	}
}

// TestTickDropsPendingEntryWhenQueuePermanentlyRejects 钉住确定性拒绝的处理：
// 编码/存储类型/目录不一致、编码字段全空时，Enqueue 每轮都会拒绝，同样的输入
// 下一轮必然再次失败。条目必须立即删除并留 Warn，否则每 5s 空转两次 DB 查询
// 直到进程退出，并占满单流 8 条上限。
//
// 把 retryable 分支改回「一律保留」→ 本用例变红（条目残留）。
func TestTickDropsPendingEntryWhenQueuePermanentlyRejects(t *testing.T) {
	p := newPendingMergeTestPlugin()
	now := time.Now()
	since := now.Add(-time.Minute)
	p.pendingMerges.put(pendingMerge{
		streamPath: "cam/a", since: since, until: now,
		expected: 2, deadline: now.Add(10 * time.Minute),
	})
	collect := func(*gorm.DB, string, time.Time, time.Time, int) ([]m7s.RecordStream, error) {
		segs := emptySegments(2)
		segs[0].FilePath, segs[1].FilePath = "cam/a-1.mp4", "cam/a-2.mp4"
		segs[0].StorageType, segs[1].StorageType = "s3", "s3"
		segs[0].Type, segs[1].Type = "mp4", "mp4"
		segs[0].AudioCodec, segs[1].AudioCodec = "aac", "aac"
		segs[0].VideoCodec, segs[1].VideoCodec = "h264", "h264"
		segs[0].StartTime, segs[0].EndTime = since, now
		segs[1].StartTime, segs[1].EndTime = now.Add(time.Second), now.Add(2*time.Second)
		return segs, nil
	}
	attempts := 0
	permanent := func(mergeRequest) (bool, bool) { attempts++; return false, false }
	p.tickPendingMerges(now, collect, permanent)
	if attempts != 1 {
		t.Fatalf("enqueue attempts = %d, want 1", attempts)
	}
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("pending entries = %d, want 0 (permanent rejection must drop the entry)", n)
	}
}

// TestTickDropsPendingEntryWhenRetryableRejectionOutlastsDeadline 钉住到期兜底：
// 暂时性拒绝一直不恢复（如 inflight 长期被占用）时，条目到达 deadline 后必须
// 放弃，不能永驻。数据保留多段，宁可不合。
//
// 去掉 expired 分支 → 本用例变红（条目残留）。
func TestTickDropsPendingEntryWhenRetryableRejectionOutlastsDeadline(t *testing.T) {
	p := newPendingMergeTestPlugin()
	now := time.Now()
	since := now.Add(-time.Minute)
	p.pendingMerges.put(pendingMerge{
		streamPath: "cam/a", since: since, until: now,
		expected: 2, deadline: now.Add(-time.Second),
	})
	collect := func(*gorm.DB, string, time.Time, time.Time, int) ([]m7s.RecordStream, error) {
		segs := emptySegments(2)
		segs[0].FilePath, segs[1].FilePath = "cam/a-1.mp4", "cam/a-2.mp4"
		segs[0].StorageType, segs[1].StorageType = "s3", "s3"
		segs[0].Type, segs[1].Type = "mp4", "mp4"
		segs[0].AudioCodec, segs[1].AudioCodec = "aac", "aac"
		segs[0].VideoCodec, segs[1].VideoCodec = "h264", "h264"
		segs[0].StartTime, segs[0].EndTime = since, now
		segs[1].StartTime, segs[1].EndTime = now.Add(time.Second), now.Add(2*time.Second)
		return segs, nil
	}
	reject := func(mergeRequest) (bool, bool) { return false, true }
	p.tickPendingMerges(now, collect, reject)
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("pending entries = %d, want 0 after deadline with retryable rejection", n)
	}
}
