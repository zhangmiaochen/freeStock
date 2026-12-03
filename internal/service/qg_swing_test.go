package service

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"

	"freestock/internal/backtest"
	"freestock/internal/config"
	"freestock/internal/qgrowth"
	"freestock/internal/score"
)

// 波段做法实验（只跑测试，不动产品默认行为）。
//
// 借鉴的规则：
//   - 只做市场上涨阶段（指数在 MA200 上方才换股）；
//   - 每股基础 1 层（10%），最多 3 层；
//   - 买前先设目标价（这里用"浮盈 X%"近似），达到就卖出，没达到就继续拿；
//   - 回调加仓：浮亏达到阈值加一层；或价格触及布林下轨后收回时加一层；
//   - 卖出后要重新符合选股条件才会再买（不追高、不接刀）。
type swingVariant struct {
	name         string
	n            int     // 最多持仓只数
	baseLayers   int     // 基础层数（1 层 = 1% 总资产）
	maxLayers    int     // 单票上限
	takeProfit   float64 // 浮动盈利达到该百分比就卖出（0 = 关闭）
	addMode      string  // none / dip / boll
	dipPct       float64 // 浮亏到该百分比加一层
	bullOnly     bool    // 指数不在 MA200 上方时，不做任何换股（只保留持股）
	targetIsBand bool    // 目标价改为"触及布林上轨"（研究用，不是默认）
	// holdRule：只要趋势没坏就一直持有（none / ma200 / ma60）。
	// 这是"看两三年赛道、敢拿长"的机械化近似：不因为掉出前 8 名就卖。
	holdRule string
	// baseline 用产品口径（月度评分加权、无额外规则）
	baseline bool
}

