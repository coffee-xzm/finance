package pipeline

import (
	"context"
	"strings"
	"testing"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/store"
)

// mkEv 造一条证据。index 是"该槽位内的序号"，与 FileMeta.Index 同义。
func mkEv(slot, kind string, index int, invoiceNo string) store.Evidence {
	e := store.Evidence{Slot: slot, Kind: kind, IndexNo: index, LocalPNG: "files/x.png"}
	if invoiceNo != "" {
		e.InvoiceNo = invoiceNo
		e.InvoiceNoSrc = "exact"
	}
	return e
}

func cent(v int64) *int64 { return &v }

func mkInst(evs []store.Evidence, groups []store.DocGroup, depts []string) store.SyncInstance {
	return store.SyncInstance{
		Sub: store.Submission{
			InstanceCode: "INST-1", Status: "PENDING", Departments: depts,
			IsAlipay: "是",
		},
		Evidence: evs,
		Groups:   groups,
	}
}

// ★ 核心回归：一单多票时，每张票的订单/付款必须精确归属到**自己的那一行**。
//
// 曾经的 bug：分组只记槽位名，落表时每一行都挂上该实例的全部订单截图，
// 图片张冠李戴。这里用"两张票、各一张订单截图"把它钉住。
func TestPlanRowsAttributesEvidencePerGroup(t *testing.T) {
	evs := []store.Evidence{
		mkEv("发票文件", "invoice", 1, "INV-A"),
		mkEv("订单截图", "order", 1, ""),
		mkEv("发票文件", "invoice", 2, "INV-B"),
		mkEv("订单截图", "order", 2, ""),
	}
	groups := []store.DocGroup{
		{GroupIndex: 0, InvoiceNo: "INV-A", InvoiceEv: "发票文件:1",
			OrderEvs: []string{"订单截图:1"}, Matched: true,
			InvoiceTotalCent: cent(4890), SupportTotalCent: cent(4890)},
		{GroupIndex: 1, InvoiceNo: "INV-B", InvoiceEv: "发票文件:2",
			OrderEvs: []string{"订单截图:2"}, Matched: true,
			InvoiceTotalCent: cent(1000), SupportTotalCent: cent(1000)},
	}

	rows := planRows(mkInst(evs, groups, nil))
	if len(rows) != 2 {
		t.Fatalf("想要 2 行（一张发票一行），得到 %d", len(rows))
	}
	if rows[0].InvoiceNo != "INV-A" || rows[1].InvoiceNo != "INV-B" {
		t.Fatalf("行的发票号码不对: %q / %q", rows[0].InvoiceNo, rows[1].InvoiceNo)
	}
	if got := rows[0].OrderEvs[0].IndexNo; got != 1 {
		t.Errorf("行 0 的订单截图应是 #1，实际 #%d —— 图片会张冠李戴", got)
	}
	if got := rows[1].OrderEvs[0].IndexNo; got != 2 {
		t.Errorf("行 1 的订单截图应是 #2，实际 #%d", got)
	}
	if rows[0].Verdict != "一致" || rows[0].Problem != "" {
		t.Errorf("金额对上的组应判「一致」且无问题，得到 %q/%q", rows[0].Verdict, rows[0].Problem)
	}
	if rows[0].GroupIdx != 1 || rows[1].GroupIdx != 2 {
		t.Errorf("分组序号应从 1 起：%d / %d", rows[0].GroupIdx, rows[1].GroupIdx)
	}
}

// 幂等键必须区分同一实例的不同发票 —— 否则第二张票会覆盖第一张。
func TestRowKeySeparatesInvoicesOfOneInstance(t *testing.T) {
	a := rowKey("INST-1", "INV-A")
	b := rowKey("INST-1", "INV-B")
	if a == b {
		t.Fatal("同一实例的两张发票算出了同一个幂等键 —— 后一张会覆盖前一张")
	}
	// 发票号码缺失时退化成只用实例号（那种行是兜底行，一实例一行）
	if rowKey("INST-1", "") != rowKey("INST-1", "  ") {
		t.Error("空号码应归一化成同一个键")
	}
	if rowKey("INST-1", "") == b {
		t.Error("兜底行的键与有号码的行撞了")
	}
}

