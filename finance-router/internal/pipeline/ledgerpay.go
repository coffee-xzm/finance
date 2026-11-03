// ledgerpay.go —— 「付款记录」的第二条来源：**流水侧**。
//
// 用户口径（2026-10-16）：「这种要从流水表、流水收集同步」。
//
// 原来付款记录只有一条来源：代建发票单时，把流水登记单的转账截图
// （flowregister 已转存进收支表「🔗 付款/收款截图」）**预填进发票表单**，
// 再由表单同步进核对表。这条链只要断一次，图就没了：
//
//	· 代建单被提交人撤销/自己另建一单（实测 EA990239：同一采购的代建单 E43D29E4
//	  09-30 被撤销，本人 10-07 自己交了发票单 → 核对表付款格空着，
//	  而对应流水行 reczz28HaEJOrmQU 明明有 1 张转账截图）；
//	· 早于「采购→登记→开票」链路的单（表单里本来就没地方放转账截图）。
//
// 所以这里补一条**同步时**的回填：核对行没有付款证据时，去流水侧取图：
//
//	① 本地库已记的采购链路（purchase_sync.ledger_record_ids）—— 最可靠
//	② 采购申请编号 → 收支表「🔗 关联申请单ID」里含该编号的行
//	③ 退一步：项目组 + 金额**唯一**命中（多笔同组同金额就不猜）
//	若那一行的「🔗 付款/收款截图」是空的，再看它的「流水审批ID」指向的
//	**流水登记单**里有没有转账截图（用户说的"流水收集"）。
//
// 图拿到后要跨表搬运（飞书附件不能跨表复用 file_token）：
// file_token/临时直链 → 下载 → 传进核对表 → 得到新的 file_token。
package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
	"github.com/coffee/finance-router/internal/store"
)

// ledgerPaySource 是"流水侧的一张付款/收款截图"。
type ledgerPaySource struct {
	RecordID string // 收支表行（溯源用）
	Token    string // 多维表格附件的 file_token（与 URL 二选一）
	URL      string // 审批系统的临时直链（现取现用，24h）
	Name     string
	Why      string // 怎么找到的（进日志，方便人核）
}

// ledgerPayRow 是匹配用的一行「27-收支表」。
type ledgerPayRow struct {
	RecordID   string
	Apply      string // 「🔗 关联申请单ID」的 文字 + 链接 拼起来（文字常常是"查看采购审批"）
	Group      string // 「🔗 项目组」
	AmountCent int64
	Shots      []feishu.AttachmentValue // 「🔗 付款/收款截图」
	FlowRaw    string                   // 「流水审批ID」原始值（里面有流水登记实例 code）
}

// PayQuery 是"给哪张单找流水侧付款截图"的输入（sync 与 archive 共用）。
type PayQuery struct {
	InstanceCode string
	Departments  []string
	AmountCent   *int64
	PurchaseNo   string
	FundSource   string
}

// PayQueryOf 从本地库的一行 submission 构造查询条件。
func PayQueryOf(sub store.Submission) PayQuery {
	return PayQuery{
		InstanceCode: sub.InstanceCode,
		Departments:  sub.Departments,
		AmountCent:   sub.AmountCent,
		PurchaseNo:   sub.PurchaseApprovalNo,
		FundSource:   sub.FundSource,
	}
}

