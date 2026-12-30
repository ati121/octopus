package op

import (
	"sync"
	"testing"
	"time"

	"github.com/bestruirui/octopus/internal/db"
	"github.com/bestruirui/octopus/internal/model"
	"gorm.io/gorm"
)

func TestImportStatsDuringRefresh(t *testing.T) {
	ctx := setupBackupTestDB(t)
	if err := InitCache(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	today := now.Format("20060102")
	yesterday := now.AddDate(0, 0, -1).Format("20060102")
	base := model.StatsMetrics{RequestSuccess: 7, InputToken: 70}
	dump := &model.DBDump{
		Version: 1, IncludeStats: true,
		StatsTotal:  []model.StatsTotal{{ID: 1, StatsMetrics: base}},
		StatsDaily:  []model.StatsDaily{{Date: today, StatsMetrics: base}, {Date: yesterday, StatsMetrics: base}},
		StatsHourly: []model.StatsHourly{{Hour: now.Hour(), Date: today, StatsMetrics: base}},
	}
	old := model.StatsDaily{Date: yesterday, StatsMetrics: model.StatsMetrics{RequestSuccess: 99}}
	other := model.StatsDaily{Date: now.AddDate(0, 0, -2).Format("20060102"), StatsMetrics: model.StatsMetrics{RequestSuccess: 12}}
	generation := statsDailyGeneration
	enqueuePendingDailyOverride(old)
	enqueuePendingDailyOverride(other)
	// 导入提交后读取日统计，恰在缓存替换前启动一次真实统计写入。
	var once sync.Once
	started, done := make(chan struct{}), make(chan struct{})
	callback := db.GetDB().Callback().Query()
	if err := callback.After("gorm:query").Register("test:request_during_restore", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*model.StatsDaily); !ok {
			return
		}
		once.Do(func() {
			go func() {
				defer close(done)
				close(started)
				delta := model.StatsMetrics{RequestSuccess: 1, InputToken: 3}
				_ = StatsTotalUpdate(delta)
				_ = StatsHourlyUpdate(delta)
				_ = StatsDailyUpdate(ctx, delta)
				_ = StatsAPIKeyUpdate(17, delta)
				_ = StatsChannelUpdate(18, delta)
				_ = StatsModelNameUpdate("test-model", 18, delta)
			}()
			<-started
			select {
			case <-done:
			case <-time.After(50 * time.Millisecond):
			}
		})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := DBImportAndRefresh(ctx, dump); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not finish after restore")
	}
	if err := statsSaveDBWithDailyOverride(ctx, old, generation); err != nil {
		t.Fatal(err)
	}
	if err := StatsSaveDB(ctx); err != nil {
		t.Fatal(err)
	}
	check := func(label string) {
		t.Helper()
		var total model.StatsTotal
		if err := db.GetDB().First(&total).Error; err != nil {
			t.Fatal(err)
		}
		if total.RequestSuccess != 8 || total.InputToken != 73 {
			t.Errorf("%s: total=%+v", label, total)
		}
		for date, want := range map[string]int64{other.Date: 12, yesterday: 7, today: 8} {
			var day model.StatsDaily
			if err := db.GetDB().Where("date = ?", date).First(&day).Error; err != nil || day.RequestSuccess != want {
				t.Errorf("%s: day=%+v want=%d err=%v", label, day, want, err)
			}
		}
	}
	check("first save")
	out, err := DBExportAll(ctx, false, true)
	if err != nil {
		t.Fatal(err)
	}
	check("export")
	if len(out.StatsHourly) != 1 || out.StatsHourly[0].RequestSuccess != 8 || len(out.StatsChannel) != 1 || out.StatsChannel[0].RequestSuccess != 1 || len(out.StatsAPIKey) != 1 || out.StatsAPIKey[0].RequestSuccess != 1 || len(out.StatsModel) != 1 || out.StatsModel[0].RequestSuccess != 1 {
		t.Errorf("export hourly=%+v channels=%+v keys=%+v models=%+v", out.StatsHourly, out.StatsChannel, out.StatsAPIKey, out.StatsModel)
	}
}
