package service

import (
	"os"
	"path/filepath"
	"testing"

	"freestock/internal/config"
)

// 实盘路径（不是回测）：按"最新交易日"生成质量成长建议，必须能跑通，
// 且候选代码要落在组合的板块范围内（主板+创业板）。
func TestLiveQualityGrowthPlan(t *testing.T) {
	dir := os.Getenv("FREESTOCK_QG_SWEEP_DIR")
	if dir == "" {
		t.Skip("需要 FREESTOCK_QG_SWEEP_DIR")
	}
	cfgStore := config.NewStoreAt(filepath.Join(dir, "config.json"))
	stock := NewStockService(cfgStore)
	svc := NewPortfolioServiceAt(stock, filepath.Join(dir, "portfolio-core.db"))
	defer svc.Close()
	store, err := svc.db()
	if err != nil {
		t.Fatal(err)
	}
	item, err := store.Get("pf_1793342681449455900_0001")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := svc.BuildPlan(item.ID)
	if err != nil {
		t.Fatalf("实盘建议生成失败：%v", err)
	}
	t.Logf("实盘建议：strengthDate=%d rows=%d candidates=%d holdings=%d dataOK=%v fingerprint=%s",
		plan.StrengthDate, len(plan.Plan.Rows), len(plan.Candidates), len(plan.Holdings), plan.DataOK, plan.Fingerprint)
	for _, row := range plan.Plan.Rows {
		if !isQGrowthCode(row.Code) {
			t.Fatalf("%s 不在质量成长代码范围（会被板块过滤掉）", row.Code)
		}
	}
	scope := scopeOfPortfolio(item)
	for _, row := range plan.Candidates {
		if !qGrowthMarketAllowed(row.Code, scope) {
			t.Fatalf("候选 %s 超出组合板块范围 %v", row.Code, scope)
		}
	}
}
