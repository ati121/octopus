package task

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/bestruirui/octopus/internal/utils/log"
	"github.com/bestruirui/octopus/internal/utils/safe"
)

type taskEntry struct {
	name        string
	interval    time.Duration
	requested   time.Duration // tasksMu 保护，包含等待循环接收的最新周期。
	fn          func()
	runOnStart  bool
	ticker      *time.Ticker
	stopCh      chan struct{}
	updateCh    chan time.Duration
	updateMu    sync.Mutex
	loopStarted atomic.Bool
}

var (
	tasks      = make(map[string]*taskEntry)
	running    = make(map[string]bool) // 按任务名互斥，覆盖停用后重新注册的情况。
	tasksMu    sync.RWMutex
	runStarted atomic.Bool
	stopping   chan struct{} // 非 nil 后拒绝新任务，所有循环和执行结束后关闭。
	active     sync.WaitGroup
)

// Register 注册一个定时任务
// runOnStart: 是否在启动时立即执行一次
func Register(name string, interval time.Duration, runOnStart bool, fn func()) {
	if interval <= 0 {
		log.Debugf("task %s not registered: interval is 0", name)
		return
	}

	tasksMu.Lock()
	if stopping != nil {
		tasksMu.Unlock()
		return
	}
	if _, exists := tasks[name]; exists {
		tasksMu.Unlock()
		log.Warnf("task %s already registered, skipping", name)
		return
	}

	entry := &taskEntry{
		name:       name,
		interval:   interval,
		requested:  interval,
		fn:         fn,
		runOnStart: runOnStart,
		stopCh:     make(chan struct{}),
		updateCh:   make(chan time.Duration, 1),
	}
	tasks[name] = entry
	tasksMu.Unlock()
	log.Debugf("task %s registered with interval %v, runOnStart: %v", name, interval, runOnStart)
	if runStarted.Load() {
		startTaskLoop(entry)
	}
}

// Update 更新任务的执行间隔
// 当 interval 为 0 时，删除任务
func Update(name string, interval time.Duration) {
	tasksMu.Lock()
	if stopping != nil {
		tasksMu.Unlock()
		return
	}
	entry, exists := tasks[name]
	if !exists {
		tasksMu.Unlock()
		log.Warnf("task %s not found", name)
		return
	}

	if interval <= 0 {
		delete(tasks, name)
		tasksMu.Unlock()
		close(entry.stopCh)
		log.Infof("task %s removed: interval is 0", name)
		return
	}
	if entry.requested == interval {
		tasksMu.Unlock()
		return
	}
	entry.requested = interval
	entry.updateMu.Lock()
	tasksMu.Unlock()

	// Keep only the newest pending interval. A buffered channel avoids losing an
	// update merely because the task loop is handling a ticker at that instant.
	select {
	case entry.updateCh <- interval:
	default:
		select {
		case <-entry.updateCh:
		default:
		}
		entry.updateCh <- interval
	}
	entry.updateMu.Unlock()
	log.Infof("task %s interval updated to %v", name, interval)
}

// RUN 启动所有注册的任务
func RUN() {
	tasksMu.RLock()
	if stopping != nil || !runStarted.CompareAndSwap(false, true) {
		tasksMu.RUnlock()
		return
	}
	active.Add(1)
	defer active.Done()
	entries := make([]*taskEntry, 0, len(tasks))
	for _, entry := range tasks {
		entries = append(entries, entry)
	}
	tasksMu.RUnlock()
	for _, entry := range entries {
		startTaskLoop(entry)
	}

}

// Stop 同步关闭调度入口。已移除的任务仍可能正在执行，统一等待它们退出。
// 调用方可用同一个截止时间并行等待 HTTP 请求和此通道。
func Stop() <-chan struct{} {
	tasksMu.Lock()
	defer tasksMu.Unlock()
	if stopping == nil {
		done := make(chan struct{})
		stopping = done
		for _, entry := range tasks {
			close(entry.stopCh)
		}
		clear(tasks)
		go func() {
			active.Wait()
			close(done)
		}()
	}
	return stopping
}

func startTaskLoop(entry *taskEntry) {
	tasksMu.RLock()
	defer tasksMu.RUnlock()
	if stopping != nil || entry == nil || tasks[entry.name] != entry || !entry.loopStarted.CompareAndSwap(false, true) {
		return
	}
	active.Add(1)
	safe.Go("task-loop:"+entry.name, func() {
		defer active.Done()
		runTask(entry)
	})
}

func runTask(entry *taskEntry) {
	// 根据配置决定是否在启动时立即执行
	if entry.runOnStart {
		triggerTask(entry, "startup")
	}

	entry.ticker = time.NewTicker(entry.interval)
	defer entry.ticker.Stop()

	for {
		select {
		case <-entry.ticker.C:
			triggerTask(entry, "ticker")
		case newInterval := <-entry.updateCh:
			entry.ticker.Reset(newInterval)
		case <-entry.stopCh:
			return
		}
	}
}

func triggerTask(entry *taskEntry, trigger string) {
	if entry == nil {
		return
	}
	tasksMu.Lock()
	if stopping != nil || tasks[entry.name] != entry {
		tasksMu.Unlock()
		return
	}
	if running[entry.name] {
		tasksMu.Unlock()
		log.Warnf("task %s skipped: previous run still in progress (trigger=%s)", entry.name, trigger)
		return
	}
	running[entry.name] = true
	active.Add(1)
	tasksMu.Unlock()
	safe.Go("task-exec:"+entry.name+":"+trigger, func() {
		defer active.Done()
		defer func() {
			tasksMu.Lock()
			delete(running, entry.name)
			tasksMu.Unlock()
		}()
		// 排队期间可能已经停用、替换或进入关停。
		tasksMu.RLock()
		allowed := stopping == nil && tasks[entry.name] == entry
		tasksMu.RUnlock()
		if allowed {
			entry.fn()
		}
	})
}
