package m7s

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	runtimepprof "runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"m7s.live/v5/pkg/storage"

	"gopkg.in/yaml.v3"

	"github.com/shirou/gopsutil/v4/cpu"

	task "github.com/eanfs/gotask"
	"m7s.live/v5/pkg/config"

	sysruntime "runtime"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"

	"github.com/phsym/console-slog"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"gorm.io/gorm"
	"m7s.live/v5/pb"
	. "m7s.live/v5/pkg"
	"m7s.live/v5/pkg/auth"
	"m7s.live/v5/pkg/db"
	"m7s.live/v5/pkg/util"
)

var (
	Version      = "v5.0.0"
	MergeConfigs = [...]string{"Publish", "Subscribe", "HTTP", "PublicIP", "PublicIPv6", "LogLevel", "EnableAuth", "DB", "Hook"}
	ExecPath     = os.Args[0]
	ExecDir      = filepath.Dir(ExecPath)
	ServerMeta   = PluginMeta{
		Name:         "Global",
		Version:      Version,
		NewPullProxy: NewHTTPPullPorxy,
		NewPuller:    NewAnnexBPuller,
	}
	Servers           task.RootManager[uint32, *Server]
	defaultLogHandler = console.NewHandler(os.Stdout, &console.HandlerOptions{TimeFormat: "15:04:05.000000"})
)

type (
	ServerConfig struct {
		FatalDir      string                   `default:"fatal" desc:""`
		PulseInterval time.Duration            `default:"5s" desc:"心跳事件间隔"`                               //心跳事件间隔
		DisableAll    bool                     `default:"false" desc:"禁用所有插件"`                            //禁用所有插件
		Armed         bool                     `default:"false" desc:"布防状态,true=布防(启用录像),false=撤防(禁用录像)"` //布防状态
		StreamAlias   map[config.Regexp]string `desc:"流别名"`
		Location      map[config.Regexp]string `desc:"HTTP路由转发规则,key为正则表达式,value为目标地址"`
		PullProxy     []*PullProxyConfig
		// PullReadTimeout 是拉流代理读超时的全局下限（yaml: global.pullreadtimeout）：
		// 小于它的代理取值会被提升，更大的代理取值保留；0 表示不设下限，代理未配置
		// 时沿用内置默认 10s。
		// 动机：RTSP 拉流内置 10s 读超时，网络秒级抖动即断开 -> unpublish ->
		// 挂在该 publisher 上的录制终止（60 分钟长录被切成多段甚至彻底停录）。
		// 现场可在 yaml 写 global.pullreadtimeout: 30s 统一放宽所有拉流代理；
		// 旧版 API 会把未指定的 readtimeout 写成 10s 存入 DB，因此这里必须是下限，
		// 否则存量代理不受影响。
		PullReadTimeout time.Duration `desc:"拉流代理读超时的全局下限；小于它的代理取值会被提升，0 表示不设下限"`
		PushProxy       []*PushProxyConfig
		Admin           struct {
			zipReader      *zip.ReadCloser
			zipLastModTime time.Time
			lastCheckTime  time.Time
			EnableLogin    bool   `default:"false" desc:"启用登录机制"` //启用登录机制
			FilePath       string `default:"admin.zip" desc:"管理员界面文件路径"`
			HomePage       string `default:"home" desc:"管理员界面首页"`
			// SecretKey JWT 签名密钥；也可用环境变量 M7S_SECRET_KEY 覆盖（优先级更高）
			SecretKey string `default:"m7s_secret_key" desc:"JWT签名密钥,可用环境变量M7S_SECRET_KEY覆盖"`
			Users     []struct {
				Username string `desc:"用户名"`
				Password string `desc:"密码"`
				Role     string `default:"user" desc:"角色,可选值:admin,user"`
			} `desc:"用户列表,仅在启用登录机制时生效"`
		} `desc:"管理员界面配置"`
		Storage                   map[string]any
		StorageAllowLocalFallback bool                 `default:"false" desc:"配置的S3不可用时是否临时使用本地存储;启用后仍保持降级状态并后台重连"`
		Upload                    storage.UploadConfig `desc:"录像上传管理配置"`
	}
	WaitStream struct {
		StreamPath string
		SubscriberCollection
		Progress SubscriptionProgress
	}
	Step struct {
		Name        string
		Description string
		Error       string
		StartedAt   time.Time
		CompletedAt time.Time
	}
	SubscriptionProgress struct {
		Steps       []Step
		CurrentStep int
	}
	Server struct {
		pb.UnimplementedApiServer
		pb.UnimplementedAuthServer
		Plugin

		ServerConfig
		Plugins              util.Collection[string, *Plugin]
		Streams              util.Manager[string, *Publisher]
		AliasStreams         util.Collection[string, *AliasStream]
		Waiting              WaitManager
		Pulls                task.WorkCollection[string, *PullJob]
		Pushs                task.WorkCollection[string, *PushJob]
		Records              task.WorkCollection[string, *RecordJob]
		Transforms           TransformManager
		PullProxies          PullProxyManager
		PushProxies          PushProxyManager
		Subscribers          SubscriberCollection
		LogHandler           MultiLogHandler
		redirectAdvisor      RedirectAdvisor
		redirectOnce         sync.Once
		pullProxyMu          sync.Mutex
		apiList              []string
		grpcServer           *grpc.Server
		grpcClientConn       *grpc.ClientConn
		lastSummaryTime      time.Time
		lastSummary          *pb.SummaryResponse
		conf                 any
		configFilePath       string
		configFileContent    []byte
		disabledPlugins      []*Plugin
		prometheusDesc       prometheusDesc
		storageRuntime       *storageRuntime
		storageReconnectWork *StorageReconnectWork
		apiRoute             *apiRouter
		rawConfig            RawConfig
		// cpuPercent 由 startCPUWatchdog 独立 goroutine 异步更新，避免在事件循环内阻塞
		cpuPercent atomic.Uint32
	}
	CheckSubWaitTimeout struct {
		task.TickTask
		s *Server
	}
	RawConfig = map[string]map[string]any
)