// 有单据没配上 → 整单进人工，不能自动通过。
//
// ★ 2026-10-13 起：整单只有一行时（= 只有一张发票），没配上的单据**图也要挂进这一行**
// —— 用户口径「多张订单截图与多张付款记录各放进一个格子」。
// 以前它们只出现在差异说明的一句话里，人想看图只能回审批单。
func TestPlanRowsLeftoverForcesManual(t *testing.T) {
	evs := []store.Evidence{
		mkEv("发票文件", "invoice", 1, "INV-A"),
		mkEv("订单截图", "order", 1, ""),
		mkEv("订单截图", "order", 2, ""), // 这张没配上
	}
	groups := []store.DocGroup{
		{GroupIndex: 0, InvoiceNo: "INV-A", InvoiceEv: "发票文件:1",
			OrderEvs: []string{"订单截图:1"}, Matched: true,
			InvoiceTotalCent: cent(4890), SupportTotalCent: cent(4890)},
	}
	inst := mkInst(evs, groups, nil)
	inst.Sub.Leftover = []string{"订单截图:2"}

	rows := planRows(inst)
	if len(rows) != 1 {
		t.Fatalf("想要 1 行，得到 %d", len(rows))
	}
	if rows[0].Verdict != "存疑" {
		t.Errorf("有没配上的单据时应判「存疑」，得到 %q", rows[0].Verdict)
	}
	if rows[0].Problem == "" {
		t.Error("必须记下问题原因，否则自动通过会把人该看的单吞掉")
	}
	if !strings.Contains(rows[0].Explain, "图已一并放进本行格子") {
		t.Errorf("差异说明里要说清「没配上的图已挂上」，得到 %q", rows[0].Explain)
	}
	if !rows[0].OnlyRow {
		t.Error("只有一个分组时应标 OnlyRow（附件按表单补齐要靠它）")
	}
	if n := len(rows[0].OrderEvs); n != 2 {
		t.Errorf("单行时没配上的订单截图也要挂上，得到 %d 张", n)
	}
}

// 反向护栏：多行（一单多票）时，没配上的单据**绝不能**塞进某一行 ——
// 那正是"图片张冠李戴"的老事故。
func TestPlanRowsMultiRowKeepsLeftoversOut(t *testing.T) {
	evs := []store.Evidence{
		mkEv("发票文件", "invoice", 1, "INV-A"),
		mkEv("发票文件", "invoice", 2, "INV-B"),
		mkEv("订单截图", "order", 1, ""),
		mkEv("付款记录", "payment", 1, ""), // 没配上
	}
	groups := []store.DocGroup{
		{GroupIndex: 0, InvoiceNo: "INV-A", InvoiceEv: "发票文件:1",
			OrderEvs: []string{"订单截图:1"}, Matched: true,
			InvoiceTotalCent: cent(100), SupportTotalCent: cent(100)},
		{GroupIndex: 1, InvoiceNo: "INV-B", InvoiceEv: "发票文件:2", Matched: true,
			InvoiceTotalCent: cent(200), SupportTotalCent: cent(200)},
	}
	inst := mkInst(evs, groups, nil)
	inst.Sub.Leftover = []string{"付款记录:1"}

	rows := planRows(inst)
	if len(rows) != 2 {
		t.Fatalf("想要 2 行，得到 %d", len(rows))
	}
	for i, r := range rows {
		if r.OnlyRow {
			t.Errorf("行 %d 不该标 OnlyRow（这不是单行实例）", i)
		}
		if len(r.PaymentEvs) != 0 {
			t.Errorf("行 %d 混进了没配上的付款图（张冠李戴）: %d 张", i, len(r.PaymentEvs))
		}
		if !strings.Contains(r.Explain, "没能配到任何发票") {
			t.Errorf("多行时没人归属的图要留在说明里提醒人工，行 %d = %q", i, r.Explain)
		}
	}
}

