package plugin_mp4

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
	"m7s.live/v5"
	"m7s.live/v5/pkg/storage"
)

// fakeMergeBackend 是只记录调用序列的最小 Storage 实现。
// 注意它**不**实现 storage.Downloader：用于验证能力缺失时整体放弃合并。
//
// mu 只保护方法内部的调用序列与对象表：默认串行的生产路径不需要它，但全局并发
// 上限是配置项（merge.maxconcurrent>1 时允许重叠），测试用同一后端跑两个任务时
// 必须有它，否则 -race 会报并发读写 map。
type fakeMergeBackend struct {
	mu      sync.Mutex
	calls   []string
	sizes   map[string]int64
	objects map[string][]byte
	// uploadedSize > 0 时，首段成功 Close 后 GetSize 返回该值，
	// 模拟「文件已被合并产物替换」。
	uploadedSize int64
	// closeErrPath / closeErr 注入对象上传（Close）失败。
	closeErrPath string
	closeErr     error
	// failCreatePath / failCreateErr 注入 CreateFile 失败（如标记写失败）。
	failCreatePath string
	failCreateErr  error
}

func (b *fakeMergeBackend) record(call string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, call)
}

func (b *fakeMergeBackend) CreateFile(ctx context.Context, path string) (storage.File, error) {
	b.record("create:" + path)
	if b.failCreatePath != "" && path == b.failCreatePath {
		return nil, b.failCreateErr
	}
	return &fakeMergeFile{backend: b, path: path}, nil
}

func (b *fakeMergeBackend) OpenFile(ctx context.Context, path string) (storage.File, error) {
	b.record("open:" + path)
	b.mu.Lock()
	data, ok := b.objects[path]
	b.mu.Unlock()
	if !ok {
		return nil, storage.ErrFileNotFound
	}
	return &fakeMergeFile{backend: b, path: path, content: append([]byte(nil), data...)}, nil
}

func (b *fakeMergeBackend) Delete(ctx context.Context, path string) error {
	b.record("delete:" + path)
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.objects, path)
	return nil
}

func (b *fakeMergeBackend) Exists(ctx context.Context, path string) (bool, error) {
	return true, nil
}

func (b *fakeMergeBackend) GetSize(ctx context.Context, path string) (int64, error) {
	b.record("size:" + path)
	b.mu.Lock()
	defer b.mu.Unlock()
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
	path    string
	content []byte
	offset  int
}

func (f *fakeMergeFile) Read(p []byte) (int, error) {
	if f.offset >= len(f.content) {
		return 0, io.EOF
	}
	n := copy(p, f.content[f.offset:])
	f.offset += n
	return n, nil
}

func (f *fakeMergeFile) Write(p []byte) (int, error) {
	f.content = append(f.content, p...)
	return len(p), nil
}

func (f *fakeMergeFile) FinalizeFromTemp(srcPath string) error {
	f.backend.record("finalize:" + srcPath)
	// 模拟真实后端接管产物：对象内容变成合并产物。
	if data, err := os.ReadFile(srcPath); err == nil {
		f.content = data
	}
	return nil
}