func (w *WaitStream) GetKey() string {
	return w.StreamPath
}

func NewServer(conf any) (s *Server) {
	s = &Server{
		conf:            conf,
		disabledPlugins: make([]*Plugin, 0),
	}
	s.ID = task.GetNextTaskID()
	s.Meta = &ServerMeta
	s.SetDescriptions(task.Description{
		"version":   Version,
		"goVersion": sysruntime.Version(),
		"os":        sysruntime.GOOS,
		"arch":      sysruntime.GOARCH,
		"cpus":      int32(sysruntime.NumCPU()),
	})
	//s.Transforms.PublishEvent = make(chan *Publisher, 10)
	s.prometheusDesc.init()
	return
}

func Run(ctx context.Context, conf any) (err error) {
	for err = ErrRestart; errors.Is(err, ErrRestart); err = Servers.AddTask(NewServer(conf), ctx).WaitStopped() {
	}
	return
}

func exit() {
	for _, meta := range plugins {
		if meta.OnExit != nil {
			meta.OnExit()
		}
	}
	if ServerMeta.OnExit != nil {
		ServerMeta.OnExit()
	}
	os.Exit(0)
}

var checkInterval = time.Second * 3 // 检查间隔为3秒

func init() {
	Servers.Init()
	Servers.AddTask(&asyncStopQueue)
	Servers.OnStop(func() {
		time.AfterFunc(3*time.Second, exit)
	})
	Servers.OnDispose(exit)
}

func (s *Server) loadAdminZip() {
	if s.Admin.zipReader != nil {
		s.Admin.zipReader.Close()
		s.Admin.zipReader = nil
	}
	if info, err := os.Stat(s.Admin.FilePath); err == nil {
		s.Admin.zipLastModTime = info.ModTime()
		s.Admin.zipReader, _ = zip.OpenReader(s.Admin.FilePath)
	}
}

func (s *Server) GetKey() uint32 {
	return s.ID
}

type errLogger struct {
	*slog.Logger
}

func (l errLogger) Println(v ...interface{}) {
	l.Error("Exporter promhttp err: ", v...)
}

