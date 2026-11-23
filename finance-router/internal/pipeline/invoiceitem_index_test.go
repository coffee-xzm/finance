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

// TestInvoiceIdemKey 钉住"拒绝后重开"的幂等键规则：
// 飞书 UUID 在实例被拒绝后仍被占用，同一个键再建会 60012 →
// 重开时用被拒实例的短 code 当后缀，保证同一张被拒的单只重开一次。
func TestInvoiceIdemKey(t *testing.T) {
	if got := invoiceIdemKey("P-1-I1", ""); got != "P-1-I1" {
		t.Errorf("没有后缀时应原样返回，实际 %q", got)
	}
	if got := invoiceIdemKey("P-1-I1", "-R610801BC"); got != "P-1-I1-R610801BC" {
		t.Errorf("带后缀时应拼在末尾，实际 %q", got)
	}
	// 两次被拒 = 两个不同的被拒单 code → 键不同（不会互相撞）
	a := invoiceIdemKey("P-1-I1", "-RAAAA")
	b := invoiceIdemKey("P-1-I1", "-RBBBB")
	if a == b {
		t.Errorf("不同被拒单应生成不同幂等键，实际都是 %q", a)
	}
}
