# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

Monibuca is a high-performance streaming server framework written in Go. It's designed to be a modular, scalable platform for real-time audio/video streaming with support for multiple protocols including RTMP, RTSP, HLS, WebRTC, GB28181, and more.

## Development Commands

### Building and Running

**Basic Run (with SQLite):**
```bash
cd example/default
go run -tags sqlite main.go
```

**Build Tags:**
- `sqlite` - Enable SQLite database support
- `sqliteCGO` - Enable SQLite with CGO
- `mysql` - Enable MySQL database support
- `postgres` - Enable PostgreSQL database support
- `duckdb` - Enable DuckDB database support
- `disable_rm` - Disable memory pool
- `fasthttp` - Use fasthttp instead of net/http
- `taskpanic` - Enable panics for testing
- `s3` - Enable AWS S3 / MinIO storage backend
- `cos` - Enable Tencent Cloud COS storage backend
- `oss` - Enable Alibaba Cloud OSS storage backend
- `enable_buddy` - Enable buddy memory allocator

**Protocol Buffer Generation:**
```bash
# Must use scripts — never use raw protoc commands
sh scripts/protoc.sh              # Generate all proto files
sh scripts/protoc.sh plugin_name  # Generate specific plugin proto
```

Windows:
```powershell
.\scripts\protoc.bat
.\scripts\protoc.bat plugin_name
```

**Release Building:**
```bash
goreleaser build
```

**发版闭环链路(v5.3.5 实践定型,缺陷修复类发版照此执行;2026-10-12 起基线分支改为 main):**
根因确认 → 修复+回归钉测试 → 单元/压测(`-race` 全绿)→ 真机复现旧缺陷+验证修复 → PR(base=main)merge → tag → 多架构镜像 → 目标环境真机部署冒烟 → 清理测试容器/镜像/临时文件/凭证
- **分支约定(2026-10-12 起)**:`main` 是唯一集成分支与默认基线(GitHub default branch);**`develop` 已弃用**—— 冻结、不再接收合并,也不要再以它为 PR base 或从它切分支;新工作一律基于 `main`
- tag 格式 `v5.X.Y.YYMMDDHHMM`(如 `v5.3.7.2610121357`),打在 **main 的发版 merge commit** 上并推 origin
- 构建机 `172.16.12.82:/home/monibuca`:github 不通 → 用 git bundle 同步(`git bundle create ^<对端HEAD> main <tag>` → scp → 对端 fetch);非交互 shell 跑 `build_docker.sh` 需 `PATH=/usr/local/go/bin:$PATH GOPROXY=https://goproxy.cn,direct GOTOOLCHAIN=auto`;arm64 build 需 qemu binfmt(缺则报 `exec format error`,`docker run --privileged --rm tonistiigi/binfmt --install arm64` 一次性装好)
- 容器冒烟:镜像 CMD 期望 `/etc/monibuca/config.yaml`,最小配置仅需 `global.db.{dsn,dbtype}`;未登录 SWR 的机器用 `docker save | gzip` + ssh 管道 + `docker load` 送镜像(勿复制 docker 凭证);验证点=容器零重启、日志无 DB 错误、API 200,页大小敏感问题必须上真机(mac `Getpagesize()` 恒报 4096)

**Cross-compile (multi-arch, no CGO):**
- `CGO_ENABLED=0 GOOS=linux GOARCH={amd64,arm64} go build -tags "cluster sqlite s3" -o monibuca_${ARCH} ./example/cluster`
- `sqlite` tag = pure-Go `ncruces/go-sqlite3` (WASM) → cross-compiles incl. arm64 with no CGO (`sqliteCGO` = mattn/CGO variant; avoid for cross-builds)
- Multi-arch image: `./Dockerfile` copies pre-built `monibuca_${TARGETARCH}`; build with `docker buildx build --platform linux/amd64,linux/arm64`
- Push to Huawei SWR needs `--provenance=false --sbom=false` (SWR rejects buildkit attestation manifests → "Invalid image, fail to parse manifest.json"); `example/default/admin.zip` is fetched at build time, not in the repo

**Testing:**
```bash
go test ./...                                          # all tests
go test ./plugin/rtsp/pkg                              # single package
go test ./test -run '^TestRestart$' -count=1           # single test
go test ./pkg/util -bench . -run '^$'                  # benchmarks only
go test -race ./...                                    # race detector
```

**Lint / Static Analysis:**
```bash
gofmt -w <changed-files>
go vet ./...
staticcheck ./...    # config in staticcheck.conf
```

## Architecture Overview

### Core Components

**Server (`server.go`):** Main server instance that manages plugins, streams, and configurations. Implements the central event loop and lifecycle management. Managed via `task.RootManager[uint32, *Server]`.

**Plugin System (`plugin.go`):** Modular architecture where functionality is provided through plugins. Each plugin embeds `task.Work` (persistent queue manager) and implements the `IPlugin` interface. Plugins can provide:
- Protocol handlers (RTMP, RTSP, etc.)
- Media transformers
- Pull/Push proxies
- Recording capabilities
- Custom HTTP endpoints

**Configuration System (`pkg/config/`):** Hierarchical configuration system with priority order (high to low):
1. **Modify** — dynamic runtime modifications
2. **Env** — environment variables (uppercase, underscore-separated prefix)
3. **File** — config file (e.g., `config.yaml`)
4. **defaultYaml** — embedded default YAML
5. **Global** — global config section
6. **Default** — struct tag `default:"..."` values

**Task System (`pkg/task/`):** Advanced asynchronous task management system with multiple layers:
- **Task:** Basic unit of work with lifecycle management (Start/Run/Dispose)
- **Job:** Container that manages multiple child tasks and provides event loops
- **Work:** Special type of Job that acts as a persistent queue manager (keepalive=true)
- **Channel:** Event-driven task for handling continuous data streams

**Storage System (`pkg/storage/`):** Abstracted file storage with pluggable backends:
- **Local** — local filesystem (always available)
- **S3** — AWS S3 / MinIO (build tag: `s3`)
- **COS** — Tencent Cloud COS (build tag: `cos`)
- **OSS** — Alibaba Cloud OSS (build tag: `oss`)

All backends implement `Storage` and `File` interfaces. Upload retry logic is centralized in `pkg/storage/retry.go` via `UploadWithRetry()`.

### Task System Deep Dive

#### Task Hierarchy and Lifecycle
```
Work (Queue Manager, keepalive=true)
  └── Job (Container with Event Loop)
      └── Task (Basic Work Unit)
          ├── Start() - Initialization phase
          ├── Run() - Main execution phase
          └── Dispose() - Cleanup phase
```

#### Task Type Selection Rules
- **No child tasks** → embed `task.Task`
- **Need child tasks, stay alive** → embed `task.Work` (persistent queue manager)
- **Need child tasks, auto-exit when children done** → embed `task.Job`
- **Need timer** → embed `task.TickTask`
- **Need semaphore/signal** → embed `task.ChannelTask`