func (s *Server) Start() (err error) {
	if err = util.CreateShutdownScript(); err != nil {
		s.Error("create shutdown script error:", err)
	}
	s.Server = s
	s.handler = s
	httpConf, tcpConf := &s.config.HTTP, &s.config.TCP
	httpConf.ListenAddr = ":8080"
	tcpConf.ListenAddr = ":50051"
	s.LogHandler.SetLevel(slog.LevelDebug)
	s.LogHandler.Add(defaultLogHandler)
	s.Logger = slog.New(&s.LogHandler).With("server", s.ID)
	storage.SetLogger(s.Logger) // 设置 storage 包的 logger
	s.Waiting.Logger = s.Logger

	var httpMux http.Handler = httpConf.CreateHttpMux()
	mux := runtime.NewServeMux(
		runtime.WithMarshalerOption("text/plain", &pb.TextPlain{}),
		runtime.WithRoutingErrorHandler(func(_ context.Context, _ *runtime.ServeMux, _ runtime.Marshaler, w http.ResponseWriter, r *http.Request, _ int) {
			httpMux.ServeHTTP(w, r)
		}),
	)
	httpConf.SetMux(mux)

	var cg RawConfig
	var configYaml []byte
	switch v := s.conf.(type) {
	case string:
		if _, err = os.Stat(v); err != nil {
			v = filepath.Join(ExecDir, v)
		}
		s.configFilePath = v
		if configYaml, err = os.ReadFile(v); err != nil {
			s.Warn("read config file failed", "error", err.Error())
		} else {
			s.configFileContent = configYaml
		}
	case []byte:
		configYaml = v
	case RawConfig:
		cg = v
	}
	if configYaml != nil {
		if err = yaml.Unmarshal(configYaml, &cg); err != nil {
			s.Error("parsing yml", "error", err)
		}
	}
	for key, value := range cg {
		if strings.Contains(key, "-") {
			key = strings.ReplaceAll(key, "-", "")
			cg[key] = value
		} else if strings.Contains(key, "_") {
			key = strings.ReplaceAll(key, "_", "")
			cg[key] = value
		}
	}
	s.rawConfig = cg
	s.Config.Parse(&s.config, "GLOBAL")
	s.Config.Parse(&s.ServerConfig, "GLOBAL")
	if cg != nil {
		s.Config.ParseUserFile(cg["global"])
	}
	// Pragmatic cluster integration: if `cluster:` is configured, enable apiRoute by default
	// (unless user explicitly set global.apiRoute.enable=false).
	if s.rawConfig != nil && s.rawConfig["cluster"] != nil {
		explicitDisable := false
		if g := s.rawConfig["global"]; g != nil {
			apiRouteAny, ok := g["apiRoute"]
			if !ok {
				apiRouteAny = g["apiroute"]
			}
			if m, ok := apiRouteAny.(map[string]any); ok {
				if v, ok := m["enable"]; ok {
					if b, ok := v.(bool); ok && !b {
						explicitDisable = true
					}
				}
			}
		}
		if !explicitDisable {
			s.config.APIRoute.Enable = true
		}
	}
	// JWT 密钥：M7S_SECRET_KEY > global.admin.secretkey > 默认 m7s_secret_key
	auth.InitSecretKey(s.ServerConfig.Admin.SecretKey)
	s.LogHandler.SetLevel(ParseLevel(s.config.LogLevel))
	s.initStorage()
	// 初始化上传并发控制器（配置来自 ServerConfig.Upload，0 值由 InitUploadManager 兜底）
	storage.InitUploadManager(s.ServerConfig.Upload)
	err = debug.SetCrashOutput(util.InitFatalLog(s.FatalDir), debug.CrashOptions{})
	if err != nil {
		s.Error("SetCrashOutput", "error", err)
		return
	}

	s.registerHandler(map[string]http.HandlerFunc{
		"/api/config/json/{name}":             s.api_Config_JSON_,
		"/api/config/yaml/all":                s.api_Config_YAML_All,
		"/api/stream/annexb/{streamPath...}":  s.api_Stream_AnnexB_,
		"/api/videotrack/sse/{streamPath...}": s.api_VideoTrack_SSE,
		"/api/audiotrack/sse/{streamPath...}": s.api_AudioTrack_SSE,
		"/annexb/{streamPath...}":             s.annexB,
		"/api/storage/schemas":                s.GetStorageSchemas,
		"/api/storage/status":                 s.GetStorageStatusHTTP,
	})

	if s.config.DSN != "" {
		if factory, ok := db.Factory[s.config.DBType]; ok {
			s.DB, err = gorm.Open(factory(s.config.DSN), &gorm.Config{})
			if err != nil {
				s.Error("failed to connect database", "error", err, "dsn", s.config.DSN, "type", s.config.DBType)
				return
			}
			sqlDB, _ := s.DB.DB()
			// SQLite/DuckDB 是单写者文件库:连接池 >1 时并发写以
			// "database is locked" 失败——录制启动的 record_streams INSERT 在
			// 帧回调里等锁直至超时(实测 10s)→ 订阅者被 ring buffer 丢弃 →
			// 录制反复重启雪崩。单连接让全部 DB 访问在池内排队,普通写毫秒级。
			if s.config.DBType == "sqlite" || s.config.DBType == "duckdb" {
				sqlDB.SetMaxIdleConns(1)
				sqlDB.SetMaxOpenConns(1)
			} else {
				sqlDB.SetMaxIdleConns(25)
				sqlDB.SetMaxOpenConns(100)
			}
			sqlDB.SetConnMaxLifetime(5 * time.Minute)
			// Auto-migrate models
			if err = s.DB.AutoMigrate(&db.User{}, &PullProxyConfig{}, &PushProxyConfig{}, &StreamAliasDB{}, &AlarmInfo{}, &UploadTask{}); err != nil {
				s.Error("failed to auto-migrate models", "error", err)
				return
			}
			// Create users from configuration if EnableLogin is true
			if s.ServerConfig.Admin.EnableLogin {
				for _, userConfig := range s.ServerConfig.Admin.Users {
					var user db.User
					// Check if user exists
					if err = s.DB.Where("username = ?", userConfig.Username).First(&user).Error; err != nil {
						// Create user if not exists
						user = db.User{
							Username: userConfig.Username,
							Password: userConfig.Password,
							Role:     userConfig.Role,
						}
						if err = s.DB.Create(&user).Error; err != nil {
							s.Error("failed to create user", "error", err, "username", userConfig.Username)
							continue
						}
						s.Info("created user from config", "username", userConfig.Username)
					} else {
						// Update existing user with config values
						user.Password = userConfig.Password
						user.Role = userConfig.Role
						if err = s.DB.Save(&user).Error; err != nil {
							s.Error("failed to update user", "error", err, "username", userConfig.Username)
							continue
						}
						s.Info("updated user from config", "username", userConfig.Username)
					}
				}
				if len(s.ServerConfig.Admin.Users) > 0 {
					configuredUsers := make(map[string]struct{}, len(s.ServerConfig.Admin.Users))
					for _, userConfig := range s.ServerConfig.Admin.Users {
						configuredUsers[strings.ToLower(strings.TrimSpace(userConfig.Username))] = struct{}{}
					}

					var defaultAdmin db.User
					if err = s.DB.Where("username = ?", "admin").First(&defaultAdmin).Error; err == nil {
						_, hasAdminInConfig := configuredUsers["admin"]
						if !hasAdminInConfig && defaultAdmin.Role == "admin" && defaultAdmin.CheckPassword("admin") {
							if err = s.DB.Delete(&defaultAdmin).Error; err != nil {
								s.Error("failed to delete default admin user", "error", err)
							} else {
								s.Info("deleted default admin user because admin.users is configured")
							}
						}
					}
				}
			}
			// Create default admin user only when login is enabled, no users are configured, and no users exist in DB
			if s.ServerConfig.Admin.EnableLogin && len(s.ServerConfig.Admin.Users) == 0 {
				var count int64
				s.DB.Model(&db.User{}).Count(&count)
				if count == 0 {
					adminUser := &db.User{
						Username: "admin",
						Password: "admin",
						Role:     "admin",
					}
					if err = s.DB.Create(adminUser).Error; err != nil {
						s.Error("failed to create default admin user", "error", err)
						return
					}
				}
			}
		}
	}

	if httpConf.ListenAddrTLS != "" {
		s.AddDependTask(CreateHTTPSWork(httpConf, s.Logger))
	}
	if httpConf.ListenAddr != "" {
		s.AddDependTask(CreateHTTPWork(httpConf, s.Logger))
	}

	var grpcServer *GRPCServer
	if tcpConf.ListenAddr != "" {
		s.grpcServer = grpc.NewServer(grpc.ChainUnaryInterceptor(
			s.AuthInterceptor(),
			s.RouteInterceptor(),
		))
		pb.RegisterApiServer(s.grpcServer, s)
		pb.RegisterAuthServer(s.grpcServer, s)
		s.grpcClientConn, err = grpc.DialContext(s.Context, tcpConf.ListenAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			s.Error("failed to dial", "error", err)
			return
		}
		s.Using(s.grpcClientConn)
		if err = pb.RegisterApiHandler(s.Context, mux, s.grpcClientConn); err != nil {
			s.Error("register handler failed", "error", err)
			return
		}
		if err = pb.RegisterAuthHandler(s.Context, mux, s.grpcClientConn); err != nil {
			s.Error("register auth handler failed", "error", err)
			return
		}
		grpcServer = &GRPCServer{s: s, tcpTask: tcpConf.CreateTCPWork(s.Logger, nil)}
		if err = s.AddTask(grpcServer.tcpTask).WaitStarted(); err != nil {
			s.Error("failed to listen", "error", err)
			return
		}
	}

	if s.storageReconnectWork != nil {
		s.AddTask(s.storageReconnectWork)
	}
	// OnStart 必须在 AddTask 之前注册：AddTask 会立即启动任务，而 OnStart 只是把回调
	// 追加进 afterStartListeners，不检查任务是否已启动，该切片又只在启动流程里消费一次。
	// 注册晚了回调就永远不触发（补传调度器与心跳检查都曾因此静默失效）。
	// 启动上传补传调度器（定时检查失败的上传任务并重试）
	if s.DB != nil {
		s.Records.OnStart(func() {
			s.Records.AddTask(&UploadRetryScheduler{s: s})
		})
	}
	if s.PulseInterval > 0 {
		s.Streams.OnStart(func() {
			s.Streams.AddTask(&CheckSubWaitTimeout{s: s})
		})
	}
	s.AddTask(&s.Records)
	s.AddTask(&s.Streams)
	s.AddTask(&s.Pulls)
	s.AddTask(&s.Pushs)
	s.AddTask(&s.Transforms)
	s.AddTask(&s.PullProxies)
	s.AddTask(&s.PushProxies)
	s.AddTask(&webHookQueueTask)
	promReg := prometheus.NewPedanticRegistry()
	promReg.MustRegister(s)
	for _, plugin := range plugins {
		p := plugin.Init(s, cg[strings.ToLower(plugin.Name)])
		if !p.Disabled {
			if collector, ok := p.handler.(prometheus.Collector); ok {
				promReg.MustRegister(collector)
			}
		}
	}
	promhttpHandler := promhttp.HandlerFor(prometheus.Gatherers{
		prometheus.DefaultGatherer,
		promReg,
	},
		promhttp.HandlerOpts{
			ErrorLog:      errLogger{s.Logger},
			ErrorHandling: promhttp.ContinueOnError,
		})
	s.handle("/api/metrics", promhttpHandler)
	if grpcServer != nil {
		s.AddTask(grpcServer, s.Logger)
	}
	s.loadAdminZip()
	// s.Transforms.AddTask(&TransformsPublishEvent{Transforms: &s.Transforms})
	s.Info("server started")
	s.startCPUWatchdog()
	s.OnStart(func() {
		for streamPath, conf := range s.config.Pull {
			s.Pull(streamPath, conf, nil)
		}
		for plugin := range s.Plugins.Range {
			if plugin.Meta.NewPuller != nil {
				for streamPath, conf := range plugin.config.Pull {
					plugin.handler.Pull(streamPath, conf, nil)
				}
			}
			if plugin.Meta.NewTransformer != nil {
				for streamPath := range plugin.config.Transform {
					plugin.onSubscribe(streamPath, url.Values{}) //按需转换
					// transformer := plugin.Meta.Transformer()
					// transformer.GetTransformJob().Init(transformer, plugin, streamPath, conf)
				}
			}
		}
		if s.DB != nil {
			s.initPullProxies()
			s.initPushProxies()
			s.initStreamAlias()
		} else {
			s.initPullProxiesWithoutDB()
			s.initPushProxiesWithoutDB()
		}
	})
	if sender, webhook := s.getHookSender(config.HookOnSystemStart); sender != nil {
		alarmInfo := AlarmInfo{
			AlarmName: string(config.HookOnSystemStart),
			AlarmType: config.AlarmStartupRunning,
		}
		sender(webhook, alarmInfo)
	}
	return
}

