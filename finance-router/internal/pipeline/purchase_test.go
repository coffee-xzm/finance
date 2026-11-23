package pipeline

import (
	"strings"
	"testing"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
)

func TestInstanceCodeFromSourceID(t *testing.T) {
	// 实测值：base64 解码后第二段是 <实例code>-<序号>。
	// 原文：7685702934683798758:1D251D53-F15F-4154-A262-FE9B7441A81B-1:fb20…:1
	const sid = "NzY4NTcwMjkzNDY4Mzc5ODc1ODoxRDI1MUQ1My1GMTVGLTQxNTQtQTI2Mi1GRTlCNzQ0MUE4MUItMTpmYjIwZWJhZDJhNjhmNDI1YTZiNjNlZjQyNDMwOTBiMTox"
	got := instanceCodeFromSourceID(sid)
	want := "1D251D53-F15F-4154-A262-FE9B7441A81B"
	if got != want {
		t.Errorf("instanceCodeFromSourceID = %q, want %q", got, want)
	}
	if instanceCodeFromSourceID("not-base64!!") != "" {
		t.Error("非法 base64 应返回空")
	}
	if instanceCodeFromSourceID("") != "" {
		t.Error("空串应返回空")
	}
}

func TestParseFieldList(t *testing.T) {
	raw := []byte(`[[
	  {"id":"a","name":"名称","type":"input","value":"测试"},
	  {"id":"b","name":"金额","type":"amount","value":234},
	  {"id":"c","name":"数量","type":"number","value":23},
	  {"id":"d","name":"规格","type":"input","value":"3mm"}
	]]`)
	items := parseFieldList(raw)
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	it := items[0]
	if it.Name != "测试" || it.Amount != 234 || it.Qty != 23 || it.Spec != "3mm" {
		t.Errorf("解析结果不对: %+v", it)
	}
}

// TestParseFieldListMulti 「多条费用明细 → 多行流水」的解析基础：
// 每条明细都要独立解析出来（RunPurchase 会为每条各写一行）。
func TestParseFieldListMulti(t *testing.T) {
	raw := []byte(`[
	  [
	    {"name":"名称","type":"input","value":"摩擦轮"},
	    {"name":"金额","type":"amount","value":100},
	    {"name":"数量","type":"number","value":1}
	  ],
	  [
	    {"name":"名称","type":"input","value":"轴承"},
	    {"name":"规格","type":"input","value":"608"},
	    {"name":"金额","type":"amount","value":40.5}
	  ]
	]`)
	items := parseFieldList(raw)
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2", len(items))
	}
	if items[0].Name != "摩擦轮" || items[0].Amount != 100 {
		t.Errorf("第一条明细解析错误: %+v", items[0])
	}
	if items[1].Name != "轴承" || items[1].Amount != 40.5 || items[1].Spec != "608" {
		t.Errorf("第二条明细解析错误: %+v", items[1])
	}
}

func TestStrAndFloatVal(t *testing.T) {
	if strVal([]byte(`"重装组"`)) != "重装组" {
		t.Error("字符串取值失败")
	}
	if strVal([]byte(`42`)) != "42" {
		t.Error("数值应转成字符串")
	}
	if floatVal([]byte(`234`)) != 234 {
		t.Error("数值取值失败")
	}
	if floatVal([]byte(`"234.5"`)) != 234.5 {
		t.Error("字符串数值应可解析")
	}
}

func TestLedgerNote(t *testing.T) {
	info := &purchaseInfo{ProjectName: "弧轮云台"}
	it := purchaseItem{Name: "摩擦轮", Spec: "M3", Qty: 2}
	if got := ledgerNote(info, it); got != "弧轮云台 ｜ 摩擦轮(M3) ×2" {
		t.Errorf("ledgerNote = %q", got)
	}
}

