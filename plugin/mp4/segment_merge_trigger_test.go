package plugin_mp4

import (
	"context"
	"errors"
	"testing"
	"time"

	task "github.com/eanfs/gotask"
	"gorm.io/gorm"
	"m7s.live/v5"
	"m7s.live/v5/pkg/config"
	mp4pb "m7s.live/v5/plugin/mp4/pb"
)

// newPendingMergeTestPlugin 返回开启了续录与多段合并的最小插件（无 Server/DB）。
func newPendingMergeTestPlugin() *MP4Plugin {
	p := newAutoResumeTestPlugin()
	p.RecordConfig.AutoResume.Enable = true
	p.RecordConfig.AutoResume.Merge.Enable = true
	p.RecordConfig.AutoResume.Merge.SettleTimeout = 10 * time.Minute
	return p
}

func emptySegments(n int) []m7s.RecordStream {
	return make([]m7s.RecordStream, n)
}

// assertPendingMerge 断言待合并表里恰有一条条目，并返回它。
func assertPendingMerge(t *testing.T, p *MP4Plugin) pendingMerge {
	t.Helper()
	entries := p.pendingMerges.snapshot()
	if len(entries) != 1 {
		t.Fatalf("pending merge entries = %d, want 1: %+v", len(entries), entries)
	}
	return entries[0]
}

// TestPendingMergeRegisteredOnGiveUp 钉住看护 Tick 的两条放弃路径都必须登记待合并：
// 断流等待超时（maxwait）与录制时长用尽（duration deadline）。用快照里的
// since/segments 登记——giveUp 时最后一段往往还没定稿，直接入队会漏掉最后一段。
func TestPendingMergeRegisteredOnGiveUp(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name     string
		intent   *resumeIntent
		streamUp bool
	}{
		{
			name: "maxwait 超时",
			intent: &resumeIntent{
				streamPath: "live/a", since: now.Add(-time.Minute),
				deadline: now.Add(time.Hour), segments: 2,
				waitingSince: now.Add(-6 * time.Minute),
			},
		},
		{
			name:     "duration 到期",
			intent:   &resumeIntent{streamPath: "live/b", since: now.Add(-2 * time.Minute), deadline: now.Add(-time.Second), segments: 3},
			streamUp: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newPendingMergeTestPlugin()
			p.RecordConfig.AutoResume.MaxWait = 5 * time.Minute
			p.resumeStore.put(c.intent)

			p.autoResumeTickWith(
				func(string) bool { return false },
				func(string) bool { return c.streamUp },
				func(*resumeIntent) { t.Fatal("give-up intent must not be resumed") },
				now,
			)

			if n := len(p.resumeStore.snapshot()); n != 0 {
				t.Fatalf("intent left after give up: %d", n)
			}
			e := assertPendingMerge(t, p)
			if e.streamPath != c.intent.streamPath {
				t.Fatalf("streamPath = %q, want %q", e.streamPath, c.intent.streamPath)
			}
			if !e.since.Equal(c.intent.since) {
				t.Fatalf("since = %v, want %v (intent 快照)", e.since, c.intent.since)
			}
			if e.expected != c.intent.segments {
				t.Fatalf("expected = %d, want %d", e.expected, c.intent.segments)
			}
			if !e.deadline.After(now) {
				t.Fatalf("deadline = %v, want future", e.deadline)
			}
		})
	}
}

// TestStopRecordRegistersPendingMerge 钉住 StopRecord 清掉意图时必须登记待合并：
// 显式 stop 后最后一段仍要等 trailer/上传/延迟写库才定稿，现场入队会漏段。
func TestStopRecordRegistersPendingMerge(t *testing.T) {
	env := newResumeWiringEnv(t)
	p := env.plugin
	p.RecordConfig.AutoResume.Merge.Enable = true
	p.RecordConfig.AutoResume.Merge.SettleTimeout = time.Minute

	p.registerResumeIntent(env.pub.StreamPath, config.Record{FilePath: ".", Duration: time.Minute})
	snap := p.resumeStore.snapshot()
	if len(snap) != 1 {
		t.Fatalf("intent count = %d, want 1", len(snap))
	}
	it := snap[0]
	it.segments = 2 // 模拟断流后续录过一段

	if _, err := p.StopRecord(context.Background(),
		&mp4pb.ReqStopRecord{StreamPath: env.pub.StreamPath}); err != nil {
		t.Fatalf("StopRecord: %v", err)
	}

	if n := len(p.resumeStore.snapshot()); n != 0 {
		t.Fatalf("intent left after StopRecord: %d", n)
	}
	e := assertPendingMerge(t, p)
	if e.streamPath != it.streamPath || !e.since.Equal(it.since) || e.expected != it.segments {
		t.Fatalf("pending merge = %+v, want streamPath=%q since=%v expected=%d",
			e, it.streamPath, it.since, it.segments)
	}
}

