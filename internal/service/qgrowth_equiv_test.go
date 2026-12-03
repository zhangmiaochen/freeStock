package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"freestock/internal/backtest"
	"freestock/internal/config"
	"freestock/internal/qgrowth"
)

// 引擎优化（批量读 + 只给候选代码价格）**不能改变回测结果**。
//
// 这里做两条硬校验：
//  1. 批量读出来的 qgBar 与逐只 DailyHistory（旧路径）逐字段一致；
//  2. 每个交易日的每条候选/持仓行，都能在 priceBars 里找到当日价格。
//
// 需要 FREESTOCK_QG_SWEEP_DIR 指向含 config.json 的目录；没设置则跳过。
func TestQGrowthBarsEquivalentToPerCode(t *testing.T) {
	dir := os.Getenv("FREESTOCK_QG_SWEEP_DIR")
	if dir == "" {
		t.Skip("需要 FREESTOCK_QG_SWEEP_DIR")
	}
	cfgStore := config.NewStoreAt(filepath.Join(dir, "config.json"))
	stock := NewStockService(cfgStore)
	svc := NewPortfolioServiceAt(stock, filepath.Join(dir, "portfolio-core.db"))
	defer svc.Close()

	provider, _ := stock.snapshot()
	if provider == nil {
		t.Skip("数据源未就绪")
	}
	// 取一小段区间与若干只代码：区间要跨月，才能覆盖分区边界
	start, end := 20250901, 20251130
	codes := []string{"600519", "000001", "300750", "002415", "601318", "000858", "002832", "603259"}
	bulk, err := svc.loadQGrowthBars(codes, start, end)
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, code := range codes {
		quotes, err := provider.DailyHistory(context.Background(), code, start, end)
		if err != nil {
			t.Fatalf("%s 逐只读失败：%v", code, err)
		}
		want := make([]qgBar, 0, len(quotes))
		for _, q := range quotes {
			if q == nil || q.Close <= 0 {
				continue
			}
			date := int(q.Date)
			if date < start || date > end {
				continue
			}
			want = append(want, qgBar{date: date, open: q.Open, close: q.Close, amount: q.Amount})
		}
		got := bulk[code]
		if len(got) != len(want) {
			t.Fatalf("%s 条数不一致：批量 %d，逐只 %d", code, len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s 第 %d 条不一致：\n批量 %+v\n逐只 %+v", code, i, got[i], want[i])
			}
		}
		checked++
	}
	if checked == 0 {
		t.Skip("样本代码都没有数据（数据湖可能未就绪）")
	}
	t.Logf("批量读与逐只读完全一致：%d 只 / %d~%d", checked, start, end)
}

// 引擎只给"进过候选池"的代码生成价格；持仓与成交都来自候选行，
// 所以每个 (日期, 代码) 都必须能在 priceBars 里查到价 —— 否则估值会缺口。
func TestQGrowthPriceCoverage(t *testing.T) {
	dir := os.Getenv("FREESTOCK_QG_SWEEP_DIR")
	if dir == "" {
		t.Skip("需要 FREESTOCK_QG_SWEEP_DIR")
	}
	cfgStore := config.NewStoreAt(filepath.Join(dir, "config.json"))
	stock := NewStockService(cfgStore)
	svc := NewPortfolioServiceAt(stock, filepath.Join(dir, "portfolio-core.db"))
	defer svc.Close()
	store, _ := svc.db()
	item, err := store.Get("pf_1793342681449455900_0001")
	if err != nil {
		t.Fatal(err)
	}
	days, bars, _, _, err := svc.buildQGrowthDays(20250101, 20251231, qgrowth.DefaultConfig(), scopeOfPortfolio(item))
	if err != nil {
		t.Fatal(err)
	}
	priced := make(map[string]map[string]bool, len(bars))
	for _, bar := range bars {
		m := priced[bar.Date]
		if m == nil {
			m = map[string]bool{}
			priced[bar.Date] = m
		}
		m[bar.Code] = true
	}
	missing := 0
	for _, day := range days {
		for _, row := range day.Rows {
			if !priced[day.Date][row.Code] {
				missing++
				if missing <= 5 {
					t.Logf("缺价：%s %s", day.Date, row.Code)
				}
			}
		}
	}
	if missing > 0 {
		t.Fatalf("%d 条候选/持仓行在 priceBars 里没有当日价格（回测估值会缺口）", missing)
	}
	t.Logf("价格覆盖完整：%d 天 / %d 条行 / %d 条价格", len(days), countRows(days), len(bars))
}

func countRows(days []backtest.StrengthDay) int {
	total := 0
	for _, day := range days {
		total += len(day.Rows)
	}
	return total
}