func (f *fakeMergeFile) Close() error {
	f.backend.record("close:" + f.path)
	if f.path == f.backend.closeErrPath && f.backend.closeErr != nil {
		return f.backend.closeErr
	}
	f.backend.mu.Lock()
	if f.backend.objects == nil {
		f.backend.objects = map[string][]byte{}
	}
	f.backend.objects[f.path] = f.content
	if f.backend.uploadedSize > 0 && !strings.HasSuffix(f.path, mergeMarkerSuffix) {
		if f.backend.sizes == nil {
			f.backend.sizes = map[string]int64{}
		}
		f.backend.sizes[f.path] = f.backend.uploadedSize
	}
	f.backend.mu.Unlock()
	return nil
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

func exactCallIndex(calls []string, call string) int {
	for i, c := range calls {
		if c == call {
			return i
		}
	}
	return -1
}

func countExactCalls(calls []string, call string) int {
	n := 0
	for _, c := range calls {
		if c == call {
			n++
		}
	}
	return n
}

// putMarker 在 fake 对象存储里预置一个合并标记。
func putMarker(t *testing.T, backend *fakeMergeBackend, filePath string, marker segmentMergeMarker) {
	t.Helper()
	data, err := json.Marshal(marker)
	if err != nil {
		t.Fatalf("marshal marker: %v", err)
	}
	if backend.objects == nil {
		backend.objects = map[string][]byte{}
	}
	backend.objects[markerPathFor(filePath)] = data
}

// putRawMarker 以原始 JSON 预置标记，用于构造旧格式（只有 segment_ids）等
// 无法用当前结构体表达的残留。
func putRawMarker(t *testing.T, backend *fakeMergeBackend, filePath string, raw string) {
	t.Helper()
	if backend.objects == nil {
		backend.objects = map[string][]byte{}
	}
	backend.objects[markerPathFor(filePath)] = []byte(raw)
}

// writeLocalMarker 在本地存储上预置合并标记（与首段同目录）。
func writeLocalMarker(t *testing.T, markerFile string, marker segmentMergeMarker) {
	t.Helper()
	data, err := json.Marshal(marker)
	if err != nil {
		t.Fatalf("marshal marker: %v", err)
	}
	if err := os.WriteFile(markerFile, data, 0o644); err != nil {
		t.Fatalf("write marker: %v", err)
	}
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
			AudioCodec: "aac", VideoCodec: "h264",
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
	// 成功路径的标记必须清理。
	if _, err := os.Stat(markerPathFor(seg1)); !os.IsNotExist(err) {
		t.Fatalf("merge marker still exists (err = %v), want removed", err)
	}

	visible := visibleMergeRecords(t, db, streamPath)
	if len(visible) != 1 {
		t.Fatalf("visible records = %d, want 1", len(visible))
	}
	if visible[0].ID != segs[0].ID {
		t.Fatalf("visible record ID = %d, want first segment %d", visible[0].ID, segs[0].ID)
	}
	// 时间戳差 = 64s，真实合并时长 ≈ 8s；Duration 必须来自 ffprobe，
	// 且单位是毫秒（record_streams.duration 语义）。
	if visible[0].Duration < 7000 || visible[0].Duration > 9000 {
		t.Fatalf("duration = %dms, want ~8000ms from ffprobe (timestamp span is 64s)", visible[0].Duration)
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
	dl0 := exactCallIndex(calls, "download:cam/a.mp4")
	dl1 := exactCallIndex(calls, "download:cam/b.mp4")
	runIdx := callIndex(calls, "run")
	createIdx := exactCallIndex(calls, "create:cam/a.mp4")
	finalizeIdx := callIndex(calls, "finalize:")
	closeIdx := exactCallIndex(calls, "close:cam/a.mp4")
	deleteIdx := exactCallIndex(calls, "delete:cam/b.mp4")
	markerDeleteIdx := exactCallIndex(calls, "delete:"+markerPathFor("cam/a.mp4"))
	if dl0 < 0 || dl1 < 0 || runIdx < 0 || createIdx < 0 || finalizeIdx < 0 || closeIdx < 0 || deleteIdx < 0 || markerDeleteIdx < 0 {
		t.Fatalf("missing call in sequence: %v", calls)
	}
	if !(dl0 < runIdx && dl1 < runIdx) {
		t.Fatalf("downloads must precede ffmpeg: %v", calls)
	}
	if !(runIdx < createIdx && createIdx < finalizeIdx && finalizeIdx < closeIdx && closeIdx < deleteIdx) {
		t.Fatalf("upload must complete before deleting originals: %v", calls)
	}
	// 标记在余段删除之后才删。
	if deleteIdx > markerDeleteIdx {
		t.Fatalf("merge marker must be removed after segment objects: %v", calls)
	}
	if n := countExactCalls(calls, "delete:cam/a.mp4"); n != 0 {
		t.Fatalf("first segment object must never be deleted: %v", calls)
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
	if _, ok := backend.objects[markerPathFor("cam/a.mp4")]; ok {
		t.Fatal("merge marker must be removed after a successful merge")
	}
}

// TestMergeAndReplaceObjectKeepSegments 钉住 keepSegments=true 时不删除原段对象，
// 但 DB 仍按合并结果更新、标记仍会清理。
func TestMergeAndReplaceObjectKeepSegments(t *testing.T) {
	backend := &fakeMergeBackend{}
	task, db, _ := newObjectMergeTask(t, backend, nil, true)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("mergeAndReplace: %v", err)
	}
	if n := countExactCalls(backend.calls, "delete:cam/b.mp4"); n != 0 {
		t.Fatalf("segment deletes = %d, want 0 when keepSegments=true: %v", n, backend.calls)
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 1 {
		t.Fatalf("visible records = %d, want 1", len(visible))
	}
	if _, ok := backend.objects[markerPathFor("cam/a.mp4")]; ok {
		t.Fatal("merge marker must be removed even when keeping segments")
	}
}

// TestMergeAndReplaceUploadFailureLeavesOriginals 钉住上传失败时整体放弃：
// 返回错误、不删除任何原段、DB 不变；且此时 merged 的所有权已移交存储后端
// （FinalizeFromTemp 成功），临时目录必须保留。
//
// 标记必须**保留**：FinalizeFromTemp 成功后 Close 失败意味着对象可能已在服务端
// 替换完成（CompleteMultipartUpload 响应丢失）。删掉标记会让下一轮把已含全部
// 内容的首段再与余段拼接，产生重复内容。保留标记时下一轮按首段大小决定收敛还是
// 重做（大小未变 → 删标记重做，见 TestMergeAndReplaceConvergesAfter... 系列）。
func TestMergeAndReplaceUploadFailureLeavesOriginals(t *testing.T) {
	backend := &fakeMergeBackend{closeErrPath: "cam/a.mp4", closeErr: errors.New("upload failed")}
	task, db, _ := newObjectMergeTask(t, backend, nil, false)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})

	err := task.mergeAndReplace(context.Background(), segs)
	if err == nil {
		t.Fatal("expected upload failure, got nil")
	}
	if n := countExactCalls(backend.calls, "delete:cam/b.mp4"); n != 0 {
		t.Fatalf("segment deletes = %d, want 0 after upload failure: %v", n, backend.calls)
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 2 {
		t.Fatalf("visible records = %d, want 2 (DB untouched)", len(visible))
	}
	// 上传结果不确定（服务端可能已替换首段）→ 标记必须保留，供下一轮收敛判定。
	if _, ok := backend.objects[markerPathFor("cam/a.mp4")]; !ok {
		t.Fatal("merge marker must be kept when the upload outcome is unknown (finalized but Close failed)")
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

// TestMergeAndReplaceRefusesWhenFirstSegmentChanged 钉住 C1 的提交点复核：
// 合并窗口是分钟级，起点检查通过后该流仍可能重新开始录制（同 fileName 复用
// 同一路径），或录制方重写了首段。上传覆盖首段前必须重新核对首段大小，不一致
// 就放弃——否则合并产物会覆盖新会话的对象。
//
// 去掉 produceObject 里的 firstSegmentStillOwned 检查 → 本用例变红（发生上传）。
func TestMergeAndReplaceRefusesWhenFirstSegmentChanged(t *testing.T) {
	backend := &fakeMergeBackend{sizes: map[string]int64{"cam/a.mp4": 1, "cam/b.mp4": 1}}
	task, db, _ := newObjectMergeTask(t, backend, nil, false)
	task.queue.runner = mergeRunnerFunc(func(ctx context.Context, inputs []string, output string) error {
		// 拼接期间新录制重写首段（O_TRUNC / trailer）：大小变化。
		backend.mu.Lock()
		backend.sizes["cam/a.mp4"] = 999
		backend.mu.Unlock()
		return os.WriteFile(output, []byte("merged"), 0o644)
	})
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})

	err := task.mergeAndReplace(context.Background(), segs)
	if err == nil {
		t.Fatal("expected refusal after first segment changed, got nil")
	}
	if stage, ok := mergeStageOf(err); !ok || stage != mergeStageDownload {
		t.Fatalf("error = %v (stage %q), want download stage so the merge can be re-queued", err, stage)
	}
	if exactCallIndex(backend.calls, "create:cam/a.mp4") >= 0 {
		t.Fatalf("must not upload when the first segment changed: %v", backend.calls)
	}
	if _, ok := backend.objects[markerPathFor("cam/a.mp4")]; ok {
		t.Fatal("marker must be removed when the first segment was not replaced")
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 2 {
		t.Fatalf("visible records = %d, want 2 (DB untouched)", len(visible))
	}
}

// TestMergeLocalRefusesWhenFirstSegmentChanged 钉住本地分支的同一复核：replace
// 前用同一个 os.Root 句柄重新 Stat 首段，大小变化即放弃，不 rename。
//
// 去掉 produceLocal 的 root.Stat 复核 → 本用例变红（首段被合并产物覆盖）。
func TestMergeLocalRefusesWhenFirstSegmentChanged(t *testing.T) {
	requireFFmpeg(t)
	root := t.TempDir()
	seg1, seg2 := makeTwoSegments(t, root)
	local, err := storage.NewLocalStorage(map[string]any{"path": root})
	if err != nil {
		t.Fatalf("new local storage: %v", err)
	}
	runner := mergeRunnerFunc(func(ctx context.Context, inputs []string, output string) error {
		list := filepath.Join(root, "concat.txt")
		if err := os.WriteFile(list, []byte("file '"+inputs[0]+"'\nfile '"+inputs[1]+"'\n"), 0o644); err != nil {
			return err
		}
		cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-y", "-f", "concat", "-safe", "0", "-i", list, "-c", "copy", output)
		if out, err := cmd.CombinedOutput(); err != nil {
			return errors.New(err.Error() + ": " + string(out))
		}
		// 模拟新录制在拼接期间重写首段。
		return os.WriteFile(seg1, []byte("new-session-data"), 0o644)
	})

	db := newSegmentMergeTestDB(t)
	const streamPath = "cam/local"
	segs := insertMergeRecords(t, db, streamPath, "local",
		[]string{filepath.Base(seg1), filepath.Base(seg2)})
	task := newLocalMergeTask(t, db, local, runner)

	err = task.mergeAndReplace(context.Background(), segs)
	if err == nil {
		t.Fatal("expected refusal after first segment changed, got nil")
	}
	if got, rerr := os.ReadFile(seg1); rerr != nil || string(got) != "new-session-data" {
		t.Fatalf("first segment was overwritten by the merge (content=%q err=%v)", got, rerr)
	}
	if _, err := os.Stat(markerPathFor(seg1)); !os.IsNotExist(err) {
		t.Fatalf("merge marker still exists (err = %v), want removed", err)
	}
	if _, err := os.Stat(seg2); err != nil {
		t.Fatalf("second segment must be preserved on refusal: %v", err)
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 2 {
		t.Fatalf("visible records = %d, want 2 (DB untouched)", len(visible))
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

// TestMergeMarkerConvergesWithoutRepasting 钉住标记收敛：标记存在且首段当前
// 大小 != original_size（说明上次已替换成功）时，不跑 ffmpeg、不 CreateFile
// 首段，只补 DB 事务 + 删余段 + 删标记。
func TestMergeMarkerConvergesWithoutRepasting(t *testing.T) {
	backend := &fakeMergeBackend{sizes: map[string]int64{
		"cam/a.mp4": 999,
		"cam/b.mp4": 1,
	}}
	task, db, runner := newObjectMergeTask(t, backend, nil, false)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})
	putMarker(t, backend, "cam/a.mp4", segmentMergeMarker{
		OriginalSize: 1, Segments: markerSegments(segs), ExpectedDuration: 8,
	})

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("mergeAndReplace: %v", err)
	}
	if len(runner.inputs) != 0 {
		t.Fatalf("ffmpeg must not run when a previous merge is detected: %v", runner.inputs)
	}
	if n := countExactCalls(backend.calls, "create:cam/a.mp4"); n != 0 {
		t.Fatalf("first segment must not be uploaded again: %v", backend.calls)
	}
	if n := countExactCalls(backend.calls, "delete:cam/b.mp4"); n != 1 {
		t.Fatalf("remaining segment must be deleted after convergence: %v", backend.calls)
	}
	visible := visibleMergeRecords(t, db, streamPath)
	if len(visible) != 1 || visible[0].ID != segs[0].ID {
		t.Fatalf("visible records = %v, want only first segment", visible)
	}
	// duration 取标记里的 expected_duration（8s → 8000ms），而不是时间戳退化值（64s）。
	if visible[0].Duration != 8000 {
		t.Fatalf("duration = %d, want 8000ms from marker", visible[0].Duration)
	}
	if _, ok := backend.objects[markerPathFor("cam/a.mp4")]; ok {
		t.Fatal("marker must be removed after convergence")
	}
}

// TestMergeMarkerEqualRunsFullMerge 钉住标记 original_size 与首段当前大小相等时
// （上次崩在替换之前）继续走完整合并，而不是误判为已合并。
func TestMergeMarkerEqualRunsFullMerge(t *testing.T) {
	backend := &fakeMergeBackend{sizes: map[string]int64{
		"cam/a.mp4": 1,
		"cam/b.mp4": 1,
	}}
	task, db, runner := newObjectMergeTask(t, backend, nil, false)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})
	putMarker(t, backend, "cam/a.mp4", segmentMergeMarker{
		OriginalSize: 1, Segments: markerSegments(segs), ExpectedDuration: 8,
	})

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("mergeAndReplace: %v", err)
	}
	if len(runner.inputs) != 1 {
		t.Fatalf("ffmpeg runs = %d, want 1 when the first segment was not replaced", len(runner.inputs))
	}
	if n := countExactCalls(backend.calls, "create:cam/a.mp4"); n != 1 {
		t.Fatalf("first segment uploads = %d, want 1: %v", n, backend.calls)
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 1 {
		t.Fatalf("visible records = %d, want 1", len(visible))
	}
	if _, ok := backend.objects[markerPathFor("cam/a.mp4")]; ok {
		t.Fatal("marker must be removed after successful merge")
	}
}

// TestMergeMarkerWriteFailureAbandonsMerge 钉住标记写失败即放弃：返回错误、
// 不动首段、不跑 ffmpeg/下载、无删段。
func TestMergeMarkerWriteFailureAbandonsMerge(t *testing.T) {
	backend := &fakeMergeBackend{
		failCreatePath: markerPathFor("cam/a.mp4"),
		failCreateErr:  errors.New("marker write failed"),
	}
	task, db, runner := newObjectMergeTask(t, backend, nil, false)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})

	if err := task.mergeAndReplace(context.Background(), segs); err == nil {
		t.Fatal("expected marker write failure, got nil")
	}
	if len(runner.inputs) != 0 {
		t.Fatalf("ffmpeg must not run after marker write failure: %v", runner.inputs)
	}
	if n := countExactCalls(backend.calls, "download:cam/a.mp4"); n != 0 {
		t.Fatalf("no download expected after marker write failure: %v", backend.calls)
	}
	if n := countExactCalls(backend.calls, "create:cam/a.mp4"); n != 0 {
		t.Fatalf("first segment must not be touched: %v", backend.calls)
	}
	if n := countExactCalls(backend.calls, "delete:cam/b.mp4"); n != 0 {
		t.Fatalf("no segment delete expected: %v", backend.calls)
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 2 {
		t.Fatalf("visible records = %d, want 2 (DB untouched)", len(visible))
	}
}

