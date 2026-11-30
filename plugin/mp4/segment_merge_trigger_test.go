package plugin_mp4

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	task "github.com/eanfs/gotask"
	"gorm.io/gorm"
	"m7s.live/v5"
	"m7s.live/v5/pkg/config"
	mp4pb "m7s.live/v5/plugin/mp4/pb"
)

// newPendingMergeTestPlugin 返回开启了续录与多段合并的最小插件（无 Server/DB）。
// 合并队列用最小实例占位：trackPendingMerge* 在队列未注册时跳过（B5），需要
// 队列可见才能测登记行为；真实注册由 startSegmentMergeQueue 覆盖。
func newPendingMergeTestPlugin() *MP4Plugin {
	p := newAutoResumeTestPlugin()
	p.RecordConfig.AutoResume.Enable = true
	p.RecordConfig.AutoResume.Merge.Enable = true
	p.RecordConfig.AutoResume.Merge.SettleTimeout = 10 * time.Minute
	p.mergeQueue.Store(&SegmentMergeQueue{plugin: p})
	return p
}

// newTestResumeIntent 造一个已登记 segments 段的意图。
func newTestResumeIntent(streamPath string, since time.Time, segments int32) *resumeIntent {
	it := &resumeIntent{streamPath: streamPath, since: since, deadline: time.Now().Add(time.Hour)}
	it.segments.Store(segments)
	return it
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
// since/segments/until 登记——giveUp 时最后一段往往还没定稿，直接入队会漏掉最后一段。
func TestPendingMergeRegisteredOnGiveUp(t *testing.T) {
	now := time.Now()
	newIntent := func(streamPath string, since time.Time, segments int32, deadline, waitingSince time.Time) *resumeIntent {
		it := newTestResumeIntent(streamPath, since, segments)
		it.deadline = deadline
		it.waitingSince = waitingSince
		return it
	}
	cases := []struct {
		name     string
		intent   *resumeIntent
		streamUp bool
	}{
		{
			name:   "maxwait 超时",
			intent: newIntent("live/a", now.Add(-time.Minute), 2, now.Add(time.Hour), now.Add(-6*time.Minute)),
		},
		{
			name:     "duration 到期",
			intent:   newIntent("live/b", now.Add(-2*time.Minute), 3, now.Add(-time.Second), time.Time{}),
			streamUp: true,
		},
		{
			name:   "单段也登记，expected 抬到 2",
			intent: newIntent("live/c", now.Add(-3*time.Minute), 1, now.Add(time.Hour), now.Add(-6*time.Minute)),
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
			if want := max(int(c.intent.segments.Load()), 2); e.expected != want {
				t.Fatalf("expected = %d, want %d", e.expected, want)
			}
			if e.until.IsZero() || e.until.Before(c.intent.since) {
				t.Fatalf("until = %v, want a timestamp after since %v", e.until, c.intent.since)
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
	// B5：合并队列未注册时 trackPendingMerge* 会跳过；本用例只验证 StopRecord
	// 的登记接线，给一个最小队列占位。
	p.mergeQueue.Store(&SegmentMergeQueue{plugin: p})

	p.registerResumeIntent(env.pub.StreamPath, config.Record{FilePath: ".", Duration: time.Minute})
	snap := p.resumeStore.snapshot()
	if len(snap) != 1 {
		t.Fatalf("intent count = %d, want 1", len(snap))
	}
	it := snap[0]
	it.segments.Store(2) // 模拟断流后续录过一段

	if _, err := p.StopRecord(context.Background(),
		&mp4pb.ReqStopRecord{StreamPath: env.pub.StreamPath}); err != nil {
		t.Fatalf("StopRecord: %v", err)
	}

	if n := len(p.resumeStore.snapshot()); n != 0 {
		t.Fatalf("intent left after StopRecord: %d", n)
	}
	e := assertPendingMerge(t, p)
	if e.streamPath != it.streamPath || !e.since.Equal(it.since) || e.expected != int(it.segments.Load()) {
		t.Fatalf("pending merge = %+v, want streamPath=%q since=%v expected=%d",
			e, it.streamPath, it.since, it.segments.Load())
	}
	if e.until.IsZero() {
		t.Fatal("until = zero, want the intent removal time (upper bound of the segment window)")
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
	it.segments.Store(2)

	p.OnRecordTaskStopped("live/a")

	if n := len(p.resumeStore.snapshot()); n != 0 {
		t.Fatalf("intent left after hook: %d", n)
	}
	e := assertPendingMerge(t, p)
	if e.expected != int(it.segments.Load()) || !e.since.Equal(it.since) {
		t.Fatalf("pending merge = %+v, want since=%v expected=%d", e, it.since, it.segments.Load())
	}

	// 第二次通知（如 StopRecord 之后再来一次通用 stop）不得重新登记：
	// 意图已被 take 取走，重复调用不产生第二条条目。
	p.OnRecordTaskStopped("live/a")
	if n := len(p.pendingMerges.snapshot()); n != 1 {
		t.Fatalf("repeat hook registered another pending merge: %d", n)
	}
}

// TestRegisterResumeIntentKeepsPreviousSessionPendingMerge 钉住 N-1：上一场的待合并
// 条目在新会话开始时必须保留——每场录制有各自的 [since, until] 窗口，旧条目本来
// 就收集不到本场的段；而「时长到期/显式 stop 后立刻开下一场」是常态，删除会让
// 上一场的合并永久丢失。第一条目最终仍按自己的窗口入队。
func TestRegisterResumeIntentKeepsPreviousSessionPendingMerge(t *testing.T) {
	p := newPendingMergeTestPlugin()
	now := time.Now()
	since1 := now.Add(-time.Hour)
	until1 := now.Add(-30 * time.Minute)
	p.pendingMerges.put(pendingMerge{
		streamPath: "live/a", since: since1, until: until1, expected: 2,
		deadline: now.Add(10 * time.Minute),
	})

	// 第二场立刻开始：不得删除第一场的条目。
	p.registerResumeIntent("live/a", config.Record{FilePath: ".", Duration: time.Minute})
	entries := p.pendingMerges.snapshot()
	if len(entries) != 1 || !entries[0].since.Equal(since1) || !entries[0].until.Equal(until1) {
		t.Fatalf("pending entries = %+v, want the previous session entry preserved", entries)
	}

	var enqueued []mergeRequest
	p.tickPendingMerges(now,
		func(_ *gorm.DB, streamPath string, since, until time.Time, _ int) ([]m7s.RecordStream, error) {
			if streamPath != "live/a" || !since.Equal(since1) || !until.Equal(until1) {
				t.Fatalf("collect window = [%v, %v], want [%v, %v]", since, until, since1, until1)
			}
			return emptySegments(2), nil
		},
		func(req mergeRequest) (bool, bool) { enqueued = append(enqueued, req); return true, true },
	)
	if len(enqueued) != 1 || !enqueued[0].since.Equal(since1) || !enqueued[0].until.Equal(until1) {
		t.Fatalf("enqueued = %+v, want the previous session merged", enqueued)
	}
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("entry left after enqueue: %d", n)
	}
}

// TestPendingMergeExpiredSessionDoesNotAffectNewSession 钉住 N-1 的第二半：第一场
// 条目到期被删除时，同流第二场的条目必须原样保留、按自己的窗口入队。
func TestPendingMergeExpiredSessionDoesNotAffectNewSession(t *testing.T) {
	p := newPendingMergeTestPlugin()
	now := time.Now()
	// 第一场：已过 deadline，窗口内只有 1 段 → 本轮放弃并删除。
	p.pendingMerges.put(pendingMerge{
		streamPath: "live/a", since: now.Add(-2 * time.Hour), until: now.Add(-90 * time.Minute),
		expected: 2, deadline: now.Add(-time.Minute),
	})
	// 第二场：未到期，窗口内有 2 段。
	since2 := now.Add(-time.Minute)
	p.pendingMerges.put(pendingMerge{
		streamPath: "live/a", since: since2, until: now, expected: 2,
		deadline: now.Add(10 * time.Minute),
	})

	var enqueued []mergeRequest
	p.tickPendingMerges(now,
		func(_ *gorm.DB, _ string, since, _ time.Time, _ int) ([]m7s.RecordStream, error) {
			if since.Equal(since2) {
				return emptySegments(2), nil
			}
			return emptySegments(1), nil
		},
		func(req mergeRequest) (bool, bool) { enqueued = append(enqueued, req); return true, true },
	)

	if len(enqueued) != 1 || !enqueued[0].since.Equal(since2) {
		t.Fatalf("enqueued = %+v, want only the new session (expired old session must not leak)", enqueued)
	}
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("entries left = %d, want 0", n)
	}
}

// TestPendingMergeStoreCapsEntriesPerStream 钉住单流条目上限：超过上限时丢弃最旧
// 的条目（防止 Tick 长期无法处理时单路流无界堆积），保留最新的。
func TestPendingMergeStoreCapsEntriesPerStream(t *testing.T) {
	p := newPendingMergeTestPlugin()
	now := time.Now()
	for i := 0; i < maxPendingMergesPerStream+1; i++ {
		it := newTestResumeIntent("live/a", now.Add(time.Duration(i)*time.Minute), 2)
		p.trackPendingMerge(it)
	}
	entries := p.pendingMerges.snapshot()
	if len(entries) != maxPendingMergesPerStream {
		t.Fatalf("entries = %d, want %d (per-stream cap)", len(entries), maxPendingMergesPerStream)
	}
	oldest, newest := entries[0].since, entries[0].since
	for _, e := range entries {
		if e.since.Before(oldest) {
			oldest = e.since
		}
		if e.since.After(newest) {
			newest = e.since
		}
	}
	if want := now.Add(time.Minute); !oldest.Equal(want) {
		t.Fatalf("oldest kept since = %v, want %v (the first entry must be dropped)", oldest, want)
	}
	if want := now.Add(time.Duration(maxPendingMergesPerStream) * time.Minute); !newest.Equal(want) {
		t.Fatalf("newest kept since = %v, want %v", newest, want)
	}
}

// TestTickPendingMerges 覆盖待合并重试的全部决策分支，并钉住「入队前核对代次、
// 入队后按代次删除」，保证同一批段不会重复入队，也不会误删新会话的条目。
func TestTickPendingMerges(t *testing.T) {
	now := time.Now()
	since := now.Add(-time.Hour)
	until := now.Add(-30 * time.Minute)

	newEntry := func(deadline time.Time, expected int) pendingMerge {
		return pendingMerge{streamPath: "live/a", since: since, until: until, expected: expected, deadline: deadline}
	}

	t.Run("只有 1 段 -> 保留且不入队", func(t *testing.T) {
		p := newPendingMergeTestPlugin()
		p.pendingMerges.put(newEntry(now.Add(10*time.Minute), 2))

		var enqueued []mergeRequest
		p.tickPendingMerges(now,
			func(*gorm.DB, string, time.Time, time.Time, int) ([]m7s.RecordStream, error) {
				return emptySegments(1), nil
			},
			func(req mergeRequest) (bool, bool) { enqueued = append(enqueued, req); return true, true },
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
		var gotUntil time.Time
		collect := func(_ *gorm.DB, _ string, _, u time.Time, _ int) ([]m7s.RecordStream, error) {
			gotUntil = u
			return emptySegments(2), nil
		}
		tick := func() {
			p.tickPendingMerges(now, collect, func(req mergeRequest) (bool, bool) { enqueued = append(enqueued, req); return true, true })
		}
		tick()
		if len(enqueued) != 1 {
			t.Fatalf("enqueued = %v, want 1 entry", enqueued)
		}
		if !gotUntil.Equal(until) {
			t.Fatalf("collect until = %v, want %v（窗口上界必须透传）", gotUntil, until)
		}
		if got := enqueued[0]; got.streamPath != "live/a" || !got.since.Equal(since) || !got.until.Equal(until) {
			t.Fatalf("mergeRequest = %+v, want streamPath=live/a since=%v until=%v", got, since, until)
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

	t.Run("expected=3 只有 2 段 -> 仍入队（段数不再是门槛）", func(t *testing.T) {
		p := newPendingMergeTestPlugin()
		p.pendingMerges.put(newEntry(now.Add(5*time.Minute), 3))

		var enqueued []mergeRequest
		collect := func(*gorm.DB, string, time.Time, time.Time, int) ([]m7s.RecordStream, error) {
			return emptySegments(2), nil
		}
		enqueue := func(req mergeRequest) (bool, bool) { enqueued = append(enqueued, req); return true, true }

		// expected 只是登记时的续录会话数（信息量）：没留下行的会话（一帧未收到、
		// 被 minduration 丢弃）不应让本场空等到 deadline。「是否已收尾」由
		// Enqueue 用「窗口内没有 end_time 为空的行」判定。
		p.tickPendingMerges(now, collect, enqueue)
		if len(enqueued) != 1 {
			t.Fatalf("enqueued = %v, want the settled two segments", enqueued)
		}
		if n := len(p.pendingMerges.snapshot()); n != 0 {
			t.Fatalf("entry left after enqueue: %d", n)
		}
	})

	t.Run("deadline 只有 1 段 -> 放弃且不入队", func(t *testing.T) {
		p := newPendingMergeTestPlugin()
		p.pendingMerges.put(newEntry(now.Add(-time.Second), 2))

		var enqueued []mergeRequest
		p.tickPendingMerges(now,
			func(*gorm.DB, string, time.Time, time.Time, int) ([]m7s.RecordStream, error) {
				return emptySegments(1), nil
			},
			func(req mergeRequest) (bool, bool) { enqueued = append(enqueued, req); return true, true },
		)

		if len(enqueued) != 0 {
			t.Fatalf("enqueued = %v, want none", enqueued)
		}
		if n := len(p.pendingMerges.snapshot()); n != 0 {
			t.Fatalf("entry left after giving up: %d", n)
		}
	})

	t.Run("collect 出错 -> 未到期保留、到期放弃（S2）", func(t *testing.T) {
		p := newPendingMergeTestPlugin()
		p.pendingMerges.put(newEntry(now.Add(10*time.Minute), 2))

		p.tickPendingMerges(now,
			func(*gorm.DB, string, time.Time, time.Time, int) ([]m7s.RecordStream, error) {
				return nil, errors.New("db down")
			},
			func(mergeRequest) (bool, bool) { t.Fatal("must not enqueue after collect error"); return true, true },
		)
		assertPendingMerge(t, p)

		// 到期后不能被持续的 collect 错误挡住：必须放弃并删除，否则条目永驻。
		p.tickPendingMerges(now.Add(11*time.Minute),
			func(*gorm.DB, string, time.Time, time.Time, int) ([]m7s.RecordStream, error) {
				return nil, errors.New("db down")
			},
			func(mergeRequest) (bool, bool) { t.Fatal("must not enqueue after collect error"); return true, true },
		)
		if n := len(p.pendingMerges.snapshot()); n != 0 {
			t.Fatalf("entry left after deadline despite collect error: %d", n)
		}
	})

	t.Run("队列未注册 -> 未到期保留、到期放弃", func(t *testing.T) {
		p := newPendingMergeTestPlugin()
		p.pendingMerges.put(newEntry(now.Add(10*time.Minute), 2))

		p.tickPendingMerges(now,
			func(*gorm.DB, string, time.Time, time.Time, int) ([]m7s.RecordStream, error) {
				return emptySegments(2), nil
			},
			nil, // 队列注册被拒 / 未注册
		)
		assertPendingMerge(t, p)

		p.tickPendingMerges(now.Add(11*time.Minute),
			func(*gorm.DB, string, time.Time, time.Time, int) ([]m7s.RecordStream, error) {
				return emptySegments(2), nil
			},
			nil,
		)
		if n := len(p.pendingMerges.snapshot()); n != 0 {
			t.Fatalf("entry left after deadline with no merge queue: %d", n)
		}
	})

	t.Run("limit 透传：队列未注册时为 0（不限）", func(t *testing.T) {
		p := newPendingMergeTestPlugin()
		p.mergeQueue.Store(nil) // 模拟队列注册被拒 / 未注册
		p.pendingMerges.put(newEntry(now.Add(10*time.Minute), 2))

		var gotLimit int
		p.tickPendingMerges(now,
			func(_ *gorm.DB, _ string, _, _ time.Time, limit int) ([]m7s.RecordStream, error) {
				gotLimit = limit
				return emptySegments(1), nil
			},
			func(mergeRequest) (bool, bool) { return true, true },
		)

		if gotLimit != 0 {
			t.Fatalf("limit = %d, want 0 when queue is not registered", gotLimit)
		}
	})

	t.Run("处理期间条目被删除 -> 不入队（S3）", func(t *testing.T) {
		p := newPendingMergeTestPlugin()
		p.pendingMerges.put(newEntry(now.Add(10*time.Minute), 2))
		entry := assertPendingMerge(t, p)

		var enqueued []mergeRequest
		p.tickPendingMerges(now,
			func(*gorm.DB, string, time.Time, time.Time, int) ([]m7s.RecordStream, error) {
				// 处理期间条目被另一条路径处理（如并发的 StopRecord）删除。
				p.pendingMerges.removeIf(entry.streamPath, entry.gen)
				return emptySegments(2), nil
			},
			func(req mergeRequest) (bool, bool) { enqueued = append(enqueued, req); return true, true },
		)

		if len(enqueued) != 0 {
			t.Fatalf("enqueued = %v, want none (deleted entry must not be enqueued)", enqueued)
		}
		if n := len(p.pendingMerges.snapshot()); n != 0 {
			t.Fatalf("entries = %d, want 0", n)
		}
	})

	t.Run("入队期间同流另一场登记 -> 只删自己，保留另一场（S3）", func(t *testing.T) {
		p := newPendingMergeTestPlugin()
		p.pendingMerges.put(newEntry(now.Add(10*time.Minute), 2))

		newerSince := now.Add(-time.Minute)
		var enqueued []mergeRequest
		p.tickPendingMerges(now,
			func(*gorm.DB, string, time.Time, time.Time, int) ([]m7s.RecordStream, error) {
				return emptySegments(2), nil
			},
			func(req mergeRequest) (bool, bool) {
				enqueued = append(enqueued, req)
				// 入队期间同流另一场录制结束、登记了新条目：按代次删除不能碰它。
				p.pendingMerges.put(pendingMerge{
					streamPath: req.streamPath, since: newerSince, until: now,
					expected: 5, deadline: now.Add(10 * time.Minute),
				})
				return true, true
			},
		)

		if len(enqueued) != 1 {
			t.Fatalf("enqueued = %v, want 1", enqueued)
		}
		e := assertPendingMerge(t, p)
		if e.expected != 5 || !e.since.Equal(newerSince) {
			t.Fatalf("newer entry deleted or damaged by stale removal: %+v", e)
		}
	})
}

// TestTickPendingMergesUntilExcludesNewSessionSegments 钉住 S1 的端到端过滤：旧条目
// 的窗口上界 until 必须真的作用到 SQL。没有 until 时，新会话已定稿的段会被一起
// 收集（这里正好凑够 2 段并触发合并），进而拼进旧文件并删掉新会话的行与对象。
func TestTickPendingMergesUntilExcludesNewSessionSegments(t *testing.T) {
	db := newSegmentMergeTestDB(t)
	p := newPendingMergeTestPlugin()
	p.DB = db
	since := time.Now().Add(-time.Hour)
	until := since.Add(10 * time.Minute)
	insert := func(fp string, createdAt time.Time) {
		t.Helper()
		if err := db.Create(&m7s.RecordStream{
			StreamPath: "cam/a", FilePath: fp, StorageType: "s3", Type: "mp4",
			StartTime: createdAt, EndTime: createdAt.Add(time.Minute), CreatedAt: createdAt,
		}).Error; err != nil {
			t.Fatalf("insert %s: %v", fp, err)
		}
	}
	insert("a/old.mp4", since.Add(time.Minute)) // 旧会话，窗口内
	insert("a/new.mp4", until.Add(time.Minute)) // 新会话，until 之后

	p.pendingMerges.put(pendingMerge{
		streamPath: "cam/a", since: since, until: until, expected: 2,
		deadline: time.Now().Add(time.Minute),
	})

	var enqueued []mergeRequest
	p.tickPendingMerges(time.Now(), collectMergeSegments,
		func(req mergeRequest) (bool, bool) { enqueued = append(enqueued, req); return true, true })

	if len(enqueued) != 0 {
		t.Fatalf("enqueued = %v, want none（新会话的段不得进入旧会话的合并窗口）", enqueued)
	}
	assertPendingMerge(t, p) // 窗口内只有 1 段：保留等待
}

// TestTickPendingMergesMultipleSessionsPerStream 钉住 N-1 的处理语义：同一
// streamPath 的多场录制条目各自独立处理、按 until 升序（先结束先合并）；同一轮
// 内每条都可入队，互不吞并（并发由真实队列的 streamPath 去重兜底）。
func TestTickPendingMergesMultipleSessionsPerStream(t *testing.T) {
	p := newPendingMergeTestPlugin()
	now := time.Now()
	older := pendingMerge{
		streamPath: "live/a", since: now.Add(-2 * time.Hour), until: now.Add(-90 * time.Minute),
		expected: 2, deadline: now.Add(10 * time.Minute),
	}
	newer := pendingMerge{
		streamPath: "live/a", since: now.Add(-time.Minute), until: now,
		expected: 2, deadline: now.Add(10 * time.Minute),
	}
	// 故意反序登记：tick 必须按 until 升序而不是登记顺序处理。
	p.pendingMerges.put(newer)
	p.pendingMerges.put(older)

	var enqueued []mergeRequest
	p.tickPendingMerges(now,
		func(*gorm.DB, string, time.Time, time.Time, int) ([]m7s.RecordStream, error) {
			return emptySegments(2), nil
		},
		func(req mergeRequest) (bool, bool) { enqueued = append(enqueued, req); return true, true },
	)

	if len(enqueued) != 2 {
		t.Fatalf("enqueued = %d, want 2 (both sessions)", len(enqueued))
	}
	if !enqueued[0].until.Equal(older.until) || !enqueued[1].until.Equal(newer.until) {
		t.Fatalf("enqueue order = [%v, %v], want until ascending", enqueued[0].until, enqueued[1].until)
	}
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("entries left = %d, want 0", n)
	}
}

// TestTickPendingMergesKeepsEntryWhileQueueBusy 钉住 N-1 的「被拒时保留到
// deadline」：同流已有合并在进行时不得删除条目（入队结果无法回传，删除等于静默
// 丢失这一场合并），等合并结束后的下一轮再入队。
func TestTickPendingMergesKeepsEntryWhileQueueBusy(t *testing.T) {
	p := newPendingMergeTestPlugin()
	now := time.Now()

	q := &SegmentMergeQueue{plugin: p}
	inflight := &SegmentMergeTask{streamPath: "live/a"}
	q.inflight.Store("live/a", inflight)
	p.mergeQueue.Store(q)

	p.pendingMerges.put(pendingMerge{
		streamPath: "live/a", since: now.Add(-time.Minute), until: now, expected: 2,
		deadline: now.Add(10 * time.Minute),
	})

	var enqueued int
	collect := func(*gorm.DB, string, time.Time, time.Time, int) ([]m7s.RecordStream, error) {
		return emptySegments(2), nil
	}
	p.tickPendingMerges(now, collect, func(mergeRequest) (bool, bool) { enqueued++; return true, true })
	if enqueued != 0 {
		t.Fatalf("enqueued while queue busy = %d, want 0", enqueued)
	}
	if n := len(p.pendingMerges.snapshot()); n != 1 {
		t.Fatalf("entries = %d, want 1 (busy queue must keep the entry)", n)
	}

	// 合并结束、槽位释放 -> 下一轮入队。
	q.inflight.Delete("live/a")
	p.tickPendingMerges(now, collect, func(mergeRequest) (bool, bool) { enqueued++; return true, true })
	if enqueued != 1 {
		t.Fatalf("enqueued after merge finished = %d, want 1", enqueued)
	}
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("entries left = %d, want 0", n)
	}
}

// TestTickPendingMergesMergeDisabled 钉住 Merge.Enable=false 时既不登记也不入队。
func TestTickPendingMergesMergeDisabled(t *testing.T) {
	p := newAutoResumeTestPlugin()
	p.RecordConfig.AutoResume.Enable = true
	p.RecordConfig.AutoResume.Merge.Enable = false

	p.trackPendingMerge(newTestResumeIntent("live/a", time.Now(), 2))
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("pending merge registered while merge disabled: %d", n)
	}

	// 即使表里已有条目（如运行期配置变化），也不得重新收集/入队。
	p.pendingMerges.put(pendingMerge{streamPath: "live/a", since: time.Now(), expected: 2, deadline: time.Now().Add(time.Minute)})
	p.tickPendingMerges(time.Now(),
		func(*gorm.DB, string, time.Time, time.Time, int) ([]m7s.RecordStream, error) {
			t.Fatal("must not collect while merge is disabled")
			return nil, nil
		},
		func(mergeRequest) (bool, bool) {
			t.Fatal("must not enqueue while merge is disabled")
			return true, true
		},
	)
	if n := len(p.pendingMerges.snapshot()); n != 1 {
		t.Fatalf("entry count = %d, want untouched 1", n)
	}
}

// TestPendingMergeConcurrentSegmentCount 覆盖 I-2 的跨 goroutine 读写：看护 Tick 自增
// segments，HTTP goroutine（StopRecord / 钩子）读它登记待合并。-race 下只要读/写
// 不是原子的就会报数据竞争；同时钉住 expected 不小于 2。
func TestPendingMergeConcurrentSegmentCount(t *testing.T) {
	p := newPendingMergeTestPlugin()
	it := newTestResumeIntent("live/a", time.Now().Add(-time.Minute), 1)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				// 段数停在收集上限以内：超过上限的 expected 会被「永远无法满足」
				// 守卫直接跳过，本用例只关心跨 goroutine 读写与单流条目上限。
				if it.segments.Load() < 50 {
					it.segments.Add(1) // 模拟 tick goroutine 的续录计段
				}
			}
		}
	}()
	for i := 0; i < 500; i++ {
		p.trackPendingMerge(it) // 模拟 HTTP goroutine 读段数并登记
	}
	close(stop)
	wg.Wait()

	// 同一意图反复登记会被单流上限收敛（保留最新 8 条），这里只关心跨 goroutine
	// 读写不报 -race、且 expected 不小于 2。
	entries := p.pendingMerges.snapshot()
	if len(entries) != maxPendingMergesPerStream {
		t.Fatalf("entries = %d, want %d (per-stream cap)", len(entries), maxPendingMergesPerStream)
	}
	for _, e := range entries {
		if e.expected < 2 {
			t.Fatalf("expected = %d, want at least 2", e.expected)
		}
	}
}

// TestTickPendingMergesWaitsForActiveRecording 钉住 B1 的活跃录制语义：只要该流
// 仍有录制任务，条目一律保留、绝不收集/入队——在录时合并会与写侧抢同一批文件。
// 续期只在 deadline 真正到期时发生（未到期时连续两次 Tick 不增加 renewals），
// 否则 12 次上限会在约 1 分钟内耗尽，与「约 2 小时」的设计不符。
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
	if !p.hasActiveRecording(env.pub.StreamPath) {
		t.Fatal("test setup: recording job should be active")
	}
	noCollect := func(*gorm.DB, string, time.Time, time.Time, int) ([]m7s.RecordStream, error) {
		t.Fatal("must not collect while recording is active")
		return nil, nil
	}
	noEnqueue := func(mergeRequest) (bool, bool) {
		t.Fatal("must not enqueue while recording is active")
		return true, true
	}

	// 未到期 + 仍活跃：直接保留，**不续期、不计数**。两次 Tick 间隔 5s 的
	// 场景钉住「续期计数只在 deadline 真正到期时才增加」——每个 Tick 都计数会
	// 让 12 次预算在 1 分钟内耗尽，与「约 2 小时」的设计不符。
	deadline := now.Add(10 * time.Minute)
	p.pendingMerges.put(pendingMerge{
		streamPath: env.pub.StreamPath,
		since:      now.Add(-time.Minute),
		until:      now,
		expected:   2,
		deadline:   deadline, // 未到期
	})
	p.tickPendingMerges(now, noCollect, noEnqueue)
	p.tickPendingMerges(now.Add(5*time.Second), noCollect, noEnqueue)
	if n := len(p.pendingMerges.snapshot()); n != 1 {
		t.Fatalf("entry count = %d, want 1 (active recording must keep it)", n)
	}
	e := assertPendingMerge(t, p)
	if !e.deadline.Equal(deadline) {
		t.Fatalf("deadline = %v, want unchanged %v before it expires", e.deadline, deadline)
	}
	if e.renewals != 0 {
		t.Fatalf("renewals = %d, want 0 while the deadline has not expired", e.renewals)
	}
	if e.retried != 0 {
		t.Fatalf("retried = %d, want 0 (keeping an active entry must not consume retries)", e.retried)
	}

	// 到期后再 Tick：仍活跃 → 保留并续期一次（计数 +1），deadline 推到新时刻。
	expiredAt := deadline.Add(time.Minute)
	p.tickPendingMerges(expiredAt, noCollect, noEnqueue)
	if n := len(p.pendingMerges.snapshot()); n != 1 {
		t.Fatalf("entry count = %d, want 1 (expired + active must still be kept)", n)
	}
	e = assertPendingMerge(t, p)
	if want := expiredAt.Add(p.RecordConfig.AutoResume.Merge.SettleTimeout); !e.deadline.Equal(want) {
		t.Fatalf("expired entry deadline = %v, want refreshed to %v", e.deadline, want)
	}
	if e.renewals != 1 {
		t.Fatalf("renewals = %d, want 1 after the first renewal at expiry", e.renewals)
	}
}

