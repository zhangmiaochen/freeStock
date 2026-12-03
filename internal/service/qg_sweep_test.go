package service

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"freestock/internal/config"
)

// 质量成长参数对照（研究用，默认跳过）。
//
//	FREESTOCK_QG_SWEEP=1 \
//	FREESTOCK_QG_SWEEP_DIR=/path/to/dir \
//	FREESTOCK_QG_SWEEP_ONLY=baseline,amount10M+deep30 \
//	FREESTOCK_QG_SWEEP_START=20000101 FREESTOCK_QG_SWEEP_END=20261120 \
//	go test -count=1 -run TestQGSweep -v ./internal/service/
//
// FREESTOCK_QG_SWEEP_DIR 里需要有 config.json 与 portfolio-core.db（或复制 bin 下的两个文件）。
// 参数本身通过 FREESTOCK_QG_* 环境变量覆盖，见 qgrowth.ConfigFromEnv。
func TestQGSweep(t *testing.T) {
	if os.Getenv("FREESTOCK_QG_SWEEP") != "1" {
		t.Skip("未设置 FREESTOCK_QG_SWEEP=1")
	}
	dir := os.Getenv("FREESTOCK_QG_SWEEP_DIR")
	if dir == "" {
		t.Fatal("需要 FREESTOCK_QG_SWEEP_DIR")
	}
	cfgStore := config.NewStoreAt(filepath.Join(dir, "config.json"))
	stock := NewStockService(cfgStore)
	svc := NewPortfolioServiceAt(stock, filepath.Join(dir, "core.db"))
	defer svc.Close()
	store, err := svc.db()
	if err != nil {
		t.Fatal(err)
	}
	item, err := store.Get("pf_1793342681449455900_0001")
	if err != nil {
		t.Fatal(err)
	}
	start, end := 20000101, 20261120
	if v := os.Getenv("FREESTOCK_QG_SWEEP_START"); v != "" {
		fmt.Sscanf(v, "%d", &start)
	}
	if v := os.Getenv("FREESTOCK_QG_SWEEP_END"); v != "" {
		fmt.Sscanf(v, "%d", &end)
	}

	type variant struct {
		name string
		env  map[string]string
	}
	all := []variant{
		{"baseline", nil},
		{"bear0", map[string]string{"FREESTOCK_QG_BEAR_EXPO": "0"}},
		{"bear0.25", map[string]string{"FREESTOCK_QG_BEAR_EXPO": "0.25"}},
		{"bear0.75", map[string]string{"FREESTOCK_QG_BEAR_EXPO": "0.75"}},
		{"bear1.0", map[string]string{"FREESTOCK_QG_BEAR_EXPO": "1"}},
		{"bear0+MA120", map[string]string{"FREESTOCK_QG_BEAR_EXPO": "0", "FREESTOCK_QG_TREND_MA": "120"}},
		{"MA150", map[string]string{"FREESTOCK_QG_TREND_MA": "150"}},
		{"MA250", map[string]string{"FREESTOCK_QG_TREND_MA": "250"}},
		{"N6+w20", map[string]string{"FREESTOCK_QG_N": "6", "FREESTOCK_QG_MAX_WEIGHT": "0.20"}},
		{"N6+w25", map[string]string{"FREESTOCK_QG_N": "6", "FREESTOCK_QG_MAX_WEIGHT": "0.25"}},
		{"N10+w12", map[string]string{"FREESTOCK_QG_N": "10", "FREESTOCK_QG_MAX_WEIGHT": "0.12"}},
		{"w20", map[string]string{"FREESTOCK_QG_MAX_WEIGHT": "0.20"}},
		{"pullback-4..-15", map[string]string{"FREESTOCK_QG_PULLBACK_HI": "-4", "FREESTOCK_QG_PULLBACK_LO": "-15"}},
		{"pullbackDeep-25", map[string]string{"FREESTOCK_QG_PULLBACK_LO": "-25"}},
		{"pullbackDeep-30", map[string]string{"FREESTOCK_QG_PULLBACK_LO": "-30"}},
		{"band0.03", map[string]string{"FREESTOCK_QG_BAND": "0.03"}},
		{"roe10", map[string]string{"FREESTOCK_QG_MIN_ROE": "10"}},
		{"roe12", map[string]string{"FREESTOCK_QG_MIN_ROE": "12"}},
		{"gross10", map[string]string{"FREESTOCK_QG_MIN_GROSS": "10"}},
		{"ocf0.2", map[string]string{"FREESTOCK_QG_MIN_OCF": "0.2"}},
		{"amount5M", map[string]string{"FREESTOCK_QG_MIN_AMOUNT20": "5000000"}},
		{"amount10M", map[string]string{"FREESTOCK_QG_MIN_AMOUNT20": "10000000"}},
		{"amount20M+deep25", map[string]string{"FREESTOCK_QG_MIN_AMOUNT20": "20000000", "FREESTOCK_QG_PULLBACK_LO": "-25"}},
		{"amount10M+deep25", map[string]string{"FREESTOCK_QG_MIN_AMOUNT20": "10000000", "FREESTOCK_QG_PULLBACK_LO": "-25"}},
		{"best+deep30", map[string]string{"FREESTOCK_QG_MIN_AMOUNT20": "10000000", "FREESTOCK_QG_PULLBACK_LO": "-30"}},
		{"best+w20", map[string]string{"FREESTOCK_QG_MIN_AMOUNT20": "10000000", "FREESTOCK_QG_PULLBACK_LO": "-25", "FREESTOCK_QG_MAX_WEIGHT": "0.20"}},
		{"best+N7", map[string]string{"FREESTOCK_QG_MIN_AMOUNT20": "10000000", "FREESTOCK_QG_PULLBACK_LO": "-25", "FREESTOCK_QG_N": "7"}},
		{"best+bear0.75", map[string]string{"FREESTOCK_QG_MIN_AMOUNT20": "10000000", "FREESTOCK_QG_PULLBACK_LO": "-25", "FREESTOCK_QG_BEAR_EXPO": "0.75"}},
		{"best+roe10", map[string]string{"FREESTOCK_QG_MIN_AMOUNT20": "10000000", "FREESTOCK_QG_PULLBACK_LO": "-25", "FREESTOCK_QG_MIN_ROE": "10"}},
		{"amount10M+N10", map[string]string{"FREESTOCK_QG_MIN_AMOUNT20": "10000000", "FREESTOCK_QG_N": "10", "FREESTOCK_QG_MAX_WEIGHT": "0.12"}},
	}
	if only := os.Getenv("FREESTOCK_QG_SWEEP_ONLY"); only != "" {
		want := map[string]bool{}
		for _, name := range strings.Split(only, ",") {
			want[strings.TrimSpace(name)] = true
		}
		filtered := make([]variant, 0, len(all))
		for _, v := range all {
			if want[v.name] {
				filtered = append(filtered, v)
			}
		}
		all = filtered
	}
	keys := []string{
		"FREESTOCK_QG_N", "FREESTOCK_QG_TREND_MA", "FREESTOCK_QG_PULLBACK_HI",
		"FREESTOCK_QG_PULLBACK_LO", "FREESTOCK_QG_MIN_ROE", "FREESTOCK_QG_MIN_GROSS",
		"FREESTOCK_QG_MAX_DEBT", "FREESTOCK_QG_MIN_OCF", "FREESTOCK_QG_MIN_AMOUNT20",
		"FREESTOCK_QG_MAX_WEIGHT", "FREESTOCK_QG_BEAR_EXPO", "FREESTOCK_QG_BAND",
	}
	for _, v := range all {
		for _, k := range keys {
			_ = os.Unsetenv(k)
		}
		for k, val := range v.env {
			_ = os.Setenv(k, val)
		}
		res, err := svc.createQualityGrowthBacktest(BacktestRequest{
			PortfolioID: item.ID, StartDate: start, EndDate: end, InitialCapital: 100000,
		}, item)
		if err != nil {
			t.Logf("%-18s ERR %v", v.name, err)
			continue
		}
		m := res.Metrics
		t.Logf("%-18s 年化=%6.2f%% 回撤=%6.2f%% 夏普=%5.2f 卡玛=%5.2f 成交=%6d 总收益=%9.2f%%",
			v.name, m.AnnualReturn, m.MaxDrawdown, m.SharpeRatio, m.CalmarRatio, m.TotalTrades, m.TotalReturn)
	}
}
