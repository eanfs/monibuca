package plugin_mp4

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"m7s.live/v5"
	"m7s.live/v5/pb"
	"m7s.live/v5/pkg/codec"
	"m7s.live/v5/pkg/util"
	mp4pb "m7s.live/v5/plugin/mp4/pb"
	mp4pkg "m7s.live/v5/plugin/mp4/pkg"
	"m7s.live/v5/plugin/mp4/pkg/box"
)

type MP4Plugin struct {
	mp4pb.UnimplementedApiServer
	m7s.Plugin
	BeforeDuration       time.Duration `default:"30s" desc:"事件录像提前时长，不配置则默认30s"`
	AfterDuration        time.Duration `default:"30s" desc:"事件录像结束时长，不配置则默认30s"`
	RecordFileExpireDays int           `default:"0" desc:"录像自动删除的天数,0或未设置表示不自动删除"`
	DiskMaxPercent       float64       `default:"90" desc:"硬盘使用百分之上限值，超上限后触发报警，并停止当前所有磁盘写入动作。"`
	OverwritePercent     float64       `default:"0" desc:"全局磁盘使用率阈值，当 storage.local 的 overwritepercent 为 0 时使用此值作为全局兼底配置。超过阈值时自动迁移或删除最旧文件。"`
	AutoRecovery         bool          `default:"false" desc:"是否自动恢复"`
	ExceptionPostUrl     string        `desc:"第三方异常上报地址"`
	EventRecordFilePath  string        `desc:"事件录像存放地址"`

	// RecordConfig 是录像相关配置（yaml: mp4.record）。
	// 字段不能命名为 Record：会遮蔽 Plugin.Record() 方法。
	RecordConfig struct {
		// WaitForPublisher：录制启动时若流尚未 publish，最多等待该时长。
		// 拉流刚发起或设备刚重连时 publisher 往往滞后数秒；旧行为立即返回
		// not found（HTTP 500），调用方（如 its-server）不重试就会整段丢录像。
		WaitForPublisher time.Duration `default:"10s" desc:"录制启动时等待流上线的最长时间，0 表示不等待；仅对本地流生效；集群 APIRoute 下路由层另有 global.apiRoute.waitstreamtimeout 窗口（默认 10s），二者独立生效"`
		// MinDuration：收尾时实际时长低于该值的片段整段丢弃（不上传对象存储、
		// 不写 record_streams/RecordEvent、删除本地文件与 sidecar）。用于抑制
		// 磁盘高 IO 下 ErrDiscard 原地重录产生的大量 <1s 碎片段。
		// 默认 0（关闭）保持既有行为。
		MinDuration time.Duration `default:"0" desc:"最小录像时长：收尾时实际时长低于该值的片段整段丢弃（不上传、不写库、删除本地文件与索引），0 表示不限制"`
		Index       struct {
			Enable        bool          `default:"true" desc:"是否写伴随索引（崩溃恢复的前提）"`
			FlushInterval time.Duration `default:"1s" desc:"伴随索引自动落盘间隔"`
		} `desc:"录像伴随索引配置"`
		Recovery struct {
			OnStart     bool          `default:"true" desc:"启动时是否自动扫描并定稿残留录像（不影响 AutoRecovery 的 DB 补录）"`
			MinAge      time.Duration `default:"5m" desc:"仅用于手动恢复(API/CLI)：sidecar/媒体 mtime 新于该阈值时视为仍在录制并跳过；实际生效值不小于 max(5s, 2×index.flushinterval)；启动自动扫描不受该值影响，固定使用 max(5s, 2×index.flushinterval) 短阈值以保证崩溃重启后自动恢复；本进程内的活跃 recorder 无论 mtime 均跳过；负数关闭保护"`
			Concurrency int           `default:"2" desc:"恢复定稿并发上限"`
			// RerunInterval 让「自动恢复」不再依赖进程重启：启动扫描失败的残留
			// （上传后端未就绪、挂载点抖动等）会在下一轮周期重扫中重试。
			// 周期重扫只处理残留 sidecar，不重复 AutoRecovery 的 DB 补录；无残留
			// 时不产生逐文件日志与 Info 汇总。仅在 recovery.onstart=true 时生效。
			RerunInterval time.Duration `default:"10m" desc:"启动自动扫描后的周期重扫间隔：自动重试启动扫描失败的残留 sidecar，0 关闭；仅在 recovery.onstart=true（自动恢复开启）时生效"`
			Dirs          []string      `desc:"额外的恢复扫描目录，空则使用录制临时目录 + pending_uploads + 录像输出目录"`
			// RequiredDirs 让"恢复能力静默失效"变成启动失败：没有可用扫描目录时
			// 崩溃残留永远不会被自动恢复，生产环境应开启。
			// yaml tag 必须显式写 requiredirs：m7s 按字段名归一化（RequiredDirs →
			// requireddirs）匹配配置键，与文档/模板里的 requiredirs 不相等，配置会被
			// 静默忽略（2026-11-09 51 负向验证复现）。
			RequiredDirs bool `yaml:"requiredirs" default:"false" desc:"恢复扫描目录为空时是否拒绝启动（防止恢复能力静默失效）"`
			// AllowUnauthenticated 控制未启用 admin.enablelogin 时
			// POST /api/recovery/run 是否接受任意来源的请求。默认 false：
			// 仅允许本地回环请求，避免任意本机进程借无鉴权端点触发恢复。
			AllowUnauthenticated bool `default:"false" desc:"未启用 admin.enablelogin 时是否允许任意来源调用 POST /api/recovery/run；false 时仅允许本地回环请求"`
		} `desc:"录像崩溃恢复配置"`
		// AutoResume 是「录制断流自动恢复」配置：/mp4/api/start 启动且指定了
		// duration 的连续录制，因流中断（publisher 销毁/重建）结束时，在流恢复后
		// 自动重新开录，无需业务系统补偿调用。事件录像、GB28181 下载录像不参与。
		// 续录会开启新文件（progressive MP4 无法跨连接续写同一文件）。
		//
		// 默认开启：录制任务的所有权挂在 publisher 上，断流即终止，只靠业务系统
		// 补偿不可靠——2026-11-21 现场补偿滞后约 9 分钟，60 分钟录制只落下
		// 12–16 分钟；16:47–17:05 摄像头会话回收后更是整场未再续录。关闭请显式
		// 配置 enable: false。
		AutoResume struct {
			Enable bool `default:"true" desc:"录制因流中断结束时是否自动续录（仅对 /mp4/api/start 启动且指定 duration 的连续录制生效）"`
			// MaxWait 默认 10m：现场断流后部分流 5m40s 才恢复，5m 会在恢复前放弃。
			// 0 表示一直等到录制 duration 用尽（意图本身有 deadline 兜底，不会永久驻留）。
			MaxWait     time.Duration `default:"10m" desc:"流中断后等待其恢复的最长时间，超时放弃续录并告警；0 表示等到录制 duration 用尽"`
			Interval    time.Duration `default:"5s" desc:"续录看护的检查间隔"`
			MaxSegments int           `default:"0" desc:"单个录制最多产生的段数（首段计入），0 表示不限制"`
			Merge       struct {
				Enable     bool   `default:"true" desc:"断流续录产生的多段在录制结束后合并为单文件上传；仅对 local 与 s3 存储生效（oss/cos 未实现下载能力，会跳过并告警）"`
				FFmpegPath string `default:"ffmpeg" desc:"ffmpeg 可执行文件路径"`
				// MaxConcurrent 是全局合并并发上限。默认 1 表示全局串行：合并要
				// 下载段、跑 ffmpeg、再上传，多路同时进行会重现 finalize storm 的
				// IO 形态（磁盘读放大 + 录制侧 reader too slow）。
				MaxConcurrent int           `default:"1" desc:"同时执行的合并任务上限，默认 1（全局串行，避免多路同时下载/拼接挤占录制 IO）；0 或负数按 1 处理"`
				TempDir       string        `desc:"合并临时目录，空则用系统临时目录"`
				Timeout       time.Duration `default:"30m" desc:"单次合并超时"`
				SettleTimeout time.Duration `default:"10m" desc:"等待最后一段定稿的最长时间：录制意图结束后按该窗口重试收集段；到期仍与期望段数不符则放弃（保留多段并告警），不会按已有段强行合并"`
				KeepSegments  bool          `default:"false" desc:"合并成功后是否保留原段对象（排障用）"`
			} `desc:"多段合并配置"`
		} `desc:"录制断流自动恢复配置"`
	} `yaml:"record" desc:"录像配置"`

	// Limits 是录制资源软保护配置（yaml: mp4.limits）。
	Limits struct {
		MaxConcurrentRecordings int `default:"0" desc:"最大并发录制数，0 表示不限制。超限时请求进入有界等待队列（容量=上限×4），排队超过 30s 返回 503；自动录像(onpub/pull_on_start)、事件录像与 GB28181 下载录像共用该名额，自动录像排队超限时记录 Error 并保留参数。"`
		MaxMemoryMB             int `default:"0" desc:"录制内存预算(MB)，0 表示不限制。当前版本仅解析并预留，尚未强制执行。"`
	} `yaml:"limits" desc:"录制资源软保护配置"`

	// recordLimiter 在 Start 时按 Limits 初始化；为 nil 时按不限制处理。
	recordLimiter atomic.Pointer[RecordLimiter]

	// resumeStore 保存可自动续录的录制意图（mp4.record.autoresume）。
	// 零值可用；仅在 AutoResume.Enable 时被写入。
	resumeStore autoResumeStore

	// pendingMerges 保存「录制意图已结束、最后一段尚未定稿」的待合并条目，
	// 由续录看护 Tick 周期重试（见 segment_merge_trigger.go）。零值可用。
	pendingMerges pendingMergeStore

	// mergeQueue 是本次插件生命周期独占的录制段合并队列（Merge.Enable 时在
	// Start 注册）。必须是每实例一个：进程内重启（/api/restart）会造新插件，
	// 包级实例在上个生命周期已被 dispose，gotask 的 stopOnce 不重置，复用会让
	// 之后所有入队被静默拒绝。用 atomic.Pointer：Start 写入与看护 Tick goroutine
	// 的读取没有其它同步边（Tick 在子任务启动时即刻运行），不能靠注册顺序。
	mergeQueue atomic.Pointer[SegmentMergeQueue]

	// storageValidator 是录制存储校验的测试注入点；生产为 nil，走
	// Server.ValidateRecordingStorage。API 接线测试不启动完整存储子系统，
	// 但必须验证 StartRecord/StopRecord 对意图表的真实副作用。
	storageValidator func() error

	// recoveryTask 供 /api/recovery/* 手动触发与状态查询；Start 时存入。
	// 用 atomic 是因为 HTTP handler 可能先于/并发于插件启动被调用。
	recoveryTask atomic.Pointer[IndexRecoveryTask]
	// recoveryState 是恢复 API 的运行时状态（运行历史/最近恢复结果）。
	recoveryState recoveryAPIState
}

