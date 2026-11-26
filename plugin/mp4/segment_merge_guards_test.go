package plugin_mp4

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
	"m7s.live/v5"
	"m7s.live/v5/pkg/config"
	"m7s.live/v5/pkg/storage"
)

// 本文件是三轴评审 A/B/D 修复的回归钉：段归属守卫（high 级、条数严格相等、
// 编码参数、目录）、标记身份、任务侧重登记、旧意图无条件 take、磁盘空间分支。

// TestMergePureVideoEndToEnd 钉住验收补丁：纯视频段（无 audio stream）经过
// ffprobe 参数比对仍能完成合并——audio 两侧都缺失属于一致，不是跳过理由。
func TestMergePureVideoEndToEnd(t *testing.T) {
	task, db, _, segs, _, _ := newLocalSidecarMerge(t)
	for i := range segs {
		segs[i].AudioCodec = ""
		if err := db.Model(&m7s.RecordStream{}).Where("id = ?", segs[i].ID).
			Update("audio_codec", "").Error; err != nil {
			t.Fatalf("clear audio codec: %v", err)
		}
	}
	task.queue.probeStreams = func(context.Context, string, string) ([]mergeStreamInfo, error) {
		return []mergeStreamInfo{{CodecType: "video", CodecName: "h264", Width: 1280, Height: 720}}, nil
	}

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("pure-video merge must succeed, got %v", err)
	}
	visible := visibleMergeRecords(t, db, "cam/local")
	if len(visible) != 1 || visible[0].Duration != 8000 {
		t.Fatalf("visible records = %+v, want one row with duration 8000ms", visible)
	}
}

// TestMergeQueueAcceptsPureVideo 钉住验收补丁：现场大量摄像头没有音轨，
// AudioCodec 为空但各段 VideoCodec 一致时必须允许合并（否则功能等于失效）。
func TestMergeQueueAcceptsPureVideo(t *testing.T) {
	since := time.Now()
	pureVideo := []m7s.RecordStream{
		{FilePath: "cam/v-001.mp4", StorageType: "s3", Type: "mp4", VideoCodec: "h264"},
		{FilePath: "cam/v-002.mp4", StorageType: "s3", Type: "mp4", VideoCodec: "h264"},
	}
	h := newMergeQueueHarness()
	h.collectReturns(pureVideo)
	h.queue.Enqueue(mergeRequest{streamPath: "cam/v", since: since, expected: 2})
	if len(h.enqueued) != 1 {
		t.Fatalf("enqueued = %d, want 1 for consistent pure-video segments", len(h.enqueued))
	}
}

// TestMergeRejectsUnverifiableCodecFields 钉住验收补丁的第三条：所有段两侧编码
// 都为空时不可验证，必须跳过并给出明确原因（不是笼统的「不满足合并前提」）。
func TestMergeRejectsUnverifiableCodecFields(t *testing.T) {
	backend := &fakeMergeBackend{}
	task, _, runner := newObjectMergeTask(t, backend, nil, false)
	base := time.Now()
	segs := []m7s.RecordStream{
		{FilePath: "cam/a.mp4", StorageType: "fake", Type: "mp4", StartTime: base, EndTime: base.Add(4 * time.Second)},
		{FilePath: "cam/b.mp4", StorageType: "fake", Type: "mp4", StartTime: base.Add(time.Minute), EndTime: base.Add(time.Minute + 4*time.Second)},
	}

	err := task.mergeAndReplace(context.Background(), segs)
	if err == nil || !strings.Contains(err.Error(), "编码字段均为空") {
		t.Fatalf("mergeAndReplace err = %v, want the unverifiable-codec error", err)
	}
	if len(runner.inputs) != 0 {
		t.Fatalf("ffmpeg must not run: %v", runner.inputs)
	}
}