// TestMergeMarkerSurvivesDBFailureAndConverges 钉住最关键的一条：
// 上传成功但 DB 事务失败时标记必须保留；紧接着再跑一次直接收敛，不能重复拼接。
//
// 这是收敛逻辑的单元级验证：直接驱动 mergeAndReplace。生产中该路径由 FIX-5 的
// 重登记触发——Go 收到 errMergeNotCommitted 后把同一窗口放回待合并表，看护 Tick
// 再入队执行（见 TestMergeTaskRequeuesWhenDBNotCommitted）。
func TestMergeMarkerSurvivesDBFailureAndConverges(t *testing.T) {
	backend := &fakeMergeBackend{
		sizes:        map[string]int64{"cam/a.mp4": 1, "cam/b.mp4": 1},
		uploadedSize: 999, // 首段上传后大小变化，模拟真实文件被替换
	}
	task, db, runner := newObjectMergeTask(t, backend, nil, false)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})

	const hookName = "test:fail_update_once"
	if err := db.Callback().Update().Before("gorm:update").Register(hookName, func(tx *gorm.DB) {
		tx.AddError(errors.New("injected update failure"))
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	if err := task.mergeAndReplace(context.Background(), segs); err == nil {
		t.Fatal("expected DB failure, got nil")
	}
	if _, ok := backend.objects[markerPathFor("cam/a.mp4")]; !ok {
		t.Fatal("marker must survive when the first segment was replaced but DB failed")
	}
	if err := db.Callback().Update().Remove(hookName); err != nil {
		t.Fatalf("remove callback: %v", err)
	}

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("second run should converge, got error: %v", err)
	}
	if len(runner.inputs) != 1 {
		t.Fatalf("ffmpeg runs = %d, want exactly 1 (second run must not repaste)", len(runner.inputs))
	}
	if n := countExactCalls(backend.calls, "create:cam/a.mp4"); n != 1 {
		t.Fatalf("first segment uploads = %d, want 1 (no repaste): %v", n, backend.calls)
	}
	visible := visibleMergeRecords(t, db, streamPath)
	if len(visible) != 1 || visible[0].ID != segs[0].ID {
		t.Fatalf("visible records = %v, want only first segment", visible)
	}
	if _, ok := backend.objects[markerPathFor("cam/a.mp4")]; ok {
		t.Fatal("marker must be removed after convergence")
	}
}

