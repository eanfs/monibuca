package plugin_mp4

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
	"m7s.live/v5"
	"m7s.live/v5/pkg/storage"
)

// fakeMergeBackend 是只记录调用序列的最小 Storage 实现。
// 注意它**不**实现 storage.Downloader：用于验证能力缺失时整体放弃合并。
type fakeMergeBackend struct {
	calls    []string
	closeErr error
	// sizes 可为每段指定大小；未指定时返回 1。
	sizes map[string]int64
}

func (b *fakeMergeBackend) record(call string) { b.calls = append(b.calls, call) }

func (b *fakeMergeBackend) CreateFile(ctx context.Context, path string) (storage.File, error) {
	b.record("create:" + path)
	return &fakeMergeFile{backend: b}, nil
}

func (b *fakeMergeBackend) OpenFile(ctx context.Context, path string) (storage.File, error) {
	b.record("open:" + path)
	return &fakeMergeFile{backend: b}, nil
}

func (b *fakeMergeBackend) Delete(ctx context.Context, path string) error {
	b.record("delete:" + path)
	return nil
}

func (b *fakeMergeBackend) Exists(ctx context.Context, path string) (bool, error) {
	return true, nil
}

func (b *fakeMergeBackend) GetSize(ctx context.Context, path string) (int64, error) {
	b.record("size:" + path)
	if size, ok := b.sizes[path]; ok {
		return size, nil
	}
	return 1, nil
}

func (b *fakeMergeBackend) GetURL(ctx context.Context, path string) (string, error) {
	return "", nil
}

func (b *fakeMergeBackend) List(ctx context.Context, prefix string) ([]storage.FileInfo, error) {
	return nil, nil
}

func (b *fakeMergeBackend) Close() error { return nil }

func (b *fakeMergeBackend) GetKey() string { return "fake" }

// fakeDownloadBackend 在 fakeMergeBackend 基础上实现 storage.Downloader。
type fakeDownloadBackend struct {
	*fakeMergeBackend
}

func (b *fakeDownloadBackend) DownloadTo(ctx context.Context, path, localPath string) error {
	b.record("download:" + path)
	return os.WriteFile(localPath, []byte("segment"), 0o644)
}

var _ storage.Downloader = (*fakeDownloadBackend)(nil)

// fakeMergeFile 只覆盖本任务走到的方法；其余 File 方法由嵌入的 nil 接口占位。
type fakeMergeFile struct {
	storage.File
	backend *fakeMergeBackend
}

func (f *fakeMergeFile) FinalizeFromTemp(srcPath string) error {
	f.backend.record("finalize:" + srcPath)
	return nil
}

func (f *fakeMergeFile) Close() error {
	f.backend.record("close")
	return f.backend.closeErr
}

// fakeMergeRunner 记录 run 调用与 inputs，并写出一个占位产物；
// 真实 ffmpeg 由 local 端到端用例覆盖。
type fakeMergeRunner struct {
	backend *fakeMergeBackend
	err     error
	inputs  [][]string
}

func (r *fakeMergeRunner) run(ctx context.Context, inputs []string, output string) error {
	r.backend.record("run")
	r.inputs = append(r.inputs, append([]string(nil), inputs...))
	if r.err != nil {
		return r.err
	}
	return os.WriteFile(output, []byte("merged"), 0o644)
}

func callIndex(calls []string, prefix string) int {
	for i, call := range calls {
		if strings.HasPrefix(call, prefix) {
			return i
		}
	}
	return -1
}

func countCalls(calls []string, prefix string) int {
	n := 0
	for _, call := range calls {
		if strings.HasPrefix(call, prefix) {
			n++
		}
	}
	return n
}