const defaultConfig m7s.DefaultYaml = `publish:
  speed: 1`

// DownloadHook 由 cluster 插件 Start 时注入。
// 返回非空 target(scheme+host 前缀,如 "http://10.0.0.5:8080")时,
// /download handler 302 到 target;返回 ("", false) 则走本地下载逻辑。
// 单机部署为 nil。
var DownloadHook func(streamPath string) (target string, ok bool)

// var exceptionChannel = make(chan *Exception)
var _ = m7s.InstallPlugin[MP4Plugin](m7s.PluginMeta{
	DefaultYaml:         defaultConfig,
	ServiceDesc:         &mp4pb.Api_ServiceDesc,
	RegisterGRPCHandler: mp4pb.RegisterApiHandler,
	NewPuller:           mp4pkg.NewPuller,
	NewRecorder:         mp4pkg.NewRecorder,
	NewPullProxy:        m7s.NewHTTPPullPorxy,
})

func init() {
	// Register MP4 control-plane methods that can be routed to the node hosting the stream.
	m7s.RegisterAPIRouteUnary("/mp4.api/List", func() any { return new(pb.RecordResponseList) })
	m7s.RegisterAPIRouteUnary("/mp4.api/Delete", func() any { return new(pb.ResponseDelete) })
	m7s.RegisterAPIRouteUnary("/mp4.api/EventStart", func() any { return new(mp4pb.ResponseEventRecord) })
	m7s.RegisterAPIRouteUnary("/mp4.api/StartRecord", func() any { return new(mp4pb.ResponseStartRecord) })
	m7s.RegisterAPIRouteUnary("/mp4.api/StopRecord", func() any { return new(mp4pb.ResponseStopRecord) })
	// StartRecord 在流尚未发布时需要等待（拉流刚发起/设备重连）；集群 APIRoute 下
	// 路由层也必须等待，否则拦截器会在进入插件 handler 前直接 404，插件的
	// record.waitforpublisher 窗口完全失效。其它 mp4 方法保持原有一次性路由行为。
	m7s.RegisterAPIRouteWaitStream("/mp4.api/StartRecord")
	// StopRecord 的副作用对象是节点内存态（录制任务/自动续录意图）：流断线或迁移后，
	// 集群无法按 streamPath 寻址到持有意图的节点，stop 必须广播到所有节点才能保证
	// 「显式 stop 优先于自动续录」。
	m7s.RegisterAPIRouteBroadcastOnNotFound("/mp4.api/StopRecord")
}

