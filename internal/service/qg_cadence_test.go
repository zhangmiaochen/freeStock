package service

import (
	"fmt"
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

// 调仓频率 / 卖出时机实验（只在测试里跑，不改产品默认行为）。
//
//	FREESTOCK_QG_CADENCE=1 FREESTOCK_QG_DIR=<含 config.json 与 portfolio-core.db 的目录> \
//	go test -count=1 -run TestQGCadence -v ./internal/service/
//
// 口径：
//   - 目标名单按 refresh 频率重算（monthly / weekly / biweekly / daily）；
//   - 止损在**每个交易日**评估（用当日收盘价与持仓状态，不含未来数据）；
//   - 止损卖出后，该代码在下次重算前不会被重新买入（避免当日来回打脸）。
type cadenceVariant struct {
	name    string
	refresh string  // monthly / weekly / biweekly / daily
	stopLos float64 // 亏损止损（%），0 = 关闭
	trail   float64 // 从最高价的回撤止损（%），0 = 关闭
	// stopOnRefreshOnly：只在调仓日检查止损，避免日内的来回打脸
	stopOnRefreshOnly bool
	// bandPct：目标层数变化小于该值（占总层数%）时不下单，控制换手
	bandPct float64
	// fillToFull：候选不足导致目标层数总和 < 满仓时，把剩余额度按比例补给已选中的票
	fillToFull bool
	// eventRefill：止损卖出后**立即**用当天候选重算并补位（不等月末）
	eventRefill bool
	// refillGate 决定补位是否出手：always / bullOnly / bullScore
	refillGate string
	// takeProfit：浮盈达到该百分比就止盈卖出（0 = 关闭）
	takeProfit float64
}

func (v cadenceVariant) String() string {
	parts := []string{v.refresh}
	if v.stopLos > 0 {
		parts = append(parts, fmt.Sprintf("SL%.0f", v.stopLos))
	}
	if v.trail > 0 {
		parts = append(parts, fmt.Sprintf("Trail%.0f", v.trail))
	}
	return v.name
}

func refreshDates(calendar []int, mode string) map[int]bool {
	isMonthEnd := make(map[int]bool, len(calendar)/20+12)
	for i, d := range calendar {
		if i == len(calendar)-1 || d/100 != calendar[i+1]/100 {
			isMonthEnd[d] = true
		}
	}
	switch mode {
	case "weekly":
		return weekEndDates(calendar, 1)
	case "biweekly":
		return weekEndDates(calendar, 2)
	case "daily":
		out := make(map[int]bool, len(calendar))
		for _, d := range calendar {
			out[d] = true
		}
		return out
	default:
		return isMonthEnd
	}
}

func TestQGCadence(t *testing.T) {
	if os.Getenv("FREESTOCK_QG_CADENCE") != "1" {
		t.Skip("未设置 FREESTOCK_QG_CADENCE=1")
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
	variants := []cadenceVariant{
		{name: "monthly(基线)", refresh: "monthly"},
		{name: "调仓日止盈15%", refresh: "monthly", takeProfit: 15, stopOnRefreshOnly: true},
		{name: "调仓日止盈20%", refresh: "monthly", takeProfit: 20, stopOnRefreshOnly: true},
		{name: "每日止盈20%", refresh: "monthly", takeProfit: 20},
	}

	for _, win := range windows {
		label := win[0].(string)
		start, end := win[1].(int), win[2].(int)
		t.Logf("===== %s (%d~%d) =====", label, start, end)

		// 每天都评估：止损需要每日检查；目标名单由 builder 按 refresh 频率更新。
		days, bars, bench, _, err := svc.buildQGrowthDaysAtCadence(start, end, cfg, scopeOfPortfolio(item), "daily")
		if err != nil {
			t.Fatalf("%s 取数失败：%v", label, err)
		}
		if len(days) == 0 || len(bars) == 0 {
			t.Fatalf("%s 没有数据", label)
		}
		calendar := make([]int, 0, len(days))
		for _, day := range days {
			if d, e := strconv.Atoi(day.Date); e == nil {
				calendar = append(calendar, d)
			}
		}
		sort.Ints(calendar)
		benchMA := benchmarkMA200(bench)

		for _, v := range variants {
			refresh := refreshDates(calendar, v.refresh)
			builder := cadencePlanBuilder(cfg, bench, benchMA, refresh, v)
			btCfg := backtest.Config{
				PortfolioID: item.ID, PortfolioName: item.Name,
				StrategyID: item.StrategyID, StrategyLabel: item.StrategyLabel,
				BenchmarkCode:       score.LowBuyIndexBenchmarkCode,
				StartDate:           strconv.Itoa(start),
				EndDate:             strconv.Itoa(end),
				TargetPositionCount: cfg.N,
				MaxStockCount:       cfg.N,
				TotalLayers:         100,
				MaxLayersPerStock:   int(cfg.MaxWeight * 100),
				InitialCapital:      100000,
				CommissionRate:      0.0003,
				TaxRate:             0.001,
				SlippagePct:         0.1,
				LotSize:             100,
				MarketScope:         scopeOfPortfolio(item),
			}
			engine := backtest.New(btCfg, days, bars, bench)
			result, err := engine.Run(builder)
			if err != nil {
				t.Logf("%-22s ERR %v", v.String(), err)
				continue
			}
			if len(result.Snapshots) == 0 {
				t.Logf("%-22s 无净值快照", v.String())
				continue
			}
			m := backtest.CalculateMetrics(result.Snapshots, result.Trades, 100000)
			t.Logf("%-22s 年化=%6.2f%% 回撤=%6.2f%% 夏普=%5.2f 卡玛=%5.2f 成交=%5d 平均仓位=%5.2f%%",
				v.String(), m.AnnualReturn, m.MaxDrawdown, m.SharpeRatio, m.CalmarRatio,
				m.TotalTrades, m.AvgPositionRatio)
		}
	}
}

// cadencePlanBuilder 生成实验用计划：目标名单按 refresh 日期更新，
// 止损每个评估日都检查。全部判断只用当日及之前的数据。
func cadencePlanBuilder(
	cfg qgrowth.Config, bench map[string]float64, benchMA map[string]float64,
	refresh map[int]bool, v cadenceVariant,
) backtest.PlanBuilder {
	targets := make(map[string]map[string]int)
	var current map[string]int
	lastExpo := 1.0
	blocked := map[string]bool{}

	return func(held []score.Row, day backtest.StrengthDay) score.RotationPlan {
		if refresh[dateInt(day.Date)] {
			expo := 1.0
			if close, ok := bench[day.Date]; ok && benchMA[day.Date] > 0 && close < benchMA[day.Date] {
				expo = cfg.BearExposure
			}
			targets[day.Date] = qGrowthTargets(day.Rows, cfg, expo)
			if v.fillToFull {
				targets[day.Date] = fillTargets(targets[day.Date], expo)
			}
			current = targets[day.Date]
			blocked = map[string]bool{}
			lastExpo = expo
		}
		if current == nil {
			current = map[string]int{}
		}
		// 非重算日：**不生成任何调仓动作**（只检查止损），否则周内
		// 候选池变化会让"月度调仓"偷偷变成日度调仓。
		plan := score.RotationPlan{}
		if refresh[dateInt(day.Date)] {
			plan = qGrowthPlanRows(held, day.Rows, current)
		}

		// 止盈：浮盈达到阈值就卖出（与止损对称，同样只在有持仓时判断）。
		if v.takeProfit > 0 {
			var tp []score.RotationRow
			for _, row := range held {
				if row.PositionLayers > 0 && row.ProfitLossPct >= v.takeProfit {
					tp = append(tp, stopRow(row, fmt.Sprintf("止盈：浮盈 %.1f%%", row.ProfitLossPct)))
					delete(current, row.Code)
				}
			}
			if len(tp) > 0 {
				plan.Rows = append(plan.Rows, tp...)
			}
		}

		// 止损：默认每个评估日都检查；stopOnRefreshOnly 时只在调仓日检查。
		if v.stopLos <= 0 && v.trail <= 0 {
			if v.bandPct > 0 {
				return applyBand(plan, v.bandPct)
			}
			return plan
		}
		if v.stopOnRefreshOnly && !refresh[dateInt(day.Date)] {
			if v.bandPct > 0 {
				return applyBand(plan, v.bandPct)
			}
			return plan
		}
		stopped := make(map[string]bool, len(held))
		var extra []score.RotationRow
		for _, row := range held {
			if blocked[row.Code] || row.PositionLayers <= 0 {
				continue
			}
			if v.stopLos > 0 && row.ProfitLossPct < 0 && row.ProfitLossPct <= -v.stopLos {
				stopped[row.Code] = true
				extra = append(extra, stopRow(row, fmt.Sprintf("止损：浮亏 %.1f%%", row.ProfitLossPct)))
				continue
			}
			if v.trail > 0 && row.HighestPrice > 0 && row.CurrentPrice > 0 {
				dd := (row.CurrentPrice/row.HighestPrice - 1) * 100
				if dd <= -v.trail {
					stopped[row.Code] = true
					extra = append(extra, stopRow(row, fmt.Sprintf("回撤止损：距最高价 %.1f%%", dd)))
				}
			}
		}
		if len(stopped) == 0 {
			return plan
		}
		// 事件驱动补位：止损后**当天**就用当天候选重算目标，把空出来的仓位补上。
		if v.eventRefill && refillAllowed(v.refillGate, day, bench, benchMA) {
			next := qGrowthTargets(day.Rows, cfg, lastExpo)
			if v.fillToFull {
				next = fillTargets(next, lastExpo)
			}
			for code := range stopped {
				delete(next, code)
				blocked[code] = true
			}
			current = next
			return qGrowthPlanRows(held, day.Rows, current)
		}

		// 被止损的代码：从计划里去掉其它动作，改为清仓；并阻止下次重算前回补。
		kept := make([]score.RotationRow, 0, len(plan.Rows))
		for _, row := range plan.Rows {
			if stopped[row.Code] {
				continue
			}
			kept = append(kept, row)
		}
		plan.Rows = append(kept, extra...)
		for code := range stopped {
			blocked[code] = true
		}
		if v.bandPct > 0 {
			return applyBand(plan, v.bandPct)
		}
		return plan
	}
}

func stopRow(row score.Row, reason string) score.RotationRow {
	return score.RotationRow{
		Code: row.Code, Name: row.Name, Action: score.ActionClear,
		ActionLabel:   score.ActionLabel(score.ActionClear),
		CurrentLayers: row.PositionLayers, TargetLayers: 0,
		LayersDelta: -row.PositionLayers, SourceType: "holding",
		Reason: reason, IsExecutable: true, Score: row.TotalScore,
	}
}

func dateInt(text string) int {
	d, _ := strconv.Atoi(text)
	return d
}

// applyBand 丢掉"目标层数变化太小"的行，减少无谓换手。
func applyBand(plan score.RotationPlan, bandPct float64) score.RotationPlan {
	if bandPct <= 0 {
		return plan
	}
	minDelta := bandPct // 1 层 = 1% 总资产
	kept := plan.Rows[:0]
	for _, row := range plan.Rows {
		delta := row.LayersDelta
		if delta < 0 {
			delta = -delta
		}
		// 清仓/建仓永远保留；只有微调才看带宽
		if delta > 0 && delta < int(minDelta) && row.TargetLayers > 0 && row.CurrentLayers > 0 {
			continue
		}
		kept = append(kept, row)
	}
	plan.Rows = kept
	return plan
}

// fillTargets 把"候选不足时剩下的额度"按比例补给已选中的票（补仓）。
// 仍受单票上限约束：分到 cap 就停，剩下的继续在其它票之间分。
func fillTargets(target map[string]int, expo float64) map[string]int {
	if len(target) == 0 {
		return target
	}
	total := int(expo*100 + 0.5)
	sum := 0
	for _, layers := range target {
		sum += layers
	}
	if sum <= 0 || sum >= total {
		return target
	}
	out := make(map[string]int, len(target))
	for code, layers := range target {
		out[code] = layers
	}
	// 迭代分配：每次把剩余额度按现有层数比例分给未封顶的票
	for round := 0; round < 20; round++ {
		remain := total - sum
		if remain <= 0 {
			break
		}
		open := make([]string, 0, len(out))
		openSum := 0
		for code, layers := range out {
			if layers < 15 {
				open = append(open, code)
				openSum += layers
			}
		}
		if len(open) == 0 || openSum == 0 {
			break
		}
		added := 0
		for _, code := range open {
			add := remain * out[code] / openSum
			if add < 1 {
				add = 1
			}
			if out[code]+add > 15 {
				add = 15 - out[code]
			}
			out[code] += add
			added += add
		}
		if added == 0 {
			break
		}
		sum += added
	}
	return out
}

// refillAllowed 判断"卖出后要不要立刻补位"：不看未来，只看当天已知的状态。
//
//	bullOnly  ：指数在 MA200 之上（熊市里宁可拿现金）
//	bullScore ：再要求当天最高分 ≥ 70（没有足够好的标的就空着）
func refillAllowed(gate string, day backtest.StrengthDay, bench, benchMA map[string]float64) bool {
	switch gate {
	case "always", "":
		return true
	case "bullOnly", "bullScore":
		close, ok := bench[day.Date]
		if !ok || benchMA[day.Date] <= 0 || close < benchMA[day.Date] {
			return false
		}
		if gate == "bullScore" {
			if len(day.Rows) == 0 || day.Rows[0].TotalScore < 70 {
				return false
			}
		}
		return true
	default:
		return true
	}
}