// TestBuildLedgerFields 锁住"采购明细 → 收支表一行"的字段契约：
// 科目按项目组规则、日期取审批完成时间、回链是数组、进度初始为待办、
// 关联人 = 采购审批的提交人（人员字段，open_id）。
func TestBuildLedgerFields(t *testing.T) {
	cfg := &config.Config{}
	cfg.Dict = config.DefaultDict()
	info := &purchaseInfo{
		InstanceCode: "P-1",
		ProjectGroup: "重装组", // 不在 tech_groups → 项目组物资
		ProjectName:  "弧轮云台",
		ApplicantOID: "ou_x", // 提交人 open_id → 关联人
	}
	it := purchaseItem{Name: "摩擦轮", Spec: "M3", Qty: 2, Amount: 234}
	f := buildLedgerFields(cfg, info, it, "https://applink/x", "recMirror", 1789800000000)

	if cfg.Field("ledger", "related_user") != "关联人" {
		t.Errorf("字典里「关联人」列名应为 关联人，实际 %q", cfg.Field("ledger", "related_user"))
	}
	if arr, ok := f[cfg.Field("ledger", "related_user")].([]map[string]any); !ok ||
		len(arr) != 1 || arr[0]["id"] != "ou_x" {
		t.Errorf("关联人（人员字段）应是提交人 open_id，实际 %#v", f[cfg.Field("ledger", "related_user")])
	}

	if f[cfg.Field("ledger", "direction")] != "支出" {
		t.Error("收支方向应为 支出")
	}
	if f[cfg.Field("ledger", "subject")] != "项目组物资" {
		t.Errorf("科目 = %v，重装组应为项目组物资", f[cfg.Field("ledger", "subject")])
	}
	// 金额 = 表单里的「金额」原值（用户 2026-10-12 更正：它是**总价**）：234
	if f[cfg.Field("ledger", "amount")] != 234.0 {
		t.Errorf("金额 = %v，应直接照抄表单金额 234（总价，不再乘数量）", f[cfg.Field("ledger", "amount")])
	}
	if f[cfg.Field("ledger", "invoice_progress")] != "待办" {
		t.Errorf("进度初值 = %v", f[cfg.Field("ledger", "invoice_progress")])
	}
	if got, ok := f[cfg.Field("ledger", "purchase_link")].([]string); !ok || len(got) != 1 || got[0] != "recMirror" {
		t.Errorf("单向关联应写 record_id 数组，实际 %#v", f[cfg.Field("ledger", "purchase_link")])
	}
	if f[cfg.Field("ledger", "occurred_at")] != int64(1789800000000) {
		t.Errorf("发生日期应取完成时间(ms)，实际 %v", f[cfg.Field("ledger", "occurred_at")])
	}
	if link, ok := f[cfg.Field("ledger", "apply_link")].(map[string]string); !ok || link["link"] == "" {
		t.Errorf("关联申请单ID 应是 {link,text}，实际 %#v", f[cfg.Field("ledger", "apply_link")])
	}

	// 技术组四组 → 技术组物资
	info2 := &purchaseInfo{InstanceCode: "P-2", ProjectGroup: "视觉组"}
	f2 := buildLedgerFields(cfg, info2, it, "", "", 0)
	if f2[cfg.Field("ledger", "subject")] != "技术组物资" {
		t.Errorf("视觉组科目 = %v，应为技术组物资", f2[cfg.Field("ledger", "subject")])
	}
	if _, ok := f2[cfg.Field("ledger", "occurred_at")]; ok {
		t.Error("没有完成时间时不应写发生日期")
	}
	// 拿不到提交人 open_id 时不写「关联人」（写空值会得到一行空白人员，不如留空给人填）
	if _, ok := f2[cfg.Field("ledger", "related_user")]; ok {
		t.Error("没有提交人 open_id 时不应写关联人")
	}
}