func (s *Server) initPullProxies() {
	// 1. First read all pull proxies from database, excluding disabled ones
	var pullProxies []*PullProxyConfig
	s.DB.Where("status != ?", PullProxyStatusDisabled).Find(&pullProxies)

	// Create a map for quick lookup of existing proxies
	existingPullProxies := make(map[uint]*PullProxyConfig)
	for _, proxy := range pullProxies {
		existingPullProxies[proxy.ID] = proxy
		proxy.Status = PullProxyStatusOffline
		proxy.InitializeWithServer(s)
	}

	// 2. Process and override with config data
	for _, configProxy := range s.PullProxy {
		if configProxy.ID != 0 {
			configProxy.InitializeWithServer(s)
			// Update or insert into database
			s.DB.Save(configProxy)

			// Override existing proxy or add to list
			if existing, ok := existingPullProxies[configProxy.ID]; ok {
				// Update existing proxy with config values
				existing.URL = configProxy.URL
				existing.Type = configProxy.Type
				existing.Name = configProxy.Name
				existing.PullOnStart = configProxy.PullOnStart
			} else {
				pullProxies = append(pullProxies, configProxy)
			}
		}
	}

	// 3. Finally add all proxies to collections, excluding disabled ones
	for _, proxy := range pullProxies {
		if proxy.CheckInterval == 0 {
			proxy.CheckInterval = time.Second * 10
		}
		if proxy.PullOnStart {
			proxy.Pull.MaxRetry = -1
		}
		if proxy.Status != PullProxyStatusDisabled {
			s.createPullProxy(proxy)
		}
	}
}