// insertMergeRecords 插入若干条同流、已定稿的 progressive mp4 段记录，
// 返回带 ID 的行。每段 4s，段间隔 1 分钟（退化时长会因此远大于真实合并时长，
// 便于钉住 ffprobe 优先级）。
func insertMergeRecords(t *testing.T, db *gorm.DB, streamPath, storageType string, files []string) []m7s.RecordStream {
	t.Helper()
	base := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	segs := make([]m7s.RecordStream, len(files))
	for i, fp := range files {
		start := base.Add(time.Duration(i) * time.Minute)
		segs[i] = m7s.RecordStream{
			StreamPath: streamPath, FilePath: fp, StorageType: storageType, Type: mergeRecordType,
			StorageLevel: 1, StartTime: start, EndTime: start.Add(4 * time.Second),
		}
		if err := db.Create(&segs[i]).Error; err != nil {
			t.Fatalf("insert %s: %v", fp, err)
		}
	}
	return segs
}

func visibleMergeRecords(t *testing.T, db *gorm.DB, streamPath string) []m7s.RecordStream {
	t.Helper()
	var rows []m7s.RecordStream
	if err := db.Where("stream_path = ?", streamPath).Order("start_time ASC").Find(&rows).Error; err != nil {
		t.Fatalf("query records: %v", err)
	}
	return rows
}

// newObjectMergeTask 组装一个走 fake 对象存储分支的合并任务。
func newObjectMergeTask(t *testing.T, backend *fakeMergeBackend, runnerErr error, keepSegments bool) (*SegmentMergeTask, *gorm.DB, *fakeMergeRunner) {
	t.Helper()
	db := newSegmentMergeTestDB(t)
	p := &MP4Plugin{Plugin: m7s.Plugin{DB: db}}
	p.RecordConfig.AutoResume.Merge.KeepSegments = keepSegments
	p.RecordConfig.AutoResume.Merge.TempDir = t.TempDir()
	runner := &fakeMergeRunner{backend: backend, err: runnerErr}
	q := &SegmentMergeQueue{
		plugin: p,
		runner: runner,
		storageResolver: func(string) (storage.Storage, error) {
			return &fakeDownloadBackend{fakeMergeBackend: backend}, nil
		},
	}
	task := &SegmentMergeTask{queue: q, streamPath: "cam/obj"}
	return task, db, runner
}

// newLocalMergeTask 组装一个走本地存储分支的合并任务。runner 为 nil 时使用
// 真实 ffmpeg（端到端用例）；否则注入 fake 以钉住 inputs/失败路径。
func newLocalMergeTask(t *testing.T, db *gorm.DB, local *storage.LocalStorage, runner mergeRunner) *SegmentMergeTask {
	t.Helper()
	p := &MP4Plugin{Plugin: m7s.Plugin{DB: db}}
	q := &SegmentMergeQueue{
		plugin: p,
		runner: runner,
		storageResolver: func(string) (storage.Storage, error) {
			return local, nil
		},
	}
	return &SegmentMergeTask{queue: q, streamPath: "cam/local"}
}