// TestMergeMarkerRemovedWhenFirstNotReplaced 钉住「本次未改动首段即失败」的清理：
// ffmpeg 失败后标记不得残留，否则下次会误判。
func TestMergeMarkerRemovedWhenFirstNotReplaced(t *testing.T) {
	backend := &fakeMergeBackend{}
	task, db, _ := newObjectMergeTask(t, backend, errors.New("ffmpeg boom"), false)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})

	if err := task.mergeAndReplace(context.Background(), segs); err == nil {
		t.Fatal("expected ffmpeg failure, got nil")
	}
	if _, ok := backend.objects[markerPathFor("cam/a.mp4")]; ok {
		t.Fatal("marker must be removed when the first segment was not replaced")
	}
	if n := countExactCalls(backend.calls, "delete:cam/b.mp4"); n != 0 {
		t.Fatalf("segment deletes = %d, want 0: %v", n, backend.calls)
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 2 {
		t.Fatalf("visible records = %d, want 2 (DB untouched)", len(visible))
	}
}

// TestMergeAndReplaceRowsAffectedZeroRollsBack 钉住 I2：首段行在收集后被并发
// 软删时，UPDATE 命中 0 行必须回滚，不得删除任何对象或其余行；首段已被替换，
// 因此标记必须保留供下次收敛。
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
	if n := countExactCalls(backend.calls, "delete:cam/b.mp4"); n != 0 {
		t.Fatalf("segment deletes = %d, want 0 after rollback: %v", n, backend.calls)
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
	if _, ok := backend.objects[markerPathFor("cam/a.mp4")]; !ok {
		t.Fatal("marker must survive after the first segment was replaced")
	}
}

