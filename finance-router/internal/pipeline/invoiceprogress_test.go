package pipeline

import (
	"encoding/json"
	"testing"
)

// TestPickLedgerBySerial 锁住 2026-10-07 那类事故：
//
//	代建流水行的「🔗 关联申请单ID」文本全是同一个按钮文案「查看采购审批」，
//	如果拿文本当身份键，一张发票单通过会把**所有**同文案的行都标成已通过。
//
// 判据：文本不是纯编号时，一律走 resolve（顺链接的实例 code 查真编号），
// 而且 resolve 的返回值**还要再判一次**是不是编号。
func TestPickLedgerBySerial(t *testing.T) {
	label := json.RawMessage(`{"link":"https://x?instanceId%3DF1AC777F-1636-43DA-93CB-6B133929B139","text":"查看采购审批"}`)
	other := json.RawMessage(`{"link":"https://x?instanceId%3D43F5E013-4A35-4E2D-A85C-F751B604D5A3","text":"查看采购审批"}`)

	rows := []ledgerRowView{
		{RecordID: "rowH2S", ApplySerial: "查看采购审批", ApplyRaw: label},   // 本单该写的那行
		{RecordID: "rowOther", ApplySerial: "查看采购审批", ApplyRaw: other}, // 别人的行，文案相同
		{RecordID: "rowDone", ApplySerial: "查看采购审批", ApplyRaw: label, Progress: "已通过"},
		{RecordID: "rowPlain", ApplySerial: "202609300002"}, // 老行：文本就是编号
	}

	// 真解析器（此处用假实现）：只有"本单那行"的链接能解出 202609300002
	resolve := func(raw json.RawMessage) string {
		if string(raw) == string(label) {
			return "202609300002"
		}
		return "202609280003" // 别人的单
	}
	got := pickLedgerBySerial(rows, map[string]bool{"202609300002": true}, "已通过", resolve)
	if len(got) != 2 { // rowH2S（链接解出）+ rowPlain（文本就是编号）
		t.Fatalf("应命中 2 行（链接解出 1 + 文本即编号 1），实际 %d：%v", len(got), rowIDs(got))
	}
	for _, r := range got {
		if r.RecordID == "rowOther" {
			t.Errorf("文案相同但编号不同的行**不该**命中（这就是 10-07 事故）")
		}
		if r.RecordID == "rowDone" {
			t.Errorf("已是「已通过」的行不该再命中")
		}
	}

	// 恶意/退化 resolve：返回的仍是按钮文案 → 一行都不该命中（护栏在里面）
	hostile := func(json.RawMessage) string { return "查看采购审批" }
	if got := pickLedgerBySerial(rows, map[string]bool{"查看采购审批": true}, "已通过", hostile); len(got) != 0 {
		t.Errorf("resolve 返回文案时不该命中任何行，实际 %v", rowIDs(got))
	}

	// 没有 resolve（链接解不出来）→ 只有"文本即编号"的行能命中
	if got := pickLedgerBySerial(rows, map[string]bool{"202609300002": true}, "已通过", nil); len(got) != 1 ||
		got[0].RecordID != "rowPlain" {
		t.Errorf("无 resolve 时只应命中文本即编号的行，实际 %v", rowIDs(got))
	}
}

func rowIDs(rows []ledgerRowView) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.RecordID)
	}
	return out
}