// TestPendingMergeDeadlineRenewalLimit 钉住 B1 的续期上限：活跃录制时 deadline
// 续期最多 maxPendingMergeDeadlineRenewals 次，下一轮放弃条目并 Warn，避免连续
// 录制数天时条目永久驻留（只等单流条数上限淘汰太晚）。
//
// 直接驱动 keepPendingMergeWhileRecording（不启动真实录制任务）：gotask v1.0.5
// 在 RecordJob dispose 时存在已知 EventLoop 数据竞争，本用例不应为此污染 -race。
func TestPendingMergeDeadlineRenewalLimit(t *testing.T) {
	p := newPendingMergeTestPlugin()
	p.RecordConfig.AutoResume.Merge.SettleTimeout = time.Minute
	capture := &logCapture{}
	p.Logger = slog.New(capture)

	now := time.Now()
	p.pendingMerges.put(pendingMerge{
		streamPath: "live/a",
		since:      now.Add(-time.Hour),
		until:      now.Add(-time.Minute),
		expected:   2,
		deadline:   now.Add(time.Minute),
		// 已经续期 11 次：下一次是第 12 次（允许），再下一次才超限放弃。
		renewals: maxPendingMergeDeadlineRenewals - 1,
	})
	e := assertPendingMerge(t, p)
	if !p.keepPendingMergeWhileRecording(e, now) {
		t.Fatal("the last allowed renewal must keep the entry")
	}
	e = assertPendingMerge(t, p)
	if e.renewals != maxPendingMergeDeadlineRenewals {
		t.Fatalf("renewals = %d, want %d after the last allowed renewal", e.renewals, maxPendingMergeDeadlineRenewals)
	}
	if want := now.Add(time.Minute); !e.deadline.Equal(want) {
		t.Fatalf("deadline = %v, want refreshed to %v", e.deadline, want)
	}

	if p.keepPendingMergeWhileRecording(e, now.Add(time.Second)) {
		t.Fatal("the entry must be given up after the renewal limit")
	}
	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("pending entries = %d, want 0 after the renewal limit", n)
	}
	if _, ok := capture.find(slog.LevelWarn, "renewal limit"); !ok {
		t.Fatal("no Warn when giving up a pending merge after the renewal limit")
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
		until:      time.Now(),
		expected:   2,
		deadline:   time.Now().Add(-time.Second),
	})

	tick := &autoResumeTask{plugin: p}
	tick.Tick(nil)

	if n := len(p.pendingMerges.snapshot()); n != 0 {
		t.Fatalf("pending merge entries = %d after Tick, want 0 (pending retry not wired)", n)
	}
}