// TestMergeAndReplaceLocalEndToEnd 是本任务的核心验收：真实 mp4 + 本地存储，
// 断言合并产物时长、原段删除、DB 只剩首段且 duration 取 ffprobe 值（不是
// 段首末时间差 —— 夹具里二者相差 ~56s，退化路径会让断言失败）。
func TestMergeAndReplaceLocalEndToEnd(t *testing.T) {
	requireFFmpeg(t)

	root := t.TempDir()
	seg1, seg2 := makeTwoSegments(t, root)
	local, err := storage.NewLocalStorage(map[string]any{"path": root})
	if err != nil {
		t.Fatalf("new local storage: %v", err)
	}

	db := newSegmentMergeTestDB(t)
	const streamPath = "cam/local"
	segs := insertMergeRecords(t, db, streamPath, "local",
		[]string{filepath.Base(seg1), filepath.Base(seg2)})
	task := newLocalMergeTask(t, db, local, nil)

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("mergeAndReplace: %v", err)
	}

	// 首段路径的内容已替换为两段之和（各 4s，容差同 Task 3）。
	if d := probeDuration(t, seg1); d < 7.5 || d > 8.5 {
		t.Fatalf("merged duration = %.3fs, want ~8s (7.5–8.5)", d)
	}
	// 其余段文件已删除。
	if _, err := os.Stat(seg2); !os.IsNotExist(err) {
		t.Fatalf("second segment still exists (err = %v), want removed", err)
	}

	visible := visibleMergeRecords(t, db, streamPath)
	if len(visible) != 1 {
		t.Fatalf("visible records = %d, want 1", len(visible))
	}
	if visible[0].ID != segs[0].ID {
		t.Fatalf("visible record ID = %d, want first segment %d", visible[0].ID, segs[0].ID)
	}
	// 时间戳差 = 64s，真实合并时长 ≈ 8s；Duration 必须来自 ffprobe。
	if visible[0].Duration < 7 || visible[0].Duration > 9 {
		t.Fatalf("duration = %ds, want ~8s from ffprobe (timestamp span is 64s)", visible[0].Duration)
	}
	if !visible[0].EndTime.Equal(segs[len(segs)-1].EndTime) {
		t.Fatalf("end_time = %v, want %v", visible[0].EndTime, segs[len(segs)-1].EndTime)
	}

	// 被合并的段是软删：行仍在（Unscoped 可查），DeletedAt 非零。
	var all []m7s.RecordStream
	if err := db.Unscoped().Where("stream_path = ?", streamPath).Order("start_time ASC").Find(&all).Error; err != nil {
		t.Fatalf("query unscoped: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("unscoped records = %d, want 2 (soft deleted row kept)", len(all))
	}
	deleted := 0
	for _, row := range all {
		if row.DeletedAt.Valid {
			deleted++
		}
	}
	if deleted != 1 {
		t.Fatalf("soft deleted rows = %d, want 1", deleted)
	}
}

// TestMergeAndReplaceObjectUploadsBeforeDeleting 钉住两条最危险的接线：
// ① 上传（CreateFile → FinalizeFromTemp → Close）必须在删除其余段之前；
// ② 传给 ffmpeg 的 inputs 必须是下载到临时目录的副本且按 start_time 升序。
func TestMergeAndReplaceObjectUploadsBeforeDeleting(t *testing.T) {
	backend := &fakeMergeBackend{}
	task, db, runner := newObjectMergeTask(t, backend, nil, false)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("mergeAndReplace: %v", err)
	}

	calls := backend.calls
	dl0, dl1 := callIndex(calls, "download:cam/a.mp4"), callIndex(calls, "download:cam/b.mp4")
	runIdx := callIndex(calls, "run")
	createIdx := callIndex(calls, "create:cam/a.mp4")
	finalizeIdx := callIndex(calls, "finalize:")
	closeIdx := callIndex(calls, "close")
	deleteIdx := callIndex(calls, "delete:cam/b.mp4")
	if dl0 < 0 || dl1 < 0 || runIdx < 0 || createIdx < 0 || finalizeIdx < 0 || closeIdx < 0 || deleteIdx < 0 {
		t.Fatalf("missing call in sequence: %v", calls)
	}
	if !(dl0 < runIdx && dl1 < runIdx) {
		t.Fatalf("downloads must precede ffmpeg: %v", calls)
	}
	if !(runIdx < createIdx && createIdx < finalizeIdx && finalizeIdx < closeIdx && closeIdx < deleteIdx) {
		t.Fatalf("upload must complete before deleting originals: %v", calls)
	}
	if countCalls(calls, "delete:") != 1 {
		t.Fatalf("delete calls = %v, want only the non-first segment", calls)
	}

	// inputs 接线：必须是临时目录里的下载副本（seg-0/seg-1），顺序按 start_time，
	// 且绝不能是原始对象路径（那会让 ffmpeg 依赖后端可直读，且绕开副本校验）。
	if len(runner.inputs) != 1 {
		t.Fatalf("run calls = %d, want 1", len(runner.inputs))
	}
	inputs := runner.inputs[0]
	if len(inputs) != 2 {
		t.Fatalf("inputs = %v, want 2", inputs)
	}
	if filepath.Base(inputs[0]) != "seg-0.mp4" || filepath.Base(inputs[1]) != "seg-1.mp4" {
		t.Fatalf("inputs = %v, want downloaded seg-0.mp4, seg-1.mp4 in order", inputs)
	}
	for _, in := range inputs {
		if in == "cam/a.mp4" || in == "cam/b.mp4" {
			t.Fatalf("ffmpeg got original object path %q, want local download", in)
		}
		if !strings.Contains(filepath.Base(filepath.Dir(in)), "m7s-merge-") {
			t.Fatalf("ffmpeg input %q is not in the task temp dir", in)
		}
	}

	visible := visibleMergeRecords(t, db, streamPath)
	if len(visible) != 1 || visible[0].ID != segs[0].ID {
		t.Fatalf("visible records = %v, want only first segment", visible)
	}
	if visible[0].Duration == 0 {
		t.Fatal("duration not updated")
	}
	if !visible[0].EndTime.Equal(segs[len(segs)-1].EndTime) {
		t.Fatalf("end_time = %v, want %v", visible[0].EndTime, segs[len(segs)-1].EndTime)
	}
}

