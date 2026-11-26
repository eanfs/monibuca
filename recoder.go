package m7s

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"

	task "github.com/eanfs/gotask"
	"m7s.live/v5/pkg/config"
	"m7s.live/v5/pkg/storage"
)

// nodeIDHookFn 由 cluster 插件 Start 时注入,返回本节点 ID。
// 单机部署时为 nil,Recorder 写库时 NodeID 字段留空。
// 使用包级变量避免 plugin/mp4 或 core 包对 plugin/cluster 的直接依赖。
var nodeIDHookFn func() string

// SetNodeIDHook 供 cluster 插件注入节点 ID 回调。
func SetNodeIDHook(fn func() string) {
	nodeIDHookFn = fn
}

type (
	IRecorder interface {
		task.ITask
		GetRecordJob() *RecordJob
	}
	// IRecordTaskStopHook 由维护插件层录制状态（如 mp4 自动续录意图）的插件实现。
	// 通用任务接口 /api/task/stop 直接 Stop RecordJob，插件状态不会随之清理，
	// 必须由插件在这里自行清理。
	IRecordTaskStopHook interface {
		OnRecordTaskStopped(streamPath string)
	}
	RecorderFactory = func(config.Record) IRecorder
	// RecordEvent 包含录像事件的公共字段

	EventRecordStream struct {
		*config.RecordEvent
		RecordStream
	}
	RecordJob struct {
		task.Job
		Event      *config.RecordEvent
		StreamPath string // 对应本地流
		Plugin     *Plugin
		Subscriber *Subscriber
		SubConf    *config.Subscribe
		RecConf    *config.Record
		recorder   IRecorder
		storage    storage.Storage // 存储实例
	}
	DefaultRecorder struct {
		task.Task
		RecordJob RecordJob
		Event     EventRecordStream
		// segmentSeq counts segments already opened by this recorder task (first = 0).
		segmentSeq int
	}
	RecordStream struct {
		ID        uint      `gorm:"primarykey"`
		StartTime time.Time `gorm:"default:NULL"`
		EndTime   time.Time `gorm:"default:NULL"`
		Duration  uint32    `gorm:"comment:录像时长;default:0"`
		FileName  string    `json:"fileName" desc:"文件名" gorm:"type:varchar(255);comment:文件名"`
		Type      string    `json:"type" desc:"录像文件类型" gorm:"type:varchar(255);comment:录像文件类型,flv,mp4,raw,fmp4,hls"`
		FilePath  string
		// StreamPath 是合并/列表/下载按流查询的主过滤列。必须用 GORM 自动命名的
		// 单列索引，不能给显式索引名：EventRecordStream 嵌入了本结构，显式名会在
		// event_record_streams 上重复创建同名索引（SQLite 索引名全局唯一）→ 迁移
		// 失败、MP4 插件启动不起来（2026-11-26 真机实证）。
		// 列类型必须显式 varchar(255)：MySQL 无法直接对 longtext 建索引（需要前缀
		// 长度），否则升级时 AutoMigrate 会失败。流路径的实际长度远小于 255。
		StreamPath   string `json:"streamPath" desc:"流路径" gorm:"index;type:varchar(255);comment:流路径"`
		AudioCodec   string
		VideoCodec   string
		NodeID       string `json:"nodeId" desc:"录制产生的节点 ID(cluster 模式)。单机部署留空。" gorm:"index;type:varchar(128);comment:cluster 节点 ID"`
		CreatedAt    time.Time
		DeletedAt    gorm.DeletedAt    `gorm:"index" yaml:"-"`
		RecordLevel  config.EventLevel `json:"eventLevel" desc:"事件级别" gorm:"type:varchar(255);comment:事件级别,high表示重要事件，无法删除且表示无需自动删除,low表示非重要事件,达到自动删除时间后，自动删除;default:'low'"`
		StorageLevel int               `json:"storageLevel" desc:"存储级别" gorm:"comment:存储级别,1=主存储,2=次级存储;default:1"`
		StorageType  string            `json:"storageType" desc:"存储类型" gorm:"type:varchar(20);comment:存储类型(local/s3/oss/cos);default:'local'"`
	}
)

func (r *DefaultRecorder) GetRecordJob() *RecordJob {
	return &r.RecordJob
}

func (r *DefaultRecorder) Start() (err error) {
	err = r.RecordJob.Subscribe()
	return
}