// TestMergeAndReplaceDBFailureSkipsDeletes 钉住「DB 事务先于删除对象」：
// 注入 UPDATE 失败后，不得产生任何段删除调用，DB 行保持原样。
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
	if n := countExactCalls(backend.calls, "delete:cam/b.mp4"); n != 0 {
		t.Fatalf("segment deletes = %d, want 0 when DB transaction fails: %v", n, backend.calls)
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 2 {
		t.Fatalf("visible records = %d, want 2 (transaction rolled back)", len(visible))
	}
	if _, ok := backend.objects[markerPathFor("cam/a.mp4")]; !ok {
		t.Fatal("marker must survive DB failure after replacement")
	}
}

// TestMergeLocalFFmpegFailureKeepsOriginals 钉住本地分支的两点：
// ① inputs 经过排序后按 start_time 升序传入 ffmpeg；② ffmpeg 失败时目标文件
// 内容原封不动（没有 CreateFile/O_TRUNC，rename 也没发生），标记被清理。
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
	if _, err := os.Stat(markerPathFor(seg1)); !os.IsNotExist(err) {
		t.Fatalf("marker must be removed when the first segment was not replaced (err = %v)", err)
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 2 {
		t.Fatalf("visible records = %d, want 2 (DB untouched)", len(visible))
	}
}