// findLedgerPay 给一张发票单找"流水侧的付款截图"；找不到返回 nil（不猜）。
func findLedgerPay(ctx context.Context, cfg *config.Config, c *feishu.Client,
	db *store.DB, q PayQuery) []ledgerPaySource {

	// ★ 资金来源 = 老师垫付 → **连流水侧也别补**（与抽取阶段同一条口径：
	//   钱不是从报销人账户走的，付款截图既无意义也不一定拿得到，见 extract.go）。
	//   只由专项资金（非个人垫付）走这条路。
	if skipPaymentByFundSource(q.FundSource) {
		return nil
	}

	flow, ok := cfg.Base(config.BaseFlow)
	tableID := cfg.Table(config.BaseFlow, "ledger")
	if !ok || flow.AppToken == "" || tableID == "" {
		return nil
	}
	recs, err := c.SearchBitableRecordsAll(ctx, flow.AppToken, tableID,
		feishu.SearchOptions{PageSize: 500})
	if err != nil {
		fmt.Printf("    ⚠ 读收支表失败（付款记录只能靠表单）：%v\n", err)
		return nil
	}
	F := func(k string) string { return cfg.Field("ledger", k) }
	rows := make([]ledgerPayRow, 0, len(recs))
	byID := map[string]ledgerPayRow{}
	for _, r := range recs {
		shots, _ := feishu.ParseAttachmentCell(r.Fields[F("screenshots")])
		row := ledgerPayRow{
			RecordID:   r.RecordID,
			Apply:      fieldTextAndLink(r.Fields[F("apply_link")]),
			Group:      cellFirstText(r.Fields[F("group")]),
			AmountCent: cellCent(r.Fields[F("amount")]),
			Shots:      shots,
			FlowRaw:    fieldTextAndLink(r.Fields[F("flow_id")]),
		}
		rows = append(rows, row)
		byID[r.RecordID] = row
	}

	// ① 本地库的采购链路：这张发票单是哪个采购开出来的 → 它的流水行。
	//    明细口径的发票单只取它自己那个明细的流水行，不把整笔采购的付款截图都挂上去。
	if db != nil {
		if it, ok, _ := db.InvoiceItemByInvoice(ctx, q.InstanceCode); ok && it != nil {
			if row, ok := byID[it.LedgerRecordID]; ok && it.LedgerRecordID != "" {
				if out := payFromLedgerRow(ctx, cfg, c, row, "本地库明细链路"); len(out) > 0 {
					return out
				}
			}
		} else if p, ok, _ := db.PurchaseByInvoice(ctx, q.InstanceCode); ok && p != nil {
			var out []ledgerPaySource
			for _, id := range p.LedgerRecordIDs {
				if row, ok := byID[id]; ok {
					out = append(out, payFromLedgerRow(ctx, cfg, c, row, "本地库采购链路")...)
				}
			}
			if len(out) > 0 {
				return out
			}
		}
	}

	// ②③ 按申请编号 / 项目组+金额 找那一行
	group := firstGroup(q.Departments, cfg)
	amount := amountCentOf(q.AmountCent)
	row, why, ok := pickLedgerPayRow(rows, q.PurchaseNo, group, amount)
	if !ok {
		return nil
	}
	return payFromLedgerRow(ctx, cfg, c, row, why)
}

// payFromLedgerRow 取这一行的转账截图；本行没有就去它的流水登记单里找（"流水收集"）。
func payFromLedgerRow(ctx context.Context, cfg *config.Config, c *feishu.Client,
	row ledgerPayRow, why string) []ledgerPaySource {
	var out []ledgerPaySource
	for i, a := range row.Shots {
		name := a.Name
		if name == "" {
			name = fmt.Sprintf("付款截图-%s-%d", short(row.RecordID), i+1)
		}
		out = append(out, ledgerPaySource{
			RecordID: row.RecordID, Token: a.FileToken, Name: name,
			Why: why + "：收支表「付款/收款截图」",
		})
	}
	if len(out) > 0 {
		return out
	}
	// 收支表那格是空的 → 看流水登记单（用户说的"流水收集"）
	code := registerCodeFromFlowID(row.FlowRaw)
	if code == "" {
		return nil
	}
	urls := registerScreenshotURLs(ctx, cfg, c, code)
	for i, u := range urls {
		out = append(out, ledgerPaySource{
			RecordID: row.RecordID, URL: u,
			Name: fmt.Sprintf("付款截图-%s-%d.jpg", short(code), i+1),
			Why:  why + "：流水登记单「转账截图」",
		})
	}
	return out
}

// skipPaymentByFundSource 判断这张单要不要"忽略付款记录"。
//
// 表单原文：「流动资金和老师垫付不需要付款记录，付款记录随便传什么都行」；
// 抽取阶段只对**老师垫付**硬跳过（流动资金仍会收，有人传就留）。
func skipPaymentByFundSource(fundSource string) bool {
	return strings.Contains(fundSource, "老师垫付")
}

// pickLedgerPayRow 按可靠度挑一行：先按采购申请编号，再退到（项目组 + 金额）唯一命中。
// 都不唯一 → 不猜（返回 false）。第二个返回值是"怎么找到的"，进日志。
func pickLedgerPayRow(rows []ledgerPayRow, purchaseNo, group string, amountCent int64) (ledgerPayRow, string, bool) {
	if no := strings.TrimSpace(purchaseNo); no != "" && no != "查看采购审批" {
		var hit []ledgerPayRow
		for _, r := range rows {
			if strings.Contains(r.Apply, no) {
				hit = append(hit, r)
			}
		}
		if len(hit) == 1 {
			return hit[0], "采购申请编号 " + no, true
		}
	}
	if group == "" || amountCent == 0 {
		return ledgerPayRow{}, "", false
	}
	var hit []ledgerPayRow
	for _, r := range rows {
		if r.AmountCent == amountCent && sameGroupName(r.Group, group) {
			hit = append(hit, r)
		}
	}
	if len(hit) == 1 {
		return hit[0], fmt.Sprintf("项目组+金额唯一命中（%s %.2f 元）", group, float64(amountCent)/100), true
	}
	return ledgerPayRow{}, "", false
}