// TestBuildRequestFields 锁住"采购 → 27采购申请表一行"的字段契约（对齐参考表 tbllUFPS…）。
func TestBuildRequestFields(t *testing.T) {
	cfg := &config.Config{}
	cfg.Dict = config.DefaultDict()
	info := &purchaseInfo{
		InstanceCode: "P-9", ApprovalName: "采购审批 - 27Test", Status: "APPROVED",
		ApplicantOID: "ou_x", ApplicantDept: "视觉组",
		ProjectName: "测试", Category: "其他", ProjectGroup: "电控组",
		StartTimeMS: 111, FinishTimeMS: 222,
	}
	it := purchaseItem{Name: "213", Spec: "M3", Amount: 234, Qty: 5}
	f := buildRequestFields(cfg, info, it, "https://applink/x")

	checks := map[string]any{
		cfg.Field("purchase", "source_id"):      "P-9",
		cfg.Field("purchase", "apply_status"):   "已通过",
		cfg.Field("purchase", "flow"):           "采购审批 - 27Test",
		cfg.Field("purchase", "project_name"):   "测试",
		cfg.Field("purchase", "category"):       "其他",
		cfg.Field("purchase", "group"):          "电控组", // 2026-09-29 新增
		cfg.Field("purchase", "applicant_dept"): "视觉组",
		cfg.Field("purchase", "detail_name"):    "213",
		cfg.Field("purchase", "detail_amount"):  234.0,
		cfg.Field("purchase", "start_time"):     int64(111),
		cfg.Field("purchase", "finish_time"):    int64(222),
	}
	for k, want := range checks {
		if f[k] != want {
			t.Errorf("%s = %v, want %v", k, f[k], want)
		}
	}
	// 用户 2026-09-19 删掉的 4 列：写进去会让整行创建失败（字段不存在），必须不再出现。
	for _, k := range []string{"detail_spec", "detail_currency", "handler", "node"} {
		if _, ok := f[cfg.Field("purchase", k)]; ok {
			t.Errorf("不应再写已删除的列 %s", cfg.Field("purchase", k))
		}
	}
	if cfg.Field("purchase", "detail_spec") != "" || cfg.Field("purchase", "detail_currency") != "" {
		t.Error("字典里不该再保留已删除列的映射（detail_spec / detail_currency）")
	}
	if arr, ok := f[cfg.Field("purchase", "applicant")].([]map[string]any); !ok ||
		len(arr) != 1 || arr[0]["id"] != "ou_x" {
		t.Errorf("发起人（人员字段）格式不对: %#v", f[cfg.Field("purchase", "applicant")])
	}
	if _, ok := f[cfg.Field("purchase", "image")]; ok {
		t.Error("商品图片本轮应留空（审批附件直链 24h 失效）")
	}
}

// 按控件 id 取出表单里的一项，便于断言（表单是 []map[string]any）。
func formItem(t *testing.T, form []map[string]any, id string) map[string]any {
	t.Helper()
	for _, f := range form {
		if f["id"] == id {
			return f
		}
	}
	return nil
}

// TestBuildInvoiceForm 锁住"代建 27发票收集"的预填契约：
// 购买人 / 物资所属部门 / 名称（名称 = <费用明细的名称> + 后缀「-采购审批」）。
func TestBuildInvoiceForm(t *testing.T) {
	cfg := &config.Config{}
	cfg.Dict = config.DefaultDict()
	info := &purchaseInfo{
		InstanceCode: "P-9", ProjectGroup: "视觉组", ProjectName: "测试",
		ApplicantID: "u_probe01",
		Items:       []purchaseItem{{Name: "QWER", Amount: 23, Qty: 4}},
	}
	depts := map[string]string{"视觉组": "od-00000000000000000000000000000000"}

	form, notes := buildInvoiceForm(cfg, info, depts, nil)
	if len(form) != 3 {
		t.Fatalf("表单应预填 3 项（购买人/部门/名称），实际 %d: %#v", len(form), form)
	}

	buyer := formItem(t, form, cfg.Control(config.RoleInvoiceCollect, "buyer"))
	if buyer == nil || buyer["type"] != "contact" {
		t.Fatalf("购买人控件缺失或类型不对: %#v", buyer)
	}
	if got := buyer["value"].([]string); len(got) != 1 || got[0] != "u_probe01" {
		t.Errorf("购买人 = %#v", buyer["value"])
	}

	dept := formItem(t, form, cfg.Control(config.RoleInvoiceCollect, "departments"))
	if dept == nil || dept["type"] != "department" {
		t.Fatalf("物资所属部门控件缺失或类型不对: %#v", dept)
	}

	name := formItem(t, form, cfg.Control(config.RoleInvoiceCollect, "name"))
	if name == nil {
		t.Fatal("「名称」控件未预填")
	}
	if name["type"] != "input" {
		t.Errorf("「名称」类型 = %v，应为 input", name["type"])
	}
	if name["value"] != "QWER-采购审批" {
		t.Errorf("「名称」= %v，应为 QWER-采购审批（取费用明细名称，不是项目名称）", name["value"])
	}
	if len(notes) != 3 {
		t.Errorf("说明条数 = %d，want 3: %#v", len(notes), notes)
	}
}