// TestTickPendingMergeForwardsBaseDirToEnqueue 钉住 Important-1：tick 构造
// mergeRequest 时必须把条目里的 baseDir 透传给 Enqueue。漏传会让 Enqueue 与
// 执行前的目录守卫拿到空字符串（守卫恒真），foreign baseDir 的段会被合并并删除。
//
// 这里走 tickPendingMerges + **真实 Enqueue**（两侧 collect 都注入），删掉
// `baseDir: e.baseDir` 时 foreign 子用例会变成入队一条而变红。
func TestTickPendingMergeForwardsBaseDirToEnqueue(t *testing.T) {
	now := time.Now()
	camSegs := mergeableTestSegments() // cam/a-*.mp4
	otherSegs := []m7s.RecordStream{
		{FilePath: "other/a-001.mp4", StorageType: "s3", Type: "mp4", AudioCodec: "aac", VideoCodec: "h264"},
		{FilePath: "other/a-002.mp4", StorageType: "s3", Type: "mp4", AudioCodec: "aac", VideoCodec: "h264"},
	}
	cases := []struct {
		name string
		segs []m7s.RecordStream
		want int
	}{
		{"foreign base dir rejected", otherSegs, 0},
		{"matching base dir accepted", camSegs, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newPendingMergeTestPlugin()
			h := newMergeQueueHarness()
			h.collectReturns(tc.segs)
			p.pendingMerges.put(pendingMerge{
				streamPath: "cam/a",
				since:      now.Add(-time.Hour),
				until:      now,
				expected:   2,
				baseDir:    "cam",
				deadline:   now.Add(time.Minute),
			})

			p.tickPendingMerges(now,
				func(*gorm.DB, string, time.Time, time.Time, int) ([]m7s.RecordStream, error) {
					return tc.segs, nil
				},
				h.queue.Enqueue,
			)

			if h.collectCalls != 1 {
				t.Fatalf("real Enqueue collect calls = %d, want 1 (tick must forward the request)", h.collectCalls)
			}
			if len(h.enqueued) != tc.want {
				t.Fatalf("enqueued = %d, want %d (baseDir from the pending entry must reach Enqueue)", len(h.enqueued), tc.want)
			}
			if tc.want == 1 && h.enqueued[0].baseDir != "cam" {
				t.Fatalf("enqueued task baseDir = %q, want cam", h.enqueued[0].baseDir)
			}
		})
	}
}

// TestMergeCorruptMarkerSkipsWithoutStorageAlarm 钉住 Minor-1：标记文件存在但
// JSON 解析失败不是存储层故障（文件已成功读到）——只记 Error 并跳过，不包
// stage=download（否则会发存储告警），也绝不改动任何段/DB。
func TestMergeCorruptMarkerSkipsWithoutStorageAlarm(t *testing.T) {
	task, db, _, segs, seg1, seg2 := newLocalSidecarMerge(t)
	capture := &logCapture{}
	task.Logger = slog.New(capture)
	if err := os.WriteFile(seg1+mergeMarkerSuffix, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("corrupt marker must skip the merge, not fail it: %v", err)
	}
	if _, ok := capture.find(slog.LevelError, "corrupt"); !ok {
		t.Fatal("corrupt marker must be reported at Error level")
	}
	if got, err := os.ReadFile(seg1); err != nil || string(got) != "ab" {
		t.Fatalf("first segment modified: content=%q err=%v", got, err)
	}
	if _, err := os.Stat(seg2); err != nil {
		t.Fatalf("second segment must survive a corrupt marker: %v", err)
	}
	if visible := visibleMergeRecords(t, db, "cam/local"); len(visible) != 2 {
		t.Fatalf("visible records = %d, want both segments untouched", len(visible))
	}
}

// TestMergeQueueWarnsWhenCodecFieldsUnverifiable 钉住 Minor-3：所有段两侧编码都
// 为空时是「确定性永不合并」，默认日志级别必须能看到（Warn），不能只记 Debug。
func TestMergeQueueWarnsWhenCodecFieldsUnverifiable(t *testing.T) {
	h := newMergeQueueHarness()
	capture := &logCapture{}
	h.queue.Logger = slog.New(capture)
	h.collectReturns([]m7s.RecordStream{
		{FilePath: "cam/a-001.mp4", StorageType: "s3", Type: "mp4"},
		{FilePath: "cam/a-002.mp4", StorageType: "s3", Type: "mp4"},
	})

	h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: time.Now(), expected: 2})

	if len(h.enqueued) != 0 {
		t.Fatalf("enqueued = %d, want 0 when codec fields are unverifiable", len(h.enqueued))
	}
	if _, ok := capture.find(slog.LevelWarn, "all empty"); !ok {
		t.Fatal("unverifiable codec fields must be reported at Warn level")
	}
}