func (s *Server) initPushProxies() {
	// 1. Read all push proxies from database
	var pushProxies []*PushProxyConfig
	s.DB.Find(&pushProxies)

	// Create a map for quick lookup of existing proxies
	existingPushProxies := make(map[uint]*PushProxyConfig)
	for _, proxy := range pushProxies {
		existingPushProxies[proxy.ID] = proxy
		proxy.Status = PushProxyStatusOffline
		proxy.InitializeWithServer(s)
	}

	// 2. Process and override with config data
	for _, configProxy := range s.PushProxy {
		if configProxy.ID != 0 {
			configProxy.InitializeWithServer(s)
			// Update or insert into database
			s.DB.Save(configProxy)

			// Override existing proxy or add to list
			if existing, ok := existingPushProxies[configProxy.ID]; ok {
				// Update existing proxy with config values
				existing.URL = configProxy.URL
				existing.Type = configProxy.Type
				existing.Name = configProxy.Name
				existing.PushOnStart = configProxy.PushOnStart
				existing.Audio = configProxy.Audio
			} else {
				pushProxies = append(pushProxies, configProxy)
			}
		}
	}

	// 3. Finally add all proxies to collections
	for _, proxy := range pushProxies {
		s.createPushProxy(proxy)
	}
}

func (s *Server) initPullProxiesWithoutDB() {
	// Process config proxies without database
	for _, proxy := range s.PullProxy {
		if proxy.ID != 0 {
			proxy.InitializeWithServer(s)
			s.createPullProxy(proxy)
		}
	}
}