func (p *MP4Plugin) RegisterHandler() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"/download/{streamPath...}":           p.download,
		"/extract/compressed/{streamPath...}": p.extractCompressedVideoHandel,
		"/extract/gop/{streamPath...}":        p.extractGopVideoHandel,
		"/snap/{streamPath...}":               p.snapHandel,
		"/api/upload/exhausted":               p.handleListExhaustedUploads,
		"/api/upload/retry":                   p.handleRetryUpload,
		"/api/recovery/list":                  p.handleRecoveryList,
		"/api/recovery/run":                   p.handleRecoveryRun,
		"/api/recovery/status/{id}":           p.handleRecoveryStatus,
	}
}

// applyRecordIndexConfig 把 record.index 注入 pkg 层录制器，并在索引关闭时告警。
//
// 告警必须走插件的 logger（p.Warn）：pkg 层没有插件 logger，用 slog.Default()
// 会绕过插件的日志路由（文件/级别/远端汇集），导致“恢复能力被关闭”这条
// 关键信息只出现在控制台。
func (p *MP4Plugin) applyRecordIndexConfig() {
	cfg := mp4pkg.IndexConfig{
		Enable:        p.RecordConfig.Index.Enable,
		FlushInterval: p.RecordConfig.Index.FlushInterval,
	}
	mp4pkg.SetIndexConfig(cfg)
	if !cfg.Enable {
		p.Warn("record.index disabled: recordings will not write a sidecar index, so interrupted recordings cannot be recovered on restart",
			"flushInterval", cfg.FlushInterval)
	}
}

