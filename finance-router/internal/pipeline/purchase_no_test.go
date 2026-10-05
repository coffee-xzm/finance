package pipeline

import (
	"testing"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/exact"
	"github.com/coffee/finance-router/internal/ocr"
)

// TestMatchPurchaseCandidate 锁住「关联采购审批号」的匹配纪律：
// 同组同金额唯一命中才用；多命中用费用明细名收敛；收敛不了就**不猜**。
func TestMatchPurchaseCandidate(t *testing.T) {
	cands := []purchaseCandidate{
		{Serial: "202609210004", Group: "飞镖组", Amount: 83, DetailName: "飞镖滑台5mm碳板"},
		{Serial: "202609180001", Group: "机械组", Amount: 810, DetailName: "3mm玻纤板"},
		{Serial: "202609260001", Group: "飞镖组", Amount: 45, DetailName: "mgn9滑块"},
		{Serial: "202609260002", Group: "飞镖组", Amount: 45, DetailName: "mgn9滑块加长版"},
	}

	// 唯一命中
	if s, ok := matchPurchaseCandidate(cands, "飞镖组", 83, ""); !ok || s != "202609210004" {
		t.Errorf("83+飞镖组 应唯一命中 202609210004，实际 %q/%v", s, ok)
	}
	// 金额差 1 分以内算同额（与 config.matching 口径一致）
	if s, ok := matchPurchaseCandidate(cands, "机械组", 810.004, ""); !ok || s != "202609180001" {
		t.Errorf("810+机械组 容差内应命中，实际 %q/%v", s, ok)
	}
	// 同组同金额两条 → 用明细名收敛
	if s, ok := matchPurchaseCandidate(cands, "飞镖组", 45, "mgn9滑块加长版"); !ok || s != "202609260002" {
		t.Errorf("同额两条应能用明细名收敛，实际 %q/%v", s, ok)
	}
	// 收敛不了 → 不猜
	if s, ok := matchPurchaseCandidate(cands, "飞镖组", 45, ""); ok {
		t.Errorf("同额两条且无品名时不该猜，实际 %q", s)
	}
	if s, ok := matchPurchaseCandidate(cands, "飞镖组", 45, "完全不相干的品名"); ok {
		t.Errorf("品名收敛不了时不该猜，实际 %q", s)
	}
	// 组不符 / 金额不符
	if _, ok := matchPurchaseCandidate(cands, "硬件组", 83, ""); ok {
		t.Error("组不匹配时不该命中")
	}
	if _, ok := matchPurchaseCandidate(cands, "飞镖组", 84, ""); ok {
		t.Error("金额不匹配时不该命中")
	}
}

// TestInvoiceAmountYuan 金额取法：精确通道（PDF 文字层/二维码）优先于模型读图。
func TestInvoiceAmountYuan(t *testing.T) {
	cents := func(v int64) *int64 { return &v }
	m := &Manifest{Files: []FileMeta{
		{Kind: "order", OCR: &ocr.Result{AmountInclTaxCent: cents(9999)}},
		{Kind: "invoice", OCR: &ocr.Result{AmountInclTaxCent: cents(8300)}},
	}}
	if got := invoiceAmountYuan(m); got != 83 {
		t.Errorf("应取发票那张的金额 83，实际 %v", got)
	}
	m.Files[1].Exact = &exact.Fields{AmountCent: cents(8400)}
	if got := invoiceAmountYuan(m); got != 84 {
		t.Errorf("精确通道应优先，实际 %v", got)
	}
	if got := invoiceAmountYuan(&Manifest{}); got != 0 {
		t.Errorf("没有发票时应返回 0，实际 %v", got)
	}
}