func validateRecordingStorage(backend storage.Storage, current StorageStatus) error {
	if current.Degraded && !current.FallbackActive {
		return status.Error(codes.Unavailable, "configured storage is not ready")
	}
	if backend == nil {
		return status.Error(codes.Unavailable, "storage is not initialized")
	}
	return nil
}

func (s *Server) ValidateRecordingStorage() error {
	backend, current := s.loadStorageSnapshot()
	return validateRecordingStorage(backend, current)
}

func (s *Server) recordingStorage() (storage.Storage, error) {
	backend, current := s.loadStorageSnapshot()
	if err := validateRecordingStorage(backend, current); err != nil {
		return nil, err
	}
	return backend, nil
}

func (r *DefaultRecorder) CreateStream(start time.Time, customFileName func(*RecordJob) string) (err error) {
	recordJob := &r.RecordJob
	sub := recordJob.Subscriber

	// 生成文件路径
	filePath := customFileName(recordJob)
	if recordJob.RecConf.FileName != "" {
		filePath = segmentRecordPath(filePath, r.segmentSeq)
	}
	fileName := filepath.Base(filePath)

	recordJob.storage, err = recordJob.Plugin.Server.recordingStorage()
	if err != nil {
		return err
	}
	storageType := recordJob.storage.GetKey()

	// Confirmed via 寸止: REQ-MP4-001 方案 B — fmp4 开片即写入 EndTime=StartTime，
	// 使列表/点播查询（依赖 end_time）在切片未结束时也能命中进行中记录。
	endTime := time.Time{}
	if recordJob.RecConf.Type == "fmp4" {
		endTime = start
	}
	r.Event.RecordStream = RecordStream{
		StartTime:    start,
		EndTime:      endTime,
		StreamPath:   sub.StreamPath,
		FilePath:     filePath,
		FileName:     fileName,
		Type:         recordJob.RecConf.Type,
		StorageLevel: 1, // 默认为主存储
		StorageType:  storageType,
	}
	// 若 cluster 插件已通过 SetNodeIDHook 注入回调,填充本节点 ID。
	if fn := nodeIDHookFn; fn != nil {
		r.Event.RecordStream.NodeID = fn()
	}

	if sub.Publisher.HasAudioTrack() {
		r.Event.AudioCodec = sub.Publisher.AudioTrack.ICodecCtx.String()
	}
	if sub.Publisher.HasVideoTrack() {
		r.Event.VideoCodec = sub.Publisher.VideoTrack.ICodecCtx.String()
	}

	if recordJob.Plugin.DB != nil && recordJob.RecConf.Mode != config.RecordModeTest {
		// ⚠️ 本函数在录制订阅的媒体路径上同步执行:超时过长时(旧值 10s),
		// DB 慢/锁等待会阻塞帧回调 → 订阅者被 ring buffer 丢弃 → 录制重启雪崩。
		// 2s 为 ring buffer 可承受的最坏阻塞;失败仅 WRN(录制照常,尾部入库兜底)。
		dbCtx, dbCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer dbCancel()
		if recordJob.Event != nil {
			r.Event.RecordEvent = recordJob.Event
			r.Event.RecordLevel = recordJob.Event.EventLevel
			r.Info("db save RecordStream begin", "filePath", r.Event.FilePath)
			if result := recordJob.Plugin.DB.WithContext(dbCtx).Save(&r.Event.RecordStream); result.Error != nil {
				r.Warn("db save RecordStream failed", "filePath", r.Event.FilePath, "err", result.Error)
			} else {
				r.Info("db save RecordStream ok", "filePath", r.Event.FilePath)
			}
			r.Info("db save RecordEvent begin", "filePath", r.Event.FilePath)
			if result := recordJob.Plugin.DB.WithContext(dbCtx).Save(&r.Event); result.Error != nil {
				r.Warn("db save RecordEvent failed", "filePath", r.Event.FilePath, "err", result.Error)
			} else {
				r.Info("db save RecordEvent ok", "filePath", r.Event.FilePath)
			}
		} else {
			r.Info("db save RecordStream begin", "filePath", r.Event.FilePath)
			if result := recordJob.Plugin.DB.WithContext(dbCtx).Save(&r.Event.RecordStream); result.Error != nil {
				r.Warn("db save RecordStream failed", "filePath", r.Event.FilePath, "err", result.Error)
			} else {
				r.Info("db save RecordStream ok", "filePath", r.Event.FilePath)
			}
		}
	}
	recordJob.SetDescription("streamPath", recordJob.StreamPath)
	recordJob.SetDescription("fileName", filePath)
	recordJob.SetDescription("startTime", start.Format("2006-01-02 15:04:05"))
	recordJob.SetDescription("streamPath", recordJob.StreamPath)
	recordJob.SetDescription("fileName", filePath)
	recordJob.SetDescription("startTime", start.Format("2006-01-02 15:04:05"))
	if recordJob.RecConf.FileName != "" {
		r.segmentSeq++
	}
	return
}

