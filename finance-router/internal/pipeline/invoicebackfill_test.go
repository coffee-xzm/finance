package pipeline

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/coffee/finance-router/internal/config"
)

// backfillCfg 返回一份带默认字典的配置（不发任何网络请求）。
func backfillCfg() *config.Config {
	c := &config.Config{}
	c.Dict = config.DefaultDict()
	c.Dict.DeptMap = map[string]string{
		"视觉组": "od-00000000000000000000000000000000",
		"硬件组": "od-11111111111111111111111111111111",
		"重装组": "od-22222222222222222222222222222222",
	}
	return c
}

// TestSelectBackfillRows 锁住"手工转入"的判据顺序：
// 本地库认得 / 方向不是支出 / 进度已完成 / -only / -limit。
func TestSelectBackfillRows(t *testing.T) {
	rows := []ledgerBackfillRow{
		{RecordID: "recKnown", Direction: "支出", Progress: "待办"},
		{RecordID: "recManual1", Direction: "支出", Progress: "待办"},
		{RecordID: "recManual2", Direction: "支出", Progress: "已通过"},
		{RecordID: "recIncome", Direction: "收入", Progress: "已通过"},
		{RecordID: "recManual3", Direction: "支出", Progress: "待办"},
	}
	known := map[string]string{"recKnown": "purchase:ABC"}

	opts := InvoiceBackfillOptions{Direction: "支出", ProgressDone: "已通过"}
	targets, skipped := selectBackfillRows(rows, known, opts)
	if got := ids(targets); strings.Join(got, ",") != "recManual1,recManual3" {
		t.Errorf("命中 = %v，want [recManual1 recManual3]", got)
	}
	reasons := map[string]string{}
	for _, s := range skipped {
		reasons[s.RecordID] = s.Reason
	}
	if !strings.Contains(reasons["recKnown"], "本地库认得") {
		t.Errorf("recKnown 应因本地库认得被跳过，实际 %q", reasons["recKnown"])
	}
	if !strings.Contains(reasons["recIncome"], "收入") {
		t.Errorf("recIncome 应因方向被跳过，实际 %q", reasons["recIncome"])
	}
	if !strings.Contains(reasons["recManual2"], "已通过") {
		t.Errorf("recManual2 应因进度被跳过，实际 %q", reasons["recManual2"])
	}

	// -only 白名单
	targets, _ = selectBackfillRows(rows, known,
		InvoiceBackfillOptions{Direction: "支出", ProgressDone: "已通过", Only: []string{"recManual3"}})
	if len(targets) != 1 || targets[0].RecordID != "recManual3" {
		t.Errorf("-only 没生效: %v", ids(targets))
	}

	// -limit
	targets, skipped = selectBackfillRows(rows, known,
		InvoiceBackfillOptions{Direction: "支出", ProgressDone: "已通过", Limit: 1})
	if len(targets) != 1 || targets[0].RecordID != "recManual1" {
		t.Errorf("-limit 没生效: %v", ids(targets))
	}
	for _, s := range skipped {
		if s.RecordID == "recManual3" && !strings.Contains(s.Reason, "-limit") {
			t.Errorf("被 limit 截断的行应记原因，实际 %q", s.Reason)
		}
	}

	// include-known / include-done 打开后应放行
	targets, _ = selectBackfillRows(rows, known,
		InvoiceBackfillOptions{Direction: "支出", ProgressDone: "已通过",
			IncludeKnown: true, IncludeDone: true})
	if len(targets) != 4 {
		t.Errorf("include-known+include-done 后应命中 4 行，实际 %v", ids(targets))
	}
}

// TestBackfillInvoiceName 备注形态：`项目名称 ｜ 品名(规格) ×数量`。
func TestBackfillInvoiceName(t *testing.T) {
	cfg := backfillCfg()
	cases := map[string]string{
		"pcb滑环验证物理连接的可靠性 | pcb滑环3路 ×1": "pcb滑环3路-采购审批",
		"27赛季夏季招新传单制作 ｜ 传单制作 ×500":     "传单制作-采购审批",
		"只有品名":           "只有品名-采购审批",
		"没有数量 | 大力马绳与皮筋": "大力马绳与皮筋-采购审批",
		"":               "",
		"   ":            "",
	}
	for note, want := range cases {
		if got := backfillInvoiceName(cfg, note); got != want {
			t.Errorf("backfillInvoiceName(%q) = %q, want %q", note, got, want)
		}
	}
	long := strings.Repeat("字", 130) + " | " + strings.Repeat("长", 130)
	got := []rune(backfillInvoiceName(cfg, long))
	if len(got) > 100+len([]rune("-采购审批")) {
		t.Errorf("名称应截断到 100 字 + 后缀，实际 %d 字", len(got))
	}
}