// TestInvoiceNameMultiDetails 多条费用明细 → 名称拼成一个值（去重、去空）。
func TestInvoiceNameMultiDetails(t *testing.T) {
	cfg := &config.Config{Dict: config.DefaultDict()}
	got := invoiceName(cfg, &purchaseInfo{Items: []purchaseItem{
		{Name: "QWER"}, {Name: " 摩擦轮 "}, {Name: "QWER"}, {Name: ""},
	}})
	if got != "QWER,摩擦轮-采购审批" {
		t.Errorf("名称 = %q，应为 QWER,摩擦轮-采购审批", got)
	}
}

// TestBuildInvoiceFormNameOptional 「名称」是选填：拿不到费用明细名称、或后缀被配成空串时，
// 宁可不写该控件，也不写「-采购审批」这种半截值。
func TestBuildInvoiceFormNameOptional(t *testing.T) {
	cfg := &config.Config{}
	cfg.Dict = config.DefaultDict()
	id := cfg.Control(config.RoleInvoiceCollect, "name")

	// ① 费用明细没有名称 → 不写（注意：项目名称有值也不顶用）
	form, _ := buildInvoiceForm(cfg, &purchaseInfo{
		ProjectGroup: "视觉组", ProjectName: "测试", ApplicantID: "u1"}, nil, nil)
	if formItem(t, form, id) != nil {
		t.Error("费用明细名称为空时不应写「名称」")
	}
	if got := invoiceName(cfg, &purchaseInfo{ProjectName: "测试", Items: []purchaseItem{{Name: "  "}}}); got != "" {
		t.Errorf("空白明细名称应返回空串，实际 %q", got)
	}

	// ② 后缀配成空串 → 只填明细名称，不加后缀
	cfg.Dict.PurchaseToInvoice.NameSuffix = ""
	form2, _ := buildInvoiceForm(cfg, &purchaseInfo{
		ProjectGroup: "视觉组", Items: []purchaseItem{{Name: "QWER"}}}, nil, nil)
	name2 := formItem(t, form2, id)
	if name2 == nil || name2["value"] != "QWER" {
		t.Errorf("后缀为空时「名称」应为 QWER，实际 %#v", name2)
	}
	if got := invoiceName(cfg, &purchaseInfo{Items: []purchaseItem{{Name: "QWER"}}}); got != "QWER" {
		t.Errorf("后缀为空时名称 = %q，应为 QWER", got)
	}
}