// createStorage 创建存储实例，返回 storage 和存储类型
func (r *DefaultRecorder) createStorage(storageConfig map[string]any) (storage.Storage, string) {
	for t, conf := range storageConfig {
		r.Info("trying to create storage", "type", t, "config", conf)
		storage, err := storage.CreateStorage(t, conf)
		if err == nil {
			r.Info("storage created successfully", "type", t)
			return storage, t
		}
		r.Error("create storage failed", "type", t, "err", err)
	}
	r.Warn("falling back to local storage", "path", r.RecordJob.RecConf.FilePath)
	localStorage, err := storage.CreateStorage("local", r.RecordJob.RecConf.FilePath)
	if err == nil {
		return localStorage, "local"
	} else {
		r.Error("create local storage failed", "err", err)
	}
	return nil, ""
}

func (r *DefaultRecorder) WriteTail(end time.Time, tailJob task.IJob) {
	r.Event.EndTime = end
	if r.RecordJob.Plugin.DB != nil && r.RecordJob.RecConf.Mode != config.RecordModeTest {
		// 与 WriteTailDeferred 共用同一个可配置超时：高 IO 下 10s 硬编码会让
		// flv/hls 的定稿同样超时，而这条路径过去既不重试也不补偿。
		dbCtx, dbCancel := context.WithTimeout(context.Background(), storage.RecordDBWriteTimeout())
		defer dbCancel()
		// 将事件和录像记录关联
		if r.RecordJob.Event != nil {
			r.Info("db save RecordEvent (WriteTail) begin", "filePath", r.Event.FilePath)
			if result := r.RecordJob.Plugin.DB.WithContext(dbCtx).Save(&r.Event); result.Error != nil {
				r.Warn("db save RecordEvent (WriteTail) failed", "filePath", r.Event.FilePath, "err", result.Error)
			} else {
				r.Info("db save RecordEvent (WriteTail) ok", "filePath", r.Event.FilePath)
			}
			r.Info("db save RecordStream (WriteTail) begin", "filePath", r.Event.FilePath)
			if result := r.RecordJob.Plugin.DB.WithContext(dbCtx).Save(&r.Event.RecordStream); result.Error != nil {
				r.Warn("db save RecordStream (WriteTail) failed", "filePath", r.Event.FilePath, "err", result.Error)
				// flv/hls 没有延迟写入闭包，失败就地登记补写，否则该录像
				// 同样会留下 end_time=NULL 的孤儿记录且无人补。
				r.persistDeferredRecordRetry(r.RecordJob.Plugin.DB, r.Event.RecordStream, r.Event.RecordEvent, result.Error, r.Event.FilePath)
			} else {
				r.Info("db save RecordStream (WriteTail) ok", "filePath", r.Event.FilePath)
			}
		} else {
			r.Info("db save RecordStream (WriteTail) begin", "filePath", r.Event.FilePath)
			if result := r.RecordJob.Plugin.DB.WithContext(dbCtx).Save(&r.Event.RecordStream); result.Error != nil {
				r.Warn("db save RecordStream (WriteTail) failed", "filePath", r.Event.FilePath, "err", result.Error)
				r.persistDeferredRecordRetry(r.RecordJob.Plugin.DB, r.Event.RecordStream, nil, result.Error, r.Event.FilePath)
			} else {
				r.Info("db save RecordStream (WriteTail) ok", "filePath", r.Event.FilePath)
			}
		}
		if tailJob == nil {
			return
		}
		tailJob.AddTask(NewEventRecordCheck(r.Event.Type, r.Event.StreamPath, r.RecordJob.Plugin.DB))
	}
}