func (s *Server) initPushProxiesWithoutDB() {
	// Process config proxies without database
	for _, proxy := range s.PushProxy {
		if proxy.ID != 0 {
			proxy.InitializeWithServer(s)
			s.createPushProxy(proxy)
		}
	}
}

func (c *CheckSubWaitTimeout) GetTickInterval() time.Duration {
	return c.s.PulseInterval
}

func (c *CheckSubWaitTimeout) Tick(any) {
	// Recover from panics to prevent crashing the Streams event loop.
	// TickTask.Tick() runs INSIDE the parent Job's event loop goroutine
	// with no per-task recover. A panic here (e.g., from cpu.Percent on
	// some Linux configurations) would kill the entire Streams event loop,
	// leaving all future subscribers without timeout enforcement.
	defer func() {
		if r := recover(); r != nil {
			c.Error("tick panic recovered", "err", r, "stack", string(debug.Stack()))
		}
	}()
	// 直接读取由 startCPUWatchdog 异步维护的原子值，避免在事件循环内同步阻塞 ~1s
	cpuPct := float64(c.s.cpuPercent.Load())
	c.Info("tick", "cpu", fmt.Sprintf("%.0f%%", cpuPct), "streams", c.s.Streams.Length, "subscribers", c.s.Subscribers.Length, "waits", c.s.Waiting.Length)
	c.s.Waiting.checkTimeout()

	// Scan all running subscribers for ones that are stuck (publisher gone /
	// disposed but Run() goroutine has not exited). This is a safety net for
	// any race or missed signal that our per-subscriber self-timeout doesn't
	// catch.
	c.s.Subscribers.Range(func(sub *Subscriber) bool {
		if sub.IsStopped() {
			return true
		}
		// Case 1: subscriber is still waiting for a publisher past WaitTimeout.
		if sub.waitingPublish() {
			waitTimeout := sub.Subscribe.WaitTimeout
			if waitTimeout <= 0 {
				waitTimeout = 10 * time.Second
			}
			if time.Since(sub.waitStartTime) > waitTimeout {
				sub.Warn("force-stop stuck waiting subscriber", "waited", time.Since(sub.waitStartTime))
				sub.Stop(ErrSubscribeTimeout)
			}
			return true
		}
		// Case 2: subscriber has a publisher but it has been disposed and
		// the Run() loop hasn't exited yet. Give it a generous grace period
		// (3×PulseInterval) before force-stopping.
		if sub.Publisher != nil && sub.Publisher.State == PublisherStateDisposed {
			grace := 3 * c.s.PulseInterval
			if grace <= 0 {
				grace = 15 * time.Second
			}
			if !sub.StartTime.IsZero() && time.Since(sub.StartTime) > grace {
				sub.Warn("force-stop subscriber with disposed publisher", "runFor", time.Since(sub.StartTime))
				sub.Stop(ErrLost)
			}
		}
		return true
	})

	// When CPU is abnormally high (≥80%), dump a goroutine pprof snapshot
	// to help diagnose busy-spinning goroutines after the fact.
	const cpuDumpThreshold = 80.0
	if cpuPct >= cpuDumpThreshold {
		c.dumpGoroutineProfile(cpuPct)
	}
}