// TestMergeQueueRequiresExactExpected 钉住 A2：条数判据是严格相等，多一段（分片
// 链/外来会话）与少一段（最后一段未定稿）都必须跳过，且不占用去重槽位。
//
// 把 `!=` 改回 `>` → 「fewer」子用例变红。
func TestMergeQueueRequiresExactExpected(t *testing.T) {
	since := time.Now()
	twoSegs := mergeableTestSegments()

	t.Run("equal enqueues", func(t *testing.T) {
		h := newMergeQueueHarness()
		h.collectReturns(twoSegs)
		h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: since, expected: 2})
		if len(h.enqueued) != 1 {
			t.Fatalf("enqueued = %d, want 1", len(h.enqueued))
		}
	})

	t.Run("fewer than expected", func(t *testing.T) {
		h := newMergeQueueHarness()
		h.collectReturns(twoSegs[:1])
		h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: since, expected: 2})
		if len(h.enqueued) != 0 {
			t.Fatalf("enqueued = %d, want 0 when fewer segments than expected", len(h.enqueued))
		}
		if _, ok := h.queue.inflight.Load("cam/a"); ok {
			t.Fatal("inflight slot leaked by the strict-equality guard")
		}
	})

	t.Run("two of three expected", func(t *testing.T) {
		// 两段本身满足 shouldMerge；只有「严格相等」能拒绝它们。把判据改回
		// `>` 时这个子用例会入队而变红。
		h := newMergeQueueHarness()
		h.collectReturns(twoSegs)
		h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: since, expected: 3})
		if len(h.enqueued) != 0 {
			t.Fatalf("enqueued = %d, want 0 when 2 segments were collected for expected=3", len(h.enqueued))
		}
	})

	t.Run("more than expected", func(t *testing.T) {
		h := newMergeQueueHarness()
		h.collectReturns(append(append([]m7s.RecordStream(nil), twoSegs...), m7s.RecordStream{
			FilePath: "cam/a-003.mp4", StorageType: "s3", Type: "mp4", AudioCodec: "aac", VideoCodec: "h264",
		}))
		h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: since, expected: 2})
		if len(h.enqueued) != 0 {
			t.Fatalf("enqueued = %d, want 0 when more segments than expected", len(h.enqueued))
		}
	})
}

// TestMergeQueueRejectsHighLevelAndForeignDir 钉住 A2.1/A2.4：high 级事件录像与
// 不在本次录制输出目录下的段都不得入队。
func TestMergeQueueRejectsHighLevelAndForeignDir(t *testing.T) {
	since := time.Now()
	high := mergeableTestSegments()
	high[1].RecordLevel = config.EventLevelHigh

	t.Run("high level", func(t *testing.T) {
		h := newMergeQueueHarness()
		h.collectReturns(high)
		h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: since})
		if len(h.enqueued) != 0 {
			t.Fatal("high level event record must not be merged")
		}
	})

	t.Run("foreign base dir", func(t *testing.T) {
		h := newMergeQueueHarness()
		h.collectReturns(mergeableTestSegments()) // cam/a-*.mp4
		h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: since, baseDir: "other"})
		if len(h.enqueued) != 0 {
			t.Fatal("segments outside the recording output dir must not be merged")
		}
	})

	t.Run("matching base dir", func(t *testing.T) {
		h := newMergeQueueHarness()
		h.collectReturns(mergeableTestSegments())
		h.queue.Enqueue(mergeRequest{streamPath: "cam/a", since: since, baseDir: "cam"})
		if len(h.enqueued) != 1 {
			t.Fatalf("enqueued = %d, want 1 with matching baseDir", len(h.enqueued))
		}
	})
}