// 单行、且所有单据都配上了：结论「一致」，说明里不该出现"没配上"。
func TestPlanRowsSingleRowNoLeftover(t *testing.T) {
	evs := []store.Evidence{
		mkEv("发票文件", "invoice", 1, "INV-A"),
		mkEv("订单截图", "order", 1, ""),
		mkEv("订单截图", "order", 2, ""),
		mkEv("付款记录", "payment", 1, ""),
		mkEv("付款记录", "payment", 2, ""),
	}
	groups := []store.DocGroup{
		{GroupIndex: 0, InvoiceNo: "INV-A", InvoiceEv: "发票文件:1",
			OrderEvs:         []string{"订单截图:1", "订单截图:2"},
			PaymentEvs:       []string{"付款记录:1", "付款记录:2"},
			Matched:          true,
			InvoiceTotalCent: cent(12345), SupportTotalCent: cent(12345)},
	}
	rows := planRows(mkInst(evs, groups, nil))
	if len(rows) != 1 || !rows[0].OnlyRow {
		t.Fatalf("一张发票一行，得到 %d 行 OnlyRow=%v", len(rows), rows[0].OnlyRow)
	}
	if rows[0].Verdict != "一致" || rows[0].Problem != "" {
		t.Errorf("都对上了应判「一致」，得到 %q/%q", rows[0].Verdict, rows[0].Problem)
	}
	if len(rows[0].OrderEvs) != 2 || len(rows[0].PaymentEvs) != 2 {
		t.Errorf("两张订单 + 两张付款都要挂在这一行：%d/%d",
			len(rows[0].OrderEvs), len(rows[0].PaymentEvs))
	}
}

// 提交形态不合规 → 也要进人工。
func TestPlanRowsFormProblemForcesManual(t *testing.T) {
	evs := []store.Evidence{mkEv("发票文件", "invoice", 1, "INV-A")}
	groups := []store.DocGroup{{GroupIndex: 0, InvoiceNo: "INV-A", InvoiceEv: "发票文件:1",
		Matched: true, InvoiceTotalCent: cent(100), SupportTotalCent: cent(100)}}
	inst := mkInst(evs, groups, nil)
	inst.Sub.FormProblem = "FORM_NON_ALIPAY_ONE_EACH：非支付宝只允许 1 张发票，实际 2 张"

	rows := planRows(inst)
	if rows[0].Verdict != "存疑" || rows[0].Problem == "" {
		t.Fatalf("形态不合规必须进人工，得到 %q/%q", rows[0].Verdict, rows[0].Problem)
	}
}

// 金额对不上 → 存疑，且说明里写清两个数。
func TestPlanRowsAmountMismatch(t *testing.T) {
	evs := []store.Evidence{mkEv("发票文件", "invoice", 1, "INV-A")}
	groups := []store.DocGroup{{GroupIndex: 0, InvoiceNo: "INV-A", InvoiceEv: "发票文件:1",
		Matched: false, InvoiceTotalCent: cent(4890), SupportTotalCent: cent(3000)}}
	rows := planRows(mkInst(evs, groups, nil))
	if rows[0].Verdict != "存疑" {
		t.Fatalf("对不上应判「存疑」，得到 %q", rows[0].Verdict)
	}
	for _, want := range []string{"48.90", "30.00"} {
		if !strings.Contains(rows[0].Explain, want) {
			t.Errorf("差异说明应含 %s，实际 %q", want, rows[0].Explain)
		}
	}
}

// 一张发票都没分出来 → 兜底行，且明确说"缺件"。
func TestPlanRowsFallbackNoInvoice(t *testing.T) {
	evs := []store.Evidence{mkEv("订单截图", "order", 1, "")}
	rows := planRows(mkInst(evs, nil, nil))
	if len(rows) != 1 || rows[0].GroupIdx != 0 {
		t.Fatalf("应恰好 1 行兜底行，得到 %d", len(rows))
	}
	if rows[0].Verdict != "缺件" {
		t.Errorf("没有发票应判「缺件」，得到 %q", rows[0].Verdict)
	}
	if len(rows[0].AllEvs) != 1 {
		t.Error("兜底行要挂上整实例的图，否则人工看不到任何图")
	}
}