#### Critical Task Constraints
- **CAN** override: `Start()`, `Dispose()`
- **CANNOT** override: `Stop()` — use `Stop(reason)` to stop a task from outside
- **CANNOT** call any `task.Task` method directly except `Stop()`
- **CANNOT** call any `task.Job` method directly except `AddTask()`
- Return `task.ErrTaskComplete` for successful completion in `Run()`
- `Run()` runs **inline on the parent Job's event loop and blocks it**; `Go()` runs on its own goroutine — never block in `Run()`/`Start()`, use `Go()` for blocking/long work
- `util.Manager` Safe* (`Server.Streams.SafeGet`/`SafeRange`) route through the event loop when `L==nil` — calling them **re-entrantly from a publish/subscribe hook** (already on that loop) deadlocks; offload via `Post`/a child task or use the passed object reference

#### Task State Machine
```
INIT → STARTING → STARTED → RUNNING → GOING → DISPOSING → DISPOSED
```

#### Queue-based Asynchronous Processing
The Task system supports sophisticated queue-based processing patterns:

1. **Work as Queue Manager:** Work instances stay alive indefinitely and manage queues of tasks
2. **Task Queuing:** Use `workInstance.AddTask(task, logger)` to queue tasks
3. **Automatic Lifecycle:** Tasks are automatically started, executed, and disposed
4. **Error Handling:** Built-in retry mechanisms and error propagation

**Example Pattern (from S3 plugin):**
```go
type UploadQueueTask struct {
    task.Work  // Persistent queue manager
}

type FileUploadTask struct {
    task.Task  // Individual work item
    // ... task-specific fields
}

// Initialize queue manager (typically in init())
var uploadQueueTask UploadQueueTask
m7s.Servers.AddTask(&uploadQueueTask)

// Queue individual tasks
uploadQueueTask.AddTask(&FileUploadTask{...}, logger)
```

#### Cross-Plugin Task Cooperation
Tasks can coordinate across different plugins through:

1. **Global Instance Pattern:** Plugins expose global instances for cross-plugin access
2. **Event-based Triggers:** One plugin triggers tasks in another plugin
3. **Shared Queue Managers:** Multiple plugins can use the same Work instance

**Example (MP4 → S3 Integration):**
```go
// In MP4 plugin: trigger S3 upload after recording completes
s3plugin.TriggerUpload(filePath, deleteAfter)

// S3 plugin receives trigger and queues upload task
func TriggerUpload(filePath string, deleteAfter bool) {
    if s3PluginInstance != nil {
        s3PluginInstance.QueueUpload(filePath, objectKey, deleteAfter)
    }
}
```

### Key Interfaces

**Publisher:** Handles incoming media streams and manages track information
**Subscriber:** Handles outgoing media streams to clients
**Puller:** Pulls streams from external sources
**Pusher:** Pushes streams to external destinations
**Transformer:** Processes/transcodes media streams
**Recorder:** Records streams to storage

### Stream Processing Flow

1. **Publisher** receives media data and creates tracks
2. **Tracks** handle audio/video data with specific codecs
3. **Subscribers** attach to publishers to receive media
4. **Transformers** can process streams between publishers and subscribers
5. **Plugins** provide protocol-specific implementations

### Post-Recording Workflow

Monibuca implements a sophisticated post-recording processing pipeline:

1. **Recording Completion:** MP4 recorder finishes writing stream data
2. **Trailer Writing:** Asynchronous task moves MOOV box to file beginning for web compatibility
3. **File Optimization:** Temporary file operations ensure atomic updates
4. **External Storage Integration:** Automatic upload to S3-compatible services with retry
5. **Cleanup:** Optional local file deletion after successful upload

This workflow uses queue-based task processing to avoid blocking the main recording pipeline.

## Plugin Development

### Creating a Plugin

1. Implement the `IPlugin` interface (which inherits `task.IJob`)
2. Define plugin metadata using `PluginMeta`
3. Register with `InstallPlugin[YourPluginType](meta)` — auto-detects name and version via reflection
4. Optionally implement protocol-specific interfaces:
   - `ITCPPlugin` for TCP servers
   - `IUDPPlugin` for UDP servers
   - `IQUICPlugin` for QUIC servers
   - `IRegisterHandler` for HTTP endpoints
   - `IPublishHookPlugin` / `ISubscribeHookPlugin` for stream hooks

### Plugin Lifecycle

1. **Init:** Configuration parsing and initialization
2. **Start:** Network listeners and task registration
3. **Run:** Active operation
4. **Dispose:** Cleanup and shutdown

### Cross-Plugin Communication Patterns

#### 1. Global Instance Pattern
```go
// Expose global instance for cross-plugin access
var s3PluginInstance *S3Plugin

func (p *S3Plugin) Start() error {
    s3PluginInstance = p  // Set global instance
    // ... rest of start logic
}

// Provide public API functions
func TriggerUpload(filePath string, deleteAfter bool) {
    if s3PluginInstance != nil {
        s3PluginInstance.QueueUpload(filePath, objectKey, deleteAfter)
    }
}
```

#### 2. Event-Driven Integration
```go
// In one plugin: trigger event after completion
if t.filePath != "" {
    t.Info("MP4 file processing completed, triggering S3 upload")
    s3plugin.TriggerUpload(t.filePath, false)
}
```

#### 3. Shared Queue Managers
Multiple plugins can share Work instances for coordinated processing.

### Asynchronous Task Development Best Practices

#### 1. Implement Task Interfaces
```go
type MyTask struct {
    task.Task
    // ... custom fields
}

func (t *MyTask) Start() error {
    // Initialize resources, validate inputs
    return nil
}

func (t *MyTask) Run() error {
    // Main work execution
    // Return task.ErrTaskComplete for successful completion
    return nil
}
```

#### 2. Use Work for Queue Management
```go
type MyQueueManager struct {
    task.Work
}

var myQueue MyQueueManager

func init() {
    m7s.Servers.AddTask(&myQueue)
}

// Queue tasks from anywhere
myQueue.AddTask(&MyTask{...}, logger)
```

#### 3. Error Handling and Retry
- Tasks automatically support retry mechanisms
- Use `task.SetRetry(maxRetry, interval)` for custom retry behavior
- Return `task.ErrTaskComplete` for successful completion
- Return other errors to trigger retry or failure handling

## Configuration Structure

### YAML Config Rules
- **All field names must be lowercase** in YAML config files
- Field name normalization: lowercase, removes underscores/hyphens
- The `"plugin"` field is always skipped during parsing
- Config structs use `default:"..."` and `desc:"..."` tags

### Global Configuration
- HTTP/TCP/UDP/QUIC listeners
- Database connections (SQLite, MySQL, PostgreSQL, DuckDB)
- Authentication settings
- Admin interface settings
- Global stream alias mappings

### Plugin Configuration
Each plugin can define its own configuration structure that gets merged with global settings.

## Database Integration

Supports multiple database backends:
- **SQLite:** Default lightweight option
- **MySQL:** Production deployments
- **PostgreSQL:** Production deployments
- **DuckDB:** Analytics use cases

Automatic migration is handled for core models including users, proxies, and stream aliases.

## Protocol Support

