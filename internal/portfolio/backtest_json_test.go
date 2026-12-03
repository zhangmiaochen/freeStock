package portfolio

import (
	"encoding/json"
	"testing"
)

// 回测列表要给界面展示"本金 + 参数快照"，字段名必须稳定。
func TestBacktestRunJSONKeys(t *testing.T) {
	run := BacktestRun{
		RunID: "btr_1", StartDate: "20150109", EndDate: "20261109",
		InitialCapital: 200000, TotalReturn: 525.23,
		SummaryJSON: `{"qualityGrowth":{"config":{"n":8,"minAmount20":30000000}}}`,
	}
	raw, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"initialCapital", "summaryJson", "startDate", "endDate", "totalReturn"} {
		if _, ok := m[key]; !ok {
			t.Fatalf("缺字段 %s", key)
		}
	}
	if m["initialCapital"].(float64) != 200000 {
		t.Fatalf("initialCapital 值不对：%v", m["initialCapital"])
	}
}