// TestRenderBackfillForm 锁住"用表格信息尽可能填"的映射，以及取不到就留空的纪律。
func TestRenderBackfillForm(t *testing.T) {
	cfg := backfillCfg()
	ctrl := func(k string) string { return cfg.Control(config.RoleInvoiceCollect, k) }

	in := backfillFormInput{
		BuyerUserID: "u12345",
		BuyerLabel:  "王润博",
		Group:       "硬件组",
		Note:        "耗材 | 焊锡 ×2",
		Subject:     "差旅相关",
		AmountFrom:  "学校报销",
	}
	form, prefilled, _ := renderBackfillForm(cfg, map[string]string{
		"硬件组": "od-11111111111111111111111111111111",
	}, in, nil)

	byID := map[string]map[string]any{}
	for _, f := range form {
		id, _ := f["id"].(string)
		byID[id] = f
	}
	if len(form) != 5 {
		t.Fatalf("应填 5 个控件（购买人/部门/名称/资金来源/物资种类），实际 %d：%v", len(form), byID)
	}
	// 购买人：contact，user_id 数组
	if v, _ := byID[ctrl("buyer")]["value"].([]string); len(v) != 1 || v[0] != "u12345" {
		t.Errorf("购买人控件 = %v", byID[ctrl("buyer")])
	}
	// 部门：department，open_id
	dept, _ := byID[ctrl("departments")]["value"].([]map[string]any)
	if len(dept) != 1 || dept[0]["open_id"] != "od-11111111111111111111111111111111" {
		t.Errorf("物资所属部门控件 = %v", byID[ctrl("departments")])
	}
	// 名称：品名 + 后缀（不是整段备注）
	if v, _ := byID[ctrl("name")]["value"].(string); v != "焊锡-采购审批" {
		t.Errorf("名称控件 = %v", byID[ctrl("name")])
	}
	// 资金来源：走 rules.fund_source_map → 字典 value
	if v, _ := byID[ctrl("fund_source")]["value"].(string); v != cfg.OptionValue(config.RoleInvoiceCollect, "资金来源", "流动资金") {
		t.Errorf("资金来源控件 = %v", byID[ctrl("fund_source")])
	}
	// 物资种类：差旅相关 → 差旅费用
	if v, _ := byID[ctrl("material_type")]["value"].(string); v != cfg.OptionValue(config.RoleInvoiceCollect, "物资种类", "差旅费用") {
		t.Errorf("物资种类控件 = %v", byID[ctrl("material_type")])
	}

	// 采购类别在时优先于科目
	in2 := in
	in2.Category = "机械加工件"
	form3, _, _ := renderBackfillForm(cfg, nil, in2, nil)
	for _, f := range form3 {
		if f["id"] == ctrl("material_type") {
			if v, _ := f["value"].(string); v != cfg.OptionValue(config.RoleInvoiceCollect, "物资种类", "机械加工") {
				t.Errorf("采购类别优先没生效，物资种类 = %v", f["value"])
			}
		}
	}
	if len(prefilled) != 5 {
		t.Errorf("prefilled 说明应有 5 条，实际 %v", prefilled)
	}

	// 项目组解析不到部门 / 科目判不出 / 没有金额来源 → 都留空且给理由
	form2, _, notes2 := renderBackfillForm(cfg, map[string]string{}, backfillFormInput{
		BuyerUserID: "u12345", BuyerLabel: "甲",
		Group: "不存在组", Note: "只有项目名", Subject: "技术组物资",
	}, nil)
	if len(form2) != 2 { // 只剩购买人 + 名称
		t.Errorf("解析不到时应只填 2 个控件，实际 %d", len(form2))
	}
	joined := strings.Join(notes2, "\n")
	for _, want := range []string{"查不到 open_department_id", "判不出", "没有「金额来源」"} {
		if !strings.Contains(joined, want) {
			t.Errorf("理由里缺 %q：%v", want, notes2)
		}
	}
}

// TestMaterialTypeText 物资种类的优先级：采购申请的「采购类别」优先于流水行的「科目」。
func TestMaterialTypeText(t *testing.T) {
	cfg := backfillCfg()
	cases := []struct{ category, subject, want, src string }{
		{"机械加工件", "技术组物资", "机械加工", "采购类别"},
		{"机械成品件", "", "机械外购件", "采购类别"},
		{"电控物资", "技术组物资", "电控物资", "采购类别"},
		{"其他", "差旅相关", "差旅费用", "科目"}, // 采购类别判不出 → 退到科目
		{"", "裁判系统赔款", "裁判系统相关", "科目"},
		{"其他", "技术组物资", "", ""}, // 都判不出
		{"", "", "", ""},
	}
	for _, c := range cases {
		text, src := materialTypeText(cfg, c.category, c.subject)
		if text != c.want || !strings.Contains(src, c.src) {
			t.Errorf("materialTypeText(%q,%q) = %q/%q, want %q/%q",
				c.category, c.subject, text, src, c.want, c.src)
		}
	}
}

