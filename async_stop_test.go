package m7s

import (
	"errors"
	"sync"
	"testing"
	"time"

	task "github.com/eanfs/gotask"
	pkg "m7s.live/v5/pkg"
	"m7s.live/v5/pkg/config"
)

// startIsolatedRoot 为每个用例建独立的根任务管理器，避免把测试队列挂到全局
// Servers 上受其它用例影响。
func startIsolatedRoot(t *testing.T) *task.RootManager[uint32, task.ManagerItem[uint32]] {
	t.Helper()
	root := new(task.RootManager[uint32, task.ManagerItem[uint32]])
	root.Init()
	t.Cleanup(func() {
		root.Stop(task.ErrTaskComplete)
		root.WaitStopped()
	})
	return root
}

func startAsyncStopQueue(t *testing.T) *task.Work {
	t.Helper()
	root := startIsolatedRoot(t)
	var queue task.Work
	if err := root.AddTask(&queue).WaitStarted(); err != nil {
		t.Fatalf("start async stop queue: %v", err)
	}
	return &queue
}

// assertReturnsWithin 断言 fn 在有界时间内返回。回归成同步实现时用例会清晰失败，
// 而不是让整个包挂到 go test 超时。
func assertReturnsWithin(t *testing.T, timeout time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		fn()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatalf("%s blocked for more than %v", what, timeout)
	}
}

func waitStoppedWithin(t *testing.T, target task.ITask, timeout time.Duration) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- target.WaitStopped() }()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		t.Fatalf("task %d did not stop within %v", target.GetTaskID(), timeout)
		return nil
	}
}

// 停止动作即使一直阻塞，stopAsyncOn 也必须立即返回：dispose 回调运行在事件
// 循环 goroutine 上，阻塞这里就等于卡住整条流的发布/订阅。
func TestStopAsyncDoesNotBlockCaller(t *testing.T) {
	queue := startAsyncStopQueue(t)

	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)

	assertReturnsWithin(t, time.Second, "stopAsyncOn", func() {
		stopAsyncOn(queue, func() {
			close(entered)
			<-release
		})
	})

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("async stop never ran")
	}
}

// 队列已停止（服务关闭中）时退化为同步执行，保证停止动作不会丢失。
func TestStopAsyncFallsBackWhenQueueStopped(t *testing.T) {
	queue := startAsyncStopQueue(t)
	queue.Stop(task.ErrTaskComplete)
	queue.WaitStopped()

	called := false
	stopAsyncOn(queue, func() { called = true })
	if !called {
		t.Fatal("stop action was dropped when the queue was stopped")
	}
}

func TestStopAsyncIgnoresNil(t *testing.T) {
	StopAsync(nil)
}

// blockingPuller 的 Stop 会阻塞到 release 关闭，用来证明收尾动作没有在调用
// afterPublisherDispose 的 goroutine 上同步执行。
type blockingPuller struct {
	task.Task
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockingPuller) GetPullJob() *PullJob { return nil }

func (s *blockingPuller) Stop(error) {
	s.once.Do(func() { close(s.entered) })
	<-s.release
}

type blockingTransformer struct {
	task.Task
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockingTransformer) GetTransformJob() *TransformJob { return nil }

func (s *blockingTransformer) Stop(error) {
	s.once.Do(func() { close(s.entered) })
	<-s.release
}

// 覆盖真实的 dispose 收尾方法（OnDispose 闭包调用的就是它）：主动停止结束
// 拉流任务，瞬时错误异步重启 puller 且不阻塞回调。
type testPullJob struct {
	PullJob
}

func (*testPullJob) Start() error { return nil }

func TestPullJobAfterPublisherDispose(t *testing.T) {
	t.Run("graceful stop ends pull job", func(t *testing.T) {
		root := startIsolatedRoot(t)
		job := &testPullJob{PullJob: PullJob{Pull: &config.Pull{MaxRetry: 3}}}
		if err := root.AddTask(job).WaitStarted(); err != nil {
			t.Fatalf("start pull job: %v", err)
		}

		assertReturnsWithin(t, time.Second, "afterPublisherDispose", func() {
			job.afterPublisherDispose(pkg.ErrPublishIdleTimeout)
		})
		if err := waitStoppedWithin(t, job, 3*time.Second); err == nil || !errors.Is(err, pkg.ErrPublishIdleTimeout) {
			t.Fatalf("pull job stop reason = %v, want %v", err, pkg.ErrPublishIdleTimeout)
		}
	})

	t.Run("transient error restarts puller without blocking", func(t *testing.T) {
		root := startIsolatedRoot(t)
		stub := &blockingPuller{entered: make(chan struct{}), release: make(chan struct{})}
		defer close(stub.release)
		job := &testPullJob{PullJob: PullJob{Pull: &config.Pull{MaxRetry: 3}}}
		job.puller = stub
		if err := root.AddTask(job).WaitStarted(); err != nil {
			t.Fatalf("start pull job: %v", err)
		}

		assertReturnsWithin(t, time.Second, "afterPublisherDispose", func() {
			job.afterPublisherDispose(errors.New("read error"))
		})
		select {
		case <-stub.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("puller was not restarted")
		}
	})
}

type testTransformJob struct {
	TransformJob
}

func (*testTransformJob) Start() error { return nil }

// 真实 Dispose 依赖 Plugin，测试里不需要。
func (*testTransformJob) Dispose() {}

func TestTransformJobAfterPublisherDispose(t *testing.T) {
	t.Run("graceful stop ends transform job", func(t *testing.T) {
		root := startIsolatedRoot(t)
		job := &testTransformJob{}
		if err := root.AddTask(job).WaitStarted(); err != nil {
			t.Fatalf("start transform job: %v", err)
		}

		assertReturnsWithin(t, time.Second, "afterPublisherDispose", func() {
			job.afterPublisherDispose(pkg.ErrPublishDelayCloseTimeout)
		})
		if err := waitStoppedWithin(t, job, 3*time.Second); err == nil || !errors.Is(err, pkg.ErrPublishDelayCloseTimeout) {
			t.Fatalf("transform job stop reason = %v, want %v", err, pkg.ErrPublishDelayCloseTimeout)
		}
	})

	t.Run("transient error restarts transformer without blocking", func(t *testing.T) {
		root := startIsolatedRoot(t)
		stub := &blockingTransformer{entered: make(chan struct{}), release: make(chan struct{})}
		defer close(stub.release)
		job := &testTransformJob{}
		job.Transformer = stub
		if err := root.AddTask(job).WaitStarted(); err != nil {
			t.Fatalf("start transform job: %v", err)
		}

		assertReturnsWithin(t, time.Second, "afterPublisherDispose", func() {
			job.afterPublisherDispose(errors.New("read error"))
		})
		select {
		case <-stub.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("transformer was not restarted")
		}
	})
}
