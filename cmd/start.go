package cmd

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/bestruirui/octopus/internal/conf"
	"github.com/bestruirui/octopus/internal/db"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/relay"
	"github.com/bestruirui/octopus/internal/server"
	"github.com/bestruirui/octopus/internal/task"
	"github.com/bestruirui/octopus/internal/utils/log"
	"github.com/bestruirui/octopus/internal/utils/safe"
	"github.com/bestruirui/octopus/internal/utils/shutdown"
	"github.com/spf13/cobra"
)

var cfgFile string

// 总预算 9 秒，HTTP、调度和启动任务共享前 5 秒，留出 4 秒保存和关库。
const drainGrace = 5 * time.Second

func drainWork(ctx context.Context, scheduled, startup <-chan struct{}, closeHTTP func() error) error {
	httpDone := make(chan error, 1)
	go func() { httpDone <- closeHTTP() }()
	var err error
	for scheduled != nil || startup != nil || httpDone != nil {
		select {
		case <-scheduled:
			scheduled = nil
		case <-startup:
			startup = nil
		case err = <-httpDone:
			httpDone = nil
		case <-ctx.Done():
			return fmt.Errorf("shutdown drain incomplete (scheduled=%t startup=%t HTTP=%t, HTTP error=%v): %w", scheduled != nil, startup != nil, httpDone != nil, err, ctx.Err())
		}
	}
	return err
}

var startCmd = &cobra.Command{
	Use:   "start",
	Short: "Start " + conf.APP_NAME,
	PreRunE: func(cmd *cobra.Command, args []string) error {
		conf.PrintBanner()
		if err := conf.Load(cfgFile); err != nil {
			return fmt.Errorf("load config: %w", err)
		}
		log.Configure(log.Config{
			Level:           conf.AppConfig.Log.Level,
			Format:          conf.AppConfig.Log.Format,
			Caller:          conf.AppConfig.Log.Caller,
			StacktraceLevel: conf.AppConfig.Log.StacktraceLevel,
		})
		return nil
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		shutdown.Init(log.Logger)
		defer shutdown.Shutdown()
		if err := db.InitDB(conf.AppConfig.Database.Type, conf.AppConfig.Database.Path, conf.IsDebug()); err != nil {
			return fmt.Errorf("database init error: %w", err)
		}
		shutdown.Register(db.Close)

		if err := op.InitCache(); err != nil {
			return fmt.Errorf("cache init error: %w", err)
		}
		shutdown.Register(op.SaveCache)

		if err := op.UserInit(); err != nil {
			return fmt.Errorf("user init error: %w", err)
		}

		// Install all cleanup hooks before an update request can trigger restart.
		ctx, cancel := context.WithCancel(cmd.Context())
		var jobs sync.WaitGroup
		ready := make(chan struct{})
		shutdown.Register(func() error {
			deadline, stop := context.WithTimeout(context.Background(), drainGrace)
			defer stop()
			scheduled := task.Stop()
			cancel()
			done := make(chan struct{})
			go func() { <-ready; jobs.Wait(); close(done) }()
			return drainWork(deadline, scheduled, done, func() error {
				err := server.Close()
				relay.CloseUpstreamWS()
				return err
			})
		})
		if err := server.Start(); err != nil {
			close(ready)
			return fmt.Errorf("server start error: %w", err)
		}

		task.Init()
		safe.Go("task-runner", task.RUN)
		jobs.Add(2)
		safe.Go("stats-site-model-backfill", func() {
			defer jobs.Done()
			op.StatsSiteModelBackfill(ctx)
		})

		// relay-log-ensure-indexes 是一个有限任务，但 CREATE INDEX 期间会持有
		// SQLite 唯一的写连接。容器在建索引时被 stop 必须做到：
		//   1. 立刻取消 warmup sleep / cooldown，让 goroutine 退出 wait。
		//   2. 进行中的 CREATE INDEX 通过 GORM/database/sql 的 ctx 链路传到
		//      modernc.org/sqlite 的 sqlite3_interrupt，SQLite 在下一个安全检查点
		//      放弃当前操作。
		//   3. shutdown.Register 等 goroutine 真正 return，再让 db.Close 关连接。
		//      与其他工作共享 drainGrace，到期记录错误并继续保存。
		safe.Go("relay-log-ensure-indexes", func() {
			defer jobs.Done()
			op.RelayLogEnsureIndexes(ctx)
		})
		close(ready)
		shutdown.Listen()
		return nil
	},
}

func init() {
	startCmd.PersistentFlags().StringVar(&cfgFile, "config", "", "config file (default is ./data/config.json)")
	rootCmd.AddCommand(startCmd)
}