// TestOnRecordTaskStoppedRegistersPendingMerge 钉住通用 /api/task/stop 钩子路径：
// 清意图 + 登记待合并；意图已被取走后重复通知不得再登记（take 语义）。
func TestOnRecordTaskStoppedRegistersPendingMerge(t *testing.T) {
	p := newPendingMergeTestPlugin()
	p.registerResumeIntent("live/a", config.Record{FilePath: ".", Duration: time.Minute})
	snap := p.resumeStore.snapshot()
	if len(snap) != 1 {
		t.Fatalf("intent count = %d, want 1", len(snap))
	}
	it := snap[0]
	it.segments = 2

	p.OnRecordTaskStopped("live/a")

	if n := len(p.resumeStore.snapshot()); n != 0 {
		t.Fatalf("intent left after hook: %d", n)
	}
	e := assertPendingMerge(t, p)
	if e.expected != it.segments || !e.since.Equal(it.since) {
		t.Fatalf("pending merge = %+v, want since=%v expected=%d", e, it.since, it.segments)
	}

	// 第二次通知（如 StopRecord 之后再来一次通用 stop）不得重新登记。
	if !p.pendingMerges.remove("live/a") {
		t.Fatal("pending merge entry missing before second hook call")
	}
	p.OnRecordTaskStopped("live/a")
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("repeat hook re-registered pending merge: %d", n)
	}
}