// TestDetailNameOf 品名兜底：没有「物资名称」时用发票单的「名称（选填）」。
func TestDetailNameOf(t *testing.T) {
	if got := detailNameOf(&Manifest{Meta: &InstanceMeta{MaterialName: "电子元件"}}); got != "电子元件" {
		t.Errorf("应优先用物资名称，实际 %q", got)
	}
	if got := detailNameOf(&Manifest{Meta: &InstanceMeta{InvoiceNameHint: "飞镖滑台5mm碳板-采购审批"}}); got != "飞镖滑台5mm碳板-采购审批" {
		t.Errorf("退回名称（选填），实际 %q", got)
	}
	if got := detailNameOf(&Manifest{}); got != "" {
		t.Errorf("没有 meta 时应返回空，实际 %q", got)
	}
}

// TestFirstGroup 物资所属部门（多选）取第一个非空项当项目组。
func TestFirstGroup(t *testing.T) {
	cfg := &config.Config{Dict: config.DefaultDict()}
	if got := firstGroup([]string{"", " 飞镖组 ", "机械组"}, cfg); got != "飞镖组" {
		t.Errorf("firstGroup = %q", got)
	}
	if got := firstGroup(nil, cfg); got != "" {
		t.Errorf("空列表应返回空，实际 %q", got)
	}
}

// TestApplicantNotBuyer 回归：发起人不再等同于表单「购买人」。
//
// 2026-10-05 用户报「已核对的后两条没有提交人」：那两张单是本人自建的、
// 表单「购买人」没选，旧代码 m.Applicant = m.Buyer 让两个字段一起空。
func TestApplicantNotBuyer(t *testing.T) {
	m := &InstanceMeta{}
	// 只有购买人时，发起人必须仍然为空（由 buildMeta 里 detail.OpenID 决定）
	m.Buyer = "王润博"
	if m.Applicant != "" || m.ApplicantOID != "" {
		t.Fatalf("发起人不该从购买人抄出来: applicant=%q oid=%q", m.Applicant, m.ApplicantOID)
	}
}

// TestLedgerItemName 流水行备注 → 品名段（`项目名 ｜ 品名(规格) ×N` → `品名(规格)`）。
func TestLedgerItemName(t *testing.T) {
	cases := map[string]string{
		"耗材（接口焊锡洗板水） | 焊锡 ×2":          "焊锡",
		"耗材（接口焊锡洗板水） | 接口 ×1":          "接口",
		"pcb滑环验证物理连接的可靠性 | pcb滑环3路 ×1": "pcb滑环3路",
		"只有品名":           "只有品名",
		"没有数量 | 大力马绳与皮筋": "大力马绳与皮筋",
		"":               "",
	}
	for note, want := range cases {
		if got := ledgerItemName(note); got != want {
			t.Errorf("ledgerItemName(%q) = %q, want %q", note, got, want)
		}
	}
}

// TestItemNameMatches 品名收敛：双向包含，空的不匹配（避免把整行都对上）。
func TestItemNameMatches(t *testing.T) {
	if !itemNameMatches("焊锡", "焊锡") {
		t.Error("完全相同应匹配")
	}
	if !itemNameMatches("飞镖滑台5mm碳板", "飞镖滑台5mm碳板 ") {
		t.Error("应忽略首尾空格")
	}
	if itemNameMatches("接口", "焊锡") {
		t.Error("不同品名不该匹配")
	}
	if itemNameMatches("", "焊锡") || itemNameMatches("焊锡", "") {
		t.Error("空的一侧不该匹配")
	}
}

// TestDeptMatches 部门比较走 dept_alias（工程组/英雄组 → 重装组）。
func TestDeptMatches(t *testing.T) {
	cfg := &config.Config{Dict: config.DefaultDict()}
	if !deptMatches(cfg, "工程组", "重装组") || !deptMatches(cfg, "英雄组", "重装组") {
		t.Error("别名应视为同一组")
	}
	if !deptMatches(cfg, "飞镖组", "飞镖组") {
		t.Error("同名应匹配")
	}
	if deptMatches(cfg, "飞镖组", "机械组") {
		t.Error("不同组不该匹配")
	}
	if deptMatches(cfg, "", "机械组") || deptMatches(cfg, "机械组", "") {
		t.Error("空的一侧不该匹配")
	}
}
