# 录制多段自动合并（segment merge）实施计划

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `mp4.record.autoresume` 开启后，断流续录产生的多段录像在录制意图结束时用 ffmpeg concat 合并为单文件，覆盖首段对象，并清理其余段，使 S3 上只留一个可播放文件。

**Architecture:** 合并走"先上传后合并"（B 方案）：各段保持现有流程独立上传 S3；autoresume 意图结束（duration 到期 / 显式 stop / 等流超时）时，按 `stream_path + created_at 窗口` 从 `record_streams` 收集该次录制的段，串行排队执行「等待段就绪 → 下载到本地临时目录 → `ffmpeg -f concat -c copy` → 上传合并文件覆盖首段对象键 → 删除其余段对象与 DB 行」。任何一步失败都降级为保留原多段，只告警不阻断。

**Tech Stack:** Go 1.x、gotask（`github.com/eanfs/gotask`）、gorm/SQLite、AWS SDK v2（S3）、ffmpeg（容器镜像 `intetech/ffmpeg` 已内置）。

**Spec:** 见本文件「Design Decisions」一节（brainstorming 中确认的 B 方案）。

## Design Decisions

- **合并输出对象键 = 第一段的 `file_path`**，即调用方 `/mp4/api/start` 请求里的 fileName。合并后 S3 上只存这一个键，its-server 按 fileName 取到的就是完整视频，不需要感知分段。
- **段间缺口压掉**：concat 按文件顺序拼接，断网期间的空白不保留（文件时长 = 各段时长之和，时间轴连续但与真实时间有偏差）。
- **`-c copy` 不转码**；编码参数不一致时 ffmpeg 退出非 0，做降级（保留多段 + 告警），不自动转码。
- **仅处理 `storageType` 一致且非空的段**；段数 < 2 直接跳过。
- **失败不重试（v1）**：合并失败保留原段，告警 `RaiseUploadAlarm`。进程在合并中途崩溃同样降级为多段——不做持久化合并队列。
- **串行执行**：合并任务跑在 `task.Work` 队列里，一次只处理一个流，避免多路同时下载/拼接挤占录制写盘 IO。
- **local 存储也支持合并**（本地文件直接拼、原地替换），但主场景是 S3。

## Global Constraints

- 任务系统：用 `task.Work`（持久队列）承载合并队列，`task.Task` 承载单次合并；禁止裸 goroutine。
- 只在 `Run()`/`Start()` 里做非阻塞初始化，阻塞工作（下载、ffmpeg）必须在 `Run()` 中同步执行但由 `Work` 队列串行保证不阻塞事件循环——实际实现为 `task.Task` 的 `Run()`，其父 Job 是该 Work。
- FFmpeg 调用必须带 context 超时（配置项，默认 30m），并 `cmd.Wait()` 收集 stderr 尾部用于告警。
- 所有日志用 `t.Info/Warn/Error`，key-value 形式。
- 新配置项必须小写 YAML 键，带 `default:"..."` 与 `desc:"..."`。
- 变更后至少 `gofmt -w <files>`、`go test ./plugin/mp4/ ./pkg/storage/ -count=1`。
- 不得引入新的外部 Go 依赖。

## Review Focus

1. **its-server 已同步的段记录被删除**：合并后删除其余段的 `record_streams` 行，若 its-server 已通过列表接口拉过这些段，其侧可能残留指向已删对象的记录。合并必须只删「本次意图窗口内」的行，且删除前确认对象已合并完成。
2. **段参数不一致**：断网期间若摄像头切换分辨率/编码，concat 失败。必须降级保留多段并告警，绝不能删任何原段。
3. **合并中途崩溃**：意图已删除、合并未完成 → 永久停留多段。v1 接受该降级，但不得留下"半删"状态（先上传合并文件成功，才能删原段；顺序不可颠倒）。
4. **临时磁盘空间**：下载全部段到本地临时目录，峰值 = 整场录像大小。必须在下载前检查可用空间（至少 1.2 倍），不足则跳过合并并告警。
5. **合并 IO 与录制抢盘**：多路同时到达意图结束点时，串行队列 + 单流一次只下载一个段，避免并发下载。