### Built-in Plugins
- **RTMP:** Real-time messaging protocol
- **RTSP:** Real-time streaming protocol
- **HLS:** HTTP live streaming
- **WebRTC:** Web real-time communication
- **GB28181:** Chinese surveillance standard
- **FLV:** Flash video format
- **MP4:** MPEG-4 format with post-processing capabilities
- **SRT:** Secure reliable transport
- **S3:** File upload integration with AWS S3/MinIO compatibility

## Authentication & Security

- JWT-based authentication for admin interface
- Stream-level authentication with URL signing
- Role-based access control (admin/user)
- Webhook support for external auth integration

## Development Guidelines

### Code Style
- Follow existing patterns and naming conventions
- Use the task system for async operations; **never use bare goroutines** — prefer `AddTask`
- Low-level task primitives live in the fork `github.com/eanfs/gotask` (≥ v1.0.6) — import that, **not** `github.com/langhuihui/gotask`
- Implement proper error handling and logging
- Use the configuration system for all settings
- Dot imports are discouraged; exception: `staticcheck.conf` whitelists `. "m7s.live/v5/pkg"`

### Logging
- Use structured logging (`slog`): always pass **key-value pairs** — `t.Info("msg", "key", value)`
- Use task's built-in logger methods (`t.Info/Warn/Error/Debug`) rather than `log.Printf`
- Keep log messages short with context in key-value fields

### Proto Generation
- **Must use** `sh scripts/protoc.sh` (global) or `sh scripts/protoc.sh <plugin_name>` (per-plugin)
- **Never** use raw `protoc` command lines directly

### Storage Backend Development
- Storage backends (S3, COS, OSS) are guarded by build tags (`s3`, `cos`, `oss`)
- All backends implement the `Storage` and `File` interfaces in `pkg/storage/storage.go`
- Upload retry logic is centralized in `pkg/storage/retry.go` via `UploadWithRetry()`
- `File.Close()` triggers upload for object storage backends; use `defer` to ensure temp file cleanup

### Testing
- Unit tests should be placed alongside source files
- Integration tests can use the example configurations
- Use the mock.py script for protocol testing
- After edits, at minimum: `gofmt -w <changed-files>` then `go test <affected-package> -count=1`

### Performance Considerations
- Memory pool is enabled by default (disable with `disable_rm`)
- Zero-copy design for media data where possible
- Lock-free data structures for high concurrency
- Efficient buffer management with ring buffers
- Queue-based processing prevents blocking main threads

## Debugging

### Built-in Debug Plugin
- Performance monitoring and profiling
- Real-time metrics via Prometheus endpoint (`/api/metrics`)
- pprof integration for memory/cpu profiling

### Logging
- Structured logging with slog
- Configurable log levels
- Log rotation support
- Fatal crash logging

### Task System Debugging
- Tasks automatically include detailed logging with task IDs and types
- Use `task.Debug/Info/Warn/Error` methods for consistent logging
- Task state and progress can be monitored through descriptions
- Event loop status and queue lengths are logged automatically

## Web Admin Interface

- Web-based admin UI served from `admin.zip`
- RESTful API for all operations
- Real-time stream monitoring
- Configuration management
- User management (when auth enabled)

## Common Issues

### Port Conflicts
- Default HTTP port: 8080
- Default gRPC port: 50051
- Check plugin-specific port configurations

### Database Connection
- Ensure proper build tags for database support
- Check DSN configuration strings
- Verify database file permissions

### Plugin Loading
- Plugins are auto-discovered from imports
- Check plugin enable/disable status
- Verify configuration merging

### Task System Issues
- Ensure Work instances are added to server during initialization
- Check task queue status if tasks aren't executing
- Verify proper error handling in task implementation
- Monitor task retry counts and failure reasons in logs