// TestMergeCodecParamMismatchSkipsWithoutTouchingOriginals 钉住 A3：ffprobe 报告
// 段编码参数不一致时放弃合并——不写标记、不替换首段、不删余段、不改 DB。
//
// 删掉 verifyMergeCodecParams 调用 → 合并会继续执行，首段内容被改写而变红。
func TestMergeCodecParamMismatchSkipsWithoutTouchingOriginals(t *testing.T) {
	task, db, _, segs, seg1, seg2 := newLocalSidecarMerge(t)
	runner := task.queue.runner.(*fakeMergeRunner)
	task.queue.probeStreams = func(_ context.Context, _ string, file string) ([]mergeStreamInfo, error) {
		if strings.Contains(file, "seg2") {
			return []mergeStreamInfo{{CodecType: "video", CodecName: "h264", Width: 640, Height: 480}}, nil
		}
		return []mergeStreamInfo{{CodecType: "video", CodecName: "h264", Width: 1280, Height: 720}}, nil
	}

	err := task.mergeAndReplace(context.Background(), segs)
	if err == nil || !strings.Contains(err.Error(), "编码参数") {
		t.Fatalf("mergeAndReplace err = %v, want codec parameter mismatch", err)
	}
	if len(runner.inputs) != 0 {
		t.Fatalf("ffmpeg must not run on codec mismatch: %v", runner.inputs)
	}
	if got, err := os.ReadFile(seg1); err != nil || string(got) != "ab" {
		t.Fatalf("first segment modified: content=%q err=%v", got, err)
	}
	if _, err := os.Stat(seg2); err != nil {
		t.Fatalf("second segment must survive codec mismatch: %v", err)
	}
	if fileExists(markerPathFor(seg1)) {
		t.Fatal("merge marker must not be written on codec mismatch")
	}
	if visible := visibleMergeRecords(t, db, "cam/local"); len(visible) != 2 {
		t.Fatalf("visible records = %d, want 2 (DB untouched)", len(visible))
	}
}

// TestMergeCodecParamMismatchObjectSkipsUpload 钉住 A3 的对象分支接线：下载副
// 本后、ffmpeg/上传之前比对参数；不一致即放弃，首段对象与 DB 都不动。
func TestMergeCodecParamMismatchObjectSkipsUpload(t *testing.T) {
	backend := &fakeMergeBackend{sizes: map[string]int64{"cam/a.mp4": 1, "cam/b.mp4": 1}}
	task, db, runner := newObjectMergeTask(t, backend, nil, false)
	task.queue.probeStreams = func(_ context.Context, _ string, file string) ([]mergeStreamInfo, error) {
		if strings.HasSuffix(file, "seg-1.mp4") {
			return []mergeStreamInfo{{CodecType: "video", CodecName: "h264", Width: 640, Height: 480}}, nil
		}
		return []mergeStreamInfo{{CodecType: "video", CodecName: "h264", Width: 1280, Height: 720}}, nil
	}
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})

	err := task.mergeAndReplace(context.Background(), segs)
	if err == nil || !strings.Contains(err.Error(), "编码参数") {
		t.Fatalf("mergeAndReplace err = %v, want codec parameter mismatch", err)
	}
	if len(runner.inputs) != 0 {
		t.Fatalf("ffmpeg must not run on codec mismatch: %v", runner.inputs)
	}
	if n := countExactCalls(backend.calls, "create:cam/a.mp4"); n != 0 {
		t.Fatalf("first segment must not be overwritten: %v", backend.calls)
	}
	if n := countExactCalls(backend.calls, "delete:cam/b.mp4"); n != 0 {
		t.Fatalf("segments must not be deleted: %v", backend.calls)
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 2 {
		t.Fatalf("visible records = %d, want 2", len(visible))
	}
}

// TestMergeMarkerFirstSegmentFilePathMismatchIsIgnored 钉住 A4：标记首段的 ID
// 相同但 file_path 不一致时，标记不覆盖当前首段，必须零写操作。
//
// 把 markerCoversFirstSegment 退回只比 ID → 会走收敛路径删除余段而变红。
func TestMergeMarkerFirstSegmentFilePathMismatchIsIgnored(t *testing.T) {
	backend := &fakeMergeBackend{sizes: map[string]int64{"cam/a.mp4": 999, "cam/b.mp4": 1}}
	task, db, runner := newObjectMergeTask(t, backend, nil, false)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})
	markerSegs := markerSegments(segs)
	markerSegs[0].FilePath = "cam/renamed.mp4"
	putMarker(t, backend, "cam/a.mp4", segmentMergeMarker{
		OriginalSize: 1, Segments: markerSegs, ExpectedDuration: 8,
	})

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("mergeAndReplace = %v, want nil (identity mismatch is a skip, not failure)", err)
	}
	if len(runner.inputs) != 0 {
		t.Fatalf("ffmpeg must not run: %v", runner.inputs)
	}
	if n := countExactCalls(backend.calls, "delete:cam/b.mp4"); n != 0 {
		t.Fatalf("marker must not delete segments when identity mismatch: %v", backend.calls)
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 2 {
		t.Fatalf("visible records = %d, want 2", len(visible))
	}
	if _, ok := backend.objects[markerPathFor("cam/a.mp4")]; !ok {
		t.Fatal("marker must be left untouched for manual inspection")
	}
}