// TestBuildInvoiceFormMaterialAndFundSource 锁住 2026-10-16 补上的两项预填：
// 「物资种类」← 采购类别、「资金来源」← 流水登记单的金额来源。
//
// 起因：线上代建**只**预填购买人/部门/名称，这两项一直是空的 —— 实测 34 行
// 「报销核对」里 12 行「物资种类」空着，全是待提交的代建单。
func TestBuildInvoiceFormMaterialAndFundSource(t *testing.T) {
	cfg := &config.Config{Dict: config.DefaultDict()}
	mtID := cfg.Control(config.RoleInvoiceCollect, "material_type")
	fsID := cfg.Control(config.RoleInvoiceCollect, "fund_source")

	// ① 判得出：机械成品件 → 机械外购件；学校报销 → 流动资金
	form, notes := buildInvoiceForm(cfg, &purchaseInfo{
		ProjectGroup: "视觉组", ApplicantID: "u1",
		Category: "机械成品件", LedgerFundSource: "学校报销",
	}, map[string]string{"视觉组": "od-0"}, nil)

	mt := formItem(t, form, mtID)
	if mt == nil {
		t.Fatalf("「物资种类」未预填：%#v", form)
	}
	if mt["type"] != "radioV2" {
		t.Errorf("「物资种类」类型 = %v，应为 radioV2", mt["type"])
	}
	if want := cfg.OptionValue(config.RoleInvoiceCollect, "物资种类", "机械外购件"); mt["value"] != want {
		t.Errorf("「物资种类」= %v，应为 %v（选项 value）", mt["value"], want)
	}

	fs := formItem(t, form, fsID)
	if fs == nil {
		t.Fatalf("「资金来源」未预填：%#v", form)
	}
	if want := cfg.OptionValue(config.RoleInvoiceCollect, "资金来源", "流动资金"); fs["value"] != want {
		t.Errorf("「资金来源」= %v，应为 %v（选项 value）", fs["value"], want)
	}
	joined := strings.Join(notes, " ")
	if !strings.Contains(joined, "物资种类 = 机械外购件") || !strings.Contains(joined, "资金来源 = 流动资金") {
		t.Errorf("说明里应写明映射来源，实际: %v", notes)
	}

	// ② 判不出：采购类别=其他 / 金额来源不认识 → 宁留空，并留下说明
	form2, notes2 := buildInvoiceForm(cfg, &purchaseInfo{
		ProjectGroup: "视觉组", ApplicantID: "u1",
		Category: "其他", LedgerFundSource: "不知从哪来的钱",
	}, map[string]string{"视觉组": "od-0"}, nil)
	if formItem(t, form2, mtID) != nil {
		t.Error("「采购类别=其他」不该猜出一个物资种类")
	}
	if formItem(t, form2, fsID) != nil {
		t.Error("金额来源没有映射时不该猜出一个资金来源")
	}
	joined2 := strings.Join(notes2, " ")
	if !strings.Contains(joined2, "其他") || !strings.Contains(joined2, "不知从哪来的钱") {
		t.Errorf("判不出时应在说明里写明原因，实际: %v", notes2)
	}

	// ③ 一个来源都没有（如没读登记单）→ 不写该控件、也不产生噪音说明
	form3, notes3 := buildInvoiceForm(cfg, &purchaseInfo{
		ProjectGroup: "视觉组", ApplicantID: "u1"}, map[string]string{"视觉组": "od-0"}, nil)
	if formItem(t, form3, mtID) != nil || formItem(t, form3, fsID) != nil {
		t.Error("没有采购类别/金额来源时不该预填这两项")
	}
	for _, n := range notes3 {
		if strings.Contains(n, "物资种类") || strings.Contains(n, "资金来源") {
			t.Errorf("来源为空时不该有这两项的说明: %q", n)
		}
	}
}

// TestLedgerAmount 金额口径：采购表单里的「金额」**就是总价**，流水行直接照抄。
//
// ★ 2026-10-12 用户更正（推翻 2026-09-21 的"单价×数量"）：焊锡那笔表单金额 31.45
//
//	就是总价，数量 2 只是信息 —— 旧口径会写成 62.90，把账记大一倍。
func TestLedgerAmount(t *testing.T) {
	cases := []struct {
		name string
		it   purchaseItem
		want float64
	}{
		{"总价照抄（数量 2）", purchaseItem{Amount: 31.45, Qty: 2}, 31.45},
		{"数量为 1", purchaseItem{Amount: 48.4, Qty: 1}, 48.4},
		{"数量缺失", purchaseItem{Amount: 27.6}, 27.6},
		{"数量为 0", purchaseItem{Amount: 27.6, Qty: 0}, 27.6},
		{"数量为负", purchaseItem{Amount: 27.6, Qty: -3}, 27.6},
		{"整数总价", purchaseItem{Amount: 23, Qty: 4}, 23},
	}
	for _, c := range cases {
		if got := ledgerAmount(c.it); got != c.want {
			t.Errorf("%s: ledgerAmount(%+v) = %v, want %v", c.name, c.it, got, c.want)
		}
	}

	// 流水行的「🔗 金额」必须等于表单金额本身（不再乘数量）
	cfg := &config.Config{}
	cfg.Dict = config.DefaultDict()
	info := &purchaseInfo{ProjectGroup: "硬件组", ProjectName: "耗材"}
	f := buildLedgerFields(cfg, info, purchaseItem{Name: "焊锡", Amount: 31.45, Qty: 2}, "", "", 0)
	if got := f[cfg.Field("ledger", "amount")]; got != 31.45 {
		t.Errorf("流水行金额 = %v, want 31.45（表单金额=总价）", got)
	}
}

