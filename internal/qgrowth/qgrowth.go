// Package qgrowth 实现"质量成长 · 趋势回调"策略的纯计算部分。
//
// 设计口径见 reports/fund_strategy/开发说明_v3.md：
//   - 基本面过滤：ROE(年化)≥8%、营收/净利同比≥0、毛利≥15%、负债≤70%、现金流/净利≥0.3
//   - 趋势：收盘 > MA200
//   - 回调：20 日回撤在 [-30%, -2%]（2026-12 全区间回测后从 -20% 放宽）
//   - 打分：0.4*质量 + 0.4*成长 + 0.2*安全（截面百分位）
//   - 权重：raw = 0.05 + rank²，归一化后单票上限 15%（迭代配平）
package qgrowth

import (
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
)

// Config 是策略参数（冻结值，见开发说明第 2 节）。
type Config struct {
	N             int     `json:"n"`
	TrendMA       int     `json:"trendMA"`
	PullbackHi    float64 `json:"pullbackHi"`    // -2
	PullbackLo    float64 `json:"pullbackLo"`    // -30
	MinROE        float64 `json:"minROE"`        // 8
	MinRevYoY     float64 `json:"minRevYoY"`     // 0
	MinNPYoY      float64 `json:"minNPYoY"`      // 0
	MinGross      float64 `json:"minGross"`      // 15
	MaxDebt       float64 `json:"maxDebt"`       // 70
	MinOCF        float64 `json:"minOCF"`        // 0.3
	MinAmount20   float64 `json:"minAmount20"`   // 1e7
	MinListedDays int     `json:"minListedDays"` // 250
	MaxWeight     float64 `json:"maxWeight"`     // 0.15
	BearExposure  float64 `json:"bearExposure"`  // 0.5
	Band          float64 `json:"band"`          // 0.01
	// Capital > 0 时启用"可负担过滤"：一手成本超过单仓预算的候选跳过，
	// 用后面的候选补位（小资金专用）。0 = 关闭。
	Capital float64 `json:"capital"`
	// LotSize 是整手股数（A 股 100）；Capital 开启时参与可负担判断。
	LotSize int `json:"lotSize"`
}

// DefaultConfig 返回冻结参数。
func DefaultConfig() Config {
	return Config{
		N: 8, TrendMA: 200, PullbackHi: -2, PullbackLo: -30,
		MinROE: 8, MinRevYoY: 0, MinNPYoY: 0, MinGross: 15, MaxDebt: 70, MinOCF: 0.3,
		// 20 日均额门槛与回调下界是 2026-12 全区间回测选出来的（2000-01~2026-11）：
		//
		//	3000 万 / -20%  年化 13.05%  回撤 43.35%  夏普 0.49（旧默认）
		//	1000 万 / -30%  年化 15.40%  回撤 44.19%  夏普 0.57（当前）
		//
		// 两段分开看：2000-2015 15.94%→20.04%，2016-2026 6.65%→9.95%，
		// 收益改善在两段都成立，但 2016 之后回撤从 23.69% 升到 31.85%（小票波动更大）。
		// 想退回旧口径：MinAmount20 改回 3e7、PullbackLo 改回 -20 即可。
		MinAmount20: 1e7, MinListedDays: 250, MaxWeight: 0.15, BearExposure: 0.5, Band: 0.01,
	}
}

// Fundamental 是某只股票在调仓日可见的最新一期财报指标（PIT 由调用方保证）。
type Fundamental struct {
	ROE         float64 // 年化 %
	RevYoY      float64 // %
	NPYoY       float64 // %
	GrossMargin float64 // %
	DebtRatio   float64 // %
	OCFRatio    float64 // 经营现金流 / 净利
	Period      string  // 报告期，如 2025Q1（用于排查）
	Valid       bool
}

// Candidate 是某只股票在某交易日的行情 + 基本面快照。
type Candidate struct {
	Code       string
	Name       string
	Close      float64
	MA200      float64
	DD20       float64 // 相对 20 日最高价的回撤，负值（%）
	Amount20   float64
	ListedDays int
	Fund       Fundamental
	Score      float64 // 由 Score 填写
}

// Eligible 判断是否通过全部过滤（不含回调，回调由 PullbackOK 单独判断）。
func (c Config) Eligible(x Candidate) bool {
	if x.Close <= 0 || x.ListedDays < c.MinListedDays || x.Amount20 < c.MinAmount20 {
		return false
	}
	if c.TrendMA > 0 && (x.MA200 <= 0 || x.Close <= x.MA200) {
		return false
	}
	f := x.Fund
	if !f.Valid {
		return false
	}
	if f.ROE < c.MinROE || f.RevYoY < c.MinRevYoY || f.NPYoY < c.MinNPYoY {
		return false
	}
	if f.GrossMargin < c.MinGross || f.DebtRatio > c.MaxDebt {
		return false
	}
	if f.OCFRatio < c.MinOCF {
		return false
	}
	return true
}

