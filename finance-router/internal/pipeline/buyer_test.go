package pipeline

import (
	"strings"
	"testing"
	"time"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/store"
)

// mkBuyerCfg 造一份只关心购买方校验的配置。
func mkBuyerCfg() *config.Config {
	c := &config.Config{}
	c.Dict.Rules.InvoiceBuyerName = "合肥工业大学"
	c.Dict.Rules.InvoiceBuyerTaxID = "12100000400016984P"
	return c
}

// TestBuyerProblem 购买方校验：名称严格相等、税号忽略大小写与空白；
// 读到不符 = 该退回（hard），完全读不到 = 交人工（不 hard）。
func TestBuyerProblem(t *testing.T) {
	cfg := mkBuyerCfg()

	cases := []struct {
		name     string
		evs      []store.Evidence
		wantHit  bool
		wantHard bool
	}{
		{"完全一致", []store.Evidence{{BuyerName: "合肥工业大学", BuyerTaxID: "12100000400016984P"}}, false, false},
		{"税号小写也算一致", []store.Evidence{{BuyerName: "合肥工业大学", BuyerTaxID: "12100000400016984p"}}, false, false},
		{"名称中间有空格", []store.Evidence{{BuyerName: "合肥工业 大学", BuyerTaxID: "12100000400016984P"}}, false, false},
		{"名称不符", []store.Evidence{{BuyerName: "合肥工业大学（宣城校区）", BuyerTaxID: "12100000400016984P"}}, true, true},
		{"税号不符", []store.Evidence{{BuyerName: "合肥工业大学", BuyerTaxID: "91340100MA2T000000"}}, true, true},
		{"只有税号且一致", []store.Evidence{{BuyerTaxID: "12100000400016984P"}}, false, false},
		{"读不到任何购买方", []store.Evidence{{Slot: "x"}}, true, false},
		{"名称读不到但税号不符", []store.Evidence{{BuyerTaxID: "91340100MA2T000000"}}, true, true},
	}
	for _, c := range cases {
		problem, hard := buyerProblem(cfg, c.evs)
		if (problem != "") != c.wantHit || hard != c.wantHard {
			t.Errorf("%s: problem=%q hard=%v，期望 hit=%v hard=%v",
				c.name, problem, hard, c.wantHit, c.wantHard)
		}
	}

	// 校验未启用（两项都空）→ 永远不报问题
	off := &config.Config{}
	if p, h := buyerProblem(off, []store.Evidence{{BuyerName: "别的公司"}}); p != "" || h {
		t.Errorf("未配置购买方时不应校验，实际 %q %v", p, h)
	}
}

// TestPlanRowsBuyerMismatchRejects 购买方不符 → 该行标记 Reject（退回发起人）。
func TestPlanRowsBuyerMismatchRejects(t *testing.T) {
	evs := []store.Evidence{
		{Slot: "发票文件", Kind: "invoice", IndexNo: 1, InvoiceNo: "INV-A",
			BuyerName: "某某科技有限公司", BuyerTaxID: "91340100MA2T000000"},
		{Slot: "订单截图", Kind: "order", IndexNo: 1},
	}
	groups := []store.DocGroup{{
		GroupIndex: 0, InvoiceNo: "INV-A", InvoiceEv: "发票文件:1",
		OrderEvs: []string{"订单截图:1"}, Matched: true,
		InvoiceTotalCent: cent(4890), SupportTotalCent: cent(4890),
	}}
	rows := planRowsWith(mkBuyerCfg(), mkInst(evs, groups, nil))
	if len(rows) != 1 {
		t.Fatalf("想要 1 行，得到 %d", len(rows))
	}
	if rows[0].Reject == "" || !strings.Contains(rows[0].Reject, "买方") {
		t.Errorf("购买方不符应标记 Reject，实际 Reject=%q Problem=%q", rows[0].Reject, rows[0].Problem)
	}
	if rows[0].Verdict != "存疑" {
		t.Errorf("购买方不符时「核对结果」应为存疑（不自动退回时靠这一列提示人），实际 %q", rows[0].Verdict)
	}

	// 同一张票但抬头正确 → 不标记
	evs[0].BuyerName = "合肥工业大学"
	evs[0].BuyerTaxID = "12100000400016984P"
	rows = planRowsWith(mkBuyerCfg(), mkInst(evs, groups, nil))
	if len(rows) != 1 || rows[0].Reject != "" {
		t.Errorf("抬头正确时不该标记 Reject，实际 %+v", rows)
	}
}

// TestPlanRowsMultiInvoiceReject 一张单多张发票：只在生效时间之后发起的实例上生效。
func TestPlanRowsMultiInvoiceReject(t *testing.T) {
	evs := []store.Evidence{
		{Slot: "发票文件", Kind: "invoice", IndexNo: 1, InvoiceNo: "INV-A"},
		{Slot: "发票文件", Kind: "invoice", IndexNo: 2, InvoiceNo: "INV-B"},
	}
	groups := []store.DocGroup{
		{GroupIndex: 0, InvoiceNo: "INV-A", InvoiceEv: "发票文件:1", Matched: true,
			InvoiceTotalCent: cent(100), SupportTotalCent: cent(100)},
		{GroupIndex: 1, InvoiceNo: "INV-B", InvoiceEv: "发票文件:2", Matched: true,
			InvoiceTotalCent: cent(200), SupportTotalCent: cent(200)},
	}

	startMS := time.Date(2026, 11, 10, 9, 0, 0, 0, time.Local).UnixMilli()

	// 生效时间在过去 → 适用，两行都标 Reject
	cfg := mkBuyerCfg()
	cfg.Review.MultiInvoiceRejectSince = time.Date(2026, 11, 6, 0, 0, 0, 0, time.Local).Format(time.RFC3339)
	inst := mkInst(evs, groups, nil)
	inst.Sub.StartTimeMS = &startMS
	rows := planRowsWith(cfg, inst)
	if len(rows) != 2 || rows[0].Reject == "" || rows[1].Reject == "" {
		t.Fatalf("生效后多张发票应都标 Reject，实际 %+v", rows)
	}
	if rows[0].Verdict != "存疑" || rows[1].Verdict != "存疑" {
		t.Errorf("多张发票时「核对结果」应为存疑，实际 %q/%q", rows[0].Verdict, rows[1].Verdict)
	}

	// 生效时间在未来 → 不追溯
	cfg2 := mkBuyerCfg()
	cfg2.Review.MultiInvoiceRejectSince = time.Date(2026, 12, 1, 0, 0, 0, 0, time.Local).Format(time.RFC3339)
	rows = planRowsWith(cfg2, inst)
	if len(rows) != 2 || rows[0].Reject != "" || rows[1].Reject != "" {
		t.Errorf("生效前发起的实例不该被多张发票规则退回，实际 %+v", rows)
	}

	// 未配置 → 规则关闭
	rows = planRowsWith(mkBuyerCfg(), inst)
	if rows[0].Reject != "" {
		t.Errorf("未配置 multi_invoice_reject_since 时不应退回，实际 %q", rows[0].Reject)
	}
}

// TestRejectReasons 退回原因去重保序。
func TestRejectReasons(t *testing.T) {
	rows := []plannedRow{
		{Reject: "未识别到发票"},
		{Reject: ""},
		{Reject: "未识别到发票"},
		{Reject: "购买方不符：x"},
	}
	got := rejectReasons(rows)
	if len(got) != 2 || got[0] != "未识别到发票" || got[1] != "购买方不符：x" {
		t.Errorf("去重保序失败: %v", got)
	}
}