// TestMergeConvergenceRequiresFullMarkerIdentity 钉住 A4 的 covered 集合身份：
// 同一 id 但 end_time 已变化的段不得被收敛删除。
//
// 删掉 convergeMerge 里的 FilePath/EndTime 比对 → cam/b.mp4 会被删除而变红。
func TestMergeConvergenceRequiresFullMarkerIdentity(t *testing.T) {
	backend := &fakeMergeBackend{
		sizes:   map[string]int64{"cam/a.mp4": 999, "cam/b.mp4": 1},
		objects: map[string][]byte{"cam/b.mp4": []byte("must survive")},
	}
	task, db, runner := newObjectMergeTask(t, backend, nil, false)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})
	markerSegs := markerSegments(segs)
	markerSegs[1].EndTime = markerSegs[1].EndTime.Add(time.Second)
	putMarker(t, backend, "cam/a.mp4", segmentMergeMarker{
		OriginalSize: 1, Segments: markerSegs, ExpectedDuration: 8,
	})

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("mergeAndReplace: %v", err)
	}
	if len(runner.inputs) != 0 {
		t.Fatalf("ffmpeg must not run during convergence: %v", runner.inputs)
	}
	if n := countExactCalls(backend.calls, "delete:cam/b.mp4"); n != 0 {
		t.Fatalf("identity-changed segment must not be deleted: %v", backend.calls)
	}
	// E6：收敛只需要首段信息，不得为后续段做存储 IO（大小/下载）。
	if n := countExactCalls(backend.calls, "size:cam/b.mp4"); n != 0 {
		t.Fatalf("convergence must not measure later segments: %v", backend.calls)
	}
	if _, ok := backend.objects["cam/b.mp4"]; !ok {
		t.Fatal("identity-changed segment object must survive")
	}
	visible := visibleMergeRecords(t, db, streamPath)
	if len(visible) != 2 {
		t.Fatalf("visible records = %d, want first (updated) and untouched second", len(visible))
	}
	if visible[0].ID != segs[0].ID || visible[0].Duration != 8000 {
		t.Fatalf("first row = id %d duration %d, want id %d duration 8000ms",
			visible[0].ID, visible[0].Duration, segs[0].ID)
	}
}

// TestDiskSpaceShortageLocalLeavesOriginals 钉住 D1 的本地分支：空间不足时在写
// 标记/替换首段之前中止，首段内容、余段、DB 全部不变。
//
// 删掉 checkMergeDiskSpace 调用 → 合并继续执行，首段被改写而变红。
func TestDiskSpaceShortageLocalLeavesOriginals(t *testing.T) {
	task, db, _, segs, seg1, seg2 := newLocalSidecarMerge(t)
	runner := task.queue.runner.(*fakeMergeRunner)
	task.queue.probeStreams = func(context.Context, string, string) ([]mergeStreamInfo, error) {
		return nil, nil // 参数校验通过（无流），只观察磁盘分支
	}
	task.queue.diskFree = func(string) (uint64, error) { return 1, nil }

	err := task.mergeAndReplace(context.Background(), segs)
	if err == nil || !strings.Contains(err.Error(), "磁盘空间不足") {
		t.Fatalf("mergeAndReplace err = %v, want disk space error", err)
	}
	if len(runner.inputs) != 0 {
		t.Fatalf("ffmpeg must not run when disk is full: %v", runner.inputs)
	}
	if got, err := os.ReadFile(seg1); err != nil || string(got) != "ab" {
		t.Fatalf("first segment modified on disk-full: content=%q err=%v", got, err)
	}
	if _, err := os.Stat(seg2); err != nil {
		t.Fatalf("second segment must survive disk-full: %v", err)
	}
	if fileExists(markerPathFor(seg1)) {
		t.Fatal("merge marker must not be written on disk-full")
	}
	if visible := visibleMergeRecords(t, db, "cam/local"); len(visible) != 2 {
		t.Fatalf("visible records = %d, want 2", len(visible))
	}
}