// TestTickPendingMerges 覆盖待合并重试的全部决策分支，并钉住「入队前必须先删除
// 条目」，保证同一批段不会重复入队。
func TestTickPendingMerges(t *testing.T) {
	now := time.Now()
	since := now.Add(-time.Hour)

	newEntry := func(deadline time.Time, expected int) pendingMerge {
		return pendingMerge{streamPath: "live/a", since: since, expected: expected, deadline: deadline}
	}

	t.Run("只有 1 段 -> 保留且不入队", func(t *testing.T) {
		p := newPendingMergeTestPlugin()
		p.pendingMerges.put(newEntry(now.Add(10*time.Minute), 2))

		var enqueued []mergeRequest
		p.tickPendingMerges(now,
			func(*gorm.DB, string, time.Time, int) ([]m7s.RecordStream, error) { return emptySegments(1), nil },
			func(req mergeRequest) { enqueued = append(enqueued, req) },
		)

		if len(enqueued) != 0 {
			t.Fatalf("enqueued = %v, want none", enqueued)
		}
		e := assertPendingMerge(t, p)
		if e.lastCount != 1 {
			t.Fatalf("lastCount = %d, want 1", e.lastCount)
		}
	})

	t.Run("达到期望段数 -> 入队一次并删除条目", func(t *testing.T) {
		p := newPendingMergeTestPlugin()
		p.pendingMerges.put(newEntry(now.Add(10*time.Minute), 2))

		var enqueued []mergeRequest
		collect := func(*gorm.DB, string, time.Time, int) ([]m7s.RecordStream, error) {
			return emptySegments(2), nil
		}
		tick := func() {
			p.tickPendingMerges(now, collect, func(req mergeRequest) { enqueued = append(enqueued, req) })
		}
		tick()
		if len(enqueued) != 1 {
			t.Fatalf("enqueued = %v, want 1 entry", enqueued)
		}
		if got := enqueued[0]; got.streamPath != "live/a" || !got.since.Equal(since) {
			t.Fatalf("mergeRequest = %+v, want streamPath=live/a since=%v", got, since)
		}
		if n := len(p.pendingMerges.snapshot()); n != 0 {
			t.Fatalf("entry left after enqueue: %d", n)
		}
		// 条目已删除：再跑一轮不得重复入队。
		tick()
		if len(enqueued) != 1 {
			t.Fatalf("enqueued = %d after second tick, want 1 (不得重复入队)", len(enqueued))
		}
	})

	t.Run("expected=3 只有 2 段 -> deadline 前保留、之后入队一次", func(t *testing.T) {
		p := newPendingMergeTestPlugin()
		p.pendingMerges.put(newEntry(now.Add(5*time.Minute), 3))

		var enqueued []mergeRequest
		collect := func(*gorm.DB, string, time.Time, int) ([]m7s.RecordStream, error) {
			return emptySegments(2), nil
		}
		enqueue := func(req mergeRequest) { enqueued = append(enqueued, req) }

		p.tickPendingMerges(now, collect, enqueue)
		if len(enqueued) != 0 {
			t.Fatalf("enqueued before deadline = %v, want none", enqueued)
		}
		assertPendingMerge(t, p)

		p.tickPendingMerges(now.Add(6*time.Minute), collect, enqueue)
		if len(enqueued) != 1 {
			t.Fatalf("enqueued after deadline = %v, want 1", enqueued)
		}
		if n := len(p.pendingMerges.snapshot()); n != 0 {
			t.Fatalf("entry left after settle timeout enqueue: %d", n)
		}
	})

	t.Run("deadline 只有 1 段 -> 放弃且不入队", func(t *testing.T) {
		p := newPendingMergeTestPlugin()
		p.pendingMerges.put(newEntry(now.Add(-time.Second), 2))

		var enqueued []mergeRequest
		p.tickPendingMerges(now,
			func(*gorm.DB, string, time.Time, int) ([]m7s.RecordStream, error) { return emptySegments(1), nil },
			func(req mergeRequest) { enqueued = append(enqueued, req) },
		)

		if len(enqueued) != 0 {
			t.Fatalf("enqueued = %v, want none", enqueued)
		}
		if n := len(p.pendingMerges.snapshot()); n != 0 {
			t.Fatalf("entry left after giving up: %d", n)
		}
	})

	t.Run("collect 出错 -> 保留条目且不 panic", func(t *testing.T) {
		p := newPendingMergeTestPlugin()
		p.pendingMerges.put(newEntry(now.Add(10*time.Minute), 2))

		p.tickPendingMerges(now,
			func(*gorm.DB, string, time.Time, int) ([]m7s.RecordStream, error) {
				return nil, errors.New("db down")
			},
			func(mergeRequest) { t.Fatal("must not enqueue after collect error") },
		)

		assertPendingMerge(t, p)
	})

	t.Run("limit 透传：队列未注册时为 0（不限）", func(t *testing.T) {
		p := newPendingMergeTestPlugin()
		p.pendingMerges.put(newEntry(now.Add(10*time.Minute), 2))

		var gotLimit int
		p.tickPendingMerges(now,
			func(_ *gorm.DB, _ string, _ time.Time, limit int) ([]m7s.RecordStream, error) {
				gotLimit = limit
				return emptySegments(1), nil
			},
			func(mergeRequest) {},
		)

		if gotLimit != 0 {
			t.Fatalf("limit = %d, want 0 when queue is not registered", gotLimit)
		}
	})
}

// TestTickPendingMergesMergeDisabled 钉住 Merge.Enable=false 时既不登记也不入队。
func TestTickPendingMergesMergeDisabled(t *testing.T) {
	p := newAutoResumeTestPlugin()
	p.RecordConfig.AutoResume.Enable = true
	p.RecordConfig.AutoResume.Merge.Enable = false

	p.trackPendingMerge(&resumeIntent{streamPath: "live/a", since: time.Now(), segments: 2})
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("pending merge registered while merge disabled: %d", n)
	}

	// 即使表里已有条目（如运行期配置变化），也不得重新收集/入队。
	p.pendingMerges.put(pendingMerge{streamPath: "live/a", since: time.Now(), expected: 2, deadline: time.Now().Add(time.Minute)})
	p.tickPendingMerges(time.Now(),
		func(*gorm.DB, string, time.Time, int) ([]m7s.RecordStream, error) {
			t.Fatal("must not collect while merge is disabled")
			return nil, nil
		},
		func(mergeRequest) { t.Fatal("must not enqueue while merge is disabled") },
	)
	if n := len(p.pendingMerges.snapshot()); n != 1 {
		t.Fatalf("entry count = %d, want untouched 1", n)
	}
}