// copyLedgerPayments 把流水侧的图搬进核对表：下载 → 传进目标表 → 返回新 file_token。
// 单张失败只跳过（付款记录是补充证据，不该让整行同步失败）。
func copyLedgerPayments(ctx context.Context, c *feishu.Client, ledgerTableID, dstAppToken string,
	srcs []ledgerPaySource) []map[string]string {

	var out []map[string]string
	for i, s := range srcs {
		tmp := s.URL
		if tmp == "" && s.Token != "" {
			urls, err := c.BatchGetTmpDownloadURL(ctx, []string{s.Token},
				feishu.BitablePermExtra(ledgerTableID, 0, nil))
			if err != nil || len(urls) == 0 || urls[0].TmpDownloadURL == "" {
				fmt.Printf("    ⚠ 流水侧第 %d 张取临时链接失败: %v\n", i+1, err)
				continue
			}
			tmp = urls[0].TmpDownloadURL
		}
		if tmp == "" {
			continue
		}
		var buf bytes.Buffer
		res, err := c.DownloadTmpURL(ctx, tmp, &buf)
		if err != nil {
			fmt.Printf("    ⚠ 流水侧第 %d 张下载失败: %v\n", i+1, err)
			continue
		}
		name := s.Name
		if name == "" {
			name = fmt.Sprintf("付款记录-%d%s", i+1, extByContentType(res.ContentType))
		}
		tok, err := c.UploadMedia(ctx, dstAppToken, "bitable_image", name, buf.Bytes())
		if err != nil {
			fmt.Printf("    ⚠ 流水侧第 %d 张上传核对表失败: %v\n", i+1, err)
			continue
		}
		out = append(out, map[string]string{"file_token": tok})
	}
	return out
}

// registerScreenshotURLs 读一张「27-流水登记」实例的「转账截图」（临时直链，24h 有效）。
func registerScreenshotURLs(ctx context.Context, cfg *config.Config, c *feishu.Client, code string) []string {
	if c == nil || code == "" {
		return nil
	}
	det, _, err := c.GetInstanceDetail(ctx, code)
	if err != nil {
		fmt.Printf("    ⚠ 读流水登记单 %s 失败: %v\n", short(code), err)
		return nil
	}
	ws, err := feishu.ParseForm(det.Form)
	if err != nil {
		return nil
	}
	return parseFlowForm(cfg, ws).Screenshots
}

// cellFirstText 取单元格的"第一个可读文本"（项目组这类列：文字或链接的显示名）。
func cellFirstText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return ""
	}
	var out string
	var walk func(x any) bool
	walk = func(x any) bool {
		switch t := x.(type) {
		case string:
			out = t
			return strings.TrimSpace(t) != ""
		case float64:
			out = fmt.Sprintf("%g", t)
			return true
		case []any:
			for _, e := range t {
				if walk(e) {
					return true
				}
			}
		case map[string]any:
			for _, k := range []string{"text", "name", "value"} {
				if walk(t[k]) {
					return true
				}
			}
		}
		return false
	}
	if walk(v) {
		return strings.TrimSpace(out)
	}
	return ""
}

// cellCent 取单元格里的金额（分）：数字、"123.45" 文本、公式形态都认。
func cellCent(raw json.RawMessage) int64 {
	t := strings.TrimSpace(fieldTextAndLink(raw))
	for _, f := range strings.Fields(t) {
		v, err := strconv.ParseFloat(strings.ReplaceAll(f, ",", ""), 64)
		if err != nil {
			continue
		}
		return int64(math.Round(v * 100))
	}
	return 0
}

// fieldTextAndLink 把一个单元格拍平成可搜索文本：文字 + 链接都留着
// （「关联申请单ID」的文字是"查看采购审批"，真正的编号在链接里）。
func fieldTextAndLink(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return ""
	}
	var parts []string
	var walk func(x any)
	walk = func(x any) {
		switch t := x.(type) {
		case string:
			parts = append(parts, t)
		case float64:
			parts = append(parts, fmt.Sprintf("%g", t))
		case []any:
			for _, e := range t {
				walk(e)
			}
		case map[string]any:
			for _, k := range []string{"text", "link", "name", "value"} {
				if s, ok := t[k].(string); ok && s != "" {
					parts = append(parts, s)
				}
				if arr, ok := t[k].([]any); ok {
					walk(arr)
				}
			}
		}
	}
	walk(v)
	return strings.Join(parts, " ")
}

// sameGroupName 比较项目组名：多维表格里是"宣管组"，部门名也是"宣管组"；
// 容忍一头带"组"另一头不带（如"硬件"与"硬件组"）。
func sameGroupName(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	return strings.TrimSuffix(a, "组") == strings.TrimSuffix(b, "组")
}

// amountCentOf 取金额（分）；nil 当 0。
func amountCentOf(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}