// TestResolveGroup 项目组以采购申请表为准，并对不一致给出告警文案。
func TestResolveGroup(t *testing.T) {
	index := map[string]purchaseRequestRow{
		"202609070001": {ProjectGroup: "无人机组"},
		"202609080001": {ProjectGroup: ""},
	}
	if g, note := resolveGroup("机械组", "202609070001", index, false); g != "无人机组" || !strings.Contains(note, "不一致") {
		t.Errorf("应改用采购申请表的项目组并告警，实际 %q / %q", g, note)
	}
	if g, note := resolveGroup("无人机组", "202609070001", index, false); g != "无人机组" || note != "" {
		t.Errorf("一致时不该有告警，实际 %q / %q", g, note)
	}
	if g, note := resolveGroup("机械组", "202609070001", index, true); g != "机械组" || note != "" {
		t.Errorf("-group-from-ledger 时应保留收支表的项目组，实际 %q / %q", g, note)
	}
	if g, _ := resolveGroup("机械组", "查不到", index, false); g != "机械组" {
		t.Errorf("对不上申请编号时应退回收支表的项目组，实际 %q", g)
	}
	if g, _ := resolveGroup("机械组", "202609080001", index, false); g != "机械组" {
		t.Errorf("采购申请表项目组为空时应退回收支表，实际 %q", g)
	}
}

// TestURLText 申请编号两种单元格形态（单对象 / 数组）。
func TestURLText(t *testing.T) {
	if got := urlText(json.RawMessage(`{"link":"http://x","text":"202609070001"}`)); got != "202609070001" {
		t.Errorf("urlText(单对象) = %q", got)
	}
	if got := urlText(json.RawMessage(`[{"text":"202609070002"}]`)); got != "202609070002" {
		t.Errorf("urlText(数组) = %q", got)
	}
	if got := urlText(json.RawMessage(`null`)); got != "" {
		t.Errorf("urlText(null) = %q", got)
	}
}

// TestRenderBackfillFormAttachments 附件只有在真的转存出 file code 时才写。
func TestRenderBackfillFormAttachments(t *testing.T) {
	cfg := backfillCfg()
	ctrl := func(k string) string { return cfg.Control(config.RoleInvoiceCollect, k) }

	// ① 2026-11-30 起发票审批单没有「付款记录」控件：即使有截图也不写它。
	form, _, notes := renderBackfillForm(cfg, nil, backfillFormInput{
		BuyerUserID: "u1", Group: "视觉组", Note: "x | y ×1",
		WithAttachments: true, RawScreenshotCount: 2, PayCodes: []string{"code1"},
		TransferNotes: []string{"付款记录：第 1 张下载失败（boom）"},
	}, nil)
	for _, f := range form {
		if f["id"] == ctrl("payment_att") {
			t.Error("发票审批单已删「付款记录」控件，不应再写它")
		}
	}
	if !strings.Contains(strings.Join(notes, "\n"), "下载失败") {
		t.Errorf("转存失败理由被吞了: %v", notes)
	}

	// ② 发票附件转存成功 → 写 attachmentV2
	form2, prefilled2, _ := renderBackfillForm(cfg, nil, backfillFormInput{
		BuyerUserID: "u1", Group: "视觉组", Note: "x | y ×1",
		WithAttachments: true, InvoiceCodes: []string{"inv1"}, RawInvoiceCount: 1,
	}, nil)
	var found bool
	for _, f := range form2 {
		if f["id"] == ctrl("invoice_att") {
			found = true
		}
		if f["id"] == ctrl("payment_att") {
			t.Error("不应该写「付款记录」控件")
		}
	}
	if !found {
		t.Errorf("发票转存成功时应写「发票」控件：%v / %v", form2, prefilled2)
	}

	// ③ 没加 -attachments 且表格里确实有附件 → 提示一句
	_, _, notes3 := renderBackfillForm(cfg, nil, backfillFormInput{
		BuyerUserID: "u1", Group: "视觉组", Note: "x | y ×1",
		RawInvoiceCount: 3,
	}, nil)
	if !strings.Contains(strings.Join(notes3, "\n"), "-attachments") {
		t.Errorf("应提示没转存附件: %v", notes3)
	}
}

// TestPersonAndAttachmentParsers 守住多维表格单元格的取值形态
// （人员列默认给 open_id；附件列给 file_token）。
func TestPersonAndAttachmentParsers(t *testing.T) {
	id, name := personOfField(json.RawMessage(
		`[{"id":"ou_aaa","name":"王润博","en_name":"W"}]`))
	if id != "ou_aaa" || name != "王润博" {
		t.Errorf("personOfField = %q/%q", id, name)
	}
	if id, _ := personOfField(json.RawMessage(`null`)); id != "" {
		t.Error("null 人员列应返回空")
	}
	toks := attachmentTokens(json.RawMessage(
		`[{"file_token":"tok1","name":"a.jpg","type":"image/jpeg"},{"file_token":"tok2"}]`))
	if strings.Join(toks, ",") != "tok1,tok2" {
		t.Errorf("attachmentTokens = %v", toks)
	}
	if toks := attachmentTokens(nil); len(toks) != 0 {
		t.Errorf("空单元格不应产生 token: %v", toks)
	}
}

func ids(rows []ledgerBackfillRow) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.RecordID)
	}
	return out
}