// TestDiskSpaceShortageObjectSkipsDownloads 钉住 D1 的对象存储分支：临时目录空间
// 不足时在任何下载/上传之前中止，原对象与 DB 不变。
//
// 删掉对象分支的 checkMergeDiskSpace → backend 先发生 download 而变红。
func TestDiskSpaceShortageObjectSkipsDownloads(t *testing.T) {
	backend := &fakeMergeBackend{sizes: map[string]int64{"cam/a.mp4": 100, "cam/b.mp4": 100}}
	task, db, runner := newObjectMergeTask(t, backend, nil, false)
	task.queue.probeStreams = func(context.Context, string, string) ([]mergeStreamInfo, error) {
		return nil, nil
	}
	task.queue.diskFree = func(string) (uint64, error) { return 1, nil }
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})

	err := task.mergeAndReplace(context.Background(), segs)
	if err == nil || !strings.Contains(err.Error(), "磁盘空间不足") {
		t.Fatalf("mergeAndReplace err = %v, want disk space error", err)
	}
	if len(runner.inputs) != 0 {
		t.Fatalf("ffmpeg must not run when disk is full: %v", runner.inputs)
	}
	if n := callIndex(backend.calls, "download:"); n >= 0 {
		t.Fatalf("no segment may be downloaded on disk-full: %v", backend.calls)
	}
	if n := callIndex(backend.calls, "create:"); n >= 0 {
		t.Fatalf("no object may be created on disk-full: %v", backend.calls)
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 2 {
		t.Fatalf("visible records = %d, want 2", len(visible))
	}
}

// TestValidatedMergedDurationFallsBackToSegmentSum 钉住 A8：ffprobe 不可用时
// duration 兜底取各段时长之和（8s），而不是含断流空洞的首末时间差（64s）。
//
// 把 `return expected` 改成首末时间差 → 断言 8s 变红。
func TestValidatedMergedDurationFallsBackToSegmentSum(t *testing.T) {
	merged := filepath.Join(t.TempDir(), "merged.mp4")
	if err := os.WriteFile(merged, []byte("merged"), 0o644); err != nil {
		t.Fatal(err)
	}
	task := &SegmentMergeTask{queue: &SegmentMergeQueue{plugin: &MP4Plugin{}}}
	segs := []m7s.RecordStream{}
	base := time.Now()
	for i := 0; i < 2; i++ {
		start := base.Add(time.Duration(i) * time.Minute) // 段间隔 1 分钟 = 断流空洞
		segs = append(segs, m7s.RecordStream{
			FilePath: "cam/a.mp4", StorageType: "s3", Type: "mp4",
			StartTime: start, EndTime: start.Add(4 * time.Second),
		})
	}
	if got, err := task.validatedMergedDuration(context.Background(), mergeSettings{}, merged, segs, 2); err != nil {
		t.Fatalf("validatedMergedDuration: %v", err)
	} else if got != 8*time.Second {
		t.Fatalf("fallback duration = %v, want 8s (sum of segments, not 64s span)", got)
	}
}

// TestApplyMergeResultHonorsCanceledContext 钉住 A7：DB 事务必须带任务 ctx，
// 插件 dispose/合并超时后不得继续提交。取消的 ctx 下事务失败，行与对象都不动。
//
// 去掉 WithContext(ctx) → 事务正常提交并删除余段对象，两个断言变红。
func TestApplyMergeResultHonorsCanceledContext(t *testing.T) {
	backend := &fakeMergeBackend{}
	task, db, _ := newObjectMergeTask(t, backend, nil, false)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := task.applyMergeResult(ctx, mergeSettings{}, segs[0], segs[1:],
		[]storage.Storage{&fakeDownloadBackend{fakeMergeBackend: backend}},
		segs[1].EndTime, 8*time.Second)
	if err == nil {
		t.Fatal("applyMergeResult must fail with a canceled context")
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 2 {
		t.Fatalf("visible records = %d, want 2 (canceled transaction must roll back)", len(visible))
	}
	if n := countExactCalls(backend.calls, "delete:cam/b.mp4"); n != 0 {
		t.Fatalf("segment deletes = %d, want 0 with a canceled context: %v", n, backend.calls)
	}
}

// TestWarnSameStreamDifferentFile 钉住 B4：本次 start 指定了与旧意图不同的首段
// 文件名时记 Warn（旧会话只合并到 cutoff 之前）；文件名相同或任一侧为空
// （自动命名）都不告警。判据必须是文件名，不是输出目录。
func TestWarnSameStreamDifferentFile(t *testing.T) {
	cases := []struct {
		name string
		old  string
		new  string
		want bool
	}{
		{"different file name", "a.mp4", "b.mp4", true},
		{"same file name", "a.mp4", "a.mp4", false},
		{"old auto-named", "", "b.mp4", false},
		{"new auto-named", "a.mp4", "", false},
		{"whitespace normalized", " a.mp4 ", "a.mp4", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &MP4Plugin{}
			capture := &logCapture{}
			p.Logger = slog.New(capture)
			p.warnSameStreamDifferentFile("live/a", tc.old, tc.new)
			if _, ok := capture.find(slog.LevelWarn, "different file name"); ok != tc.want {
				t.Fatalf("warn logged = %v, want %v", ok, tc.want)
			}
		})
	}
}