// TestParseFieldListNewChildNames 2026-10-13 表单把费用明细的子控件改名成
// 「名称（标注数量，如：轴承*3）」「金额（总价）」—— 解析必须仍然认得出，
// 而且**不能**把名称里的「数量」当成数量列（那会让数量凭空冒出来）。
func TestParseFieldListNewChildNames(t *testing.T) {
	raw := []byte(`[[
	  {"id":"a","name":"名称（标注数量，如：轴承*3）","type":"input","value":"轴承*3"},
	  {"id":"b","name":"金额（总价）","type":"amount","value":88.5}
	]]`)
	items := parseFieldList(raw)
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	if items[0].Name != "轴承*3" || items[0].Amount != 88.5 {
		t.Errorf("新子控件名解析错误: %+v", items[0])
	}
	if items[0].Qty != 0 {
		t.Errorf("「名称（标注数量…）」不该被当成数量列，Qty = %v", items[0].Qty)
	}
}

// TestFirstString 锁住"控件值的多种形态"——多维表格关联控件的值可能包成
// 对象/数组，只认纯字符串会静默读空（2026-10-13 采购审批换成关联控件）。
func TestFirstString(t *testing.T) {
	cases := []struct{ raw, want string }{
		{`"步兵组"`, "步兵组"},
		{`42`, "42"},
		{`[{"text":"飞镖组"}]`, "飞镖组"},
		{`[{"name":"拉簧"}]`, "拉簧"},
		{`[{"open_id":"ou_x"}]`, "ou_x"},
		{`["u7x2k9qz"]`, "u7x2k9qz"},
		{`["步兵组"]`, "步兵组"},
		{`{"text":"步兵组"}`, "步兵组"},
		{`{"value":[{"text":"步兵组"}]}`, "步兵组"},
		{`{"options":[{"name":"飞镖组"}]}`, "飞镖组"},
		{`{}`, ""},
	}
	for _, c := range cases {
		if got := firstString([]byte(c.raw)); got != c.want {
			t.Errorf("firstString(%s) = %q, want %q", c.raw, got, c.want)
		}
	}
}

// TestParsePurchaseNewLinkedForm 锁住 2026-10-13 新采购表单的解析：
// 「所属项目组」「项目名称」是多维表格关联控件（radioV2），
// 「项目审批负责人」是 contact 控件（给的是用户 ID，写表前要换 open_id）。
func TestParsePurchaseNewLinkedForm(t *testing.T) {
	form := `[
	  {"id":"w1","name":"所属项目组","type":"radioV2","value":"哨兵组"},
	  {"id":"w2","name":"采购类别","type":"radioV2","value":"机械成品件"},
	  {"id":"w3","name":"项目名称","type":"radioV2","value":"小弹丸三摩擦发射机构"},
	  {"id":"w4","name":"项目审批负责人","type":"contact","value":["u_probe01"]},
	  {"id":"w5","name":"费用明细","type":"fieldList","value":[[
	     {"id":"w5a","name":"名称（标注数量，如：轴承*3）","type":"input","value":"2006 摩擦轮"},
	     {"id":"w5b","name":"金额（总价）","type":"amount","value":105}
	  ]]}
	]`
	info, err := parsePurchase(&feishu.InstanceDetail{
		InstanceCode: "C-1", SerialNumber: "202610130006", Status: "APPROVED", Form: form,
	})
	if err != nil {
		t.Fatalf("parsePurchase 失败: %v", err)
	}
	if info.ProjectGroup != "哨兵组" {
		t.Errorf("所属项目组 = %q", info.ProjectGroup)
	}
	if info.ProjectName != "小弹丸三摩擦发射机构" {
		t.Errorf("项目名称 = %q", info.ProjectName)
	}
	if info.ProjectApproverID != "u_probe01" {
		t.Errorf("项目审批负责人原始 ID = %q", info.ProjectApproverID)
	}
	if len(info.Items) != 1 || info.Items[0].Name != "2006 摩擦轮" || info.Items[0].Amount != 105 {
		t.Errorf("明细解析错误: %+v", info.Items)
	}

	// 写采购申请表：负责人只能用解析出来的 open_id（原始 user_id 不许写进人员列）。
	cfg := &config.Config{}
	cfg.Dict = config.DefaultDict()
	if _, ok := buildRequestFields(cfg, info, info.Items[0], "")[cfg.Field("purchase", "approver")]; ok {
		t.Error("还没解析出 open_id 时不该写「项目审批负责人」")
	}
	info.ApproverOpenID = "ou_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	f := buildRequestFields(cfg, info, info.Items[0], "")
	arr, ok := f[cfg.Field("purchase", "approver")].([]map[string]any)
	if !ok || len(arr) != 1 || arr[0]["id"] != "ou_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Errorf("项目审批负责人（人员字段）格式不对: %#v", f[cfg.Field("purchase", "approver")])
	}
	if cfg.Field("purchase", "group") != "所属项目组" || cfg.Field("purchase", "approver") != "项目审批负责人" {
		t.Errorf("字典里的列名没跟上新表单: group=%q approver=%q",
			cfg.Field("purchase", "group"), cfg.Field("purchase", "approver"))
	}
}