func TestDurationMillisTruncates(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want uint32
	}{
		{-time.Millisecond, 0},
		{0, 0},
		{500 * time.Microsecond, 0},
		{7*time.Second + 999*time.Millisecond, 7999},
		{8 * time.Second, 8000},
		{time.Duration(^uint32(0))*time.Millisecond + time.Millisecond, ^uint32(0)},
	}
	for _, tc := range cases {
		if got := durationMillis(tc.in); got != tc.want {
			t.Errorf("durationMillis(%v) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// TestMergeDurationWritesMillis 显式钉住 A1：两段各 30 分钟，写入
// record_streams.duration 必须是 3600000（毫秒），不是 3600（秒）。
func TestMergeDurationWritesMillis(t *testing.T) {
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	segs := []m7s.RecordStream{
		{StartTime: base, EndTime: base.Add(30 * time.Minute)},
		{StartTime: base.Add(time.Hour), EndTime: base.Add(90 * time.Minute)},
	}
	if got := durationMillis(expectedMergedDuration(segs)); got != 3600000 {
		t.Fatalf("durationMillis(2x30min) = %d, want 3600000 ms", got)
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

// TestMergeMarkerConvergenceKeepsSegmentsAddedAfterMerge 钉住 N-C1：段集合在
// 「上次替换成功、DB 失败」之后又扩张（A,B → A,B,C）时，收敛只能处理标记覆盖的
// A/B，绝不能删除从未被合并进首段的 C 的行与对象。
func TestMergeMarkerConvergenceKeepsSegmentsAddedAfterMerge(t *testing.T) {
	backend := &fakeMergeBackend{
		sizes:   map[string]int64{"cam/a.mp4": 999, "cam/b.mp4": 1, "cam/c.mp4": 1},
		objects: map[string][]byte{"cam/c.mp4": []byte("never merged content")},
	}
	task, db, runner := newObjectMergeTask(t, backend, nil, false)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4", "cam/c.mp4"})
	putMarker(t, backend, "cam/a.mp4", segmentMergeMarker{
		OriginalSize: 1, Segments: markerSegments(segs[:2]), ExpectedDuration: 8,
	})

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("mergeAndReplace: %v", err)
	}
	if len(runner.inputs) != 0 {
		t.Fatalf("ffmpeg must not run during convergence: %v", runner.inputs)
	}
	if n := countExactCalls(backend.calls, "create:cam/a.mp4"); n != 0 {
		t.Fatalf("first segment must not be re-uploaded: %v", backend.calls)
	}
	if n := countExactCalls(backend.calls, "delete:cam/b.mp4"); n != 1 {
		t.Fatalf("marker-covered segment B must be deleted exactly once: %v", backend.calls)
	}
	if n := countExactCalls(backend.calls, "delete:cam/c.mp4"); n != 0 {
		t.Fatalf("segment C was never merged and must not be deleted: %v", backend.calls)
	}
	if _, ok := backend.objects["cam/c.mp4"]; !ok {
		t.Fatal("segment C object must survive convergence")
	}
	if _, ok := backend.objects[markerPathFor("cam/a.mp4")]; ok {
		t.Fatal("marker must be removed after successful convergence")
	}

	visible := visibleMergeRecords(t, db, streamPath)
	if len(visible) != 2 {
		t.Fatalf("visible records = %v, want first and C only", visible)
	}
	first, third := visible[0], visible[1]
	if first.ID != segs[0].ID {
		t.Fatalf("visible first ID = %d, want %d", first.ID, segs[0].ID)
	}
	if first.Duration != 8000 {
		t.Fatalf("first duration = %d, want 8000ms from marker", first.Duration)
	}
	if !first.EndTime.Equal(segs[1].EndTime) {
		t.Fatalf("first end_time = %v, want marker last end_time %v", first.EndTime, segs[1].EndTime)
	}
	if third.ID != segs[2].ID {
		t.Fatalf("visible third ID = %d, want untouched segment C %d", third.ID, segs[2].ID)
	}
	if third.Duration != 0 || !third.EndTime.Equal(segs[2].EndTime) {
		t.Fatalf("segment C row was modified: duration=%d end_time=%v", third.Duration, third.EndTime)
	}
}

// TestMergeMarkerMismatchedFirstSegmentIsIgnored 钉住收敛的身份前置条件：
// 标记首段 ID 与当前首段不一致时零写操作——不合并、不删段、不删标记、不改 DB，
// 返回 nil（不升级成告警）。
func TestMergeMarkerMismatchedFirstSegmentIsIgnored(t *testing.T) {
	backend := &fakeMergeBackend{sizes: map[string]int64{"cam/a.mp4": 999, "cam/b.mp4": 1}}
	task, db, runner := newObjectMergeTask(t, backend, nil, false)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})
	marker := segmentMergeMarker{OriginalSize: 1, Segments: markerSegments(segs), ExpectedDuration: 8}
	marker.Segments[0].ID = segs[0].ID + 1000
	putMarker(t, backend, "cam/a.mp4", marker)

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("identity mismatch must be a silent skip, got error: %v", err)
	}
	if len(runner.inputs) != 0 {
		t.Fatalf("ffmpeg must not run: %v", runner.inputs)
	}
	for _, prefix := range []string{"create:", "finalize:", "delete:"} {
		if idx := callIndex(backend.calls, prefix); idx >= 0 {
			t.Fatalf("unexpected write call %q in %v", backend.calls[idx], backend.calls)
		}
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 2 {
		t.Fatalf("visible records = %d, want 2 (DB untouched)", len(visible))
	}
	if _, ok := backend.objects[markerPathFor("cam/a.mp4")]; !ok {
		t.Fatal("marker must be left untouched when identity cannot be verified")
	}
}

// TestMergeMarkerLegacyFormatIsIgnored 钉住旧格式（只有 segment_ids）标记：
// 无法核对身份 → 保守处理，零写操作。
func TestMergeMarkerLegacyFormatIsIgnored(t *testing.T) {
	backend := &fakeMergeBackend{sizes: map[string]int64{"cam/a.mp4": 999, "cam/b.mp4": 1}}
	task, db, runner := newObjectMergeTask(t, backend, nil, false)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})
	// 旧格式：segment_ids 指明段身份，但新实现不再信任它。
	putRawMarker(t, backend, "cam/a.mp4",
		`{"original_size":1,"segment_ids":[`+jsonID(segs[0].ID)+`,`+jsonID(segs[1].ID)+`],"expected_duration":8}`)

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("legacy marker must be a silent skip, got error: %v", err)
	}
	if len(runner.inputs) != 0 {
		t.Fatalf("ffmpeg must not run: %v", runner.inputs)
	}
	for _, prefix := range []string{"create:", "finalize:", "delete:"} {
		if idx := callIndex(backend.calls, prefix); idx >= 0 {
			t.Fatalf("unexpected write call %q in %v", backend.calls[idx], backend.calls)
		}
	}
	if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 2 {
		t.Fatalf("visible records = %d, want 2 (DB untouched)", len(visible))
	}
	if _, ok := backend.objects[markerPathFor("cam/a.mp4")]; !ok {
		t.Fatal("legacy marker must be left untouched")
	}
}