---

## File Structure

| 文件 | 责任 |
|---|---|
| `pkg/storage/storage.go` | 新增可选接口 `Downloader`（下载对象到指定本地路径） |
| `pkg/storage/s3.go` | 实现 `DownloadTo` |
| `pkg/storage/local.go` | 实现 `DownloadTo` |
| `plugin/mp4/segment_merge.go` | 段收集（DB 查询）、合并判据、产物替换（覆盖首段对象、删其余对象与行） |
| `plugin/mp4/segment_merge_ffmpeg.go` | ffmpeg concat 执行器（可注入 runner） |
| `plugin/mp4/segment_merge_task.go` | `SegmentMergeQueue`（task.Work）+ `SegmentMergeTask`（task.Task） |
| `plugin/mp4/auto_resume.go` | 意图 `giveUp` 时触发合并；意图记录 `since` 窗口起点 |
| `plugin/mp4/api.go` | `StopRecord` 清除意图时触发合并 |
| `plugin/mp4/index.go` | 配置项 `RecordConfig.AutoResume.Merge`；启动时注册合并队列 |
| `plugin/mp4/*_test.go` | 各任务对应测试 |

---

### Task 1: storage.Downloader 接口与实现

**Files:**
- Modify: `pkg/storage/storage.go`（接口定义）
- Modify: `pkg/storage/s3.go`（S3 实现）
- Modify: `pkg/storage/local.go`（local 实现）
- Test: `pkg/storage/download_test.go`

**Interfaces:**
- Consumes: 现有 `Storage` 接口、S3 `downloader` 字段
- Produces:
  ```go
  // Downloader 是 Storage 的可选能力：把对象下载到指定本地路径。
  type Downloader interface {
      DownloadTo(ctx context.Context, path, localPath string) error
  }
  ```

- [ ] **Step 1: 写失败测试（local）**

```go
func TestLocalStorageDownloadTo(t *testing.T) {
    dir := t.TempDir()
    src := filepath.Join(dir, "a.mp4")
    if err := os.WriteFile(src, []byte("hello"), 0o644); err != nil { t.Fatal(err) }
    st := &LocalStorage{Root: dir}
    dst := filepath.Join(t.TempDir(), "copy.mp4")
    if err := st.DownloadTo(context.Background(), "a.mp4", dst); err != nil { t.Fatalf("DownloadTo: %v", err) }
    got, _ := os.ReadFile(dst)
    if string(got) != "hello" { t.Fatalf("content = %q", got) }
}
```

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./pkg/storage -run TestLocalStorageDownloadTo -count=1`
Expected: FAIL（`DownloadTo` 未定义）

- [ ] **Step 3: 实现接口与 local/S3 方法**

`storage.go` 加 `Downloader` 接口（放在 `Discarder` 旁，注释写明"可选能力，调用方用类型断言"）。
`local.go`：`func (s *LocalStorage) DownloadTo(ctx context.Context, path, localPath string) error` —— 打开源文件、创建目标、`io.Copy`，源不存在返回 `ErrFileNotFound`。
`s3.go`：`func (s *S3Storage) DownloadTo(ctx context.Context, path, localPath string) error` —— 与现有 `downloadToTemp()` 同构，但写入 `localPath`（`os.Create(localPath)` + `s.downloader.DownloadWithContext`），失败时删除半成品并映射 `ErrFileNotFound`。

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./pkg/storage -run TestLocalStorageDownloadTo -count=1` 与 `go build -tags s3 ./pkg/storage/`
Expected: PASS / 编译通过

- [ ] **Step 5: Commit**

```bash
git add pkg/storage/storage.go pkg/storage/local.go pkg/storage/s3.go pkg/storage/download_test.go
git commit -m "feat(storage): 新增 Downloader 可选接口，支持对象下载到指定路径"
```