// TestParseFieldListPerItemImages 2026-10-14 用户口径：商品图片与明细绑定。
//
// 表单把「商品图片（只能填一张）」挪进了费用明细 → 每条明细各带自己的图，
// 解析必须逐条挂到 purchaseItem.Images 上（否则图片会全部落到第一行）。
func TestParseFieldListPerItemImages(t *testing.T) {
	raw := []byte(`[
	  [
	    {"id":"a","name":"名称（标注数量，如：轴承*3）","type":"input","value":"轴承*3"},
	    {"id":"b","name":"金额（总价）","type":"amount","value":24},
	    {"id":"c","name":"商品图片（只能填一张）","type":"attachmentV2",
	     "value":["https://x/1.png"]}
	  ],
	  [
	    {"id":"a","name":"名称（标注数量，如：轴承*3）","type":"input","value":"运费"},
	    {"id":"b","name":"金额（总价）","type":"amount","value":5},
	    {"id":"c","name":"商品图片（只能填一张）","type":"attachmentV2",
	     "value":["https://x/2a.png","https://x/2b.png"]}
	  ]
	]`)
	items := parseFieldList(raw)
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2", len(items))
	}
	if len(items[0].Images) != 1 || items[0].Images[0] != "https://x/1.png" {
		t.Errorf("第 1 条明细的图不对: %v", items[0].Images)
	}
	if len(items[1].Images) != 2 {
		t.Errorf("第 2 条明细应解析出 2 张（违反规则的单要能被检查出来）: %v", items[1].Images)
	}
}

// TestCheckItemImageOverflow 一条明细只能填一张：多了就列出来（服务据此退回）。
func TestCheckItemImageOverflow(t *testing.T) {
	info := &purchaseInfo{Items: []purchaseItem{
		{Name: "轴承", Images: []string{"u1"}},
		{Name: "运费", Images: []string{"u1", "u2"}},
		{Name: "垫片"},
	}}
	over := CheckItemImageOverflow(info)
	if len(over) != 1 {
		t.Fatalf("只该有 1 条明细超标，得到 %d：%+v", len(over), over)
	}
	if over[0].Index != 2 || over[0].Count != 2 || over[0].Name != "运费" {
		t.Errorf("超标明细定位不对: %+v", over[0])
	}
	// 合规的单不报
	ok := &purchaseInfo{Items: []purchaseItem{{Name: "轴承", Images: []string{"u1"}}}}
	if got := CheckItemImageOverflow(ok); len(got) != 0 {
		t.Errorf("合规的单不该报超标: %+v", got)
	}
}