## Common Pitfalls
- **对象存储崩溃恢复的三要素 + 键名陷阱（2026-11-06 196 现场）。** 恢复能力要生效必须同时满足：① `mp4.record.index.enable=true`（伴随索引 `.m7sidx` 是恢复前提，v5.3.8 起才有；v5.3.7 的残留没有 sidecar，无论怎么配都恢复不了）；② `storage.s3.tempdir` 指向**持久**目录（容器内路径必须与 compose 挂载一致），且被读到；③ 该目录在恢复扫描集合内（`record.recovery.dirs` 留空时默认含 tempdir + `pending_uploads` + 录像输出目录；**一旦显式配置 dirs，默认集合被整体替换**，漏写 tempdir 等于关闭恢复）。**键名陷阱**：恢复任务读的是**原始 YAML map**（键保留用户写法），v5.3.13 及更早硬编码 `conf["tempdir"]`，现场写驼峰 `tempDir` 就读不到 → 启动报 `tempdir is not configured`、扫描集合为空，崩溃残留永不恢复（196 的 13 个 `s3writer_*.tmp` 即因此滞留）。v5.3.14 起按 `pkg/config` 同一规则归一化（`tempDir`/`tempdir`/`temp_dir` 均可读），模板统一小写。**排障只看两个信号**：`index recovery task started` 的 `dirs`（实际可用目录）必须非空且含 tempdir；不得出现 `no recovery scan dirs available` Error。生产建议开 `storage.s3.requiretempdir: true` + `mp4.record.recovery.requiredirs: true`，把漏配变成启动失败。回归钉 `plugin/mp4/recovery_index_tempdir_test.go`、`pkg/storage/s3_tempdir_test.go`。
- **跨节点 relay 的 pull-proxy 建好后必须立刻 Pull（2026-11-06 三机真机复现）。** `ClusterPlugin.ensureRelay` 建 relay proxy 时 `PullOnStart/StopOnIdle` 都是 false，而 `Server.OnSubscribe` 的兜底循环只对 `conf.Status == PullProxyStatusOnline` 的 proxy 调 `Pull()`；新建 proxy 初始状态是 **Offline**（要等下一次 `TCPPullProxy.Tick` 探测才转 Online）。于是**首次订阅必然等满 subscribe timeout（10s）后失败，第二次订阅（proxy 已 Online）才拿到流**——跨节点 relay 在课堂首播场景 100% 不可用。修复：`ensureRelay` 在 `EnsurePullProxy` 返回 `created=true` 的同一时刻调 `proxy.Pull()`（复用已有 proxy 不重复 Pull，其 PullJob 由 OnSubscribe 兜底与 Tick 维护），判据抽成 `relayShouldPullNow`，首发拉流的执行点抽成 `pullRelayProxy`（可注入 `relayPullHook`），回归钉 `plugin/cluster/relay_pull_now_test.go`：断言 created=true 触发一次、created=false 不触发、proxy 为空不 panic——只测判据函数是摆设（删掉调用点也不会红），实测删掉 `pullNow` 分支该用例即 FAIL。另注意 RTMP 播放**不支持** 302 重定向（`plugin/rtmp` 里没有 `GetRedirectTarget` 调用），RTMP 跨节点只能靠 relay；`proxyOnRedirect` 只对 rtsp/flv 有意义。
- **RTSP DESCRIBE 的轨道等待必须受超时约束（2026-11-05 196 AI 拉流排查）。** `Plugin.SubscribeWithConfig` 过去只用 `waitTimeout` 等 publisher 出现，`WaitTrack` 不在超时保护内：publisher 已存在但无 track（摄像头重连/无数据）时 DESCRIBE 会阻塞到 publisher 停止（实测 17–26s，最长可到 `subscribe.waittimeout` 600s）后才 400；流不存在时直接挂到 600s 无响应。AI（OpenCV 默认 30s 打开超时）整批打开因此失败。修复：新增 `Publisher.WaitTrackContext`（`WaitTrack` 委托它），`SubscribeWithConfig` 用剩余等待预算约束轨道等待，并新增 `config.Subscribe.InitialWaitTimeout`（0 = 沿用 `waittimeout`）作为**首次订阅**的总预算（等 publisher + 等轨道共用一个）；**只能压 `InitialWaitTimeout`，不要压 `WaitTimeout`**——后者同时是 subscriber 全生命周期的重等预算（`subscriber.go` `checkPublishChanged` 与 `server.go` 卡死兜底），压到 3s 会让已在播放的连接在 publisher 短暂消失（拉流 `retryinterval` 默认 5s）时提前放弃。RTSP 侧 `rtsp.initialwaittimeout`（默认 3s，0 沿用全局）只写 `InitialWaitTimeout`；超时（等流/等轨道）**503 + Retry-After: 1**，publisher 明确不提供所需轨道（`ErrNoTrack`）与其它错误 **400**（固定状态文本，原因只进日志）；调用方取消按 `context.Canceled` 原样返回，不当作超时；publisher 在等待期间被停止时按超时处理（重试）而非 `ErrNoTrack`。**不要用 404 表示「流不存在」**：拉流代理/跨节点 relay 是异步拉起 publisher 的，客户端也常早于推流接入，404 会让 AI/OpenCV 这类客户端按永久失败放弃，正好抵消「快速失败可重试」的目的。健康流仍 0.01s 返回 200。回归钉 `plugin/rtsp/describe_wait_test.go` + `publisher_wait_track_test.go`（含 `resolveSubscribeTimeout` 只收紧不放大、不改写 `WaitTimeout`）。另建议 `publish.publishtimeout` 不要配 600s（无数据 publisher 会长期占位），30s 左右更利于快速重连。另建议 `publish.publishtimeout` 不要配 600s（无数据 publisher 会长期占位），30s 左右更利于快速重连。
- **拉流代理 `stop_on_idle: false` 必须同时关掉 `publish.idletimeout`（v5.3.9 录像全丢回归，2026-11-05 196 现场）。** `BasePullProxy.Pull()` 过去只把 `DelayCloseTimeout` 置 0，`IdleTimeout` 仍继承全局 `publish.idletimeout`（196 为 600s）；v5.3.9 的 `9b61d32d`（"修复空闲超时重拉循环"）把 `ErrPublishIdleTimeout` 加入 `shouldStopPullJobOnPublishStop`，于是常驻拉流代理在 10 分钟无订阅后被 publisher 空闲超时关闭 → PullJob 结束 → 拉流代理状态机停在 Online/Pulling 且不再 `Pull()` → 流在无人重新订阅前不会自愈（`Server.OnSubscribe` 会重拉已停的 PullJob）。v5.3.7 及更早版本 idle 超时走 `puller.Stop` 重启（有"空闲→重拉"循环，但流会自己回来），所以升级后才暴露。现场表现：课堂开播时 its-server `POST /mp4/api/start/<streamPath>` 大量 500 `not found`、整节课无录像（82 次/2 天，单批成功率 2/27、4/18）。修复：`buildPullPublishConfig` 在 `!StopOnIdle` 时同时清零 `DelayCloseTimeout` 与 `IdleTimeout`，`Pull()` 经 `publishConfig()` 取配置（`pull_proxy.go`）；`UpdatePullProxy` 在 `StopOnIdle` 变化时重建 PullJob（原地改运行中 Publisher 的 timeout 字段与它的 event loop 并发读写；且 false→true 时无法恢复全局 IdleTimeout），`ReadTimeout` 变化同样重建（读超时在连接建立时固化）。回归钉 `pull_proxy_publish_config_test.go` + `plugin/mp4/api_wait_stream_test.go`。另 `/mp4/api/start` 增加 `mp4.record.waitforpublisher`（默认 10s，仅对本地流生效）；集群 APIRoute 下路由层对 `/mp4.api/StartRecord` 另等 `global.apiRoute.waitstreamtimeout`（默认 10s，见下方条目），且 not found→404 / 同一目标已在录制→200 + 已有 task（幂等，避免自动续录与业务补偿冲突）/ 同 key 并发注册→409（不再一律 500）。`/mp4/api/stop` 在录制已因断流结束、只剩自动续录意图时返回 200（取消待续录），不再是 404；集群 APIRoute 下 `/mp4.api/StopRecord` 在流无法寻址时广播到所有节点（`RegisterAPIRouteBroadcastOnNotFound`），否则持有意图的远端节点清不掉。见 `plugin/mp4/api.go`、`grpc_api_route_wait.go`
- staticcheck 二进制的编译 go 版本低于 go.mod `go 1.26` 时报 "module requires at least go1.26" 拒跑——非代码问题,升级 staticcheck 或跳过
- gopls/IDE 对 build-tag 门控文件(`//go:build sqlite` 等)报 "No packages found" 是误报,以 `go vet -tags <tag>` 为准
- Forgetting required build tags for DB/protocol/storage-specific behavior
- Editing `.proto` but not regenerating with `scripts/protoc.sh`
- Adding non-whitelisted dot imports
- Overriding `Stop()` instead of using `Stop(reason)` from outside
- Calling `task.Task` methods directly (only `Stop()` is allowed)
- Using uppercase field names in YAML config files
- Using bare goroutines instead of the task system
- Bypassing task lifecycle conventions in async plugin code
- **录制多段合并（`mp4.record.autoresume.merge`，v5.4.1 起）只处理 progressive mp4 的续录多段。** 断流续录每段是独立文件（progressive MP4 无法跨连接续写），录制意图结束（duration 到期 / 显式 `/mp4/api/stop` / 等流超时放弃）后由看护 Tick 把 `[意图起点-2s, 意图被删除时刻]` 窗口内同流已定稿的段合并为一个文件：首段被合并产物替换，其余段的行与对象删除。**仅在 `mp4.record.autoresume.enable` 与 `mp4.record.autoresume.merge.enable` 同时为 true 时生效**；全局并发受 `merge.maxconcurrent`（默认 1 = 全局串行，避免多路同时下载/拼接/上传挤占录制 IO）限制，同一流另经 inflight 去重串行；同流多场待合并条目可并存，合并中时保留条目等下轮重试（不丢弃）；旧意图被新 `start` 覆盖时，其窗口上界取新录制启动前 1 秒（`created_at` 可能只到秒级，防止同秒新段混入），上界早于本场起点时按空窗口跳过（数据完整保留）。**入队门槛是「窗口内没有未定稿的段」（`end_time IS NULL` = 最后一段仍在上传/trailer 重写），不再要求段数与续录会话数严格相等**：`expected` 仅作日志与「会话数超过合并上限提前放弃」判断；一帧未收到的会话、被 `record.minduration` 丢弃的碎片都不留下行，严格相等会让整场永远无法满足而空等到 `settletimeout`；同一会话内多出的已定稿行（`ErrDiscard` 原地重录/开片失败重试）属本场，一并合并。段归属由时间窗口 + 目录/编码/存储/级别守卫保证（显式 `fragment` 分片链在登记前即被排除），执行前还会按同一窗口复核段集合，变化即放弃本次合并。**编码守卫允许某一侧为空**：纯视频（摄像头无音轨）与纯音频录像只要各段一致即可合并，一侧有值另一侧为空视为不一致，所有段两侧编码都为空视为不可验证并跳过（Enqueue 记 Warn）。**同流持续在录时待合并条目的 deadline 只在真正到期时续期，最多 12 次**（`settletimeout` 默认 10m，约 2 小时；超限放弃并 Warn，避免连续录制数天时条目永久驻留；每 5s 一次的 Tick 不计数）。ffprobe 缺失时退化为**仅比对 DB 中的编码字段**（时长也回退为各段 `end_time-start_time` 之和）。待合并条目单流上限 8，单次合并段数上限 `min(autoresume.maxsegments, 64)`（maxsegments=0 时为 64）。**fmp4 不合并**：其 `end_time`/`duration` 在录制中被周期性推进，不能当定稿信号，容器形态也与 ffmpeg concat 产物不一致——升级说明里要写清「`record.type: fmp4` 时不发生合并」。**幂等协议**：合并前在首段旁写标记 `<首段文件名>.merge.json`（v2：`original_size` + 每段 `id/file_path/end_time`），**首段已替换但 DB 事务未提交时，合并任务会在进程内把同一窗口重登记到待合并表（最多重登记 3 次、每次间隔 1 分钟；超限放弃并记 Error，带 `streamPath`/`since`/`until` 与标记路径）**，由看护 Tick 在 `merge.settletimeout` 窗口内重试收敛（标记在，重试只补 DB/删余段，不会重复拼接）；**进程崩溃/重启后不自动收敛**（待合并条目纯内存、`Start` 不回填），需人工按 `<首段>.merge.json` 处置；**标记与 `record_streams` 不一致时合并会记 Error 并跳过（`marker does not match current segment set`），需人工核对后删除该标记文件再重新触发**——不要直接删段或改库。`merge.settletimeout`（默认 10m）= 意图结束后等最后一段定稿的窗口；到期仍有**未定稿的段或不足两段则放弃（保留多段并 Warn）**，不会按已有段强行合并（回归钉 `segment_merge_review3_test.go` 的 `TestCountUnsettledMergeSegmentsOnlyCountsOpenRows`、`segment_merge_fixes_test.go` 的 `TestMergeQueueWaitsForUnsettledSegments` 与 `TestMergeQueueAcceptsSegmentsBeyondExpected`）；`merge.keepsegments`（默认 false）= 合并成功后保留原段对象排障（代价是对象重复计费）；`merge.timeout`（默认 30m）为单次合并上限（上传阶段使用独立 context，超时不硬中断上传）；`merge.ffmpegpath`（默认 `ffmpeg`，镜像内必须可用；`Start` 时 `LookPath` 失败则只告警一次并整体关闭合并、不影响录制）/`merge.tempdir`（默认系统临时目录，注册队列时一次性清理超过 24h 的 `m7s-merge-*` 残留；非 Unix 平台无法校验目录属主，按 fail-closed 跳过清理）。**未配置 `storage.local` 时本地存储根为进程 cwd**（registry 隐式注入 `.`，与 v5.3.x 行为一致；根自身、空路径、`.`、`..` 仍被拒绝）。合并是独立队列任务（用 `Go()` 而非 `Run()`，不阻塞插件事件循环；任务 context 随插件 dispose 取消，`Dispose` 最多等 30s 让合并 goroutine 退出），队列每个插件生命周期重建，`/api/restart` 后照常接纳任务；但**待合并条目是纯内存态**（无持久化、`Start` 不回填），重启即丢失——该场录像保持多段，直到同流下一次录制意图结束才可能重新登记。入队被拒时经 `AddTaskRejected` 兜底回收去重槽位。**显式分片录制（`fragment>0`）不登记合并**：分片链属于用户配置，登记前即由 `Fragment>0` 守卫排除（否则恰好两片会被拼成单文件并删分片）。**段对象尚未上传成功时保留待合并条目**：`upload_tasks` 中本次收集到的段（按 `object_key` 精确命中 `record_streams.file_path`）存在 status≠成功且 `retry_count < max_retries` 的记录，等补传调度完成再合并（否则下载 404、条目已消费、补传成功后也不会再合并）；同流其它场次或补传已耗尽的失败行不阻塞。**入队拒绝分两类**：暂时性（同流合并竞态、collect 瞬时失败、段集合变化、队列未就绪、窗口内仍有未定稿的段）保留条目到下一轮、最迟到 deadline 放弃；确定性（编码/存储类型/目录不一致、编码字段全空、参数非法）立即删除条目并 Warn，避免每 5s 空转并占满单流 8 条上限。下载阶段失败会重登记（暂时性存储故障可自愈）。合并临时产物 `.merge-*.mp4` 会被恢复扫描跳过（超过 24h 的普通文件会被回收），不会被登记成新录像。**段窗口归属有两层结构性守卫**：`since` 取录制启动前捕获的 cutoff，且收集要求 `end_time > since`——上一场会话的段必然在 cutoff 前结束，即使 `created_at` 落在 2s 回看容差内也进不了本场窗口（否则紧邻的上一场段会混进本场合并集并被删除）。**合并仅支持 local 与 s3**：oss/cos 未实现 `storage.Downloader`，遇到时 Warn 后跳过（不是异常）。**音频编码兼容（v5.4.3 起）**：ffmpeg 的 MP4 muxer 不能承载 G.711（`pcm_alaw`/`pcm_mulaw`，大华/海康摄像头常见），合并时这类音频转 AAC（`-c:a aac -b:a 64k`，视频仍 `-c:v copy`），并把首段 `record_streams.audio_codec` 更新为 `aac`、同时写入 `.merge.json` 的 `audio_codec`（崩溃收敛据此修正 DB）；MP4 兼容编码（aac/mp3/ac3/eac3/alac）仍全量 `-c copy`。实际编码由 produce 阶段探测本地副本得出（对象存储下首段下载前无法探测），标记先写、拿到编码后补写；补写失败只 Warn。回归钉 `segment_merge_audio_codec_test.go`（G.711→AAC、AAC 仍 copy、local/object 两条路径的 DB 元数据）。**真机端到端验收已在 Linux 测试机完成（2026-11-26）**：录 56s → 断流 40s → 续录 61s → stop，得到单对象 27.9MB / 117.306s（≈两段之和）、`record_streams` 仅一条有效行且 duration=117306ms、余段行软删、余段对象与 `.merge.json` 标记均删除、无本地残留。
- Importing `github.com/langhuihui/gotask` instead of the fork `github.com/eanfs/gotask`
- **Registering `OnStart` *after* `AddTask` — the callback never fires.** `Task.OnStart` only appends to `afterStartListeners` (no already-started check) and that slice is consumed once during the start sequence, so `AddTask(&x); x.OnStart(f)` silently drops `f`. Always register `OnStart` **before** `AddTask`. This silently killed both `UploadRetryScheduler` (upload retry never ran → failed uploads stranded in `pending_uploads` forever) and `CheckSubWaitTimeout` until 2026-07-16; regression tests in `upload_retry_register_test.go`. 已核查全仓其余 `.OnStart(` 调用点均在 AddTask 之前(Manager.Add 正确封装,经其路由的任务天然安全)。根治在上游 gotask:`OnStart` 检查任务已启动则立即补发(连带修监听器切片的并发写);上游修复后 `TestOnStartAfterAddTaskNeverFires` 会转红,即为可放宽此顺序约束的信号
- **`SetRetry` 不配 `SetMaxRetryInterval` = 指数退避无上限。** gotask 退避 = `RetryInterval×2^(retryCount-1)`,上限判断被 `MaxRetryInterval > 0` 门控——不设就无界。源/目标长时间中断后 retryDelay 涨到小时级,网络恢复了任务还在睡,**永不自愈只能重启进程**(2026-07-17 实证:IPS 封禁 16h 后 30 路 puller 全部 `retryDelay=11h22m40s`;`RetryInterval: 5s` 配置只是基数,不是"每 5s 重试")。凡 `SetRetry(非零,...)` 必须跟 `GetTask().SetMaxRetryInterval(30*time.Second)`;已修 puller/pusher/transformer/cascade 四处(recoder 早在 `ae298dab` 修过);语义钉在 `retry_backoff_test.go`。注意 `retryCount` 只在 Start 成功后归零(task.go:386),所以短暂抖动无感、长中断致命
- **dispose 回调里不要同步 Stop 其它任务 —— 用 `StopAsync`（issue #47，2026-12-02）。** `Publisher/Transformer.OnDispose` 回调运行在所属 Job 的事件循环 goroutine 上；回调里同步 `Stop` 会走 `stopOnce.Do` → `stop()`（等待 Start 完成 + 串行收尾），轻则让该循环卡住数秒、经 `Manager.Safe*` → `Job.Call` 的 `/api/stream/*` 一起挂起，重则形成“循环等待自己”的死锁（现场表现为 `/api/sysinfo` 正常但 `/api/stream/*` 全部超时）。跨任务停止一律 `StopAsync(func(){ ... })`（`async_stop.go`：独立 `task.Work` 队列 + `Go()`，入队成功即返回；队列已停止时静默同步兜底，运行中队列满时同步兜底并记 Warn）。gotask v1.0.6 同时兜底：`Job.Call` 默认最多等 5s（超时 `ErrCallTimeout`，队列满立即返回 `ErrTooManyChildren`），`Task.stop` 等待 Start 最多 2s（`ErrWaitStartedTimeout` 后跳过 closeOnStop）；需要感知错误的调用方用 `Job.CallContext(ctx, f) error`。回归钉 `async_stop_test.go`（阻塞的停止动作不能卡住 `afterPublisherDispose`；把它改回同步调用即红，且是有界失败而非挂死），主动停止判据共享 `isDeliberatePublishStop`（`puller_stop_reason_test.go` 覆盖被包裹哨兵）。**遗留缺口（后续 PR）**：v1.0.6 的 `Call` 超时/中止后回调仍可能延后执行，而 `Manager.Safe*`、`api.go GetTransformList`、`push_proxy.go`、`server.go CallOnStreamTask` 仍按"Call 返回即回调已完成"的假设读取闭包写入的结果变量；事件循环卡死超过 5s 时这些路径会读到零值，且延后执行的回调与调用方读取存在数据竞争。改用 `CallContext` 并据此返回 503 的改造尚未落地，本 PR 只做 P0 止血。
- Pushing multi-arch images to SWR without `--provenance=false --sbom=false`
- **ncruces sqlite 的 WAL 在 64K 页 ARM 内核上必崩 —— 别为并发锁把 WAL 加回默认 DSN。** ncruces/go-sqlite3(纯 Go/WASM,`sqlite` tag)的 WAL 依赖 `-shm` 共享内存 mmap,页大小 65536 的内核(Kylin V10 SP3 / openEuler 20.03 SP3,kernel 4.19 aarch64)上 DB 初始化即报 `sqlite3: disk I/O error` crashloop,删 m7s.db 重建也无效(非文件损坏,是页大小不兼容);4K 页 x86 不触发,所以"SWR 有 arm64 镜像跑过"≠"64K 页内核能跑"。v5.3.x(`dd2b96ec`)为治并发写锁给纯路径 DSN 注入 WAL 引入此回归,2026-07-29 修复:`pkg/db/sqlite.go` 去掉 WAL 与 synchronous,仅留 busy_timeout。并发写锁的真正根治是 `server.go` 的 `MaxOpenConns(1)` 单连接池,不依赖 WAL;24 写+24 读压测(`pkg/db/sqlite_stress_test.go`)钉死无锁风暴/不卡死/尾延迟 <2s,回归钉 `TestBuildSQLiteDSN_NoWALNoSync`。真机验证工具 `example/arm-sqlite-check/`(172.16.12.175/.216 双机实证:旧 WAL DSN 崩、新 DSN 正常)。另注意:非 WAL 下 `synchronous=NORMAL` 断电可能损坏整库,不要单独加回
- **Untuned upload IO settings are now visible at startup (2026-11-22 finalize storm).** Incident shape: 36 synchronized 60-minute recordings all stopped in the same minute; 59 files / 28.9 GiB were uploaded between 20:46:16 and 20:49:51, 28 of them started while all 4 upload slots were busy, and each slot issued the SDK default 5 x 64 MB range reads. Disk write latency spiked, the record subscribers fell behind the publisher ring (~1 GOP) and logged 150 `reader too slow` plus 23 `ErrDiscard` (in-place `RecordJob` retry, so those segments were recorded twice). `storage.IOWarnings` (called from `InitUploadManager`) now emits one `[storage] WARNING:` line per untuned knob at startup — grep those lines first when a record-heavy node misbehaves (read rate 0, trailer write rate 0, queue 0, or more than 4 upload slots). Knobs and starting points: `global.upload.readratembps` (128–256 on SATA/NVMe shared with recording), `global.upload.trailerwriteratembps` (64–128), `global.upload.maxconcurrentuploads` (2–4), `global.upload.maxqueueduploads` (8), `global.storage.s3.concurrency` (keep it in the 2–4 range — every extra part upload multiplies concurrent disk read pressure), and `global.publish.buffertime` (3–5 s on record-heavy nodes). Exceeding `maxqueueduploads` does not block: overflow spills to the durable `pending_uploads` queue, which is picked up by `UploadRetryScheduler`'s 5-minute tick, so a spill survives restarts but is deliberately delayed. Validate every value on the target hardware — this work only makes the knobs exist and safe, it does not tune them. Regression tests: `pkg/storage/io_diagnostics_test.go`.
- **Two IO defaults change on purpose (`storage.s3.concurrency: 2`, `upload.maxqueueduploads: 8`).** Upgrading without these keys now caps S3 multipart concurrency at 2 (SDK default was 5) and bounds queued record finalizations at 8 (previously unbounded; overflow spills to `pending_uploads`, adding up to one 5-minute retry tick of delay). Both are intentional mitigations for the finalize storm — mention them in release notes rather than treating them as accidental behavior changes. `readratembps` and `trailerwriteratembps` keep their 0 (unlimited) defaults, so throughput is unchanged unless configured.
- **上传失败进入 pending 后必须补写延迟入库（2026-11-23 v5.3.20 验收 T7/T8 实证）。** `finalizeUploadTask` 上传失败 → `failUpload` → `onFail` 把媒体移入 `pending_uploads` 并登记 `upload_tasks`，但失败路径从不写 `record_streams`；补传调度成功后 `MarkUploadSuccess` 只更新 `upload_tasks` 并删本地文件，也不会回写——该录像 `end_time=NULL`/`duration=0` 永久存在，按时间范围查询/列表静默漏掉它。T7（旧镜像）：13:26:19 第 4 次上传失败 → pending 登记成功，13:28:42 补传成功，`record_streams` id=11 仍为空。修复：`onFail` 返回“媒体是否被保留”，`failUpload` 在保留时执行延迟入库；`recoverTempAfterFinalizeFailure`、insert-range 回滚路径同样补写；恢复上传的 pending 登记也返回 true。回归钉 `plugin/mp4/pkg/upload_registration_test.go` 的 `TestUploadFailureRegistersPendingAndWritesDeferredRecord`（去掉 `saveDeferredRecord` 调用即红）与 `TestRecoverTempAfterFinalizeFailureWritesDeferredRecord`，以及 `upload_handoff_test.go` 的“保留则写 / 无补传队列不写”两分支。T8（修复版真机）：13:37:33 登记 pending，2ms 后 `db save RecordStream (deferred) ok`，13:40:52 补传成功，`end_time/duration` 保持正确。另：新配置模板在 `global.upload` 显式加 `readratembps:128`、`trailerwriteratembps:64`、`maxconcurrentuploads:4`、`maxqueueduploads:8`，`storage.s3.concurrency:2`，并加 `publish.buffertime:3s`（启动时 `[storage] WARNING:`/recording IO 告警可用于巡检这些项）
- mp4 record API: `POST /mp4/api/start|stop/<streamPath>` (gRPC-gateway, streamPath in URL), records **local** streams only; cluster HTTP is under `/cluster/api/cluster/*`
- **集群 APIRoute 下 `/mp4/api/start` 的等待分两层**：路由层 `global.apiRoute.waitstreamtimeout`（默认 10s，仅对插件用 `RegisterAPIRouteWaitStream` 注册的方法生效，当前只有 `/mp4.api/StartRecord`）先等流出现在本机或 peer——本机出现→本地执行，peer 出现→转发，窗口用尽→404；进入 handler 后本地仍有 `mp4.record.waitforpublisher`（默认 10s）。等待类方法的转发超时 = `forwardtimeout + waitstreamtimeout`（默认 20s，避免目标节点自身的等待未结束就先超时），单请求阻塞上限 = `waitstreamtimeout + forwardtimeout + waitstreamtimeout`（默认 30s）。该上限成立的前提是目标节点插件等待窗口（`mp4.record.waitforpublisher`）不大于 `waitstreamtimeout`；若调大插件窗口，需同步调大 `forwardtimeout`。`waitstreamtimeout: 0`、APIRoute 未启用或方法未注册时行为与旧版一致，其它 API 方法不等待。`/mp4.api/StopRecord` 不在等待类方法内：流寻址失败时走 stream-not-found 广播（注册一次本地 handler + 逐 peer 转发，任一成功即成功），保证断流/迁移场景下显式 stop 仍能清掉各节点的自动续录意图
- mp4 start API 请求体所有字段都是 proto **string**——`duration`/`fragment` 必须传 JSON 字符串(`"900s"`/`"0"`),传数字会被 grpc-gateway 拒绝 **400** `invalid value for string type`。老版本(无该字段)因 `DiscardUnknown` 静默忽略数字字段,升级后才暴露(2026-07-15 196 演示环境 its-server 事故根因,报告见 `example/cluster-e2e/cluster-e2e-reports/report-2026-07-15-196-its-record-400.md`)
- mp4 start 不传 `fragment` 时**默认 1 分钟分片**(`StartRecord` handler 里 `fragment = time.Minute`);要录单文件必须显式 `"fragment":"0"`
- **指定 fileName + fragment>0 no longer overwrites**: the server names the first
  segment exactly as requested and appends `-001`, `-002`, ... for later segments
  (retry or fragment rotation). `"fragment":"0"` is still required for a
  single-file recording.