// TestMergeAndReplaceObjectKeepSegments 钉住 keepSegments=true 时不删除原段对象，
// 但 DB 仍按合并结果更新。
func TestMergeAndReplaceObjectKeepSegments(t *testing.T) {
	backend := &fakeMergeBackend{}
	task, db, _ := newObjectMergeTask(t, backend, nil, true)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("mergeAndReplace: %v", err)
	}
	if n := countCalls(backend.calls, "delete:"); n != 0 {
		t.Fatalf("delete calls = %d, want 0 when keepSegments=true: %v", n, backend.calls)
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 1 {
		t.Fatalf("visible records = %d, want 1", len(visible))
	}
}

// TestMergeAndReplaceUploadFailureLeavesOriginals 钉住上传失败时整体放弃：
// 返回错误、不删除任何原段、DB 不变；且此时 merged 的所有权已移交存储后端
// （FinalizeFromTemp 成功），临时目录必须保留而非被 RemoveAll 删掉。
func TestMergeAndReplaceUploadFailureLeavesOriginals(t *testing.T) {
	backend := &fakeMergeBackend{closeErr: errors.New("upload failed")}
	task, db, _ := newObjectMergeTask(t, backend, nil, false)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})

	err := task.mergeAndReplace(context.Background(), segs)
	if err == nil {
		t.Fatal("expected upload failure, got nil")
	}
	if n := countCalls(backend.calls, "delete:"); n != 0 {
		t.Fatalf("delete calls = %d, want 0 after upload failure: %v", n, backend.calls)
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 2 {
		t.Fatalf("visible records = %d, want 2 (DB untouched)", len(visible))
	}

	var finalizedPath string
	for _, call := range backend.calls {
		if strings.HasPrefix(call, "finalize:") {
			finalizedPath = strings.TrimPrefix(call, "finalize:")
		}
	}
	if finalizedPath == "" {
		t.Fatalf("FinalizeFromTemp not called: %v", backend.calls)
	}
	if _, statErr := os.Stat(filepath.Dir(finalizedPath)); statErr != nil {
		t.Fatalf("temp dir must be kept after upload failure (backend may retain the artifact): %v", statErr)
	}
}

// TestMergeAndReplaceRejectsStorageWithoutDownload 钉住能力缺失（OSS/COS 等未实现
// Downloader）：Warn 后安静放弃，返回 nil（不触发存储异常告警），且不产生任何
// 存储调用（连只读的 GetSize 都不做）。
func TestMergeAndReplaceRejectsStorageWithoutDownload(t *testing.T) {
	db := newSegmentMergeTestDB(t)
	backend := &fakeMergeBackend{}
	p := &MP4Plugin{Plugin: m7s.Plugin{DB: db}}
	q := &SegmentMergeQueue{
		plugin: p,
		storageResolver: func(string) (storage.Storage, error) {
			return backend, nil // 不是 Downloader，也不是 *storage.LocalStorage
		},
	}
	const streamPath = "cam/nodl"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})
	task := &SegmentMergeTask{queue: q, streamPath: streamPath, segments: segs}

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("capability gap must be a silent skip, got error: %v", err)
	}
	if len(backend.calls) != 0 {
		t.Fatalf("storage calls = %v, want none", backend.calls)
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 2 {
		t.Fatalf("visible records = %d, want 2 (DB untouched)", len(visible))
	}
}