// TestRowImages 图片跟着明细走：第 N 条明细的图只写第 N 行。
//
// 老实例（图片是整单一个顶层控件）没有明细级图片 → 退回旧行为：整单的图挂第一行。
func TestRowImages(t *testing.T) {
	info := &purchaseInfo{
		Images: []string{"整单-1"}, // 老表单形态
		Items: []purchaseItem{
			{Name: "A", Images: []string{"A-1"}},
			{Name: "B", Images: []string{"B-1", "B-2"}},
			{Name: "C"},
		},
	}
	if got := rowImages(info, info.Items[0], 0); len(got) != 1 || got[0] != "A-1" {
		t.Errorf("第 1 行应挂自己的图: %v", got)
	}
	if got := rowImages(info, info.Items[1], 1); len(got) != 2 || got[0] != "B-1" {
		t.Errorf("第 2 行应挂自己的两张图: %v", got)
	}
	if got := rowImages(info, info.Items[2], 2); len(got) != 0 {
		t.Errorf("第 3 行没有图就不该挂: %v", got)
	}

	// 老实例：没有明细级图片 → 整单的图只挂第一行
	old := &purchaseInfo{Images: []string{"整单-1", "整单-2"},
		Items: []purchaseItem{{Name: "A"}, {Name: "B"}}}
	if got := rowImages(old, old.Items[0], 0); len(got) != 2 {
		t.Errorf("老实例整单的图应挂第一行: %v", got)
	}
	if got := rowImages(old, old.Items[1], 1); len(got) != 0 {
		t.Errorf("老实例第二行不该挂整单的图: %v", got)
	}
}

// TestBuildInvoiceFormCategoryCopyAndWorkingCapital 锁住 2026-11-23 的两条补充：
//  ① 「物资种类」：采购类别与发票单选项**同名**时照抄（视觉物资/机械外购件 这类）；
//  ② 「资金来源」：新登记表单没有「金额来源」→ 按「是否走流动资金」推，
//     是 → 流动资金；否 → 留空（个人/老师垫付分不清，用户口径不猜）。
func TestBuildInvoiceFormCategoryCopyAndWorkingCapital(t *testing.T) {
	cfg := &config.Config{Dict: config.DefaultDict()}
	mtID := cfg.Control(config.RoleInvoiceCollect, "material_type")
	fsID := cfg.Control(config.RoleInvoiceCollect, "fund_source")

	// ① 采购类别=视觉物资：不在映射表，但与「物资种类」选项同名 → 照抄
	form, notes := buildInvoiceForm(cfg, &purchaseInfo{
		ProjectGroup: "视觉组", ApplicantID: "u1", Category: "视觉物资",
	}, map[string]string{"视觉组": "od-0"}, nil)
	mt := formItem(t, form, mtID)
	if mt == nil {
		t.Fatalf("同名类别应照抄成「物资种类」，实际未预填：%#v", form)
	}
	if want := cfg.OptionValue(config.RoleInvoiceCollect, "物资种类", "视觉物资"); mt["value"] != want {
		t.Errorf("「物资种类」= %v，应为视觉物资的选项 value %v", mt["value"], want)
	}
	if !strings.Contains(strings.Join(notes, " "), "物资种类 = 视觉物资") {
		t.Errorf("说明里应写明照抄来源，实际: %v", notes)
	}

	// 「其他」不是选项 → 仍然留空（不猜）
	formOther, _ := buildInvoiceForm(cfg, &purchaseInfo{
		ProjectGroup: "视觉组", Category: "其他",
	}, map[string]string{"视觉组": "od-0"}, nil)
	if formItem(t, formOther, mtID) != nil {
		t.Error("采购类别=其他 不该猜出物资种类")
	}

	// ② 是否走流动资金=是 → 资金来源=流动资金
	form2, _ := buildInvoiceForm(cfg, &purchaseInfo{
		ProjectGroup: "视觉组", ApplicantID: "u1", WorkingCapital: "是",
	}, map[string]string{"视觉组": "od-0"}, nil)
	fs := formItem(t, form2, fsID)
	if fs == nil {
		t.Fatalf("走流动资金时应预填「资金来源」：%#v", form2)
	}
	if want := cfg.OptionValue(config.RoleInvoiceCollect, "资金来源", "流动资金"); fs["value"] != want {
		t.Errorf("「资金来源」= %v，应为流动资金的选项 value %v", fs["value"], want)
	}

	// 否 → 留空
	form3, _ := buildInvoiceForm(cfg, &purchaseInfo{
		ProjectGroup: "视觉组", ApplicantID: "u1", WorkingCapital: "否",
	}, map[string]string{"视觉组": "od-0"}, nil)
	if formItem(t, form3, fsID) != nil {
		t.Error("不走流动资金时应把「资金来源」留空（个人/老师垫付分不清）")
	}
}