- `duration` 到点后 monibuca 自行停录,之后外部再调 `/mp4/api/stop` 会得 not found(本修复起为 **HTTP 404**,v5.3.9 及更早为 500)——调用方应把 not-found 当幂等成功
- Cross-node record on a non-owner node: trigger auto-relay first via a **subscribe**, then record the now-local stream. Whether a subscribe relays or 302-redirects depends on the per-plugin `proxyOnRedirect` flag (`default:"false"` = 302 redirect; set `true` = local pull proxy instead). With `proxyOnRedirect: false` FLV 302-redirects and won't relay — use RTSP/RTMP; with `proxyOnRedirect: true` (the 3-node e2e configs set this on rtsp+flv) FLV/RTSP relay and return 200

## Known Issues (待其它环境修复)

记录 cluster v1 工作中发现、但本环境无法或不应当处修的事项。

### ~~mp4 分片录制 + 指定 fileName 时反复覆盖同一文件(数据丢失)~~ (fixed 2026-11-22)

- **Status**: fixed in `m7s.DefaultRecorder.CreateStream`.
- The first segment keeps the requested `fileName`; every later segment opened by
  the same recorder task (in-process retry after `ErrDiscard`, or `fragment>0`
  rotation) gets `-001`, `-002`, ... appended before the extension, e.g.
  `rec-1.mp4` -> `rec-1-001.mp4`. This applies to mp4, flv and hls recorders.
