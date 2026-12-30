package task

import (
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bestruirui/octopus/internal/db"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
)

func isolateScheduler(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		select {
		case <-Stop():
		case <-time.After(2 * time.Second):
			t.Fatal("scheduler did not drain")
		}
		tasksMu.Lock()
		stopping = nil
		runStarted.Store(false)
		tasksMu.Unlock()
	})
}

func TestStopWaitsForRemovedTaskAndRejectsRestarts(t *testing.T) {
	isolateScheduler(t)
	started, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	var calls atomic.Int32
	Register("removed", time.Hour, true, func() { calls.Add(1); close(started); <-release })
	old := tasks["removed"]
	RUN()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("startup missing")
	}
	Update("removed", 0)
	Register("new", time.Hour, false, func() { calls.Add(1) })
	entry := tasks["new"]
	done := Stop()
	if Stop() != done {
		t.Fatal("duplicate stop")
	}
	select {
	case <-done:
		t.Fatal("removed task still running")
	default:
	}
	finish()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stop did not complete")
	}
	triggerTask(old, "ticker")
	triggerTask(entry, "startup")
	Register("late", time.Millisecond, true, func() { calls.Add(1) })
	Update("new", time.Millisecond)
	RUN()
	if len(tasks) != 0 || calls.Load() != 1 || len(entry.updateCh) != 0 {
		t.Fatal("scheduler restarted")
	}
}

func TestStopBeforeRunner(t *testing.T) {
	isolateScheduler(t)
	Register("pending", time.Hour, true, func() { t.Error("unexpected initial run") })
	entry := tasks["pending"]
	<-Stop()
	RUN()
	startTaskLoop(entry)
	if entry.loopStarted.Load() || runStarted.Load() {
		t.Fatal("started after stop")
	}
}

func TestRefreshConfiguredIntervals(t *testing.T) {
	if db.GetDB() != nil {
		_ = db.Close()
	}
	if err := db.InitDB("sqlite", filepath.Join(t.TempDir(), "interval.db"), false); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := op.InitCache(); err != nil {
		t.Fatal(err)
	}
	old := tasks
	tasks = make(map[string]*taskEntry)
	defer func() { tasks = old }()
	set := func(key model.SettingKey, value string) {
		t.Helper()
		if err := op.SettingSetString(key, value); err != nil {
			t.Fatal(err)
		}
	}
	keys := []model.SettingKey{model.SettingKeySyncLLMInterval, model.SettingKeySiteSyncInterval, model.SettingKeySiteCheckinInterval}
	for _, key := range keys {
		set(key, "0")
	}
	set(model.SettingKeyStatsSaveInterval, "1.5")
	Init()
	if tasks[TaskVideoCleanup] == nil || tasks[TaskWSAffinityCleanup] == nil || tasks[string(model.SettingKeyOutlierRetireInterval)] == nil {
		t.Fatal("bad legacy setting blocked unrelated tasks")
	}
	stats := tasks[TaskStatsSave]
	if stats == nil || stats.interval != 10*time.Minute {
		t.Fatal("missing default stats interval")
	}
	set(model.SettingKeyStatsSaveInterval, "2")
	RefreshInterval(model.SettingKeyStatsSaveInterval)
	if len(stats.updateCh) != 1 || <-stats.updateCh != 2*time.Minute {
		t.Fatal("stats interval not updated online")
	}
	RefreshInterval(model.SettingKeyStatsSaveInterval)
	if len(stats.updateCh) != 0 {
		t.Fatal("unchanged import reset pending stats timer")
	}
	for _, key := range keys {
		for range 2 {
			if tasks[string(key)] != nil {
				t.Fatalf("%s should be disabled", key)
			}
			set(key, "1")
			RefreshInterval(key)
			entry := tasks[string(key)]
			if entry == nil || entry.interval != time.Hour || entry.runOnStart {
				t.Fatalf("%s not restored correctly", key)
			}
			RefreshInterval(key)
			if tasks[string(key)] != entry {
				t.Fatalf("%s duplicated", key)
			}
			set(key, "0")
			RefreshInterval(key)
		}
	}
}

func TestStatsSaveIntervalRange(t *testing.T) {
	for _, value := range []string{"0", "-1", "1.5", "", strconv.Itoa(model.MaxStatsSaveMinutes + 1)} {
		s := model.Setting{Key: model.SettingKeyStatsSaveInterval, Value: value}
		if s.Validate() == nil {
			t.Fatalf("accepted %q", value)
		}
	}
	for _, value := range []string{"1", strconv.Itoa(model.MaxStatsSaveMinutes)} {
		s := model.Setting{Key: model.SettingKeyStatsSaveInterval, Value: value}
		if err := s.Validate(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReenableDoesNotOverlapPreviousRun(t *testing.T) {
	isolateScheduler(t)
	const name = "test_reenable"
	started := make(chan struct{}, 3)
	release := make(chan struct{})
	fn := func() {
		started <- struct{}{}
		<-release
	}
	defer close(release)
	Register(name, time.Hour, false, fn)
	old := tasks[name]
	triggerTask(old, "first")
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("initial trigger did not run")
	}
	Update(name, 0)
	Register(name, time.Hour, false, fn)
	defer Update(name, 0)
	triggerTask(old, "stale")
	triggerTask(tasks[name], "reenabled")
	select {
	case <-started:
		t.Fatal("overlapping execution after re-registration")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestUpdateKeepsLatestPendingInterval(t *testing.T) {
	const name = "test_latest_interval"
	entry := &taskEntry{
		name:     name,
		interval: time.Hour,
		fn:       func() {},
		stopCh:   make(chan struct{}),
		updateCh: make(chan time.Duration, 1),
	}
	tasksMu.Lock()
	tasks[name] = entry
	tasksMu.Unlock()
	t.Cleanup(func() {
		tasksMu.Lock()
		delete(tasks, name)
		tasksMu.Unlock()
	})

	Update(name, 2*time.Hour)
	Update(name, 3*time.Hour)
	if got := <-entry.updateCh; got != 3*time.Hour {
		t.Fatalf("expected latest interval, got %v", got)
	}
}

func TestRegisterStartsTaskAfterRunnerStarted(t *testing.T) {
	isolateScheduler(t)
	const name = "test_dynamic_register"
	fired := make(chan struct{}, 1)
	runStarted.Store(true)
	Register(name, 5*time.Millisecond, false, func() {
		select {
		case fired <- struct{}{}:
		default:
		}
	})
	t.Cleanup(func() {
		Update(name, 0)
		runStarted.Store(false)
	})

	select {
	case <-fired:
	case <-time.After(time.Second):
		t.Fatal("dynamically registered task did not start")
	}
}