// applyRecordMinDurationConfig 把 record.minduration 注入 pkg 层录制器。
// 与索引配置同样的原因：录制器在 pkg 包内，无法直接读取插件配置。
//
// 只覆盖本插件负责的字段，其余保持 pkg 层现值：整体 New 一份结构会在将来
// 新增字段时把它们静默清零（该结构是跨包共享的全局状态）。
func (p *MP4Plugin) applyRecordMinDurationConfig() {
	cfg := mp4pkg.GetRecordConfig()
	cfg.MinDuration = p.RecordConfig.MinDuration
	mp4pkg.SetRecordConfig(cfg)
}

func (p *MP4Plugin) Start() (err error) {
	// 录制并发软保护：0 表示不限制，保持既有行为（无队列、无拒绝）。
	p.recordLimiter.Store(NewRecordLimiter(p.Limits.MaxConcurrentRecordings))
	if p.Limits.MaxMemoryMB > 0 {
		// 预留配置：当前版本只解析、记录，不执行内存预算判定。
		p.Warn("limits.maxmemorymb is configured but not enforced yet",
			"maxMemoryMB", p.Limits.MaxMemoryMB)
	}

	// 录制器在 pkg 包内，无法直接读取插件配置；在录制开始前注入。
	p.applyRecordIndexConfig()
	p.applyRecordMinDurationConfig()

	storageType := ""
	if p.Server != nil {
		storageType = p.Server.GetStorageStatus().ActiveType
	}
	p.warnRecordingIOConfig(storageType)

	if p.DB != nil {
		err = p.DB.AutoMigrate(&Exception{})
		if err != nil {
			return
		}
		err = p.DB.AutoMigrate(&mp4pkg.TagModel{})
		if err != nil {
			return
		}
		if p.OverwritePercent > 0 {
			var storageTask StorageManagementTask
			storageTask.DB = p.DB
			storageTask.DiskMaxPercent = p.DiskMaxPercent
			storageTask.OverwritePercent = p.OverwritePercent
			storageTask.RecordFileExpireDays = p.RecordFileExpireDays
			storageTask.plugin = p
			p.AddTask(&storageTask)
		}
	}

	// 恢复任务合并了旧 RecordRecoveryTask：启动扫描先补 DB 记录（AutoRecovery），
	// 再定稿 sidecar。索引定稿不依赖 DB，因此即使 DB 未启用也会运行。
	// onstart=false 只关闭索引扫描；AutoRecovery 的 DB 补录仍在任务 Start 中执行。
	//
	// 任务始终注册：/api/recovery/run 需要在关闭启动扫描时仍能手动触发，
	// 同时保留运行状态供 /api/recovery/status 查询。空闲的 Work 无额外开销。
	recoveryTask := &IndexRecoveryTask{
		DB:            p.DB,
		plugin:        p,
		Dirs:          p.RecordConfig.Recovery.Dirs,
		Concurrency:   p.RecordConfig.Recovery.Concurrency,
		MinAge:        p.RecordConfig.Recovery.MinAge,
		RerunInterval: p.RecordConfig.Recovery.RerunInterval,
		RunOnStart:    p.RecordConfig.Recovery.OnStart,
		RunDBBackfill: p.AutoRecovery && p.DB != nil,
	}
	// 按 sidecar 记录的存储类型解析上传后端：用本 server 的 registry 且
	// 绝不回落到当前活跃存储（S3 不可用时也不写 local）。
	if server := p.Server; server != nil {
		recoveryTask.ResolveUploadStorage = server.GetStorageForType
	}
	// 恢复能力校验必须在注册任务之前：任务用 AddTask 注册（未 WaitStarted），
	// Start() 返回的 error 不会让插件启动失败，只有在这里返回才能阻断带病上线。
	dirs, missing := recoveryTask.describeRecoveryDirs()
	if err := validateRecoveryDirs(dirs, missing, p.RecordConfig.Recovery.RequiredDirs); err != nil {
		p.Error("recovery dirs validation failed",
			"error", err, "dirs", dirs, "missingDirs", missing, "tempdir", recoveryTask.mediaTempDir())
		return err
	}
	// observer 必须在任务启动前设置（之后只读）。
	recoveryTask.observer = p.observeRecovery
	p.recoveryTask.Store(recoveryTask)
	p.AddTask(recoveryTask)

	// 多段合并队列：仅在续录与合并同时开启时注册（两者缺一都没人会登记待
	// 合并条目，注册空队列纯属浪费）。必须在 autoResumeTask 之前注册：看护
	// Tick 启动即跑，首轮就应能看到队列。
	if p.shouldRegisterMergeQueue() {
		p.startSegmentMergeQueue()
	}
	// 录制断流自动恢复看护：仅开启时注册（空闲 Tick 也有开销）。
	// 独立于 recoveryTask：前者只管崩溃残留定稿，这里管"流恢复后自动续录"。
	if p.RecordConfig.AutoResume.Enable {
		p.AddTask(&autoResumeTask{plugin: p})
	}
	// go func() { //处理所有异常，录像中断异常、录像读取异常、录像导出文件中断、磁盘容量低于阈值异常、磁盘异常
	// 	for exception := range exceptionChannel {
	// 		p.SendToThirdPartyAPI(exception)
	// 	}
	// }()
	_, port, _ := strings.Cut(p.GetCommonConf().HTTP.ListenAddr, ":")
	if port == "80" {
		p.PlayAddr = append(p.PlayAddr, "http://{hostName}/mp4/{streamPath}.mp4")
	} else if port != "" {
		p.PlayAddr = append(p.PlayAddr, fmt.Sprintf("http://{hostName}:%s/mp4/{streamPath}.mp4", port))
	}
	_, port, _ = strings.Cut(p.GetCommonConf().HTTP.ListenAddrTLS, ":")
	if port == "443" {
		p.PlayAddr = append(p.PlayAddr, "https://{hostName}/mp4/{streamPath}.mp4")
	} else if port != "" {
		p.PlayAddr = append(p.PlayAddr, fmt.Sprintf("https://{hostName}:%s/mp4/{streamPath}.mp4", port))
	}
	return
}