// TestMergeAndReplaceAlreadyMergedSkipsWork 钉住 C2 幂等：首段大小已接近全部段
// 总大小（上次上传成功但 DB 未提交）时，不再跑 ffmpeg/上传，只补 DB 事务 + 删段。
func TestMergeAndReplaceAlreadyMergedSkipsWork(t *testing.T) {
	backend := &fakeMergeBackend{sizes: map[string]int64{
		"cam/a.mp4": 1000,
		"cam/b.mp4": 10,
	}}
	task, db, runner := newObjectMergeTask(t, backend, nil, false)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("mergeAndReplace: %v", err)
	}
	if len(runner.inputs) != 0 {
		t.Fatalf("ffmpeg must not run for already-merged state: %v", runner.inputs)
	}
	if n := countCalls(backend.calls, "create:"); n != 0 {
		t.Fatalf("upload must not run for already-merged state: %v", backend.calls)
	}
	if n := countCalls(backend.calls, "delete:cam/b.mp4"); n != 1 {
		t.Fatalf("remaining segment must be deleted after convergence: %v", backend.calls)
	}
	visible := visibleMergeRecords(t, db, streamPath)
	if len(visible) != 1 || visible[0].ID != segs[0].ID {
		t.Fatalf("visible records = %v, want only first segment", visible)
	}
	if visible[0].Duration == 0 {
		t.Fatal("duration not updated on convergence path")
	}
}

