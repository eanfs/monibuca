package m7s

import (
	"context"
	"slices"
	"time"

	task "github.com/eanfs/gotask"
	"m7s.live/v5/pkg"
	"m7s.live/v5/pkg/config"
	"m7s.live/v5/pkg/util"
)

type (
	ITransformer interface {
		task.ITask
		GetTransformJob() *TransformJob
	}
	TransformerFactory = func() ITransformer
	TransformJob       struct {
		task.Job
		StreamPath      string           // 对应本地流
		Config          config.Transform // 对应目标流
		Plugin          *Plugin
		OriginPublisher *Publisher
		Publisher       *Publisher
		Subscriber      *Subscriber
		Transformer     ITransformer
	}
	DefaultTransformer struct {
		task.Task
		TransformJob TransformJob
	}
	TransformedMap struct {
		StreamPath   string
		Target       string
		TransformJob *TransformJob
	}
	TransformManager struct {
		task.Work
		util.Collection[string, *TransformedMap]
	}
)

func (t *TransformedMap) GetKey() string {
	return t.Target
}

func (r *DefaultTransformer) GetTransformJob() *TransformJob {
	return &r.TransformJob
}

func (p *TransformJob) Subscribe() (err error) {
	subConfig := p.Plugin.config.Subscribe
	subConfig.SubType = SubscribeTypeTransform
	p.Subscriber, err = p.Plugin.SubscribeWithConfig(p.Transformer, p.StreamPath, subConfig)
	if err == nil {
		p.Subscriber.Using(p.Transformer)
	}
	return
}

// afterPublisherDispose 由 publisher 的 OnDispose 回调调用（仍在事件循环
// goroutine 上）。收尾动作经 StopAsync 入队到独立队列执行，入队成功后回调
// 立即返回；队列停止/过载时的同步兜底见 StopAsync。
func (p *TransformJob) afterPublisherDispose(reason error) {
	if isDeliberatePublishStop(reason) {
		StopAsync(func() { p.Stop(reason) })
	} else {
		StopAsync(func() { p.Transformer.Stop(reason) })
	}
}

// bindPublisherDispose 在 publisher 上注册收尾回调（由 Publish 调用，单独抽出
// 便于测试真实 OnDispose 路径）。回调运行在 publisher 所属 Job 的事件循环上，
// 因此收尾动作必须经 StopAsync 卸载。
func (p *TransformJob) bindPublisherDispose(publisher *Publisher) {
	publisher.OnDispose(func() {
		p.afterPublisherDispose(publisher.StopReason())
	})
}

func (p *TransformJob) Publish(streamPath string) (err error) {
	var conf = p.Plugin.GetCommonConf().Publish
	conf.PubType = PublishTypeTransform
	p.Publisher, err = p.Plugin.PublishWithConfig(context.WithValue(p.Transformer, Owner, p.Transformer), streamPath, conf)
	if err == nil {
		p.bindPublisherDispose(p.Publisher)
	}
	return
}

func (p *TransformJob) Init(transformer ITransformer, plugin *Plugin, pub *Publisher, conf config.Transform) *TransformJob {
	p.Plugin = plugin
	p.Config = conf
	p.StreamPath = pub.StreamPath
	p.OriginPublisher = pub
	p.Transformer = transformer
	p.SetDescriptions(task.Description{
		"streamPath": pub.StreamPath,
		"conf":       conf,
	})
	transformer.SetRetry(-1, time.Second*2)
	// 退避上限 30s,理由同 puller:无上限时持续失败后转码任务不自愈。
	transformer.GetTask().SetMaxRetryInterval(30 * time.Second)
	if sender, webhook := plugin.getHookSender(config.HookOnTransformStart); sender != nil {
		transformer.OnStart(func() {
			alarmInfo := AlarmInfo{
				AlarmName:  string(config.HookOnTransformStart),
				AlarmType:  config.AlarmTransformRecover,
				StreamPath: pub.StreamPath,
			}
			sender(webhook, alarmInfo)
		})
	}
	if sender, webhook := plugin.getHookSender(config.HookOnTransformEnd); sender != nil {
		transformer.OnDispose(func() {
			alarmInfo := AlarmInfo{
				AlarmName:  string(config.HookOnTransformEnd),
				AlarmType:  config.AlarmTransformOffline,
				StreamPath: pub.StreamPath,
				AlarmDesc:  transformer.StopReason().Error(),
			}
			sender(webhook, alarmInfo)
		})
	}
	plugin.Server.Transforms.AddTask(p, plugin.Logger.With("streamPath", pub.StreamPath))
	return p
}

func (p *TransformJob) Start() (err error) {
	s := p.Plugin.Server
	if slices.ContainsFunc(p.Config.Output, func(to config.TransfromOutput) bool {
		return s.Transforms.Has(to.Target)
	}) {
		return pkg.ErrTransformSame
	}
	for _, to := range p.Config.Output {
		if to.Target != "" {
			s.Transforms.Set(&TransformedMap{
				StreamPath:   to.StreamPath,
				Target:       to.Target,
				TransformJob: p,
			})
		}
	}
	p.Info("transform +1", "count", s.Transforms.Length)
	p.AddTask(p.Transformer, p.Logger)
	return
}

func (p *TransformJob) Dispose() {
	transList := &p.Plugin.Server.Transforms
	p.Info("transform -1", "count", transList.Length)
	for _, to := range p.Config.Output {
		transList.RemoveByKey(to.Target)
	}
}