// dumpGoroutineProfile writes a goroutine pprof snapshot to a timestamped
// file so busy-spinning goroutines can be identified post-hoc. At most one
// dump is written per 60-second window to avoid filling up disk space during
// a sustained CPU spike.
var lastGoroutineDump time.Time

func dumpGoroutineProfile(logger *slog.Logger, reason string, cpuPct float64) {
	if time.Since(lastGoroutineDump) < 60*time.Second {
		return
	}
	dir := os.TempDir()
	fname := filepath.Join(dir, fmt.Sprintf("m7s_goroutine_%s.pprof", time.Now().Format("20060102_150405")))
	f, err := os.Create(fname)
	if err != nil {
		logger.Error("goroutine dump create failed", "err", err)
		return
	}
	defer f.Close()
	if err = runtimepprof.Lookup("goroutine").WriteTo(f, 2); err != nil {
		logger.Error("goroutine dump write failed", "err", err)
		return
	}
	lastGoroutineDump = time.Now()
	logger.Warn(reason,
		"cpu", fmt.Sprintf("%.2f%%", cpuPct),
		"file", fname,
		"goroutines", sysruntime.NumGoroutine(),
	)
}

func (c *CheckSubWaitTimeout) dumpGoroutineProfile(cpuPct float64) {
	dumpGoroutineProfile(c.Logger, "high CPU detected, goroutine dump written", cpuPct)
}

// startCPUWatchdog starts a completely independent goroutine that monitors
// CPU usage and dumps goroutine profiles when anomalies are detected.
// Unlike CheckSubWaitTimeout.Tick() which runs inside the Streams event loop
// (and dies if the event loop crashes), this goroutine is standalone and
// survives any task framework failures.
func (s *Server) startCPUWatchdog() {
	logger := s.Logger.With("component", "cpu-watchdog")
	go func() {
		// Also listen for platform signal (SIGUSR1 on Unix) for on-demand goroutine dump.
		sigCh, stopSignal := setupDumpSignal()
		defer stopSignal()

		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()

		var consecutiveHigh int
		const cpuThreshold = 80.0

		for {
			select {
			case <-s.Done():
				return
			case <-sigCh:
				// Manual trigger via: kill -USR1 <pid>
				logger.Warn("SIGUSR1 received, dumping goroutine profile")
				dumpGoroutineProfile(logger, "SIGUSR1 goroutine dump written", 0)
			case <-ticker.C:
				percents, err := cpu.Percent(0, false)
				if err != nil || len(percents) == 0 {
					continue
				}
				cpuPct := percents[0]
				// 更新原子值供 CheckSubWaitTimeout.Tick() 非阻塞读取
				s.cpuPercent.Store(uint32(cpuPct))
				if cpuPct >= cpuThreshold {
					consecutiveHigh++
					// Dump on first detection and then every 60s
					if consecutiveHigh == 1 || consecutiveHigh%12 == 0 {
						logger.Warn("watchdog: high CPU",
							"cpu", fmt.Sprintf("%.2f%%", cpuPct),
							"goroutines", sysruntime.NumGoroutine(),
							"consecutiveHigh", consecutiveHigh,
							"subscribers", s.Subscribers.Length,
							"streams", s.Streams.Length,
						)
						dumpGoroutineProfile(logger, "watchdog: goroutine dump written", cpuPct)
					}
				} else {
					if consecutiveHigh > 0 {
						logger.Info("watchdog: CPU recovered",
							"cpu", fmt.Sprintf("%.2f%%", cpuPct),
							"wasHighFor", fmt.Sprintf("%ds", consecutiveHigh*5),
						)
					}
					consecutiveHigh = 0
				}
			}
		}
	}()
	logger.Info("CPU watchdog started", "threshold", "80%", "signal", "SIGUSR1")
}

func (s *Server) CallOnStreamTask(callback func()) {
	s.Streams.Call(callback)
}

func (s *Server) Dispose() {
	if s.DB != nil {
		db, err := s.DB.DB()
		if err == nil {
			if cerr := db.Close(); cerr != nil {
				s.Error("close db error", "error", cerr)
			}
		}
	}
	if s.storageRuntime != nil && s.storageRuntime.registry != nil {
		if err := s.storageRuntime.registry.Close(); err != nil {
			s.Error("close storage registry failed", "err", err)
		}
	}
}

func (s *Server) GetPublisher(streamPath string) (publisher *Publisher, err error) {
	var ok bool
	publisher, ok = s.Streams.SafeGet(streamPath)
	if !ok {
		err = ErrNotFound
		return
	}
	return
}

