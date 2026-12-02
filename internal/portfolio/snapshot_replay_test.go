package portfolio

import (
	"path/filepath"
	"testing"

	"freestock/internal/score"
)

// 历史回放依赖这两个读函数：落档 → 读回必须一模一样。
// 以前只有写、没有读，所以"那天到底建议了什么"事后查不到。
func TestSnapshotReplayRoundTrip(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "replay.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	signals := []RotationSignalRow{
		{
			PortfolioID: "p1", TradeDate: "20261130", StrategyID: "quality_growth_pullback",
			StrategyLabel: "质量成长·趋势回调", Code: "002832", Name: "比音勒芬",
			Action: score.ActionClear, CurrentLayers: 8, TargetLayers: 0, LayersDelta: -8,
			Reason: "不在本期质量成长名单", IsExecutable: true,
		},
		{
			PortfolioID: "p1", TradeDate: "20261130", StrategyID: "quality_growth_pullback",
			Code: "600519", Name: "贵州茅台", Action: score.ActionKeep,
			CurrentLayers: 4, TargetLayers: 4,
		},
	}
	if err := store.ReplaceRotationSignals("p1", "20261130", signals); err != nil {
		t.Fatal(err)
	}
	got, err := store.LoadRotationSignals("p1", "20261130")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("应读回 2 行，实际 %d", len(got))
	}
	if got[0].Code != "002832" || got[0].Action != score.ActionClear || got[0].LayersDelta != -8 {
		t.Errorf("清仓行读回不一致：%+v", got[0])
	}
	if !got[0].IsExecutable {
		t.Error("isExecutable 应为 true")
	}

	cands := []CandidateSnapshot{{
		PortfolioID: "p1", TradeDate: "20261130", StrategyID: "quality_growth_pullback",
		CandidateRank: 1, Code: "600519", Name: "贵州茅台", TotalScore: 88.5, ClosePrice: 1460.21,
	}}
	if err := store.ReplaceCandidateSnapshots("p1", "20261130", cands); err != nil {
		t.Fatal(err)
	}
	gotCands, err := store.LoadCandidateSnapshots("p1", "20261130")
	if err != nil {
		t.Fatal(err)
	}
	if len(gotCands) != 1 || gotCands[0].Code != "600519" || gotCands[0].TotalScore != 88.5 {
		t.Fatalf("候选快照读回不一致：%+v", gotCands)
	}

	// 没有落档的日期：读回空且不报错
	empty, err := store.LoadRotationSignals("p1", "20261129")
	if err != nil {
		t.Fatalf("未落档日期不应报错：%v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("未落档日期应返回空，实际 %d 行", len(empty))
	}
}
