package service

import (
	"fmt"
	"sort"
	"strconv"

	"freestock/internal/portfolio"
	"freestock/internal/score"
)

// PlanReplay 是"某一天真的落档下来的那份建议"。
//
// 与 BuildPlan 的区别：BuildPlan 是**现在重算**（会掺今天的复权因子、
// 股票池、当前权益），Replay 读的是当天写进 rotation_signal 的原样数据 ——
// 事后核对"那天到底建议了什么"只能用它。
type PlanReplay struct {
	PortfolioID   string `json:"portfolioId"`
	TradeDate     int    `json:"tradeDate"`
	Found         bool   `json:"found"`
	StrategyID    string `json:"strategyId"`
	StrategyLabel string `json:"strategyLabel"`
	// Summary 是当天落档的动作统计（来自 score snapshot），方便一眼看出全清/全保
	Summary string `json:"summary,omitempty"`
	// PortfolioScore / HealthLabel / CandidateCount 也来自当天的评分快照
	PortfolioScore float64 `json:"portfolioScore,omitempty"`
	HealthLabel    string  `json:"healthLabel,omitempty"`
	CandidateCount int     `json:"candidateCount,omitempty"`
	ClearCount     int     `json:"clearCount,omitempty"`
	AddCount       int     `json:"addCount,omitempty"`
	KeepCount      int     `json:"keepCount,omitempty"`

	Rows       []score.RotationRow `json:"rows"`
	Candidates []score.Row         `json:"candidates"`
	Message    string              `json:"message,omitempty"`
}

// ReplayPlanAt 读回某组合某一天落档的调仓建议（**不重算**）。
func (s *PortfolioService) ReplayPlanAt(portfolioID string, date int) (*PlanReplay, error) {
	if date <= 0 {
		return nil, fmt.Errorf("请选择一个交易日（YYYYMMDD）")
	}
	store, err := s.analyticsDB()
	if err != nil {
		return nil, err
	}
	tradeDate := strconv.Itoa(date)
	replay := &PlanReplay{PortfolioID: portfolioID, TradeDate: date}

	signals, err := store.LoadRotationSignals(portfolioID, tradeDate)
	if err != nil {
		return nil, err
	}
	if len(signals) == 0 {
		replay.Message = fmt.Sprintf(
			"%d 没有落档的调仓建议。历史回放只能读当时存下来的记录，"+
				"重算（BuildPlan）会掺入今天的数据，不能当作当天的结论。", date)
		return replay, nil
	}
	replay.Found = true
	replay.StrategyID = signals[0].StrategyID
	replay.StrategyLabel = signals[0].StrategyLabel
	replay.Rows = make([]score.RotationRow, 0, len(signals))
	for _, sig := range signals {
		replay.Rows = append(replay.Rows, score.RotationRow{
			Code:                 sig.Code,
			Name:                 sig.Name,
			Action:               sig.Action,
			ActionLabel:          score.ActionLabel(sig.Action),
			Score:                sig.Score,
			ScoreGap:             sig.ScoreGap,
			RankNo:               sig.RankNo,
			CandidateCode:        sig.CandidateCode,
			CandidateName:        sig.CandidateName,
			CandidateScore:       sig.CandidateScore,
			ExpectedImprovement:  sig.ExpectedImprovement,
			Reason:               sig.Reason,
			SourceType:           sig.SourceType,
			FromPair:             sig.SourceType == "pair",
			CurrentLayers:        sig.CurrentLayers,
			TargetLayers:         sig.TargetLayers,
			LayersDelta:          sig.LayersDelta,
			IsExecutable:         sig.IsExecutable,
			RequiresConfirmation: sig.RequiresConfirm,
			ExecutionMode:        sig.ExecutionMode,
			ExecutionModeLabel:   sig.ExecutionModeLabel,
		})
	}
	sort.SliceStable(replay.Rows, func(i, j int) bool {
		if replay.Rows[i].RankNo != replay.Rows[j].RankNo {
			return replay.Rows[i].RankNo < replay.Rows[j].RankNo
		}
		return replay.Rows[i].Code < replay.Rows[j].Code
	})

	// 候选池也一并读回（有就展示），动作统计来自评分快照
	if snaps, err := store.LoadCandidateSnapshots(portfolioID, tradeDate); err == nil {
		replay.Candidates = make([]score.Row, 0, len(snaps))
		for _, snap := range snaps {
			replay.Candidates = append(replay.Candidates, score.Row{
				Code: snap.Code, Name: snap.Name, Industry: snap.Industry,
				Market: snap.Market, TotalScore: snap.TotalScore, Close: snap.ClosePrice,
			})
		}
	}
	if scores, err := store.LoadScoreSnapshots(portfolioID, 0); err == nil {
		for _, snap := range scores {
			if snap.TradeDate != tradeDate {
				continue
			}
			replay.Summary = snap.ActionSummaryJSON
			replay.PortfolioScore = snap.PortfolioScore
			replay.HealthLabel = snap.HealthLabel
			replay.CandidateCount = snap.CandidateCount
			replay.ClearCount = snap.ClearCount
			replay.AddCount = snap.AddCount
			replay.KeepCount = snap.KeepCount
			break
		}
	}
	return replay, nil
}

// ReplayDates 返回有落档的交易日列表（倒序，最多 limit 天）。
func (s *PortfolioService) ReplayDates(portfolioID string, limit int) ([]int, error) {
	store, err := s.analyticsDB()
	if err != nil {
		return nil, err
	}
	raw, err := store.SnapshotDates(portfolioID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]int, 0, len(raw))
	for _, text := range raw {
		if date, err := strconv.Atoi(text); err == nil {
			out = append(out, date)
		}
	}
	return out, nil
}

// errKeep 保证 portfolio 包在本文件被引用（快照类型在同一包内使用）
var _ = portfolio.Portfolio{}