// PullbackOK 判断是否落在回调买点区间。
func (c Config) PullbackOK(x Candidate) bool {
	return x.DD20 <= c.PullbackHi && x.DD20 >= c.PullbackLo
}

// rankPct 返回每个元素的百分位（最小=1/n，最大=1）。
//
// **并列值取平均名次**（与 pandas `rank(pct=True)` 的默认行为一致）：
// 早期实现用"稳定排序后依次给不同名次"，并列的股票会拿到不同分数，
// 既与参考实现不一致，也让结果依赖 map 遍历顺序（同一区间两次回测结果会变）。
func rankPct(vals []float64) []float64 {
	n := len(vals)
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		if vals[idx[a]] != vals[idx[b]] {
			return vals[idx[a]] < vals[idx[b]]
		}
		return idx[a] < idx[b]
	})
	out := make([]float64, n)
	for i := 0; i < n; {
		j := i
		for j+1 < n && vals[idx[j+1]] == vals[idx[i]] {
			j++
		}
		avg := float64(i+j+2) / 2.0 / float64(n)
		for k := i; k <= j; k++ {
			out[idx[k]] = avg
		}
		i = j + 1
	}
	return out
}

// Score 给候选打截面分（只在"已通过过滤"的集合内计算）。
func Score(cands []Candidate) {
	n := len(cands)
	if n == 0 {
		return
	}
	roe := make([]float64, n)
	gm := make([]float64, n)
	rev := make([]float64, n)
	np := make([]float64, n)
	negDebt := make([]float64, n)
	ocf := make([]float64, n)
	for i, c := range cands {
		roe[i] = c.Fund.ROE
		gm[i] = c.Fund.GrossMargin
		rev[i] = c.Fund.RevYoY
		np[i] = c.Fund.NPYoY
		negDebt[i] = -c.Fund.DebtRatio
		ocf[i] = c.Fund.OCFRatio
	}
	rROE, rGM := rankPct(roe), rankPct(gm)
	rRev, rNP := rankPct(rev), rankPct(np)
	rDebt, rOCF := rankPct(negDebt), rankPct(ocf)
	for i := range cands {
		quality := 0.6*rROE[i] + 0.4*rGM[i]
		growth := 0.5*rRev[i] + 0.5*rNP[i]
		safety := 0.5*rDebt[i] + 0.5*rOCF[i]
		cands[i].Score = 0.4*quality + 0.4*growth + 0.2*safety
	}
}

// Weights 按"score² + 单票上限"分配权重。
//
// scores 必须按分数降序（第 0 个是第一名）。返回权重和 == 1（上限允许时），
// 若 k*cap < 1（例如 3 只、cap 15%），剩余部分留现金，和 < 1。
func Weights(scores []float64, cap float64) []float64 {
	k := len(scores)
	if k == 0 {
		return nil
	}
	raw := make([]float64, k)
	sum := 0.0
	for i := range scores {
		r := float64(k-i) / float64(k) // 1.0, (k-1)/k, ..., 1/k
		raw[i] = 0.05 + r*r
		sum += raw[i]
	}
	w := make([]float64, k)
	for i := range raw {
		w[i] = raw[i] / sum
	}
	if cap <= 0 || cap >= 1 {
		return w
	}
	// 迭代配平：超限的**永久**压到 cap，超额按比例分给尚未封顶的；
	// 如果全部封顶（k*cap < 1），剩余部分留现金（权重和 < 1）。
	frozen := make([]bool, k)
	for iter := 0; iter < 40; iter++ {
		over := false
		for i := range w {
			if !frozen[i] && w[i] > cap+1e-12 {
				over = true
				break
			}
		}
		if !over {
			break
		}
		excess := 0.0
		for i := range w {
			if !frozen[i] && w[i] > cap+1e-12 {
				excess += w[i] - cap
				w[i] = cap
				frozen[i] = true
			}
		}
		restSum := 0.0
		for i := range w {
			if !frozen[i] {
				restSum += w[i]
			}
		}
		if restSum <= 0 {
			break
		}
		for i := range w {
			if !frozen[i] {
				w[i] += excess * w[i] / restSum
			}
		}
	}
	return w
}