// ★ 2026-10-12 用户口径：「审出了发票重复，对核对结果标记重复」。
// 抽取阶段把判定写进 submission.verdict，这里锁住"它能盖过分组算出来的缺件/存疑"。
func TestPlanRowsMarksDuplicate(t *testing.T) {
	inst := mkInst(nil, nil, nil)
	inst.Sub.Verdict = store.VerdictDuplicate
	inst.Sub.DupOwner = "AC73E440-4099-43A5-A636-5A615CA31EF6"
	rows := planRows(inst)
	if len(rows) != 1 {
		t.Fatalf("应恰好 1 行，得到 %d", len(rows))
	}
	if rows[0].Verdict != "重复" {
		t.Fatalf("判重复的单核对结果应为「重复」，得到 %q", rows[0].Verdict)
	}
	if !strings.Contains(rows[0].Explain, "AC73E440") {
		t.Errorf("差异说明要带上「首次来自谁」（审计线索），实际 %q", rows[0].Explain)
	}
}

// ★ 人工审核初值（2026-10-12 收窄）：只有"对不上(存疑)"才预置「驳回」；
// 缺件/重复写「待审」—— 否则一张票都还没交的代建空单会显示成"被驳回"。
func TestBuildRowFieldsReviewInitial(t *testing.T) {
	cfg := flowCfg()
	H := cfg.Field(config.BaseReview, "human_review")
	cases := []struct {
		verdict, problem, want string
	}{
		{"一致", "", "通过"},
		{"存疑", "发票 100.00 元，订单/付款合计 30.00 元，对不上", "驳回"},
		{"缺件", "未识别到发票", "待审"},
		{"重复", "发票与已报销的单重复", "待审"},
	}
	for _, c := range cases {
		r := plannedRow{Sub: store.Submission{InstanceCode: "INST-1"},
			Verdict: c.verdict, Problem: c.problem}
		f, err := buildRowFields(context.Background(), cfg, nil, "app", r, true)
		if err != nil {
			t.Fatalf("%s: buildRowFields: %v", c.verdict, err)
		}
		if got := f[H]; got != c.want {
			t.Errorf("核对=%s 时人工审核应为 %q，得到 %#v", c.verdict, c.want, got)
		}
	}
}

// 分组只有发票号码、没有任何证据引用（老数据）时，不应崩，也不应误挂别组的图。
func TestResolveBackwardCompatibleSlotOnly(t *testing.T) {
	evs := []store.Evidence{
		mkEv("订单截图", "order", 1, ""),
		mkEv("订单截图", "order", 2, ""),
	}
	ix := indexEvidence(evs)
	if got := resolveOne(ix, "订单截图:2", ""); len(got) != 1 || got[0].IndexNo != 2 {
		t.Fatalf("精确引用应只解析出一张图，得到 %d 张", len(got))
	}
	// 旧格式（纯槽位名）退化成整个槽位
	if got := resolveOne(ix, "订单截图", ""); len(got) != 2 {
		t.Errorf("旧格式应退化成整槽位 2 张，得到 %d", len(got))
	}
	// 引用了不存在的证据 → 空，而不是随便挑一张
	if got := resolveOne(ix, "订单截图:9", ""); len(got) != 0 {
		t.Errorf("引用不存在时应返回空，得到 %d 张", len(got))
	}
}

// 配对依据要落进表里，人工复核时才知道"凭什么配上的"。
func TestExplainCarriesReasons(t *testing.T) {
	evs := []store.Evidence{mkEv("发票文件", "invoice", 1, "INV-A")}
	groups := []store.DocGroup{{GroupIndex: 0, InvoiceNo: "INV-A", InvoiceEv: "发票文件:1",
		Matched: true, InvoiceTotalCent: cent(4890), SupportTotalCent: cent(4890),
		Reasons: []string{"发票备注里的订单号 123 命中 订单截图"}}}
	rows := planRows(mkInst(evs, groups, nil))
	if !strings.Contains(rows[0].Explain, "凭什么") && !strings.Contains(rows[0].Explain, "命中") {
		t.Errorf("差异说明里应保留配对依据，得到 %q", rows[0].Explain)
	}
}

