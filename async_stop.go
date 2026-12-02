package m7s

import (
	task "github.com/eanfs/gotask"
)

// asyncStopWork 是 StopAsync 的独立队列：dispose 回调里需要 Stop 别的任务时，
// 只把动作入队，立即把事件循环让出来。
type asyncStopWork struct {
	task.Work
}

type asyncStopTask struct {
	task.Task
	stop func()
}

// Go 让每次停止在各自的 goroutine 上执行，避免某个 Stop 等待过久时阻塞队列
// 里其它停止动作。
func (t *asyncStopTask) Go() error {
	t.stop()
	return nil
}

var asyncStopQueue asyncStopWork

// StopAsync 把可能阻塞的停止动作从当前事件循环上卸载到独立队列执行。
//
// Publisher/Transformer 的 OnDispose 回调运行在所属 Job 的事件循环 goroutine 上。
// 在回调里同步 Stop 会等待该循环处理任务收尾：轻则让 API 请求挂起数秒，重则
// 形成"循环等待自己"的死锁。StopAsync 入队成功后立即返回。
//
// 队列已停止（服务关闭中）或输入队列满（瞬时并发停止过多）时退化为同步执行，
// 避免丢失停止动作。过载回退会让调用方阻塞到 Stop 返回——其中等待 Start 的部分
// 由 gotask v1.0.6 限制在 2s，其余收尾不设上限——并记录 Warn。
func StopAsync(stop func()) {
	stopAsyncOn(&asyncStopQueue.Work, stop)
}

func stopAsyncOn(queue *task.Work, stop func()) {
	if stop == nil {
		return
	}
	added := queue.AddTask(&asyncStopTask{stop: stop})
	rejected, reason := AddTaskRejected(queue, added)
	if !rejected {
		return
	}
	if !queue.IsStopped() {
		// 队列还在运行却拒收 = 输入通道满。同步兜底会阻塞调用方的事件循环，
		// 但丢掉停止动作更糟；留下告警便于定位过载。
		queue.Warn("async stop queue rejected, falling back to sync", "reason", reason)
	}
	stop()
}