// WeightsFor 是 Weights 的便利封装：四舍五入到 1e-6。
func WeightsFor(scores []float64, cap float64) []float64 {
	w := Weights(scores, cap)
	for i := range w {
		w[i] = math.Round(w[i]*1e6) / 1e6
	}
	return w
}

// ConfigFromEnv 在 DefaultConfig 基础上按环境变量覆盖关键参数。
//
// 只给**回测/研究**用：实盘计划仍走 DefaultConfig，避免改一个环境变量
// 就悄悄改变了真实建议。跑完回测请把参数记在结论里（回测结果会打印）。
//
//	FREESTOCK_QG_N               持仓只数           (1..30)
//	FREESTOCK_QG_TREND_MA        趋势均线           (50..400)
//	FREESTOCK_QG_PULLBACK_HI     回撤上界（%）       (-30..0)
//	FREESTOCK_QG_PULLBACK_LO     回撤下界（%）       (-60..0)
//	FREESTOCK_QG_MIN_ROE         ROE 下限（%）       (0..50)
//	FREESTOCK_QG_MIN_GROSS       毛利率下限（%）      (0..90)
//	FREESTOCK_QG_MAX_DEBT        负债率上限（%）      (0..100)
//	FREESTOCK_QG_MIN_OCF         现金流/净利下限     (0..3)
//	FREESTOCK_QG_MIN_AMOUNT20    20 日均额下限（元）  (0..1e10)
//	FREESTOCK_QG_MAX_WEIGHT      单票上限（0-1）      (0.02..1)
//	FREESTOCK_QG_BEAR_EXPO       熊市仓位系数        (0..1)
//	FREESTOCK_QG_BAND            免打扰带（0-1）      (0..0.1)
func ConfigFromEnv() Config {
	c := DefaultConfig()
	c.N = envInt("FREESTOCK_QG_N", c.N, 1, 30)
	c.TrendMA = envInt("FREESTOCK_QG_TREND_MA", c.TrendMA, 50, 400)
	c.PullbackHi = envFloat("FREESTOCK_QG_PULLBACK_HI", c.PullbackHi, -30, 0)
	c.PullbackLo = envFloat("FREESTOCK_QG_PULLBACK_LO", c.PullbackLo, -60, 0)
	if c.PullbackLo > c.PullbackHi {
		c.PullbackLo = c.PullbackHi
	}
	c.MinROE = envFloat("FREESTOCK_QG_MIN_ROE", c.MinROE, 0, 50)
	c.MinGross = envFloat("FREESTOCK_QG_MIN_GROSS", c.MinGross, 0, 90)
	c.MaxDebt = envFloat("FREESTOCK_QG_MAX_DEBT", c.MaxDebt, 0, 100)
	c.MinOCF = envFloat("FREESTOCK_QG_MIN_OCF", c.MinOCF, 0, 3)
	c.MinAmount20 = envFloat("FREESTOCK_QG_MIN_AMOUNT20", c.MinAmount20, 0, 1e10)
	c.MaxWeight = envFloat("FREESTOCK_QG_MAX_WEIGHT", c.MaxWeight, 0.02, 1)
	c.BearExposure = envFloat("FREESTOCK_QG_BEAR_EXPO", c.BearExposure, 0, 1)
	c.Band = envFloat("FREESTOCK_QG_BAND", c.Band, 0, 0.1)
	return c
}

// Describe 返回一行参数摘要（写进回测结果，避免"不知道跑的是哪组参数"）。
func (c Config) Describe() string {
	return strings.Join([]string{
		"N=" + strconv.Itoa(c.N),
		"MA" + strconv.Itoa(c.TrendMA),
		"pullback=" + trimFloat(c.PullbackLo) + ".." + trimFloat(c.PullbackHi) + "%",
		"ROE>=" + trimFloat(c.MinROE),
		"gross>=" + trimFloat(c.MinGross),
		"debt<=" + trimFloat(c.MaxDebt),
		"ocf>=" + trimFloat(c.MinOCF),
		"amount20>=" + strconv.FormatFloat(c.MinAmount20/1e6, 'f', 0, 64) + "M",
		"maxW=" + trimFloat(c.MaxWeight),
		"bearExpo=" + trimFloat(c.BearExposure),
		"band=" + trimFloat(c.Band),
	}, " ")
}

func trimFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func envInt(name string, fallback, min, max int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < min || v > max {
		return fallback
	}
	return v
}

func envFloat(name string, fallback, min, max float64) float64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || v < min || v > max {
		return fallback
	}
	return v
}