func jsonID(id uint) string {
	return strconv.FormatUint(uint64(id), 10)
}

// TestMergeConvergenceRowsAffectedZeroKeepsMarker 钉住收敛路径同样检查 RowsAffected：
// 首段行已被并发软删时 UPDATE 命中 0 行必须回滚，保留标记、不删任何对象。
func TestMergeConvergenceRowsAffectedZeroKeepsMarker(t *testing.T) {
	backend := &fakeMergeBackend{sizes: map[string]int64{"cam/a.mp4": 999, "cam/b.mp4": 1}}
	task, db, _ := newObjectMergeTask(t, backend, nil, false)
	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})
	putMarker(t, backend, "cam/a.mp4", segmentMergeMarker{
		OriginalSize: 1, Segments: markerSegments(segs), ExpectedDuration: 8,
	})
	if err := db.Delete(&m7s.RecordStream{}, segs[0].ID).Error; err != nil {
		t.Fatalf("soft delete first row: %v", err)
	}

	if err := task.mergeAndReplace(context.Background(), segs); err == nil {
		t.Fatal("expected rollback error when the first row is gone, got nil")
	}
	if n := countExactCalls(backend.calls, "delete:cam/b.mp4"); n != 0 {
		t.Fatalf("segment deletes = %d, want 0 after convergence rollback: %v", n, backend.calls)
	}
	if _, ok := backend.objects[markerPathFor("cam/a.mp4")]; !ok {
		t.Fatal("marker must survive a convergence rollback")
	}
}

// TestMergeSkipsEmptyFirstSegment 钉住首段 size 0：合并必然产不出可用内容，
// 直接 Warn + 返回 nil。此时标记语义退化（0 与任何非 0 都会被误判为已替换），
// 因此有标记时也必须不动它。
func TestMergeSkipsEmptyFirstSegment(t *testing.T) {
	t.Run("without marker", func(t *testing.T) {
		backend := &fakeMergeBackend{sizes: map[string]int64{"cam/a.mp4": 0, "cam/b.mp4": 1}}
		task, db, runner := newObjectMergeTask(t, backend, nil, false)
		const streamPath = "cam/obj"
		segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})

		if err := task.mergeAndReplace(context.Background(), segs); err != nil {
			t.Fatalf("empty first segment must be a silent skip, got error: %v", err)
		}
		if len(runner.inputs) != 0 {
			t.Fatalf("ffmpeg must not run: %v", runner.inputs)
		}
		for _, prefix := range []string{"create:", "finalize:", "delete:"} {
			if idx := callIndex(backend.calls, prefix); idx >= 0 {
				t.Fatalf("unexpected write call %q in %v", backend.calls[idx], backend.calls)
			}
		}
		if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 2 {
			t.Fatalf("visible records = %d, want 2 (DB untouched)", len(visible))
		}
	})

	t.Run("with marker", func(t *testing.T) {
		backend := &fakeMergeBackend{sizes: map[string]int64{"cam/a.mp4": 0, "cam/b.mp4": 1}}
		task, db, runner := newObjectMergeTask(t, backend, nil, false)
		const streamPath = "cam/obj"
		segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})
		putMarker(t, backend, "cam/a.mp4", segmentMergeMarker{
			OriginalSize: 1, Segments: markerSegments(segs), ExpectedDuration: 8,
		})

		if err := task.mergeAndReplace(context.Background(), segs); err != nil {
			t.Fatalf("empty first segment must be a silent skip, got error: %v", err)
		}
		if len(runner.inputs) != 0 {
			t.Fatalf("ffmpeg must not run: %v", runner.inputs)
		}
		if _, ok := backend.objects[markerPathFor("cam/a.mp4")]; !ok {
			t.Fatal("degenerate size-0 marker must be left untouched")
		}
		if visible := visibleMergeRecords(t, db, streamPath); len(visible) != 2 {
			t.Fatalf("visible records = %d, want 2 (DB untouched)", len(visible))
		}
	})
}