// WriteTailDeferred 设置结束时间，并返回一个延迟执行的 DB 写入函数。
// 与 WriteTail 不同，它不立即写库，而是将写库操作包装成闭包返回。
// 调用方应在 MP4 文件完整写入（moov 移到头部）后再调用该闭包，
// 以保证数据库记录在文件可播放之后才更新 EndTime。
// 闭包返回 error：record_streams 写库失败时返回非 nil（此时文件已上传成功但
// DB 无索引记录 = 孤儿文件），调用方据此补偿；RecordEvent 写库失败仅告警不计入。
func (r *DefaultRecorder) WriteTailDeferred(end time.Time) func(tailJob task.IJob) error {
	r.Event.EndTime = end
	if r.RecordJob.Plugin.DB == nil || r.RecordJob.RecConf.Mode == config.RecordModeTest {
		return nil
	}
	db := r.RecordJob.Plugin.DB
	streamType := r.Event.Type
	streamPath := r.Event.StreamPath
	filePath := r.Event.FilePath
	if r.RecordJob.Event != nil {
		eventSnap := r.Event // 值拷贝：捕获正确的 EndTime 和 RecordStream.ID，RecordEvent 指针稳定
		return func(tailJob task.IJob) error {
			dbCtx, cancel := context.WithTimeout(context.Background(), storage.RecordDBWriteTimeout())
			defer cancel()
			r.Info("db save RecordEvent (deferred) begin", "filePath", filePath)
			if result := db.WithContext(dbCtx).Save(&eventSnap); result.Error != nil {
				r.Warn("db save RecordEvent (deferred) failed", "filePath", filePath, "err", result.Error)
			} else {
				r.Info("db save RecordEvent (deferred) ok", "filePath", filePath)
			}
			r.Info("db save RecordStream (deferred) begin", "filePath", filePath)
			var streamErr error
			if result := db.WithContext(dbCtx).Save(&eventSnap.RecordStream); result.Error != nil {
				streamErr = result.Error
				r.Warn("db save RecordStream (deferred) failed", "filePath", filePath, "err", result.Error)
				if r.persistDeferredRecordRetry(db, eventSnap.RecordStream, eventSnap.RecordEvent, streamErr, filePath) {
					streamErr = fmt.Errorf("%w: %w", ErrRecordDBRetryQueued, streamErr)
				}
			} else {
				r.Info("db save RecordStream (deferred) ok", "filePath", filePath)
			}
			if tailJob != nil {
				tailJob.AddTask(NewEventRecordCheck(streamType, streamPath, db))
			}
			return streamErr
		}
	}
	streamSnap := r.Event.RecordStream // 值拷贝
	return func(tailJob task.IJob) error {
		dbCtx, cancel := context.WithTimeout(context.Background(), storage.RecordDBWriteTimeout())
		defer cancel()
		r.Info("db save RecordStream (deferred) begin", "filePath", filePath)
		var streamErr error
		if result := db.WithContext(dbCtx).Save(&streamSnap); result.Error != nil {
			streamErr = result.Error
			r.Warn("db save RecordStream (deferred) failed", "filePath", filePath, "err", result.Error)
			if r.persistDeferredRecordRetry(db, streamSnap, nil, streamErr, filePath) {
				streamErr = fmt.Errorf("%w: %w", ErrRecordDBRetryQueued, streamErr)
			}
		} else {
			r.Info("db save RecordStream (deferred) ok", "filePath", filePath)
		}
		if tailJob != nil {
			tailJob.AddTask(NewEventRecordCheck(streamType, streamPath, db))
		}
		return streamErr
	}
}

// ErrRecordDBRetryQueued 表示延迟入库失败，但定稿数据已成功写入补写队列，
// 会在下一个补传 tick 自愈。调用方据此降级为 Warn，不再发「孤儿文件」告警
// ——否则「已安排重试」与「孤儿文件」两条信号自相矛盾。
var ErrRecordDBRetryQueued = errors.New("record db write failed but retry is queued")

// persistDeferredRecordRetry 在 record_streams 延迟写库失败后，把定稿数据
// 持久化进 upload_tasks（kind=record-db），由补传调度器周期性补写。
//
// 这条路径必须可观测：写入重试队列失败时记 Error 并返回 false，调用方还会
// 上报告警，绝不允许「写库失败 → 静默丢弃」。
func (r *DefaultRecorder) persistDeferredRecordRetry(db *gorm.DB, stream RecordStream,
	event *config.RecordEvent, cause error, filePath string) bool {
	if err := saveRecordDBRetry(db, stream, event, cause); err != nil {
		r.Error("deferred record db write failed and retry could not be persisted",
			"filePath", filePath, "streamPath", stream.StreamPath, "cause", cause, "err", err)
		return false
	}
	r.Warn("deferred record db write queued for retry",
		"filePath", filePath, "streamPath", stream.StreamPath, "cause", cause)
	return true
}

func (p *RecordJob) GetKey() string {
	return p.RecConf.FilePath
}