// TestMergeAndReplaceRowsAffectedZeroRollsBack 钉住 I2：首段行在收集后被并发
// 软删时，UPDATE 命中 0 行必须回滚，不得删除任何对象或其余行。
func TestMergeAndReplaceRowsAffectedZeroRollsBack(t *testing.T) {
	backend := &fakeMergeBackend{}
	task, db, _ := newObjectMergeTask(t, backend, nil, false)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})
	if err := db.Delete(&m7s.RecordStream{}, segs[0].ID).Error; err != nil {
		t.Fatalf("soft delete first row: %v", err)
	}

	if err := task.mergeAndReplace(context.Background(), segs); err == nil {
		t.Fatal("expected rollback error when first row is gone, got nil")
	}
	if n := countCalls(backend.calls, "delete:"); n != 0 {
		t.Fatalf("delete calls = %d, want 0 after rollback: %v", n, backend.calls)
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 1 || visible[0].ID != segs[1].ID {
		t.Fatalf("visible records = %v, want only the second row", visible)
	}
	var all []m7s.RecordStream
	if err := db.Unscoped().Where("stream_path = ?", streamPath).Find(&all).Error; err != nil {
		t.Fatalf("unscoped query: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("unscoped rows = %d, want 2 (no row physically removed)", len(all))
	}
}

// TestMergeAndReplaceDBFailureSkipsDeletes 钉住「DB 事务先于删除对象」：
// 注入 UPDATE 失败后，不得产生任何 Delete 调用，DB 行保持原样。
// （把删对象循环移到事务之前会让本用例变红。）
func TestMergeAndReplaceDBFailureSkipsDeletes(t *testing.T) {
	backend := &fakeMergeBackend{}
	task, db, _ := newObjectMergeTask(t, backend, nil, false)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})
	if err := db.Callback().Update().Before("gorm:update").Register("test:fail_update", func(tx *gorm.DB) {
		tx.AddError(errors.New("injected update failure"))
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}

	if err := task.mergeAndReplace(context.Background(), segs); err == nil {
		t.Fatal("expected DB failure, got nil")
	}
	if n := countCalls(backend.calls, "delete:"); n != 0 {
		t.Fatalf("delete calls = %d, want 0 when DB transaction fails: %v", n, backend.calls)
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 2 {
		t.Fatalf("visible records = %d, want 2 (transaction rolled back)", len(visible))
	}
}

// TestMergeLocalFFmpegFailureKeepsOriginals 钉住本地分支的两点：
// ① inputs 经过排序后按 start_time 升序传入 ffmpeg；② ffmpeg 失败时目标文件
// 内容原封不动（没有 CreateFile/O_TRUNC，rename 也没发生）。
func TestMergeLocalFFmpegFailureKeepsOriginals(t *testing.T) {
	root := t.TempDir()
	seg1 := filepath.Join(root, "seg1.mp4")
	seg2 := filepath.Join(root, "seg2.mp4")
	if err := os.WriteFile(seg1, []byte("first-original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(seg2, []byte("second-original"), 0o644); err != nil {
		t.Fatal(err)
	}
	local, err := storage.NewLocalStorage(map[string]any{"path": root})
	if err != nil {
		t.Fatalf("new local storage: %v", err)
	}

	db := newSegmentMergeTestDB(t)
	const streamPath = "cam/local"
	segs := insertMergeRecords(t, db, streamPath, "local", []string{"seg1.mp4", "seg2.mp4"})
	runner := &fakeMergeRunner{backend: &fakeMergeBackend{}, err: errors.New("ffmpeg boom")}
	task := newLocalMergeTask(t, db, local, runner)

	// 故意倒序传入：mergeAndReplace 必须自己按 StartTime 排序。
	reversed := []m7s.RecordStream{segs[1], segs[0]}
	if err := task.mergeAndReplace(context.Background(), reversed); err == nil {
		t.Fatal("expected ffmpeg failure, got nil")
	}

	if len(runner.inputs) != 1 {
		t.Fatalf("run calls = %d, want 1", len(runner.inputs))
	}
	inputs := runner.inputs[0]
	if len(inputs) != 2 || inputs[0] != seg1 || inputs[1] != seg2 {
		t.Fatalf("inputs = %v, want [%s %s] in start_time order", inputs, seg1, seg2)
	}
	if got, err := os.ReadFile(seg1); err != nil || string(got) != "first-original" {
		t.Fatalf("first segment must be untouched on failure: content=%q err=%v", got, err)
	}
	if _, err := os.Stat(seg2); err != nil {
		t.Fatalf("second segment must survive ffmpeg failure: %v", err)
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 2 {
		t.Fatalf("visible records = %d, want 2 (DB untouched)", len(visible))
	}
}

func TestDurationSecondsTruncates(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want uint32
	}{
		{-time.Second, 0},
		{0, 0},
		{500 * time.Millisecond, 0},
		{7*time.Second + 999*time.Millisecond, 7},
		{8 * time.Second, 8},
		{time.Duration(^uint32(0))*time.Second + time.Second, ^uint32(0)},
	}
	for _, tc := range cases {
		if got := durationSeconds(tc.in); got != tc.want {
			t.Errorf("durationSeconds(%v) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestFFprobePathDerivation(t *testing.T) {
	cases := []struct {
		ffmpeg string
		want   string
	}{
		{"", "ffprobe"},
		{"ffmpeg", "ffprobe"},
		{"ffmpeg.exe", "ffprobe.exe"},
		{filepath.Join("/opt", "ffmpeg", "bin", "ffmpeg"), filepath.Join("/opt", "ffmpeg", "bin", "ffprobe")},
		{filepath.Join("/opt", "ffmpeg", "bin", "ffmpeg.exe"), filepath.Join("/opt", "ffmpeg", "bin", "ffprobe.exe")},
	}
	for _, tc := range cases {
		if got := ffprobePath(tc.ffmpeg); got != tc.want {
			t.Errorf("ffprobePath(%q) = %q, want %q", tc.ffmpeg, got, tc.want)
		}
	}
}