---

### Task 2: 段收集与合并判据

**Files:**
- Create: `plugin/mp4/segment_merge.go`
- Test: `plugin/mp4/segment_merge_test.go`

**Interfaces:**
- Consumes: `m7s.RecordStream`（根包）、`*gorm.DB`
- Produces:
  ```go
  // collectMergeSegments 返回 since 之后、指定流、已定稿（end_time 非空）的 mp4 录像段，按开始时间升序。
  func collectMergeSegments(db *gorm.DB, streamPath string, since time.Time) ([]m7s.RecordStream, error)

  // shouldMerge 判定一组段是否需要合并：>=2 段、storage_type 一致且非空、file_path 非空。
  func shouldMerge(segs []m7s.RecordStream) bool
  ```

- [ ] **Step 1: 写失败测试**

```go
func TestCollectMergeSegmentsFiltersWindowAndStream(t *testing.T) {
    db := newTestDB(t) // 现有测试辅助：sqlite 内存库 + AutoMigrate(&m7s.RecordStream{})
    since := time.Now().Add(-time.Hour)
    insert := func(sp, fp, st string, start time.Time, end time.Time) {
        db.Create(&m7s.RecordStream{StreamPath: sp, FilePath: fp, StorageType: st, StartTime: start, EndTime: end})
    }
    insert("cam/a", "a/1.mp4", "s3", since.Add(time.Minute), since.Add(2*time.Minute))
    insert("cam/a", "a/2.mp4", "s3", since.Add(3*time.Minute), since.Add(4*time.Minute))
    insert("cam/a", "a/old.mp4", "s3", since.Add(-time.Hour), since.Add(-59*time.Minute)) // 窗口外
    insert("cam/b", "b/1.mp4", "s3", since.Add(time.Minute), since.Add(2*time.Minute))    // 别的流
    insert("cam/a", "a/pending.mp4", "s3", since.Add(5*time.Minute), time.Time{})         // 未定稿

    segs, err := collectMergeSegments(db, "cam/a", since)
    if err != nil { t.Fatal(err) }
    if len(segs) != 2 { t.Fatalf("len = %d, want 2", len(segs)) }
    if segs[0].FilePath != "a/1.mp4" || segs[1].FilePath != "a/2.mp4" { t.Fatalf("order = %v", segs) }
}

func TestShouldMergeRequiresTwoConsistentSegments(t *testing.T) {
    mk := func(fp, st string) m7s.RecordStream { return m7s.RecordStream{FilePath: fp, StorageType: st} }
    cases := []struct{ name string; segs []m7s.RecordStream; want bool }{
        {"single", []m7s.RecordStream{mk("a.mp4", "s3")}, false},
        {"two same", []m7s.RecordStream{mk("a.mp4", "s3"), mk("b.mp4", "s3")}, true},
        {"mixed storage", []m7s.RecordStream{mk("a.mp4", "s3"), mk("b.mp4", "local")}, false},
        {"empty storage", []m7s.RecordStream{mk("a.mp4", ""), mk("b.mp4", "")}, false},
        {"empty path", []m7s.RecordStream{mk("", "s3"), mk("b.mp4", "s3")}, false},
    }
    for _, tc := range cases {
        if got := shouldMerge(tc.segs); got != tc.want { t.Errorf("%s: %v, want %v", tc.name, got, tc.want) }
    }
}
```

- [ ] **Step 2: 运行确认失败**

Run: `go test ./plugin/mp4 -run 'TestCollectMergeSegments|TestShouldMerge' -count=1`
Expected: FAIL（未定义）

- [ ] **Step 3: 实现**

`collectMergeSegments`：`db.Where("stream_path = ? AND type = ? AND created_at >= ? AND end_time IS NOT NULL", streamPath, "mp4", since).Order("start_time").Find(&segs)`。
`shouldMerge`：按测试中的四条判据实现。

- [ ] **Step 4: 运行确认通过**