// newLocalSidecarMerge 搭一个本地合并场景：两段内容很小的文件 + 注入 fake runner
// （产物足够通过大小兜底校验），便于观察 sidecar 清理而不依赖真实 ffmpeg。
func newLocalSidecarMerge(t *testing.T) (*SegmentMergeTask, *gorm.DB, *storage.LocalStorage, []m7s.RecordStream, string, string) {
	t.Helper()
	root := t.TempDir()
	seg1 := filepath.Join(root, "seg1.mp4")
	seg2 := filepath.Join(root, "seg2.mp4")
	if err := os.WriteFile(seg1, []byte("ab"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(seg2, []byte("cd"), 0o644); err != nil {
		t.Fatal(err)
	}
	local, err := storage.NewLocalStorage(map[string]any{"path": root})
	if err != nil {
		t.Fatalf("new local storage: %v", err)
	}
	db := newSegmentMergeTestDB(t)
	segs := insertMergeRecords(t, db, "cam/local", "local", []string{"seg1.mp4", "seg2.mp4"})
	runner := &fakeMergeRunner{backend: &fakeMergeBackend{}}
	task := newLocalMergeTask(t, db, local, runner)
	return task, db, local, segs, seg1, seg2
}

// TestMergeLocalRemovesSegmentSidecars 钉住 M9：正常合并成功后清理首段与余段
// 遗留的 .m7sidx / .m7sidx.recovering / .m7sidx.failed，否则启动恢复会按旧索引
// 为同一路径再插一行（余段的对象与 DB 行已删，残留 sidecar 会凭空复活一条记录）；
// .failed 虽不再重试，同样是已删除段的孤儿产物，必须一并清掉。
func TestMergeLocalRemovesSegmentSidecars(t *testing.T) {
	task, db, _, segs, seg1, seg2 := newLocalSidecarMerge(t)
	for _, base := range []string{seg1, seg2} {
		for _, suffix := range []string{".m7sidx", ".m7sidx.recovering", ".m7sidx.failed"} {
			if err := os.WriteFile(base+suffix, []byte("idx"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("mergeAndReplace: %v", err)
	}
	for _, base := range []string{seg1, seg2} {
		for _, suffix := range []string{".m7sidx", ".m7sidx.recovering", ".m7sidx.failed"} {
			if _, err := os.Stat(base + suffix); !os.IsNotExist(err) {
				t.Fatalf("sidecar %q must be removed (err = %v)", base+suffix, err)
			}
		}
	}
	if _, err := os.Stat(seg2); !os.IsNotExist(err) {
		t.Fatalf("second segment must be removed (err = %v)", err)
	}
	if visible := visibleMergeRecords(t, db, "cam/local"); len(visible) != 1 {
		t.Fatalf("visible records = %d, want 1", len(visible))
	}
}

// TestMergeLocalSidecarRemovalFailureIsBestEffort 钉住 sidecar 删除失败的降级：
// 只 Warn，合并本身仍然成功（删除不了 .m7sidx 目录不影响已生效的合并结果）。
func TestMergeLocalSidecarRemovalFailureIsBestEffort(t *testing.T) {
	task, db, _, segs, seg1, _ := newLocalSidecarMerge(t)
	sidecarDir := seg1 + ".m7sidx"
	if err := os.MkdirAll(filepath.Join(sidecarDir, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sidecarDir, "child", "keep"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("sidecar cleanup failure must not fail the merge: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sidecarDir, "child", "keep")); err != nil {
		t.Fatalf("non-empty sidecar dir must be left as-is (remove fails, merge continues): %v", err)
	}
	if marker := seg1 + mergeMarkerSuffix; fileExists(marker) {
		t.Fatalf("marker %q must be removed after successful merge", marker)
	}
	if visible := visibleMergeRecords(t, db, "cam/local"); len(visible) != 1 {
		t.Fatalf("visible records = %d, want 1", len(visible))
	}
}

// TestMergeConvergenceRemovesSegmentSidecars 钉住 N-4：收敛路径也要清理首段
// 遗留 sidecar（上次可能崩在 rename 与收尾之间）。
func TestMergeConvergenceRemovesSegmentSidecars(t *testing.T) {
	task, db, _, segs, seg1, seg2 := newLocalSidecarMerge(t)
	sidecar := seg1 + ".m7sidx"
	if err := os.WriteFile(sidecar, []byte("idx"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeLocalMarker(t, seg1+mergeMarkerSuffix, segmentMergeMarker{
		OriginalSize: 1, Segments: markerSegments(segs), ExpectedDuration: 8,
	})

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("merging a convergent marker must succeed: %v", err)
	}
	if got, err := os.ReadFile(seg1); err != nil || string(got) != "ab" {
		t.Fatalf("convergence must not rewrite the first segment: content=%q err=%v", got, err)
	}
	if _, err := os.Stat(seg2); !os.IsNotExist(err) {
		t.Fatalf("marker-covered second segment must be deleted (err = %v)", err)
	}
	if _, err := os.Stat(sidecar); !os.IsNotExist(err) {
		t.Fatalf("convergence must remove stale sidecar (err = %v)", err)
	}
	if fileExists(seg1 + mergeMarkerSuffix) {
		t.Fatal("marker must be removed after convergence")
	}
	visible := visibleMergeRecords(t, db, "cam/local")
	if len(visible) != 1 || visible[0].Duration != 8000 {
		t.Fatalf("visible records = %v, want one row with duration 8000ms", visible)
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// TestMergeLocalKeepSegmentsRetainsRemainingSidecars 钉住第二轮三轴 Minor：
// keepsegments=true 时余段对象被保留，其恢复 sidecar 也必须保留（否则被保留的
// 对象失去恢复索引）；首段已被合并产物替换，首段 sidecar 仍须清理。
func TestMergeLocalKeepSegmentsRetainsRemainingSidecars(t *testing.T) {
	task, _, _, segs, seg1, seg2 := newLocalSidecarMerge(t)
	task.queue.plugin.RecordConfig.AutoResume.Merge.KeepSegments = true
	for _, base := range []string{seg1, seg2} {
		if err := os.WriteFile(base+".m7sidx", []byte("idx"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("mergeAndReplace: %v", err)
	}
	if _, err := os.Stat(seg1 + ".m7sidx"); !os.IsNotExist(err) {
		t.Fatalf("first segment sidecar must be removed (err = %v)", err)
	}
	if _, err := os.Stat(seg2); err != nil {
		t.Fatalf("keepsegments=true must keep the remaining segment object: %v", err)
	}
	if _, err := os.Stat(seg2 + ".m7sidx"); err != nil {
		t.Fatalf("keepsegments=true must keep the remaining segment sidecar: %v", err)
	}
}