- The segment counter advances only after the segment's storage is resolved, so a
  failure during that resolution does not consume the requested name. A failure
  after `CreateStream` returns (for example in the plugin's `CreateFile`) does
  advance the counter: the next attempt starts at `-001`.
- `fragment` still defaults to 1 minute on the API; callers that want a single
  file must still send `"fragment":"0"`.
- **Caller restart contract**: a new recording that reuses a fixed `fileName` must
  not pick a name that already carries a server-generated `-NNN` suffix. A caller
  that restarts `<base>` as `<base>-001` (its own convention) after an in-process
  retry already produced `<base>-001.mp4` would collide with that object key.
  Restart with a fresh base name (or a new recording id). Segments past 999 get
  four digits and fall outside the its-server `(-\d{3}){0,3}` pattern.

### its-server(xde-media-spring-boot-starter)对接 v5.3.1 的 3 处待改

2026-07-15 196 演示环境事故(录制 400、视频未上传 MinIO)结论,详见 `example/cluster-e2e/cluster-e2e-reports/report-2026-07-15-196-its-record-400.md`:
1. `Mp4StartRequest.duration` 需 `Integer`→`String`(发 `"900"` 或 `"900s"`);
2. stop 收到 not-found(本修复起为 404;v5.3.9 及更早为 500)应视为幂等成功(duration 到点 monibuca 已自停);
3. single-file recordings must still send `"fragment":"0"` (the API defaults to
   1-minute fragments); the fileName overwrite bug above is fixed.

### gotask 库 `-race` 下 EventLoop 数据竞争

- **现状（2026-12-02，gotask v1.0.6）**: `Job.blocked`（新旧 `EventLoop.run` goroutine 与 dashboard 并发读写）已在 v1.0.6 用互斥锁修复。仍存在的 `-race` 失败都是**预存在**的，且在 v1.0.5 基线同样复现：
  - `Task.state` 由事件循环 goroutine 在 `start()/dispose()` 写，测试/调试接口 `GetState()` 从别的 goroutine 并发读（如 `TestDedicatedStorageReconnectWorkLifecycleNonRace`，以及 `TestS3ReconnectSecretsNeverEscapeStatusAlarmOrLogs` 偶发被同包其它用例的后台任务波及）。`pkg/task` 的 `Test_Hooks` 会直接挂起 60s。
  - `Task.reset()` 在重试时整体替换 `stopOnce`（普通字段），与父 Job `waitChildrenDispose` 里并发 `Stop` 的读写竞争（`TestStorageReconnectTickStopsRetryingPermanentError` 等偶发）。根治可改为 `atomic.Pointer[sync.Once]`。
  - `OnStart` 在 `AddTask` 之后注册：`afterStartListeners` 追加与 start 读取竞争（`TestOnStartAfterAddTaskNeverFires` 本身就在复现该问题）。
- **本仓影响**: 仅 `-race` 标志下抓得到，正常测试与生产无功能问题。
- **修复方向**: upstream 把 `Task.state` 改为原子读写（或提供 `GetState` 的原子读），并让 `OnStart` 对已启动任务立即补发（连带修监听器切片并发写）。未完成前，`-race` 验收请排除上述用例，并注明原因。

### example/cluster-e2e/smoke.sh 半自动场景

- **位置**: `example/cluster-e2e/smoke.sh`。
- **自动覆盖**: 场景 1 (membership) / 2 (推流) / 3 (跨节点订阅) / 8 (origin 失联) / 10 (lb-suggest)。
- **手动验证留待**: 场景 4 (pull-proxy 复用计数) / 5 (录制 API 路由到 origin) / 6 (跨节点录制列表) / 7 (跨节点 /download 302) / 9 (first-write-wins)。
- **原因**: mp4 record API 路径 / record id schema 在多种部署下表现不同,需真实 docker-compose stack 上手动逐场景 curl + 看日志,无法纯 bash 一次断完。
- **修复需要**: 在已起的真 docker stack 上跑 smoke.sh,看哪些手动场景能自动化、补 assertion。

### cluster 必须节点本地 sqlite —— 不支持共享 DB(决策已定)

- **约束**: cluster 部署**每节点各自本地 sqlite**(`dsn: /data/m7s.db`),集群协调全走 Consul。`example/cluster-e2e/` 的 compose + 三份 config 已按此形态。
- **原因**: `PullProxyConfig`(`pull_proxy.go`)**无节点归属列**,共享 DB 时任一节点重启会加载全表 `pull_on_start` → **拉全网 + KV 属主冲突 + 负载激增**(2026-06-03 实证)。
- **代价(已接受)**: 录制元数据各存各的 → **跨节点录制列表聚合 / 跨节点 `/download` 302 不支持**;需在属主节点直接取回。
- **若将来要支持共享 DB**: 需给 `PullProxyConfig` 加节点归属列 + 按本节点过滤(含 migration),并重跑 cluster 全套回归。

### ~~cluster auto-relay 后 first-write-wins 永久失效~~(已修,2026-07-17)

- **真实根因**(修复时勘误,非最初判断的"OnDispose 泄漏"):relay pull-proxy 是**常驻按需路由**——`StopOnIdle` 只让空闲 publisher 5s 关闭,proxy 本体不销毁(下次订阅由 `Server.OnSubscribe` 重新 `Pull()`),所以 `activeRelays` 条目常驻是**设计使然**。缺陷在分类:`StreamRegistry.OnPublish` 只按 streamPath 命中 `activeRelays` 就把 publisher 当 relay 派生跳过 first-write-wins——入站推流(`Type="server"`)撞上曾 relay 过的路径即漏防 → 脑裂,全程无告警。
- **实证**(2026-07-16 报告 §3):同一条流同一节点,relay 前推同名流 `exit=224`(被停,正确);relay 后推 `exit=0`(漏防)。
- **修复**: `streamregistry.go` OnPublish 分类加 `pub.Type == PublishTypePull` 门槛(relay 派生必为 pull 派生,`PullJob.Init` 强制 PubType=pull)。回归测试 `plugin/cluster/streamregistry_c5_test.go`(push 撞 relay 路由必须 acquire / relay 本体仍跳过 / 普通 pull 照常注册)。
- **排障陷阱**: `/api/proxy/pull/list` 只列 **DB 持久化**的 pull proxy;`EnsurePullProxy` 建的内存 relay proxy 永远不在里面,别据此判断 relay proxy 已消失。

### progressive MP4 录制中崩溃不可恢复(结构性限制)

- **现象**: `record.type: mp4`(progressive)的 moov 仅在停止时写入(`writeTrailerTask.Start`),录制中磁盘上无 moov、mdat 占位 size=8;进程被 kill/断电则该段不可播,`plugin/mp4/recovery.go` 依赖 demuxer 找 moov 也无法重建。
- **缓解**: 配 `fragment` 分段可把损失限制在当前段;或改用 `record.type: fmp4` —— init moov 修复后 moof/mdat 自描述,录制中崩溃文件仍可播,天然崩溃安全。
- **彻底修复方向**: progressive 周期性 moov 快照(IO 代价大,31 路并发录制场景需评估)或崩溃后从裸 mdat 重建索引的恢复工具;与 trailer 零重写/fMP4 旁路计划同族,待排期。

### example/cluster-e2e 未实跑验证

- **位置**: `example/cluster-e2e/`(Dockerfile + docker-compose + 3 configs + smoke.sh + README)。
- **状态**: yaml + bash 语法都过(yq / `bash -n` / `docker buildx --check`),**但完整 docker stack + ffmpeg sample.mp4 在本环境未真跑**。
- **修复需要**: 在能跑 docker desktop 的环境上 `./smoke.sh`,看哪些场景需调端口/超时/yaml 字段名等。