// ★ 2026-10-16：核对结果是服务算的结论，必须能改 —— 否则"代建单当时缺件、
// 本人补齐后重抽"这一路永远改不掉表里的「缺件」，那一行还会一直挂在"需人工"里。
func TestMergeVerdict(t *testing.T) {
	V, E := "核对结果", "差异说明"

	// 判定变了 → 结果与说明一起写。
	f := map[string]any{V: "一致", E: "发票 701.00 元 / 订单 1 张 / 无差异"}
	mergeVerdict(f, "缺件", "一致", "发票 701.00 元 / 订单 1 张 / 无差异", V, E)
	if f[V] != "一致" || f[E] != "发票 701.00 元 / 订单 1 张 / 无差异" {
		t.Fatalf("判定变了应连说明一起写，得到 %v", f)
	}

	// 判定没变 → 只保证结果在，不动说明（把人留的字与「已通知」标记留住）。
	f = map[string]any{V: "存疑", E: "发票 60.00 元 / 订单 1 张 / 金额对不上 [已通知]"}
	mergeVerdict(f, "存疑", "存疑", "发票 60.00 元 / 订单 1 张 / 金额对不上", V, E)
	if f[E] != "发票 60.00 元 / 订单 1 张 / 金额对不上 [已通知]" {
		t.Fatalf("判定没变不该改说明，得到 %v", f[E])
	}

	// 表里还没有判定（空）→ 也写。
	f = map[string]any{V: "缺件", E: "缺发票"}
	mergeVerdict(f, "", "缺件", "缺发票", V, E)
	if f[V] != "缺件" || f[E] != "缺发票" {
		t.Fatalf("空判定应写入，得到 %v", f)
	}

	// 本次没算出判定（不该发生）→ 什么都不写。
	f = map[string]any{}
	mergeVerdict(f, "缺件", "", "", V, E)
	if len(f) != 0 {
		t.Fatalf("没有新判定时不该写，得到 %v", f)
	}
}

// ★ 2026-10-16 用户口径：管理员手工删掉的核对行 = 有问题、不用填的行，
// 全量 sync 不许把它重建回来；但"当初就没写成功"的必须照常补。
func TestReviewRowsDeleted(t *testing.T) {
	present := map[string]bool{"recA": true, "recB": true}
	cases := []struct {
		name   string
		stored []string
		want   bool
	}{
		{"没写过 → 该补（10-05 那批写失败的）", nil, false},
		{"写过、还在 → 正常", []string{"recA"}, false},
		{"写过、被删了 → 不再重建", []string{"recGone"}, true},
		{"多行单删掉一行 → 正常（只补缺的那行）", []string{"recA", "recGone"}, false},
		{"多行单全被删 → 不再重建", []string{"recGone1", "recGone2"}, true},
	}
	for _, c := range cases {
		if got := reviewRowsDeleted(c.stored, present); got != c.want {
			t.Errorf("%s：reviewRowsDeleted=%v，期望 %v", c.name, got, c.want)
		}
	}
}

func TestSameStrings(t *testing.T) {
	cases := []struct {
		a, b []string
		want bool
	}{
		{nil, nil, true},
		{[]string{"a"}, []string{"a"}, true},
		{[]string{"a", "b"}, []string{"b", "a"}, true},
		{[]string{"a"}, nil, false},
		{[]string{"a"}, []string{"b"}, false},
		{[]string{"a", "b"}, []string{"a"}, false},
	}
	for _, c := range cases {
		if got := sameStrings(c.a, c.b); got != c.want {
			t.Errorf("sameStrings(%v,%v)=%v，期望 %v", c.a, c.b, got, c.want)
		}
	}
}

// 人删过的实例不能回写 id —— 否则"已删"标记被自己的 sync 清空，下次又建回来（实测踩到）。
func TestShouldStoreReviewIDs(t *testing.T) {
	cases := []struct {
		name         string
		adminDeleted bool
		ids, stored  []string
		want         bool
	}{
		{"人删过 → 不回写（保住标记）", true, nil, []string{"recGone"}, false},
		{"有了新行 id → 回写", false, []string{"recA"}, nil, true},
		{"一模一样 → 不回写", false, []string{"recA"}, []string{"recA"}, false},
		{"顺序不同但相同 → 不回写", false, []string{"a", "b"}, []string{"b", "a"}, false},
	}
	for _, c := range cases {
		if got := shouldStoreReviewIDs(c.adminDeleted, c.ids, c.stored); got != c.want {
			t.Errorf("%s：shouldStoreReviewIDs=%v，期望 %v", c.name, got, c.want)
		}
	}
}
