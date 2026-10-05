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
		"视觉组":  "od-00000000000000000000000000000000",
		"硬件组":  "od-11111111111111111111111111111111",
		"重装组":  "od-22222222222222222222222222222222",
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
		"只有品名":                        "只有品名-采购审批",
		"没有数量 | 大力马绳与皮筋":            "大力马绳与皮筋-采购审批",
		"":                            "",
		"   ":                         "",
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

// TestRenderBackfillFormAttachments 附件只有在真的转存出 file code 时才写。
func TestRenderBackfillFormAttachments(t *testing.T) {
	cfg := backfillCfg()
	ctrl := func(k string) string { return cfg.Control(config.RoleInvoiceCollect, k) }

	// ① 表格里有截图但转存全失败 → 不写控件，理由保留
	form, _, notes := renderBackfillForm(cfg, nil, backfillFormInput{
		BuyerUserID: "u1", Group: "视觉组", Note: "x | y ×1",
		WithAttachments: true, RawScreenshotCount: 2,
		TransferNotes: []string{"付款记录：第 1 张下载失败（boom）"},
	}, nil)
	for _, f := range form {
		if f["id"] == ctrl("payment_att") {
			t.Error("转存失败时不应写「付款记录」控件")
		}
	}
	if !strings.Contains(strings.Join(notes, "\n"), "下载失败") {
		t.Errorf("转存失败理由被吞了: %v", notes)
	}

	// ② 转存成功 → 写 attachmentV2
	form2, prefilled2, _ := renderBackfillForm(cfg, nil, backfillFormInput{
		BuyerUserID: "u1", Group: "视觉组", Note: "x | y ×1",
		WithAttachments: true, PayCodes: []string{"code1"}, RawScreenshotCount: 1,
	}, nil)
	var found bool
	for _, f := range form2 {
		if f["id"] == ctrl("payment_att") {
			found = true
			if v, _ := f["value"].([]string); len(v) != 1 || v[0] != "code1" {
				t.Errorf("付款记录 value = %v", f["value"])
			}
		}
	}
	if !found {
		t.Errorf("转存成功时应写「付款记录」控件：%v / %v", form2, prefilled2)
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