// TestShouldRegisterMergeQueue 钉住 E5：续录关闭或合并关闭都不注册队列
// （没人会登记待合并条目，注册空队列纯属浪费）。
func TestShouldRegisterMergeQueue(t *testing.T) {
	cases := []struct {
		name   string
		resume bool
		merge  bool
		want   bool
	}{
		{"both enabled", true, true, true},
		{"resume disabled", false, true, false},
		{"merge disabled", true, false, false},
		{"both disabled", false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &MP4Plugin{}
			p.RecordConfig.AutoResume.Enable = tc.resume
			p.RecordConfig.AutoResume.Merge.Enable = tc.merge
			if got := p.shouldRegisterMergeQueue(); got != tc.want {
				t.Fatalf("shouldRegisterMergeQueue() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestDiscoverSidecarsSkipsMergeTempDirs 钉住 B7：恢复扫描跳过 m7s-merge-*
// 临时目录，崩溃残留的 seg-*.mp4/merged.mp4 与 sidecar 不得被登记为录像。
func TestDiscoverSidecarsSkipsMergeTempDirs(t *testing.T) {
	root := t.TempDir()
	tempDir := filepath.Join(root, "m7s-merge-123456")
	if err := os.MkdirAll(tempDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{
		filepath.Join(tempDir, "merged.mp4"),
		filepath.Join(tempDir, "merged.mp4.m7sidx"),
		filepath.Join(root, "cam", "a.mp4.m7sidx"),
	} {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	files, _, _, errs := discoverSidecars([]string{root}, 1000, 100)

	if len(errs) != 0 {
		t.Fatalf("unexpected scan errors: %v", errs)
	}
	if len(files) != 1 || filepath.Base(filepath.Dir(files[0])) != "cam" {
		t.Fatalf("discovered = %v, want only cam/a.mp4.m7sidx (merge temp dir must be skipped)", files)
	}
}

// TestTrackPendingMergeSkipsWhenQueueUnavailable 钉住 B5：合并管线未注册
// （ffmpeg 缺失或队列被拒）时不要登记待合并，否则每场都留一条 10 分钟后才
// 放弃的条目。去掉 mergeQueue==nil 门控 → 条目数变红。
func TestTrackPendingMergeSkipsWhenQueueUnavailable(t *testing.T) {
	p := newPendingMergeTestPlugin()
	p.mergeQueue.Store(nil)
	it := newTestResumeIntent("live/a", time.Now().Add(-time.Hour), 2)

	p.trackPendingMergeUntil(it, time.Time{})

	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("pending entries = %d, want 0 when the merge pipeline is unavailable", n)
	}
}

// TestRegisterResumeIntentAlwaysTakesOldIntent 钉住 B3：旧意图的 take + 待合并
// 登记必须发生在 AutoResume 关闭 / duration<=0 的早退之前。
//
// 把 take 移回早退之后 → 两个子用例都不会产生待合并条目而变红。
func TestRegisterResumeIntentAlwaysTakesOldIntent(t *testing.T) {
	cases := []struct {
		name   string
		enable bool
		dur    time.Duration
	}{
		{"auto resume disabled", false, time.Minute},
		{"zero duration", true, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newPendingMergeTestPlugin()
			p.RecordConfig.AutoResume.Enable = tc.enable
			old := newTestResumeIntent("live/a", time.Now().Add(-time.Hour), 3)
			p.resumeStore.put(old)

			p.registerResumeIntent("live/a", config.Record{FilePath: ".", Duration: tc.dur})

			if n := len(p.resumeStore.snapshot()); n != 0 {
				t.Fatalf("old intent left: %d, want taken unconditionally", n)
			}
			e := assertPendingMerge(t, p)
			if !e.since.Equal(old.since) || e.expected != 3 {
				t.Fatalf("pending entry = %+v, want old intent since=%v expected=3", e, old.since)
			}
		})
	}
}

// TestMergeTaskRequeueIsBoundedForSkippedMerge 钉住 B2/C1 的衔接：任务侧跳过
// 重登记同样受 maxMergeRequeueAttempts 限制，超限后记 Error 并放弃。
func TestMergeTaskRequeueIsBoundedForSkippedMerge(t *testing.T) {
	p := newPendingMergeTestPlugin()
	capture := &logCapture{}
	task := &SegmentMergeTask{
		queue:      &SegmentMergeQueue{plugin: p},
		streamPath: "cam/obj",
		since:      time.Now().Add(-time.Hour),
		until:      time.Now().Add(-time.Minute),
		expected:   2,
		retried:    maxMergeRequeueAttempts,
	}
	task.Logger = slog.New(capture)

	task.requeueMerge(mergeRequeueReasonRecording)
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("pending entries after limit = %d, want 0", n)
	}
	if _, ok := capture.find(slog.LevelError, "giving up"); !ok {
		t.Fatal("no Error-level log when skip requeue limit is exceeded")
	}
}

// TestMergeFailuresRaiseAlarmOnlyForStorageErrors 钉住 C1：只有存储层/DB 错误才发
// AlarmStorageException，且 description 带阶段；ffmpeg 失败不发。
func TestMergeFailuresRaiseAlarmOnlyForStorageErrors(t *testing.T) {
	newAlarmTask := func(t *testing.T, backend *fakeMergeBackend, runnerErr error) (*SegmentMergeTask, *gorm.DB) {
		t.Helper()
		db := newSegmentMergeTestDB(t)
		if err := db.AutoMigrate(&m7s.AlarmInfo{}); err != nil {
			t.Fatalf("migrate alarms: %v", err)
		}
		p := &MP4Plugin{Plugin: m7s.Plugin{DB: db}}
		p.RecordConfig.AutoResume.Merge.TempDir = t.TempDir()
		runner := &fakeMergeRunner{backend: backend, err: runnerErr}
		q := &SegmentMergeQueue{
			plugin: p, runner: runner,
			diskFree: func(string) (uint64, error) { return 1 << 62, nil },
			storageResolver: func(string) (storage.Storage, error) {
				return &fakeDownloadBackend{fakeMergeBackend: backend}, nil
			},
		}
		q.probeStreams = func(context.Context, string, string) ([]mergeStreamInfo, error) {
			return nil, nil
		}
		q.collect = collectMergeSegments
		segs := insertMergeRecords(t, db, "cam/obj", "fake", []string{"cam/a.mp4", "cam/b.mp4"})
		task := &SegmentMergeTask{
			queue: q, streamPath: "cam/obj", expected: 2, segments: segs,
			done: make(chan struct{}),
		}
		task.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
		if err := task.Go(); err != nil {
			t.Fatalf("Go() = %v", err)
		}
		return task, db
	}
	alarms := func(t *testing.T, db *gorm.DB) []m7s.AlarmInfo {
		t.Helper()
		var rows []m7s.AlarmInfo
		if err := db.Where("alarm_type = ?", config.AlarmStorageException).Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		return rows
	}

	t.Run("ffmpeg failure does not alarm", func(t *testing.T) {
		backend := &fakeMergeBackend{sizes: map[string]int64{"cam/a.mp4": 1, "cam/b.mp4": 1}}
		_, db := newAlarmTask(t, backend, errors.New("ffmpeg exploded"))
		if rows := alarms(t, db); len(rows) != 0 {
			t.Fatalf("storage alarms = %d after ffmpeg failure, want 0 (C1: only storage/DB errors alarm)", len(rows))
		}
	})

	t.Run("upload failure alarms with stage", func(t *testing.T) {
		backend := &fakeMergeBackend{
			sizes:        map[string]int64{"cam/a.mp4": 1, "cam/b.mp4": 1},
			closeErrPath: "cam/a.mp4",
			closeErr:     errors.New("upload boom"),
		}
		_, db := newAlarmTask(t, backend, nil)
		rows := alarms(t, db)
		if len(rows) != 1 {
			t.Fatalf("storage alarms = %d after upload failure, want 1", len(rows))
		}
		if !strings.Contains(rows[0].AlarmDesc, "stage=produce") {
			t.Fatalf("alarm description = %q, want stage=produce", rows[0].AlarmDesc)
		}
	})
}