Run: `go test ./plugin/mp4 -run 'TestCollectMergeSegments|TestShouldMerge' -count=1`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add plugin/mp4/segment_merge.go plugin/mp4/segment_merge_test.go
git commit -m "feat(mp4): 新增录制段收集与合并判据"
```

---

### Task 3: ffmpeg concat 执行器

**Files:**
- Create: `plugin/mp4/segment_merge_ffmpeg.go`
- Test: `plugin/mp4/segment_merge_ffmpeg_test.go`

**Interfaces:**
- Consumes: 无
- Produces:
  ```go
  // mergeRunner 抽象 ffmpeg 调用，便于单测注入。
  type mergeRunner interface {
      run(ctx context.Context, inputs []string, output string) error
  }
  type ffmpegRunner struct{ path string }
  func (r ffmpegRunner) run(ctx context.Context, inputs []string, output string) error
  ```

- [ ] **Step 1: 写失败测试（真实 ffmpeg 集成）**

```go
func TestFFmpegRunnerConcatenatesSegments(t *testing.T) {
    if _, err := exec.LookPath("ffmpeg"); err != nil { t.Skip("ffmpeg not installed") }
    dir := t.TempDir()
    src := filepath.Join(dir, "src.mp4")
    // 用 lavfi 生成 8 秒源，切两段（各自从 0 计时，模拟独立录制）
    run(t, "ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25",
        "-t", "8", "-c:v", "libx264", "-pix_fmt", "yuv420p", src)
    seg1, seg2 := filepath.Join(dir, "seg1.mp4"), filepath.Join(dir, "seg2.mp4")
    run(t, "ffmpeg", "-v", "error", "-y", "-i", src, "-t", "4", "-c", "copy", "-reset_timestamps", "1", seg1)
    run(t, "ffmpeg", "-v", "error", "-y", "-ss", "4", "-i", src, "-t", "4", "-c", "copy", "-reset_timestamps", "1", seg2)

    out := filepath.Join(dir, "out.mp4")
    if err := (ffmpegRunner{path: "ffmpeg"}).run(context.Background(), []string{seg1, seg2}, out); err != nil {
        t.Fatalf("run: %v", err)
    }
    // ffprobe 校验时长 ≈ 8s（±0.5s）
    ...
}
```

- [ ] **Step 2: 运行确认失败**

Run: `go test ./plugin/mp4 -run TestFFmpegRunnerConcatenatesSegments -count=1`
Expected: FAIL（ffmpegRunner 未定义）

- [ ] **Step 3: 实现 ffmpegRunner**

写 `list.txt`（每行 `file '<abs path>'`，单引号转义 `'` 为 `'\''`），执行：
`exec.CommandContext(ctx, r.path, "-v", "error", "-y", "-f", "concat", "-safe", "0", "-i", listPath, "-c", "copy", "-movflags", "+faststart", output)`。
失败时返回 `fmt.Errorf("ffmpeg concat: %w: %s", err, tail(stderr, 512))`。

- [ ] **Step 4: 运行确认通过**

Run: `go test ./plugin/mp4 -run TestFFmpegRunnerConcatenatesSegments -count=1`
Expected: PASS（无 ffmpeg 时 SKIP）

- [ ] **Step 5: Commit**

```bash
git add plugin/mp4/segment_merge_ffmpeg.go plugin/mp4/segment_merge_ffmpeg_test.go
git commit -m "feat(mp4): 新增 ffmpeg concat 合并执行器"
```

---

### Task 4: 合并队列与任务（Work + Task）

**Files:**
- Create: `plugin/mp4/segment_merge_task.go`
- Test: `plugin/mp4/segment_merge_task_test.go`

**Interfaces:**
- Consumes: Task 2 的 `collectMergeSegments`/`shouldMerge`，Task 3 的 `mergeRunner`
- Produces:
  ```go
  type mergeRequest struct {
      streamPath string
      since      time.Time
      storage    storage.Storage
  }
  // SegmentMergeQueue 是 task.Work 队列，启动时 AddTask 到 Server。
  type SegmentMergeQueue struct {
      task.Work
      plugin *MP4Plugin
      runner mergeRunner
  }
  func (q *SegmentMergeQueue) Enqueue(req mergeRequest)
  ```

- [ ] **Step 1: 写失败测试**

测试 `enqueue` 判据（段数不足不排队）：注入 fake `collectMergeSegments` 结果，断言 `Enqueue` 只有在 `shouldMerge` 为真时向 Work 队列添加任务。可用可注入的 `collect func(...)` 字段。

- [ ] **Step 2: 运行确认失败**

Run: `go test ./plugin/mp4 -run TestMergeQueueEnqueue -count=1`

- [ ] **Step 3: 实现队列与任务骨架**

`SegmentMergeQueue.Enqueue`：调用 collect → shouldMerge → `q.AddTask(&SegmentMergeTask{...}, q.Logger)`；不加锁的重复排队用 `sync.Map` 按 streamPath 去重（同一流合并中不重复入队）。

- [ ] **Step 4: 运行确认通过**

- [ ] **Step 5: Commit**

```bash
git commit -m "feat(mp4): 新增录制段合并队列"
```

---

### Task 5: 合并执行与产物替换

**Files:**
- Modify: `plugin/mp4/segment_merge.go`（追加 `mergeAndReplace`）
- Modify: `plugin/mp4/segment_merge_task.go`（`SegmentMergeTask.Run`）
- Test: `plugin/mp4/segment_merge_replace_test.go`

**Interfaces:**
- Consumes: Task 1 `storage.Downloader`、Task 2/3
- Produces:
  ```go
  // mergeAndReplace 执行下载→拼接→上传覆盖首段→删除其余段对象→更新 DB。
  func (t *SegmentMergeTask) mergeAndReplace(ctx context.Context, segs []m7s.RecordStream) error
  ```

- [ ] **Step 1: 写失败测试（local 端到端）**

用 local storage + 两段真实 mp4（lavfi 生成），断言：合并后首段路径的内容时长 ≈ 两段之和、其余段文件被删除、DB 只剩首段行且 duration 更新。

- [ ] **Step 2: 运行确认失败**

- [ ] **Step 3: 实现 mergeAndReplace**

顺序（不可颠倒）：
1. 检查临时目录空间（`syscall.Statfs`，可用 < 段总大小×1.2 → 跳过并告警）
2. 逐段下载到 `tempdir/merge-<id>/seg-N.mp4`（用 `storage.Downloader`；不支持则跳过并告警）
3. `runner.run(ctx, inputs, merged)`
4. `storage.CreateFile(ctx, segs[0].FilePath)` → `io.Copy` 合并文件 → `Close()`（上传；覆盖首段对象）
5. 成功后：`storage.Delete` 其余各段对象
6. DB：`Update` 首段行 `end_time`/`duration`，`Delete` 其余行（软删）
7. 清理临时目录（defer）

任一步失败 → 清理临时文件、返回错误（Task 4 的 Run 捕获后 `RaiseUploadAlarm` 告警，不改动原段与 DB）。

- [ ] **Step 4: 运行确认通过**

Run: `go test ./plugin/mp4 -run TestMergeAndReplace -count=1`

- [ ] **Step 5: Commit**

- [ ] **Step 6: 端到端真机验证（.70）**

手动跑一次：录 60s → iptables 断网 40s → 恢复续录 60s → stop；确认 S3 上该流只剩一个对象、`ffprobe` 时长 ≈ 两段之和、DB 只剩一行。记录到计划的执行记录中。

---

### Task 6: 触发接入（giveUp / StopRecord / OnRecordTaskStopped）

**Files:**
- Modify: `plugin/mp4/auto_resume.go`（`resumeIntent` 增加 `since time.Time`；`giveUp` 分支入队）
- Modify: `plugin/mp4/api.go:882`（`StopRecord`）
- Modify: `plugin/mp4/index.go`（`Start` 中注册 `SegmentMergeQueue`）

**Interfaces:**
- Consumes: Task 4 的 `SegmentMergeQueue.Enqueue`
- Produces: 无对外接口

- [ ] **Step 1: 写失败测试**

测试 `autoResumeTickWith` 在 `resumeActionGiveUp` 时调用注入的 `enqueueMerge` 回调（`maxwait` 超时与 deadline 到期两条路径各一次）；`StopRecord` 清除意图时同样触发。

- [ ] **Step 2: 运行确认失败**

- [ ] **Step 3: 实现接入**

- `resumeIntent` 增加 `since`：`registerResumeIntent` 时设 `time.Now()`（作为段收集窗口起点）。
- `autoResumeTickWith` 增加参数 `enqueue func(streamPath string, since time.Time)`；在 `giveUp`（两种原因都）调用。
- `StopRecord`：`forgetResumeIntent` 返回 true 时，用意图里的 `since` 入队（需让 `forgetResumeIntent` 返回 `*resumeIntent` 而非 bool，或在删除前快照）。
- `index.go` Start：`p.AddTask(&SegmentMergeQueue{plugin: p, runner: ffmpegRunner{path: p.RecordConfig.AutoResume.Merge.FFmpegPath}})`。

- [ ] **Step 4: 运行确认通过**

Run: `go test ./plugin/mp4 -run 'TestAutoResume|TestStopRecord' -count=1`

- [ ] **Step 5: Commit**

---

### Task 7: 配置项、文档与部署模板

**Files:**
- Modify: `plugin/mp4/index.go`（`RecordConfig.AutoResume` 下新增 `Merge`）
- Modify: `/Users/lrc/Work/xde-installer/roles/monibuca/templates/monibuca-config-v5.yaml.j2`
- Modify: `CLAUDE.md`（已知行为）

**Interfaces:**
- Produces:
  ```go
  Merge struct {
      Enable        bool          `default:"true"  desc:"断流续录产生的多段在录制结束后合并为单文件上传"`
      FFmpegPath    string        `default:"ffmpeg" desc:"ffmpeg 可执行文件路径"`
      TempDir       string        `desc:"合并临时目录，空则用系统临时目录"`
      Timeout       time.Duration `default:"30m"   desc:"单次合并超时"`
      KeepSegments  bool          `default:"false" desc:"合并成功后是否保留原段对象（排障用）"`
  }
  ```

- [ ] **Step 1–4:** 配置项 + 单测（默认值解析断言）
- [ ] **Step 5: 部署模板**

xde-installer 模板在 `autoresume` 下补：
```yaml
      merge:
        enable: true
        timeout: 30m