// TestSegmentMergeQueueSurvivesRestart 钉住 I-1：进程内重启（/api/restart 的
// ErrRestart 语义）会造新的插件实例，合并队列必须每实例一个并真的能接纳任务。
// 退回包级共享实例时，第二个生命周期的 AddTask 会被 gotask 拒绝（已 dispose 的
// 任务 stopOnce 不重置），Enqueue 永久失败而待合并条目已被删除 → 合并静默失效。
// 探针必须走真实 q.Work.AddTask + m7s.AddTaskRejected（注入 q.addTask 会绕过
// 失效点，用例就失去意义）。
//
// 本用例不纳入 -race 门禁（测试名不匹配该门禁；它是靠 dispose 第一个生命周期的
// Work 来复现的，而 gotask v1.0.5 在 Work 最后一个子任务 dispose 时存在已知的
// EventLoop 数据竞争，见 limits_test.go 顶部说明，属上游缺陷）。
func TestSegmentMergeQueueSurvivesRestart(t *testing.T) {
	if raceEnabled {
		// D3：本用例靠 dispose 第一个生命周期的 Work 复现 gotask v1.0.5 的
		// EventLoop 已知数据竞争（上游缺陷）。-race 下跳过本用例，使整包
		// `go test -race ./plugin/mp4` 不再被它污染。
		t.Skip("skipping gotask lifecycle race repro under -race (upstream event loop race)")
	}
	startLifecycle := func(t *testing.T) (*MP4Plugin, func()) {
		t.Helper()
		var root task.RootManager[uint32, task.ManagerItem[uint32]]
		root.Init()
		rec := &fakeRecordingRecorder{started: make(chan struct{}, 1)}
		p := &MP4Plugin{}
		p.Logger = slog.New(slog.DiscardHandler)
		p.Server = &m7s.Server{}
		p.Meta = &m7s.PluginMeta{
			Name:        "MP4",
			NewRecorder: func(config.Record) m7s.IRecorder { return rec },
		}
		p.RecordConfig.AutoResume.Enable = true
		p.RecordConfig.AutoResume.Merge.Enable = true
		// Start 会先 LookPath(Merge.FFmpegPath)，缺失时有意不注册队列。用测试
		// 二进制自身的路径保证队列一定注册（本用例只验证生命周期，不跑 ffmpeg）。
		if exe, err := os.Executable(); err == nil {
			p.RecordConfig.AutoResume.Merge.FFmpegPath = exe
		}
		// Start 会把 record.index 配置写进 pkg 层全局状态；保持开启，避免影响同包
		// 其它用例对索引行为的假设。
		p.RecordConfig.Index.Enable = true
		p.RecordConfig.Index.FlushInterval = time.Second
		if err := root.AddTask(p).WaitStarted(); err != nil {
			t.Fatalf("plugin start failed: %v", err)
		}
		return p, func() {
			root.Stop(task.ErrStopByUser)
			_ = root.WaitStopped()
		}
	}
	assertQueueAccepts := func(t *testing.T, p *MP4Plugin) {
		t.Helper()
		q := p.mergeQueue.Load()
		if q == nil {
			t.Fatal("merge queue not registered for this plugin lifecycle")
		}
		// 真实注册探针：必须走队列自己的 Work.AddTask + m7s.AddTaskRejected。
		// 注入 q.addTask 会绕过这两步，而 I-1 的失效点正是「Work 已被上个生命周期
		// dispose，新 AddTask 被同步拒绝」——只有真实 AddTask 能复现。
		// 用一个常驻空任务（无 Start/Run，停住子任务表）作为探针。
		var keeper task.Task
		child := q.Work.AddTask(&keeper)
		if rejected, reason := m7s.AddTaskRejected(&q.Work, child); rejected {
			t.Fatalf("merge queue rejected a real child task: %v", reason)
		}
	}

	p1, stop1 := startLifecycle(t)
	assertQueueAccepts(t, p1)
	stop1()

	p2, stop2 := startLifecycle(t)
	defer stop2()
	assertQueueAccepts(t, p2)
}

