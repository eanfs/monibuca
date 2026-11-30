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

// TestPendingUploadBlockedIgnoresStaleAndExhaustedRows 钉住待上传守卫的过滤：
// upload_tasks 行成功后不删除、补传耗尽后也永久保留（status=3）。只按
// stream_path+status 统计会让该流历史上任何一条陈旧/耗尽行永久停掉它的合并。
//
// 去掉 created_at 窗口 → 陈旧行（stale）用例变红；去掉 retry_count<max_retries
// → 耗尽行用例变红。
func TestPendingUploadBlockedIgnoresStaleAndExhaustedRows(t *testing.T) {
	db := newSegmentMergeTestDB(t)
	p := newPendingMergeTestPlugin()
	p.DB = db
	since := time.Now().Add(-10 * time.Minute)

	insert := func(localPath string, status m7s.UploadStatus, retry, max int, createdAt time.Time) {
		if err := db.Create(&m7s.UploadTask{
			LocalPath: localPath, ObjectKey: localPath, StorageType: "s3",
			StreamPath: "cam/a", Status: status, RetryCount: retry, MaxRetries: max,
			CreatedAt: createdAt,
		}).Error; err != nil {
			t.Fatalf("insert upload task %s: %v", localPath, err)
		}
	}
	// 本次窗口之外的陈旧失败行（状态仍为失败、还会被补传调度重试，但与本次无关）。
	insert("old.mp4", m7s.UploadStatusFailed, 1, 10, since.Add(-time.Hour))
	// 窗口内但补传已耗尽的失败行：不会再被处理，等它只会拖到续期上限。
	insert("exhausted.mp4", m7s.UploadStatusFailed, 10, 10, since.Add(time.Minute))
	if p.pendingUploadBlocked("cam/a", since) {
		t.Fatal("stale/exhausted upload tasks must not block the merge")
	}

	// 窗口内仍会自动重试的任务 → 必须继续等待。
	insert("pending.mp4", m7s.UploadStatusFailed, 2, 10, since.Add(2*time.Minute))
	if !p.pendingUploadBlocked("cam/a", since) {
		t.Fatal("a retryable upload task inside the window must block the merge")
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
	reject := func(mergeRequest) bool { attempts++; return false }
	p.tickPendingMerges(now, collect, reject)
	if attempts != 1 {
		t.Fatalf("enqueue attempts = %d, want 1", attempts)
	}
	if n := len(p.pendingMerges.snapshot()); n != 1 {
		t.Fatalf("pending entries = %d, want 1 (rejection must keep the entry)", n)
	}

	// 队列恢复接纳后同一轮重试必须删除条目。
	accept := func(mergeRequest) bool { attempts++; return true }
	p.tickPendingMerges(now, collect, accept)
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("pending entries = %d, want 0 after acceptance", n)
	}
}