func (s *Server) OnPublish(p *Publisher) {
	for plugin := range s.Plugins.Range {
		plugin.onPublish(p)
	}
	for pushProxy := range s.PushProxies.Range {
		conf := pushProxy.GetConfig()
		if conf.Status == PushProxyStatusOnline && pushProxy.GetStreamPath() == p.StreamPath && !conf.PushOnStart {
			pushProxy.Push()
		}
	}
}

func (s *Server) OnSubscribe(streamPath string, args url.Values) {
	for plugin := range s.Plugins.Range {
		plugin.onSubscribe(streamPath, args)
	}
	for pullProxy := range s.PullProxies.Range {
		conf := pullProxy.GetConfig()
		if conf.Status == PullProxyStatusOnline && pullProxy.GetStreamPath() == streamPath {
			existingJob := pullProxy.GetPullJob()
			if existingJob == nil || existingJob.IsStopped() {
				pullProxy.Pull()
			} else {
				s.Debug("[fix5] OnSubscribe: skip Pull(), existingJob still active", "streamPath", streamPath, "jobId", existingJob.ID)
			}
			if w, ok := s.Waiting.Get(streamPath); ok {
				if job := pullProxy.GetPullJob(); job != nil {
					job.Progress = &w.Progress
				}
			}
		}
	}
}

// initStorage creates the configured global backend. S3 startup failures use
// explicit fallback policy and are retried in a dedicated storage work queue.
func (s *Server) initStorage() {
	s.storageRuntime = &storageRuntime{registry: storage.NewRegistry(s.ServerConfig.Storage)}
	s.storageReconnectWork = nil
	_, hasS3 := s.ServerConfig.Storage[string(storage.StorageTypeS3)]
	if !hasS3 {
		s.initLegacyStorage()
		return
	}

	checkedAt := time.Now()
	backend, err := s.storageRuntime.registry.GetOrCreate(string(storage.StorageTypeS3))
	if err == nil {
		s.activateStorage(backend, newStorageStatus("s3", "s3", false, false, checkedAt, nil))
		s.Info("global storage created", "type", "s3")
		return
	}

	if s.StorageAllowLocalFallback {
		local, localErr := s.storageRuntime.registry.GetOrCreate(string(storage.StorageTypeLocal))
		if localErr != nil {
			s.Error("create fallback local storage failed",
				"errorCategory", storageErrorCategory(localErr),
				"error", storageErrorSummary(localErr))
			s.activateStorage(storage.NewUnavailableStorage("s3"), newStorageStatus("s3", "s3", true, false, checkedAt, err))
		} else {
			s.activateStorage(local, newStorageStatus("s3", "local", true, true, checkedAt, err))
			s.Warn("S3 unavailable, temporary local fallback active",
				"type", "s3",
				"errorCategory", storageErrorCategory(err),
				"error", storageErrorSummary(err))
		}
	} else {
		s.activateStorage(storage.NewUnavailableStorage("s3"), newStorageStatus("s3", "s3", true, false, checkedAt, err))
		s.Error("S3 unavailable, recording disabled until recovery",
			"type", "s3",
			"errorCategory", storageErrorCategory(err),
			"error", storageErrorSummary(err))
	}
	s.scheduleStorageReconnect()
}

// initLegacyStorage preserves the pre-recovery behavior for local, OSS and COS.
func (s *Server) initLegacyStorage() {
	for storageType := range s.ServerConfig.Storage {
		backend, err := s.storageRuntime.registry.GetOrCreate(storageType)
		if err == nil {
			s.activateStorage(backend, newStorageStatus(storageType, storageType, false, false, time.Now(), nil))
			s.Info("global storage created", "type", storageType)
			return
		}
		s.Warn("create storage failed", "type", storageType, "err", err)
	}
	fallbackRegistry := storage.NewRegistry(nil)
	backend, err := fallbackRegistry.GetOrCreate(string(storage.StorageTypeLocal))
	if err != nil {
		s.Error("fallback local storage failed", "err", err)
		if closeErr := fallbackRegistry.Close(); closeErr != nil {
			s.Error("close fallback storage registry failed", "err", closeErr)
		}
		return
	}
	if err := s.storageRuntime.registry.Close(); err != nil {
		s.Error("close failed storage registry failed", "err", err)
	}
	s.storageRuntime = &storageRuntime{registry: fallbackRegistry}
	s.activateStorage(backend, newStorageStatus("local", "local", false, false, time.Now(), nil))
	s.Info("fallback to local storage", "path", ".")
}