// TestStartSegmentMergeQueueDisabledWithoutFFmpeg 钉住 FIX-8：ffmpeg 不可用时
// 只告警一次且完全不注册队列（mergeQueue 保持 nil，待合并条目到期后放弃），
// 绝不因合并依赖缺失而影响录制。
func TestStartSegmentMergeQueueDisabledWithoutFFmpeg(t *testing.T) {
	p := &MP4Plugin{}
	p.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	p.RecordConfig.AutoResume.Merge.Enable = true
	p.RecordConfig.AutoResume.Merge.FFmpegPath = filepath.Join(t.TempDir(), "no-such-ffmpeg")

	p.startSegmentMergeQueue()

	if q := p.mergeQueue.Load(); q != nil {
		t.Fatal("merge queue must not be registered when ffmpeg is unavailable")
	}
}

// TestMergeConfigDefaults 钉住 mp4.record.autoresume.merge 全部配置项的默认值与
// yaml 键绑定：用归一化后的规范键（全小写、无下划线）配合非默认值，逐个验证键
// 真的绑定到了字段上。注意 pkg/config 两侧都归一化，ffmpeg_path/ffmpegPath 同样
// 会绑定，本用例测不出拼写偏差；文档里的规范拼写由部署模板与 CLAUDE.md 保证。
func TestMergeConfigDefaults(t *testing.T) {
	p := &MP4Plugin{}
	config.Parse(p, nil)
	m := p.RecordConfig.AutoResume.Merge
	if !m.Enable {
		t.Fatal("merge.enable default = false, want true")
	}
	if got := m.FFmpegPath; got != "ffmpeg" {
		t.Fatalf("merge.ffmpegpath default = %q, want ffmpeg", got)
	}
	if got := m.TempDir; got != "" {
		t.Fatalf("merge.tempdir default = %q, want empty (系统临时目录)", got)
	}
	if got := m.Timeout; got != 30*time.Minute {
		t.Fatalf("merge.timeout default = %v, want 30m", got)
	}
	if got := m.SettleTimeout; got != 10*time.Minute {
		t.Fatalf("merge.settletimeout default = %v, want 10m", got)
	}
	if got := m.MaxConcurrent; got != 1 {
		t.Fatalf("merge.maxconcurrent default = %d, want 1 (全局串行)", got)
	}
	if m.KeepSegments {
		t.Fatal("merge.keepsegments default = true, want false")
	}

	p2 := &MP4Plugin{}
	config.Parse(p2, map[string]any{
		"record": map[string]any{
			"autoresume": map[string]any{
				"merge": map[string]any{
					"enable":        false,
					"ffmpegpath":    "/opt/ffmpeg/bin/ffmpeg",
					"maxconcurrent": 3,
					"tempdir":       "/data/merge-tmp",
					"timeout":       "45m",
					"settletimeout": "2m",
					"keepsegments":  true,
				},
			},
		},
	})
	m2 := p2.RecordConfig.AutoResume.Merge
	if m2.Enable {
		t.Fatal("merge.enable: false not bound")
	}
	if got := m2.FFmpegPath; got != "/opt/ffmpeg/bin/ffmpeg" {
		t.Fatalf("merge.ffmpegpath = %q, want /opt/ffmpeg/bin/ffmpeg", got)
	}
	if got := m2.TempDir; got != "/data/merge-tmp" {
		t.Fatalf("merge.tempdir = %q, want /data/merge-tmp", got)
	}
	if got := m2.Timeout; got != 45*time.Minute {
		t.Fatalf("merge.timeout = %v, want 45m", got)
	}
	if got := m2.SettleTimeout; got != 2*time.Minute {
		t.Fatalf("merge.settletimeout = %v, want 2m", got)
	}
	if got := m2.MaxConcurrent; got != 3 {
		t.Fatalf("merge.maxconcurrent = %d, want 3", got)
	}
	if !m2.KeepSegments {
		t.Fatal("merge.keepsegments: true not bound")
	}
}