// shouldRegisterMergeQueue 报告是否需要注册多段合并队列：续录与合并必须同时
// 开启，缺一都不会有人登记待合并条目（E5）。
func (p *MP4Plugin) shouldRegisterMergeQueue() bool {
	return p.RecordConfig.AutoResume.Enable && p.RecordConfig.AutoResume.Merge.Enable
}

func (p *MP4Plugin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	redirectPath := strings.TrimPrefix(r.URL.Path, "/")
	if p.Server != nil && p.Server.RedirectIfNeeded(w, r, "mp4", redirectPath) {
		p.Debug("redirect issued", "protocol", "http", "path", redirectPath)
		return
	}
	streamPath := strings.TrimSuffix(redirectPath, ".mp4")
	if r.URL.RawQuery != "" {
		streamPath += "?" + r.URL.RawQuery
	}
	sub, err := p.Subscribe(r.Context(), streamPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sub.RemoteAddr = r.RemoteAddr
	var ctx util.HTTP_WS_Writer
	ctx.Conn, err = sub.CheckWebSocket(w, r)
	if err != nil {
		return
	}
	ctx.WriteTimeout = p.GetCommonConf().WriteTimeout
	ctx.ContentType = "video/mp4"
	ctx.ServeHTTP(w, r)

	muxer := mp4pkg.NewMuxer(mp4pkg.FLAG_FRAGMENT)
	err = muxer.WriteInitSegment(&ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var audio, video *mp4pkg.Track
	var nextFragmentId uint32
	if sub.Publisher.HasVideoTrack() && sub.SubVideo {
		v := sub.Publisher.VideoTrack.AVTrack
		if err = v.WaitReady(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var codecID box.MP4_CODEC_TYPE
		switch v.ICodecCtx.FourCC() {
		case codec.FourCC_H264:
			codecID = box.MP4_CODEC_H264
		case codec.FourCC_H265:
			codecID = box.MP4_CODEC_H265
		}
		video = muxer.AddTrack(codecID)
		video.Timescale = 1000
		video.Samplelist = []box.Sample{
			{
				KeyFrame: true,
			},
		}
		video.ICodecCtx = v.ICodecCtx
	}

	if sub.Publisher.HasAudioTrack() && sub.SubAudio {
		a := sub.Publisher.AudioTrack.AVTrack
		if err = a.WaitReady(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var codecID box.MP4_CODEC_TYPE
		switch a.ICodecCtx.FourCC() {
		case codec.FourCC_MP4A:
			codecID = box.MP4_CODEC_AAC
		case codec.FourCC_ALAW:
			codecID = box.MP4_CODEC_G711A
		case codec.FourCC_ULAW:
			codecID = box.MP4_CODEC_G711U
		case codec.FourCC_OPUS:
			codecID = box.MP4_CODEC_OPUS
		}
		audio = muxer.AddTrack(codecID)
		audio.Timescale = 1000
		audio.ICodecCtx = a.ICodecCtx
		audio.Samplelist = []box.Sample{
			{
				KeyFrame: true,
			},
		}
	}
	err = muxer.WriteMoov(&ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	ctx.Flush()
	m7s.PlayBlock(sub, func(frame *mp4pkg.AudioFrame) (err error) {
		if audio.Samplelist[0].Buffers != nil {
			audio.Samplelist[0].Duration = sub.AudioReader.AbsTime - audio.Samplelist[0].Timestamp
			nextFragmentId++
			// Create moof box for this track
			moof := audio.MakeMoof(nextFragmentId)
			// Create mdat box for this track
			mdat := box.CreateMemoryBox(box.TypeMDAT, audio.Samplelist[0].Memory)
			box.WriteTo(&ctx, moof, mdat)
			err = ctx.Flush()
		}
		audio.Samplelist[0].Timestamp = sub.AudioReader.AbsTime
		audio.Samplelist[0].Memory = frame.Memory
		return
	}, func(frame *mp4pkg.VideoFrame) (err error) {
		if video.Samplelist[0].Buffers != nil {
			video.Samplelist[0].Duration = sub.VideoReader.AbsTime - video.Samplelist[0].Timestamp
			nextFragmentId++
			// Create moof box for this track
			moof := video.MakeMoof(nextFragmentId)
			// Create mdat box for this track
			mdat := box.CreateMemoryBox(box.TypeMDAT, video.Samplelist[0].Memory)
			box.WriteTo(&ctx, moof, mdat)
			err = ctx.Flush()
		}
		video.Samplelist[0].Memory = frame.Memory
		video.Samplelist[0].Timestamp = sub.VideoReader.AbsTime
		video.Samplelist[0].CTS = uint32(frame.CTS / time.Millisecond)
		video.Samplelist[0].KeyFrame = sub.VideoReader.Value.IDR
		return
	})
}