// TestTickPendingMergesWaitsForActiveRecording 钉住最关键的顺序约束：录制任务仍活跃
// 时既不能收集段也不能入队（会抢在最后一段写入之前合并），即便条目已过 deadline。
func TestTickPendingMergesWaitsForActiveRecording(t *testing.T) {
	env := newRecordingTestEnv(t)
	p := env.plugin
	p.RecordConfig.AutoResume.Merge.Enable = true
	p.RecordConfig.AutoResume.Merge.SettleTimeout = time.Minute

	job := p.RecordWithDispose(env.pub, config.Record{FilePath: "active.mp4"}, nil, nil)
	if err := job.WaitStarted(); err != nil {
		t.Fatalf("record job failed to start: %v", err)
	}
	select {
	case <-env.rec.started:
	case <-time.After(time.Second):
		t.Fatal("recorder child did not start")
	}
	// 常驻空任务保证 dispose 时 job 的事件循环仍在运行（gotask v1.0.5 已知竞争）。
	var keeper task.Task
	if err := job.AddTask(&keeper).WaitStarted(); err != nil {
		t.Fatalf("add keeper task: %v", err)
	}
	defer func() {
		job.Stop(task.ErrTaskComplete)
		_ = job.WaitStopped()
	}()

	now := time.Now()
	p.pendingMerges.put(pendingMerge{
		streamPath: env.pub.StreamPath,
		since:      now.Add(-time.Minute),
		expected:   2,
		deadline:   now.Add(-time.Second), // 已过 deadline 也只能保留
	})

	p.tickPendingMerges(now,
		func(*gorm.DB, string, time.Time, int) ([]m7s.RecordStream, error) {
			t.Fatal("must not collect while recording is active")
			return nil, nil
		},
		func(mergeRequest) { t.Fatal("must not enqueue while recording is active") },
	)

	if n := len(p.pendingMerges.snapshot()); n != 1 {
		t.Fatalf("entry count = %d, want 1 (active recording must keep it)", n)
	}
	if !p.hasActiveRecording(env.pub.StreamPath) {
		t.Fatal("test setup: recording job should be active")
	}
}

// TestAutoResumeTickRunsPendingMergeRetry 钉住接线本身：看护 Tick 必须在续录决策之后
// 跑一轮待合并重试。只测 tickPendingMerges 是摆设——删掉 Tick 里的调用仍然全绿。
// 这里用「DB 未配置 + 条目已过 deadline」的可观测结果（条目被放弃删除）验证。
func TestAutoResumeTickRunsPendingMergeRetry(t *testing.T) {
	p := newPendingMergeTestPlugin()
	p.pendingMerges.put(pendingMerge{
		streamPath: "live/a",
		since:      time.Now().Add(-time.Minute),
		expected:   2,
		deadline:   time.Now().Add(-time.Second),
	})

	tick := &autoResumeTask{plugin: p}
	tick.Tick(nil)

	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("pending merge entries = %d after Tick, want 0 (pending retry not wired)", n)
	}
}

// TestMergeConfigDefaults 钉住新增配置项 mp4.record.autoresume.merge.settletimeout
// 的默认值与 yaml 键绑定：字段名归一化后必须与文档里的 settletimeout 一致，
// 写错键会被静默忽略（见 CLAUDE.md 的配置键陷阱）。
func TestMergeConfigDefaults(t *testing.T) {
	p := &MP4Plugin{}
	config.Parse(p, nil)
	if !p.RecordConfig.AutoResume.Merge.Enable {
		t.Fatal("merge.enable default = false, want true")
	}
	if got := p.RecordConfig.AutoResume.Merge.SettleTimeout; got != 10*time.Minute {
		t.Fatalf("merge.settletimeout default = %v, want 10m", got)
	}

	p2 := &MP4Plugin{}
	config.Parse(p2, map[string]any{
		"record": map[string]any{
			"autoresume": map[string]any{
				"merge": map[string]any{
					"enable":        false,
					"settletimeout": "2m",
				},
			},
		},
	})
	if p2.RecordConfig.AutoResume.Merge.Enable {
		t.Fatal("merge.enable: false not bound")
	}
	if got := p2.RecordConfig.AutoResume.Merge.SettleTimeout; got != 2*time.Minute {
		t.Fatalf("merge.settletimeout = %v, want 2m", got)
	}
}