func TestQGSwing(t *testing.T) {
	if os.Getenv("FREESTOCK_QG_SWING") != "1" {
		t.Skip("未设置 FREESTOCK_QG_SWING=1")
	}
	dir := os.Getenv("FREESTOCK_QG_DIR")
	if dir == "" {
		t.Fatal("需要 FREESTOCK_QG_DIR")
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
	cfg := qgrowth.DefaultConfig()

	windows := [][3]any{
		{"全区间 2000-2026", 20000101, 20261120},
		{"2000-2015", 20000101, 20151231},
		{"2016-2026", 20160101, 20261120},
	}
	variants := []swingVariant{
		{name: "基线(月度评分)", n: 8, maxLayers: 15, baseline: true},
		{name: "赛道持有:跌破MA200才卖", n: 8, maxLayers: 15, holdRule: "ma200"},
		{name: "赛道持有:跌破MA60才卖", n: 8, maxLayers: 15, holdRule: "ma60"},
		{name: "赛道持有MA200+目标15%", n: 8, maxLayers: 15, holdRule: "ma200", takeProfit: 15},
	}

	for _, win := range windows {
		label := win[0].(string)
		start, end := win[1].(int), win[2].(int)
		t.Logf("===== %s (%d~%d) =====", label, start, end)
		days, bars, bench, _, err := svc.buildQGrowthDaysAtCadence(start, end, cfg, scopeOfPortfolio(item), "daily")
		if err != nil {
			t.Fatalf("%s 取数失败：%v", label, err)
		}
		benchMA := benchmarkMA200(bench)
		boll := bollingerIndex(bars)
		ma200 := movingAverageIndex(bars, 200)
		ma60 := movingAverageIndex(bars, 60)
		calendar := make([]int, 0, len(days))
		for _, day := range days {
			if d, e := strconv.Atoi(day.Date); e == nil {
				calendar = append(calendar, d)
			}
		}
		sort.Ints(calendar)
		monthEnd := map[int]bool{}
		for i, d := range calendar {
			if i == len(calendar)-1 || d/100 != calendar[i+1]/100 {
				monthEnd[d] = true
			}
		}

		for _, v := range variants {
			btCfg := backtest.Config{
				PortfolioID: item.ID, PortfolioName: item.Name,
				StrategyID: item.StrategyID, StrategyLabel: item.StrategyLabel,
				BenchmarkCode:       score.LowBuyIndexBenchmarkCode,
				StartDate:           strconv.Itoa(start),
				EndDate:             strconv.Itoa(end),
				TargetPositionCount: v.n,
				MaxStockCount:       v.n,
				TotalLayers:         100,
				MaxLayersPerStock:   v.maxLayers,
				InitialCapital:      100000,
				CommissionRate:      0.0003,
				TaxRate:             0.001,
				SlippagePct:         0.1,
				LotSize:             100,
				MarketScope:         scopeOfPortfolio(item),
			}
			engine := backtest.New(btCfg, days, bars, bench)
			var builder backtest.PlanBuilder
			if v.baseline {
				builder = cadencePlanBuilder(cfg, bench, benchMA, monthEnd, cadenceVariant{name: "baseline"})
			} else if v.holdRule != "" {
				ma := ma200
				if v.holdRule == "ma60" {
					ma = ma60
				}
				builder = convictionBuilder(monthEnd, cfg, ma, boll, v)
			} else {
				builder = swingBuilder(monthEnd, cfg, bench, benchMA, boll, v)
			}
			result, err := engine.Run(builder)
			if err != nil {
				t.Logf("%-30s ERR %v", v.name, err)
				continue
			}
			if len(result.Snapshots) == 0 {
				t.Logf("%-30s 无净值快照", v.name)
				continue
			}
			m := backtest.CalculateMetrics(result.Snapshots, result.Trades, 100000)
			t.Logf("%-30s 年化=%6.2f%% 回撤=%6.2f%% 夏普=%5.2f 卡玛=%5.2f 成交=%5d 平均仓位=%5.2f%%",
				v.name, m.AnnualReturn, m.MaxDrawdown, m.SharpeRatio, m.CalmarRatio,
				m.TotalTrades, m.AvgPositionRatio)
		}
	}
}

type bollPoint struct {
	mid   float64
	lower float64
	upper float64
}

// bollingerIndex 按代码/日期算 BOLL(20,2)。
func bollingerIndex(bars []backtest.PriceBar) map[string]map[string]bollPoint {
	byCode := make(map[string][]backtest.PriceBar, 1024)
	for _, bar := range bars {
		byCode[bar.Code] = append(byCode[bar.Code], bar)
	}
	out := make(map[string]map[string]bollPoint, len(byCode))
	for code, list := range byCode {
		sort.Slice(list, func(i, j int) bool { return list[i].Date < list[j].Date })
		points := make(map[string]bollPoint, len(list))
		for i := 19; i < len(list); i++ {
			sum, sumSq := 0.0, 0.0
			for j := i - 19; j <= i; j++ {
				sum += list[j].Close
				sumSq += list[j].Close * list[j].Close
			}
			mean := sum / 20
			variance := sumSq/20 - mean*mean
			if variance < 0 {
				variance = 0
			}
			dev := math.Sqrt(variance)
			points[list[i].Date] = bollPoint{mid: mean, lower: mean - 2*dev, upper: mean + 2*dev}
		}
		out[code] = points
	}
	return out
}

// swingBuilder 实现"波段"规则：月度选股 + 目标价止盈 + 回调/布林加仓。
func swingBuilder(
	monthEnd map[int]bool, cfg qgrowth.Config, bench, benchMA map[string]float64,
	boll map[string]map[string]bollPoint, v swingVariant,
) backtest.PlanBuilder {
	var current map[string]int
	addedOnce := map[string]bool{}

	bull := func(date string) bool {
		close, ok := bench[date]
		return ok && benchMA[date] > 0 && close >= benchMA[date]
	}

	return func(held []score.Row, day backtest.StrengthDay) score.RotationPlan {
		date := day.Date
		d, _ := strconv.Atoi(date)
		isRebalance := monthEnd[d]

		if bull(date) || !v.bullOnly {
			if isRebalance || current == nil {
				current = swingTargets(day.Rows, v)
			}
		}
		if current == nil {
			current = map[string]int{}
		}

		plan := score.RotationPlan{EntryAllowed: true}
		if isRebalance && (bull(date) || !v.bullOnly) {
			plan = qGrowthPlanRows(held, day.Rows, current)
		}

		var extra []score.RotationRow
		for _, row := range held {
			if row.PositionLayers <= 0 {
				continue
			}
			target := current[row.Code]
			// 目标价止盈：达到预设浮盈（或布林上轨）就卖出（不管是否调仓日）
			if v.targetIsBand {
				if p, ok := boll[row.Code][date]; ok && p.upper > 0 && row.CurrentPrice >= p.upper {
					extra = append(extra, swingSell(row, fmt.Sprintf("触及布林上轨 %.2f（现价 %.2f）", p.upper, row.CurrentPrice)))
					delete(current, row.Code)
					continue
				}
			}
			if v.takeProfit > 0 && row.ProfitLossPct >= v.takeProfit {
				extra = append(extra, swingSell(row, fmt.Sprintf("达到目标 +%.0f%%（实际 %.1f%%）", v.takeProfit, row.ProfitLossPct)))
				delete(current, row.Code)
				continue
			}
			// 加仓（最多 maxLayers）
			if v.addMode == "" || target >= v.maxLayers {
				continue
			}
			add := false
			reason := ""
			switch v.addMode {
			case "dip":
				if row.ProfitLossPct < 0 && row.ProfitLossPct <= -v.dipPct {
					add, reason = true, fmt.Sprintf("回调 %.1f%% 加一层", row.ProfitLossPct)
				}
			case "boll":
				if p, ok := boll[row.Code][date]; ok && p.lower > 0 && row.CurrentPrice > 0 {
					if row.CurrentPrice <= p.lower*1.01 {
						add, reason = true, "触及布林下轨加一层"
					}
				}
				if add && addedOnce[row.Code] {
					add = false
				}
			}
			if !add {
				continue
			}
			step := v.baseLayers
			if step < 1 {
				step = 10
			}
			newTarget := target + step
			if newTarget > v.maxLayers {
				newTarget = v.maxLayers
			}
			if newTarget <= target {
				continue
			}
			addedOnce[row.Code] = true
			extra = append(extra, score.RotationRow{
				Code: row.Code, Name: row.Name, Action: score.ActionAddLayer,
				ActionLabel:   score.ActionLabel(score.ActionAddLayer),
				CurrentLayers: row.PositionLayers, TargetLayers: newTarget,
				LayersDelta: newTarget - row.PositionLayers, SourceType: "holding",
				Reason: reason, IsExecutable: true, Score: row.TotalScore,
			})
			current[row.Code] = newTarget
		}
		if len(extra) > 0 {
			// 同代码只保留最后一次动作
			seen := map[string]int{}
			for i, row := range plan.Rows {
				seen[row.Code] = i
			}
			for _, row := range extra {
				if i, ok := seen[row.Code]; ok {
					plan.Rows[i] = row
					continue
				}
				plan.Rows = append(plan.Rows, row)
				seen[row.Code] = len(plan.Rows) - 1
			}
		}
		return plan
	}
}

func swingTargets(rows []score.Row, v swingVariant) map[string]int {
	out := make(map[string]int, v.n)
	base := v.baseLayers
	if base < 1 {
		base = 10
	}
	for i, row := range rows {
		if i >= v.n {
			break
		}
		out[row.Code] = base
	}
	return out
}

func swingSell(row score.Row, reason string) score.RotationRow {
	return score.RotationRow{
		Code: row.Code, Name: row.Name, Action: score.ActionClear,
		ActionLabel:   score.ActionLabel(score.ActionClear),
		CurrentLayers: row.PositionLayers, TargetLayers: 0,
		LayersDelta: -row.PositionLayers, SourceType: "holding",
		Reason: reason, IsExecutable: true, Score: row.TotalScore,
	}
}

// movingAverageIndex 计算每只股票每个日期的 N 日均线（只用当日及以前的数据）。
func movingAverageIndex(bars []backtest.PriceBar, window int) map[string]map[string]float64 {
	byCode := make(map[string][]backtest.PriceBar, 1024)
	for _, bar := range bars {
		byCode[bar.Code] = append(byCode[bar.Code], bar)
	}
	out := make(map[string]map[string]float64, len(byCode))
	for code, list := range byCode {
		sort.Slice(list, func(i, j int) bool { return list[i].Date < list[j].Date })
		if len(list) < window {
			continue
		}
		sum := 0.0
		points := make(map[string]float64, len(list))
		for i, bar := range list {
			sum += bar.Close
			if i >= window {
				sum -= list[i-window].Close
			}
			if i >= window-1 {
				points[bar.Date] = sum / float64(window)
			}
		}
		out[code] = points
	}
	return out
}

// convictionBuilder 实现"看赛道拿长线"的机械化版本：
//   - 持仓只要还在均线上方就不卖（不因为掉出前 8 名而卖出）；
//   - 跌破均线才卖，空出的名额从当天候选里补；
//   - 可选：浮盈达到目标就卖（"上涨时卖得坚决"）。
func convictionBuilder(
	monthEnd map[int]bool, cfg qgrowth.Config, ma map[string]map[string]float64,
	boll map[string]map[string]bollPoint, v swingVariant,
) backtest.PlanBuilder {
	// layers 记录每只持仓的目标层数（买多少由评分权重决定，这里简化为等权基础层）
	layers := map[string]int{}
	base := v.baseLayers
	if base < 1 {
		base = int(cfg.MaxWeight * 100)
	}
	if base < 1 {
		base = 10
	}
	refresh := func(held []score.Row, day backtest.StrengthDay) score.RotationPlan {
		plan := score.RotationPlan{EntryAllowed: true}
		heldSet := map[string]bool{}
		for _, row := range held {
			heldSet[row.Code] = true
			// 趋势破坏 → 卖出
			if points, ok := ma[row.Code]; ok {
				if avg, ok := points[day.Date]; ok && row.CurrentPrice > 0 && row.CurrentPrice < avg {
					plan.Rows = append(plan.Rows, swingSell(row, fmt.Sprintf("跌破均线 %.2f（现价 %.2f）", avg, row.CurrentPrice)))
					delete(layers, row.Code)
					continue
				}
			}
			// 赛道没坏：保持当前层数（不因为排名下降而卖）
			plan.Rows = append(plan.Rows, score.RotationRow{
				Code: row.Code, Name: row.Name, Action: score.ActionKeep,
				ActionLabel:   score.ActionLabel(score.ActionKeep),
				CurrentLayers: row.PositionLayers, TargetLayers: row.PositionLayers,
				SourceType: "holding", Reason: "赛道未破坏，继续持有",
				IsExecutable: false, Score: row.TotalScore,
			})
		}
		// 用当天候选补空缺（不超过 v.n 只）
		slots := v.n - len(heldSet)
		if slots > 0 {
			for _, row := range day.Rows {
				if slots <= 0 {
					break
				}
				if heldSet[row.Code] {
					continue
				}
				target := base
				if target > v.maxLayers {
					target = v.maxLayers
				}
				plan.Rows = append(plan.Rows, score.RotationRow{
					Code: row.Code, Name: row.Name, Action: score.ActionAdd,
					ActionLabel:   score.ActionLabel(score.ActionAdd),
					CurrentLayers: 0, TargetLayers: target, LayersDelta: target,
					SourceType: "candidate", Reason: "补入赛道候选",
					IsExecutable: true, Score: row.TotalScore,
				})
				heldSet[row.Code] = true
				layers[row.Code] = target
				slots--
			}
		}
		return plan
	}

	return func(held []score.Row, day backtest.StrengthDay) score.RotationPlan {
		d, _ := strconv.Atoi(day.Date)
		var plan score.RotationPlan
		if monthEnd[d] {
			plan = refresh(held, day)
		}
		// 止盈：任何一天都可以（"上涨时卖得坚决"）
		if v.takeProfit > 0 {
			var profits []score.RotationRow
			for _, row := range held {
				if row.PositionLayers > 0 && row.ProfitLossPct >= v.takeProfit {
					profits = append(profits, swingSell(row, fmt.Sprintf("达到目标 +%.0f%%（实际 %.1f%%）", v.takeProfit, row.ProfitLossPct)))
					delete(layers, row.Code)
				}
			}
			if len(profits) > 0 {
				plan.Rows = append(plan.Rows, profits...)
			}
		}
		return plan
	}
}
