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
	getSize  int64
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
	if b.getSize > 0 {
		return b.getSize, nil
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
	f.backend.record("finalize:" + filepath.Base(srcPath))
	return nil
}

func (f *fakeMergeFile) Close() error {
	f.backend.record("close")
	return f.backend.closeErr
}

// fakeMergeRunner 记录 run 调用并写出一个占位产物；真实 ffmpeg 由 local 端到端用例覆盖。
type fakeMergeRunner struct {
	backend *fakeMergeBackend
	err     error
}

func (r fakeMergeRunner) run(ctx context.Context, inputs []string, output string) error {
	r.backend.record("run")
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

// insertMergeRecords 插入若干条同流、已定稿的 mp4 段记录，返回带 ID 的行。
func insertMergeRecords(t *testing.T, db *gorm.DB, streamPath, storageType string, files []string) []m7s.RecordStream {
	t.Helper()
	base := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	segs := make([]m7s.RecordStream, len(files))
	for i, fp := range files {
		start := base.Add(time.Duration(i) * time.Minute)
		segs[i] = m7s.RecordStream{
			StreamPath: streamPath, FilePath: fp, StorageType: storageType, Type: "mp4",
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
func newObjectMergeTask(t *testing.T, backend *fakeMergeBackend, runnerErr error, keepSegments bool) (*SegmentMergeTask, *gorm.DB) {
	t.Helper()
	db := newSegmentMergeTestDB(t)
	p := &MP4Plugin{Plugin: m7s.Plugin{DB: db}}
	p.RecordConfig.AutoResume.Merge.KeepSegments = keepSegments
	q := &SegmentMergeQueue{
		plugin: p,
		runner: fakeMergeRunner{backend: backend, err: runnerErr},
		storageResolver: func(string) (storage.Storage, error) {
			return &fakeDownloadBackend{fakeMergeBackend: backend}, nil
		},
	}
	task := &SegmentMergeTask{queue: q, streamPath: "cam/obj"}
	return task, db
}

// TestMergeAndReplaceLocalEndToEnd 是本任务的核心验收：真实 mp4 + 本地存储，
// 断言合并产物时长、原段删除、DB 只剩首段且 duration/end_time 正确。
func TestMergeAndReplaceLocalEndToEnd(t *testing.T) {
	requireFFmpeg(t)

	root := t.TempDir()
	seg1, seg2 := makeTwoSegments(t, root)
	local, err := storage.NewLocalStorage(map[string]any{"path": root})
	if err != nil {
		t.Fatalf("new local storage: %v", err)
	}

	db := newSegmentMergeTestDB(t)
	p := &MP4Plugin{Plugin: m7s.Plugin{DB: db}}
	q := &SegmentMergeQueue{
		plugin: p,
		storageResolver: func(string) (storage.Storage, error) {
			return local, nil
		},
	}
	const streamPath = "cam/local"
	segs := insertMergeRecords(t, db, streamPath, "local",
		[]string{filepath.Base(seg1), filepath.Base(seg2)})
	task := &SegmentMergeTask{queue: q, streamPath: streamPath, segments: segs}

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
	if visible[0].Duration == 0 {
		t.Fatal("duration not updated")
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

// TestMergeAndReplaceObjectUploadsBeforeDeleting 钉住顺序：上传（CreateFile →
// FinalizeFromTemp → Close）必须在删除其余段对象之前完成。
func TestMergeAndReplaceObjectUploadsBeforeDeleting(t *testing.T) {
	backend := &fakeMergeBackend{}
	task, db := newObjectMergeTask(t, backend, nil, false)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})
	task.segments = segs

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
	task, db := newObjectMergeTask(t, backend, nil, true)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})
	task.segments = segs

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
// 返回错误、不删除任何原段、DB 不变。
func TestMergeAndReplaceUploadFailureLeavesOriginals(t *testing.T) {
	backend := &fakeMergeBackend{closeErr: errors.New("upload failed")}
	task, db := newObjectMergeTask(t, backend, nil, false)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})
	task.segments = segs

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
}

// TestMergeAndReplaceRejectsStorageWithoutDownload 钉住能力缺失：既不支持下载
// 又不是本地存储时整体放弃，且不产生任何存储调用（连只读的 GetSize 都不做）。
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

	if err := task.mergeAndReplace(context.Background(), segs); err == nil {
		t.Fatal("expected error for storage without downloader, got nil")
	}
	if len(backend.calls) != 0 {
		t.Fatalf("storage calls = %v, want none", backend.calls)
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 2 {
		t.Fatalf("visible records = %d, want 2 (DB untouched)", len(visible))
	}
}

// TestCollectMergeSegmentsExcludesUnfinishedFMP4 钉住 end_time > start_time 过滤：
// fmp4 开片即写 EndTime=StartTime，进行中的段不得参与合并。
func TestCollectMergeSegmentsExcludesUnfinishedFMP4(t *testing.T) {
	db := newSegmentMergeTestDB(t)
	since := time.Now().Add(-time.Hour)
	start := since.Add(time.Minute)

	if err := db.Create(&m7s.RecordStream{
		StreamPath: "cam/a", FilePath: "a/pending.m4s", StorageType: "local", Type: "fmp4",
		StartTime: start, EndTime: start, // 进行中：EndTime == StartTime
	}).Error; err != nil {
		t.Fatalf("insert pending: %v", err)
	}
	if err := db.Create(&m7s.RecordStream{
		StreamPath: "cam/a", FilePath: "a/done.mp4", StorageType: "local", Type: "mp4",
		StartTime: start, EndTime: start.Add(30 * time.Second),
	}).Error; err != nil {
		t.Fatalf("insert done: %v", err)
	}

	segs, err := collectMergeSegments(db, "cam/a", since, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 1 || segs[0].FilePath != "a/done.mp4" {
		t.Fatalf("segs = %v, want only a/done.mp4", segs)
	}
}