// GetStorage 获取存储实例
func (p *RecordJob) GetStorage() storage.Storage {
	return p.storage
}

func (p *RecordJob) Subscribe() (err error) {

	p.Subscriber, err = p.Plugin.SubscribeWithConfig(p.recorder.GetTask().Context, p.StreamPath, *p.SubConf)
	return
}

func (p *RecordJob) Init(recorder IRecorder, plugin *Plugin, streamPath string, conf config.Record, subConf *config.Subscribe) *RecordJob {
	p.Plugin = plugin
	p.RecConf = &conf
	p.Event = conf.Event
	p.StreamPath = streamPath
	if subConf == nil {
		conf := p.Plugin.config.Subscribe
		subConf = &conf
	}
	subConf.SubType = SubscribeTypeVod
	p.SubConf = subConf
	p.recorder = recorder
	p.SetDescriptions(task.Description{
		"plugin":     plugin.Meta.Name,
		"streamPath": streamPath,
		"filePath":   conf.FilePath,
		"append":     conf.Append,
		"fragment":   conf.Fragment,
	})
	recorder.SetRetry(-1, time.Second)
	// 退避上限 30s 作雪崩断路器:录制反复失败(如磁盘 IO 风暴导致订阅者被
	// ring discard)时,1-2s 疯狂重启会以「新建文件+trailer+上传」持续放大
	// IO 形成正反馈。首次重试仍 1s 起步,持续失败时指数退避到 30s。
	recorder.GetTask().SetMaxRetryInterval(30 * time.Second)
	if sender, webhook := plugin.getHookSender(config.HookOnRecordStart); sender != nil {
		recorder.OnStart(func() {
			alarmInfo := AlarmInfo{
				AlarmName:  string(config.HookOnRecordStart),
				AlarmType:  config.AlarmStorageExceptionRecover,
				StreamPath: streamPath,
				FilePath:   conf.FilePath,
			}
			sender(webhook, alarmInfo)
		})
	}

	if sender, webhook := plugin.getHookSender(config.HookOnRecordEnd); sender != nil {
		recorder.OnDispose(func() {
			alarmInfo := AlarmInfo{
				AlarmType:  config.AlarmStorageException,
				AlarmDesc:  recorder.StopReason().Error(),
				AlarmName:  string(config.HookOnRecordEnd),
				StreamPath: streamPath,
				FilePath:   conf.FilePath,
			}
			sender(webhook, alarmInfo)
		})
	}

	plugin.Server.Records.AddTask(p, plugin.Logger.With("filePath", conf.FilePath, "streamPath", streamPath))
	return p
}

func (p *RecordJob) Start() (err error) {
	// dir := p.FilePath
	// if p.Fragment == 0 || p.Append {
	// 	dir = filepath.Dir(p.FilePath)
	// }
	// p.SetDescription("filePath", p.FilePath)
	// if err = os.MkdirAll(dir, 0755); err != nil {
	// 	return
	// }
	p.AddTask(p.recorder, p.Logger)
	return
}

func NewEventRecordCheck(t string, streamPath string, db *gorm.DB) *eventRecordCheck {
	return &eventRecordCheck{
		DB:         db,
		streamPath: streamPath,
		Type:       t,
	}
}

type eventRecordCheck struct {
	task.Task
	DB         *gorm.DB
	streamPath string
	Type       string
}

func (t *eventRecordCheck) Run() (err error) {
	var eventRecordStreams []EventRecordStream
	queryRecord := EventRecordStream{
		RecordEvent: &config.RecordEvent{
			EventLevel: config.EventLevelHigh,
		},
		RecordStream: RecordStream{
			StreamPath: t.streamPath,
			Type:       t.Type,
		},
	}
	t.DB.Where(&queryRecord).Find(&eventRecordStreams) //搜索事件录像，且为重要事件（无法自动删除）
	if len(eventRecordStreams) > 0 {
		for _, recordStream := range eventRecordStreams {
			var unimportantEventRecordStreams []RecordStream
			query := `start_time <= ? and end_time >= ? and stream_path=? and type=?`
			t.DB.Where(query, recordStream.EndTime, recordStream.StartTime, t.streamPath, t.Type).Find(&unimportantEventRecordStreams)
			if len(unimportantEventRecordStreams) > 0 {
				for _, unimportantEventRecordStream := range unimportantEventRecordStreams {
					unimportantEventRecordStream.RecordLevel = config.EventLevelHigh
					t.DB.Save(&unimportantEventRecordStream)
				}
			}
		}
	}
	return
}
