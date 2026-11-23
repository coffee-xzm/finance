package pipeline

import "testing"

// TestIndexOfLedgerID 钉住"明细序号从采购流水行顺序还原"这条规则：
// purchase_sync.ledger_record_ids 是按明细顺序记的，序号 = 位置 + 1。
func TestIndexOfLedgerID(t *testing.T) {
	ids := []string{"L-1", "L-2", "L-3"}
	cases := []struct {
		id   string
		want int
	}{
		{"L-1", 1},
		{"L-3", 3},
		{"L-9", 0}, // 不在采购里（自建流水行）→ 不能猜
		{"", 0},
	}
	for _, c := range cases {
		if got := indexOfLedgerID(ids, c.id); got != c.want {
			t.Errorf("indexOfLedgerID(%q) = %d，期望 %d", c.id, got, c.want)
		}
	}
	if got := indexOfLedgerID(nil, "L-1"); got != 0 {
		t.Errorf("空列表应返回 0，实际 %d", got)
	}
}