```
（注明依赖 monibuca ≥ v5.4.1，旧镜像忽略。）

- [ ] **Step 6: Commit（两个仓库分别提交）**

---

## Self-Review

- **Spec 覆盖**：B 方案的三步（收集 → 拼接 → 替换）分别落在 Task 2/3/5；触发点覆盖 duration 到期、显式 stop、等流超时三种意图结束路径（Task 6）；配置与部署模板在 Task 7。
- **类型一致性**：`collectMergeSegments`、`shouldMerge`、`mergeRunner`、`SegmentMergeQueue.Enqueue`、`mergeAndReplace` 在各任务间签名一致。
- **Review Focus 对应测试**：段参数不一致 → Task 3 的失败路径（ffmpeg 非 0 退出）+ Task 5 的"失败不动原段"断言；半删状态 → Task 5 的顺序断言（先上传后删）；空间不足 → Task 5 的空间检查分支测试；its-server 残留 → 只删窗口内行（Task 2 的窗口过滤测试）。
- **比例**：计划未包含实现体，仅签名与测试断言。

## Known v1 Limitations

- 合并中途进程崩溃 → 保留多段，不自动重试。
- 不做跨节点合并（cluster 模式下段可能分布在不同节点，v1 只在段所在节点处理；跨节点场景需先经 relay/单节点录制）。
- 段间缺口压缩（时间轴不还原真实空档）。

## 实施偏差（终审修订）

计划正文保留原设计，以下为实现落地时与计划/初版实现的差异（终审裁定后定稿）：

- **fmp4 排除**：合并范围收窄为 `record.type: mp4`（progressive）。fmp4 的
  `end_time`/`duration` 在录制中被周期性推进，不能作为定稿信号，容器形态也与
  ffmpeg concat 产物不一致；`record.type: fmp4` 时不发生合并（升级说明需写明）。
- **待合并表（pendingMergeStore）**：意图结束不直接入队，而是登记
  `[since, until]` 窗口 + expected + deadline，由看护 Tick 周期重试到段数达标或
  `merge.settletimeout`。同一 streamPath 允许多场条目并存（每场一个窗口），
  合并中时保留条目等下一轮重试。
- **标记协议 v2**：`<首段>.merge.json` 记录 `original_size` + 每段
  `id/file_path/end_time` + `expected_duration`。收敛（首段大小 != original_size）
  只处理标记覆盖的段，标记与当前集合首段不匹配时记 Error 并跳过。
- **只实现 `Go()`**：合并是分钟级阻塞操作，必须走 gotask 的独立 goroutine；
  不得再补 `Run()`（gotask 同时见到 Run/Go 会先跑 Run 并 Stop）。任务 context
  随插件 dispose 取消，`Dispose` 最多等 30s 让 Go 退出。
- **全局串行**：新增 `merge.maxconcurrent`（默认 1）。gotask 的 Work 不是串行
  队列（每个子任务各起 goroutine），必须用信号量限制全局并发；同一流另由
  inflight 去重串行。磁盘空间检查在执行名额内进行。
- **expected 守卫 + 执行前复核**：窗口内段数必须与本次意图期望**严格相等**
  （多于 = 显式 fragment 分片链、上一场会话、同流另一路录制；少于 = 最后一段
  未定稿），否则跳过并 Warn；执行前用同一窗口/limit 重新收集，有序段 ID 与
  入队时不一致即放弃、不删任何对象，并把同一窗口重新登记（B2）。
  `fragment > 0` 的录制在登记阶段即显式跳过，不依赖段数判断。
  `created_at` 回看容差由 30s 收紧到 2s。
- **DB 未提交可收敛**：首段已替换但 DB 事务失败时返回可识别信号，任务把同一
  窗口重新登记到待合并表（deadline = now + settletimeout；settletimeout≤0 时
  按 1m），由 Tick 重试收敛；重登记最多 3 次、每次间隔 1 分钟（retryAfter 未到
  的条目保留但不处理），超限放弃并记 Error（带窗口与标记路径）交给人工；下载
  阶段失败（暂时性存储故障）同样重登记，其余失败不重登记。
- **存储加固放宽**：`isUnsafeStorageRoot` 只拒绝文件系统根，cwd 允许作为存储根
  （registry 未配置 `storage.local` 时的隐式默认）；根自身/空路径/`.`/`..` 仍由
  `objectRelPath`/`relativeWithin`/`isStorageRootTarget` 与 `os.Root` 拒绝。
- **可回收的临时目录泄漏**：上传失败保留临时目录改为 Error 日志（带 `tempDir`），
  队列注册时一次性清理超过 24h 的 `m7s-merge-*`。
- **ffmpeg 缺失的降级**：`Start` 时 `LookPath(Merge.FFmpegPath)` 失败只告警一次
  并整体关闭合并（不注册队列），不影响录制。

## 三轴评审后的守卫与单位修正（终审第二轮）

code-review / review-pr / simplify 三轴评审后按控制方裁定补齐以下守卫；全部
「守卫失败只跳过，绝不删任何行/对象」：

- **A1 `duration` 单位修正（Critical）**：`record_streams.duration` 是毫秒
  （录制路径写 `AbsTime.Milliseconds()`，恢复路径按 `duration * time.Millisecond`
  反推）。合并曾写入秒，列表时长会缩小 1000 倍；统一改为 `durationMillis`
  （整毫秒截断、负数归零、超出 uint32 饱和），标记里的 `expected_duration`
  仍是浮点秒（协议字段不变）。
- **A2 段归属守卫（Critical）**：`shouldMerge` 增加 `record_level != high`
  （事件录像不可自动删除）、编码字段非空且全等、同类目录；入队要求窗口内段数
  与录制意图期望**严格相等**（多于/少于都跳过），并追加「所有段落在本次录制
  输出目录（`baseDir`）下」的校验。执行前按同一窗口复核有序段 ID。
- **A3 实际编码参数校验**：对象分支下载后、本地分支替换前用 ffprobe 比对
  `codec_name/width/height/sample_rate/channels`；不一致即放弃（不写标记、不
  替换首段、不删余段、不改 DB）。ffprobe 缺失/解析失败只退化为编码字段比对，
  不阻断合并。
- **A4 标记身份核对**：`markerCoversFirstSegment` 同时比对首段 `id`、`file_path`
  与 `end_time`；收敛（`convergeMerge`）只删除标记覆盖且身份完全一致
  （`file_path` + `end_time`）的段，当前集合里标记之外的新段一律保留。
- **A5 收集排序**：`start_time ASC, id ASC`，同起始时间按 ID 稳定排序，保证
  合并顺序与标记顺序确定。
- **B1 活跃录制不抢跑**：看护 Tick 发现同流仍在录制时，仅在 deadline 到期时
  把该条目续到 `now + settletimeout`（settletimeout≤0 按 1m）并保留
  （不收集、不入队），续期次数上限 12；未到期时不续期、不计数。
- **B2 任务侧跳过必须重登记**：待合并条目在入队时已从表里删除，任务因「同流
  又在录制」或「段集合变化」跳过时必须把同一窗口重新登记，否则这一场合并
  静默永久丢失；重登记与「DB 未提交收敛」共用上限（3 次 × 1 分钟）。
- **B3 旧意图无条件 take**：覆盖旧意图时的 take + 待合并登记发生在
  `autoresume.enable` / `duration<=0` 早退之前——关闭自动续录不能让上一场
  已结束的录制丢掉合并机会。
- **B5 无合并能力不登记**：队列未注册（ffmpeg 缺失/注册被拒）时跳过待合并
  登记，避免条目到期后只剩一条放弃日志。
- **B7 恢复扫描跳过合并临时目录**：索引恢复的两处目录遍历都跳过
  `m7s-merge-*`，避免把合并中间产物当录像恢复。
- **C1 告警只给存储/DB 错误**：失败按阶段（download/produce/commit/delete）
  标注，只有存储层/DB 错误发 `AlarmStorageException` 且 description 带
  `stage=`；ffmpeg/ffprobe/编码参数/标记不匹配只记 Error 日志。
- **D1 磁盘空间检查可注入**：`GetDiskFreeBytes` 抽成队列的 `diskFree`，本地与
  对象分支各自有「空间不足时不写标记、不动首段」的用例；对象分支在创建临时
  目录后、任何下载之前检查。
- **E 存储接口收敛**：`LocalStorage.Delete` 委托 `DeleteFromStorageLevel(level=1)`；
  新增 `DeleteObject`（绝对路径走 `RemoveWithin`、相对路径按 level）与
  `DownloadToFromStorageLevel`；API 删除与合并删段共用同一入口；
  `ErrInvalidObjectPath` 映射为独立摘要，不再被报成「存储暂时不可用」。
- **F3 空窗口 clamp**：显式 cutoff 早于本场起点时取
  `until = it.since - segmentLookbackSlack - 1ns`（真正空窗口）；只 clamp 到
  `since` 仍会收进 `[since-容差, since)` 的段，前移到 `now` 则会收进新会话的段。
