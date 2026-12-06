// flowregister 实现「27-流水登记」这一步（用户 2026-09-21 定的新流程，
// 见 docs/archive/30-review/33 §12.15）。
//
// 流程：
//
//	采购审批通过
//	  → 写「27 - 收支表」（每条费用明细一行，暂不开发票单）
//	  → **每条明细**给财务登记人开一张预填好的「27-流水登记」，退回到发起 + 私信通知
//	  → 登记人核对/补齐后提交（该表单没有审批人 → 提交即通过）
//	  → 用登记单的数据**覆盖**那一行流水（登记数据为准），并写「流水审批ID」
//	  → 该采购**所有明细**都登记完成后，才给采购提交人开「27发票收集」（带付款截图）
//
// 两条硬约束：
//   - 覆盖写是**显式覆盖**（不走"只填空"策略）——用户明确"以登记数据为主"；
//   - 幂等锚点是流水行的**「流水审批ID」列**（= 登记实例 code）：
//     事件重放时先按它找行，找到就更新、找不到才新建，所以重复事件不会插出重复行。
package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
	"github.com/coffee/finance-router/internal/store"
)

// FlowRegisterOptions 配置一次「27-流水登记」结算。
type FlowRegisterOptions struct {
	CfgPath  string
	Instance string // 登记单实例 code
	DryRun   bool
	Force    bool // 忽略本地已完成标记，重跑覆盖
}

// flowForm 是「27-流水登记」解析出来的值。
type flowForm struct {
	Kind         string   // 转入 / 支出
	Transfer     float64  // 转账金额
	Expense      float64  // 支出金额
	DateMS       int64    // 转账日期
	Note         string   // 备注
	Source       string   // 金额来源（老表单控件；新表单已删）
	Destination  string   // 金额去向
	// WorkingCapital 是「是否走流动资金」（是/否）。2026-11 的新登记表单把
	// 「金额来源」删了、换成这个控件 —— 发票单的「资金来源」只能从它推：
	// 是 → 流动资金；否 → 留空（个人/老师垫付分不清，用户 2026-11-23 口径）。
	WorkingCapital string
	Screenshots  []string // 转账截图的临时直链（24h）
	ApplicantID  string   // 登记人 user_id
	ApplicantOID string   // 登记人 open_id
	InstanceCode string
}

// Amount 返回这张登记单该写进「🔗 金额」的数：
// 转入 → 转账金额；支出 → 支出金额（缺失时用另一个兜底，不要把金额抹成 0）。
func (f *flowForm) Amount() float64 {
	if f.Kind == "转入" {
		if f.Transfer != 0 {
			return f.Transfer
		}
		return f.Expense
	}
	if f.Expense != 0 {
		return f.Expense
	}
	return f.Transfer
}

// Direction 把登记单的「类型」映射成收支表「收支方向」的选项值。
//
// ★ 登记表单写的是「转入」，而收支表的选项是「收入」——两者是同一个意思，
// 这里做映射（用户 2026-09-21 问的"余额公式是否同时支持转入和支出"，见
// docs/archive/30-review/33 §12.15：公式里收入是 `+收入和`，本来就支持）。
func (f *flowForm) Direction() string {
	if f.Kind == "转入" {
		return "收入"
	}
	return "支出"
}

// parseFlowForm 从登记审批的表单里抽出要用的值。
//
// 控件先按 **id** 匹配（config 字典 controls.ledger_register），id 对不上时按控件名兜底，
// 这样用户改个控件 id 也不会静默丢值。
func parseFlowForm(cfg *config.Config, ws []feishu.FormWidget) *flowForm {
	f := &flowForm{}
	get := func(key, name string) (feishu.FormWidget, bool) {
		id := cfg.Control(config.RoleLedgerRegister, key)
		for _, w := range ws {
			if id != "" && w.ID == id {
				return w, true
			}
		}
		for _, w := range ws {
			if name != "" && strings.Contains(w.Name, name) {
				return w, true
			}
		}
		return feishu.FormWidget{}, false
	}

	if w, ok := get("date", "转账日期"); ok {
		f.DateMS = dateValueMS(w.Value)
	}
	if w, ok := get("kind", "类型"); ok {
		f.Kind = optionText(cfg, "类型", w.Value)
	}
	if w, ok := get("transfer_amount", "转账金额"); ok {
		f.Transfer = floatVal(w.Value)
	}
	if w, ok := get("expense_amount", "支出金额"); ok {
		f.Expense = floatVal(w.Value)
	}
	if w, ok := get("source", "金额来源"); ok {
		f.Source = optionText(cfg, "金额来源", w.Value)
	}
	if w, ok := get("working_capital", "是否走流动资金"); ok {
		f.WorkingCapital = optionText(cfg, "是否走流动资金", w.Value)
	}
	if w, ok := get("destination", "金额去向"); ok {
		f.Destination = optionText(cfg, "金额去向", w.Value)
	}
	if w, ok := get("screenshot", "转账截图"); ok {
		f.Screenshots = w.AttachmentURLs()
	}
	if w, ok := get("note", "备注"); ok {
		f.Note = strVal(w.Value)
	}
	return f
}

// optionText 把单选控件的值翻译成**选项文字**。
//
// 审批实例里 radioV2 的值是选项的内部 value（形如 `m3n27dc0-euksyzgrrz-0`），
// 用 config 字典反向查出文字；查不到就原样返回（有的表单直接给文字）。
func optionText(cfg *config.Config, field string, raw json.RawMessage) string {
	s := strVal(raw)
	if s == "" {
		// 兜底 1：值可能是对象（{text|name|value:...}）
		var obj map[string]any
		if json.Unmarshal(raw, &obj) == nil {
			for _, k := range []string{"text", "name", "value"} {
				if v, ok := obj[k].(string); ok && strings.TrimSpace(v) != "" {
					s = strings.TrimSpace(v)
					break
				}
			}
		}
	}
	if s == "" {
		// 兜底 2：值可能是对象数组
		for _, seg := range jsonRawToMaps(raw) {
			for _, k := range []string{"text", "name", "value"} {
				if v, ok := seg[k].(string); ok && strings.TrimSpace(v) != "" {
					s = strings.TrimSpace(v)
					break
				}
			}
			if s != "" {
				break
			}
		}
	}
	if s == "" {
		return ""
	}
	if m, ok := cfg.Dict.Options[config.RoleLedgerRegister]; ok {
		if opts, ok := m[field]; ok {
			for text, val := range opts {
				if val == s {
					return text
				}
			}
		}
	}
	return s
}

// dateValueMS 把日期控件的值读成 Unix 毫秒。
// 审批实例里可能是 RFC3339 字符串（新的 date 控件）或毫秒数（老控件）。
func dateValueMS(raw json.RawMessage) int64 {
	if len(raw) == 0 {
		return 0
	}
	var n int64
	if json.Unmarshal(raw, &n) == nil && n > 0 {
		return n
	}
	var s string
	if json.Unmarshal(raw, &s) != nil || strings.TrimSpace(s) == "" {
		return 0
	}
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05Z07:00", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UnixMilli()
		}
	}
	if v, err := strconv.ParseInt(s, 10, 64); err == nil {
		return v
	}
	return 0
}

// buildFlowRegisterForm 组装代建「27-流水登记」的预填表单（纯函数）。
//
// 预填的是**确定**的部分：类型=支出、支出金额=采购金额、转账日期=采购完成时间、
// 备注=项目名+品名/规格/数量。「金额来源 / 金额去向 / 转账截图」是登记人的判断，
// 不预填（预填错了比留空更容易误导）。
func buildFlowRegisterForm(cfg *config.Config, info *purchaseInfo, it purchaseItem,
	finishMS int64) (form []map[string]any, notes []string) {

	form = []map[string]any{}
	ctrl := func(k string) string { return cfg.Control(config.RoleLedgerRegister, k) }

	if id := ctrl("kind"); id != "" {
		if v := cfg.OptionValue(config.RoleLedgerRegister, "类型", "支出"); v != "" {
			form = append(form, map[string]any{"id": id, "type": "radioV2", "value": v})
			notes = append(notes, "类型 = 支出")
		}
	}
	if id := ctrl("expense_amount"); id != "" {
		if amt := ledgerAmount(it); amt != 0 {
			form = append(form, map[string]any{"id": id, "type": "amount", "value": amt, "currency": "CNY"})
			notes = append(notes, fmt.Sprintf("支出金额 = %.2f", amt))
		}
	}
	// ★ 转账日期只在**当天**才预填：该表单的日期控件带范围校验（dateCheckType），
	//   实测把昨天的日期塞进去会被拒：`1390001 date: 2026-09-21 out of range`
	//   （2026-09-22 建单时踩到）。而且"转账日期"本来是登记人知道、我们不知道的信息，
	//   留空让他填比猜一个错的好。
	if id := ctrl("date"); id != "" && finishMS > 0 {
		t := time.UnixMilli(finishMS)
		if sameDay(t, time.Now()) {
			form = append(form, map[string]any{"id": id, "type": "date", "value": t.Format(time.RFC3339)})
			notes = append(notes, "转账日期 = "+t.Format("2006-01-02"))
		} else {
			notes = append(notes, fmt.Sprintf("转账日期留空（采购完成于 %s，不是今天；表单对过去的日期报 out of range）",
				t.Format("2006-01-02")))
		}
	}
	if id := ctrl("note"); id != "" {
		if n := ledgerNote(info, it); n != "" {
			form = append(form, map[string]any{"id": id, "type": "textarea", "value": n})
			notes = append(notes, "备注 = "+n)
		}
	}
	return form, notes
}

// createFlowRegisterDraft 代建一张「27-流水登记」并退回到发起人。
//
// uuid 由调用方给（正常是 `<采购实例code>-<明细序号>`）：同一明细重复处理会撞
// 60012（UUID 冲突），所以"重跑到同一明细"必须换一个 uuid（见 RunPurchase 里的重建分支）。
func createFlowRegisterDraft(ctx context.Context, cfg *config.Config, client *feishu.Client,
	registerCode string, info *purchaseInfo, it purchaseItem, idx int, finishMS int64,
	uuid string) (string, error) {

	form, notes := buildFlowRegisterForm(cfg, info, it, finishMS)
	for _, n := range notes {
		fmt.Printf("  预填 %s\n", n)
	}
	return createRegisterDraft(ctx, cfg, client, registerCode, form, uuid, cfg.RegisterUserID(),
		"请核对/补齐流水信息（转账日期、金额、截图、金额来源/去向）后提交")
}

// createRegisterDraft 是"建登记单 + 退回到发起人"的公共部分（逐明细 / 整采购两种口径共用）。
//
// userID 是这张单的**发起人**：
//   - 逐明细（老口径）→ 登记人（肖瑞帆），沿用 2026-09 起的行为；
//   - 整采购（2026-12-06 起）→ 采购审批的提交人，由他补截图后提交。
func createRegisterDraft(ctx context.Context, cfg *config.Config, client *feishu.Client,
	registerCode string, form []map[string]any, uuid, userID, rollbackNote string) (string, error) {

	if strings.TrimSpace(userID) == "" {
		return "", fmt.Errorf("登记单发起人为空（采购提交人 / flow_register.user_id 都没配）")
	}
	// 「再次提交」会另开一张新实例 → 新实例没有本地「采购↔登记单」绑定，
	// 自动校验就再也认不出它；代建单一律关掉（见 2026-09-30 代建发票单的同类事故）。
	noSubmitAgain := false
	req := feishu.CreateInstanceRequest{
		ApprovalCode:     registerCode,
		UserID:           userID,
		Form:             form,
		UUID:             uuid,
		AllowResubmit:    true,
		AllowSubmitAgain: &noSubmitAgain,
	}
	newCode, err := client.CreateInstance(ctx, req)
	if err != nil && isDateRangeErr(err) {
		// 自愈：日期控件被表单的范围校验拒了 → 去掉该项再试（登记人自己填日期）
		req.Form = dropFormField(req.Form, cfg.Control(config.RoleLedgerRegister, "date"))
		fmt.Println("  ↻ 转账日期被表单拒了（out of range），去掉该预填项重试")
		newCode, err = client.CreateInstance(ctx, req)
	}
	if err != nil && strings.Contains(err.Error(), "60012") {
		// UUID 冲突 = 这个幂等键**已经被用过**（例如上一张单建出来了但没退回去，
		// 本地换了 uuid 重建却撞上了历史键）。换一个带时间戳的 uuid 再试一次：
		// 宁可多一张作废单，也不要让这笔采购永远补不回来。
		req.UUID = fmt.Sprintf("%s-r%d", uuid, time.Now().Unix())
		fmt.Printf("  ↻ uuid %s 已被占用（60012），改用 %s 重试\n", uuid, req.UUID)
		newCode, err = client.CreateInstance(ctx, req)
	}
	if err != nil {
		return "", err
	}
	det, _, err := client.GetInstanceDetail(ctx, newCode)
	if err != nil {
		return newCode, fmt.Errorf("建单成功但读详情失败（需人工退回到发起）: %w", err)
	}
	var task *feishu.TaskItem
	for i := range det.TaskList {
		if strings.EqualFold(det.TaskList[i].Status, "PENDING") {
			task = &det.TaskList[i]
			break
		}
	}
	if task == nil {
		// ★ 实测（2026-09-21）：「27-流水登记」的审批节点若配成**自动通过**，
		//   建单后实例立刻 APPROVED（timeline 只有 START + AUTO_PASS），
		//   既没有待办可退回（回退报 10112 no permission over task），
		//   登记人也永远拿不到可编辑的表单 —— "先填再撤回"就落不了地。
		//   正解：把该节点改成**真实审批人**（例如登记人本人），见 docs/33 §12.15。
		return newCode, fmt.Errorf("建单成功但审批定义的这个节点是「自动通过」，"+
			"没有可退回的待办任务（实例已 %s）→ 请把「27-流水登记」的审批节点改成真实审批人",
			det.Status)
	}
	if err := client.SpecifiedRollback(ctx, task.UserID, task.ID, []string{"START"},
		rollbackNote); err != nil {
		return newCode, fmt.Errorf("建单成功但退回失败（需人工退回）: %w", err)
	}
	return newCode, nil
}

// notifyRegistrant 私信登记人：有 N 张流水登记单要填。
func notifyRegistrant(ctx context.Context, cfg *config.Config, client *feishu.Client,
	info *purchaseInfo, codes []string, itemNames []string) error {

	userID := cfg.RegisterUserID()
	if userID == "" {
		return fmt.Errorf("config 缺 flow_register.user_id，无法通知登记人")
	}
	text := buildRegisterDraftNotice(cfg, info, codes)
	if err := sendWithAdminFallback(ctx, cfg, client, userID, text,
		fmt.Sprintf("采购「%s」的代建流水登记单已创建", info.ProjectName)); err != nil {
		return err
	}
	fmt.Printf("  ✓ 已私信登记人 %s：%d 张流水登记单待补\n", userID, len(codes))
	return nil
}

// buildRegisterDraftNotice 是 draft 模式（代建预填单 + 退回发起）发给登记人的正文。
//
// 要短：一句结论 + 每张单一行（明细名/金额 + 链接）+ 一行"补什么"。
// 链接是必需的（他可能在手机飞书里点开就要填）。
func buildRegisterDraftNotice(cfg *config.Config, info *purchaseInfo, codes []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "【流水登记】采购审批「%s」已通过，代建了 %d 张「27-流水登记」待你补齐：\n",
		info.ProjectName, len(codes))
	for i, c := range codes {
		name, amt := "", 0.0
		if i < len(info.Items) {
			name, amt = info.Items[i].Name, ledgerAmount(info.Items[i])
		}
		fmt.Fprintf(&b, "%d. %s（%.2f）\n", i+1, name, amt)
		if c != "" {
			fmt.Fprintf(&b, "   %s\n", buildApprovalApplink(cfg, c))
		} else {
			b.WriteString("   （代建后这里是登记单链接）\n")
		}
	}
	b.WriteString("补：转账日期 / 转账截图 / 金额来源 / 金额去向。提交后在审批里通过 → " +
		"系统按登记数据覆盖「27 - 收支表」对应行，全部明细登记完后自动开「27发票收集」。\n")
	b.WriteString("提示：这些单在飞书里显示「审批中」是正常的（= 退回发起人待重提）。" +
		"请在飞书「待办」里点开 → 补内容 → 点「提交」；别点「再次提交」（那会另开一张新单）。")
	return b.String()
}

// ── 2026-11-30 新口径：一笔采购只建一张流水登记单 ──
//
// 用户口径：「一个采购审批单创建一个流水审批，一个流水审批的金额等是采购审批中
// 所有明细的总和」。这张单据通过后**不覆盖**各行自己的金额（一行 = 一条明细），
// 只把共有信息（是否走流动资金 / 金额去向 / 转账截图 / 转账日期 / 金额来源）
// 回写到该采购的全部流水行，见 RunFlowRegister 的 per-purchase 分支。

// purchaseRegisterTotal 返回一笔采购所有明细金额之和（= 这张登记单的「支出金额」）。
func purchaseRegisterTotal(info *purchaseInfo) float64 {
	total := 0.0
	for _, it := range info.Items {
		total += ledgerAmount(it)
	}
	return total
}

// purchaseRegisterNote 是整采购登记单的「备注」：项目名 + 明细条数/合计金额。
// 不含逐明细品名（明细名在各行流水自己的「🔗 备注」里）。
func purchaseRegisterNote(info *purchaseInfo, total float64) string {
	name := strings.TrimSpace(info.ProjectName)
	body := fmt.Sprintf("%d 项明细，合计 %.2f 元", len(info.Items), total)
	if name == "" {
		return body
	}
	return name + "（" + body + "）"
}

// buildPurchaseRegisterForm 组装"整采购一张"的「27-流水登记」预填表单（纯函数）。
//
// 2026-12-06 用户口径：这张单**交给采购审批的提交人**核对/补截图后提交，预填：
// 转账日期 = 建单当天、类型 = 支出、是否走流动资金 = 是、金额去向 = 物资购买、
// 支出金额 = 全部明细合计、备注 = 项目名（N 项明细，合计 X 元）。
// 提交后服务会校验这几个预填项有没有被改（见 registerguard.go）：不一致就退回发起人。
func buildPurchaseRegisterForm(cfg *config.Config, info *purchaseInfo, total float64,
	now time.Time) (form []map[string]any, notes []string) {

	form = []map[string]any{}
	ctrl := func(k string) string { return cfg.Control(config.RoleLedgerRegister, k) }

	if id := ctrl("kind"); id != "" {
		if v := cfg.OptionValue(config.RoleLedgerRegister, "类型", "支出"); v != "" {
			form = append(form, map[string]any{"id": id, "type": "radioV2", "value": v})
			notes = append(notes, "类型 = 支出")
		}
	}
	if id := ctrl("working_capital"); id != "" {
		if v := cfg.OptionValue(config.RoleLedgerRegister, "是否走流动资金", "是"); v != "" {
			form = append(form, map[string]any{"id": id, "type": "radioV2", "value": v})
			notes = append(notes, "是否走流动资金 = 是")
		}
	}
	if id := ctrl("destination"); id != "" {
		if v := cfg.OptionValue(config.RoleLedgerRegister, "金额去向", "物资购买"); v != "" {
			form = append(form, map[string]any{"id": id, "type": "radioV2", "value": v})
			notes = append(notes, "金额去向 = 物资购买")
		}
	}
	if id := ctrl("expense_amount"); id != "" && total != 0 {
		form = append(form, map[string]any{"id": id, "type": "amount", "value": total, "currency": "CNY"})
		notes = append(notes, fmt.Sprintf("支出金额 = %.2f（%d 项明细合计）", total, len(info.Items)))
	}
	if id := ctrl("date"); id != "" {
		form = append(form, map[string]any{"id": id, "type": "date", "value": now.Format(time.RFC3339)})
		notes = append(notes, "转账日期 = "+now.Format("2006-01-02")+"（建单当天）")
	}
	if id := ctrl("note"); id != "" {
		if n := purchaseRegisterNote(info, total); n != "" {
			form = append(form, map[string]any{"id": id, "type": "textarea", "value": n})
			notes = append(notes, "备注 = "+n)
		}
	}
	return form, notes
}

// createPurchaseRegisterDraft 代建"整采购一张"的「27-流水登记」，发起人 = 采购提交人，
// 建完立刻退回到发起人（让他补截图后提交）。
//
// uuid = `<采购实例code>-ALL`：同一采购重跑会撞 60012（建单成功但本地没落库时），
// 由 createRegisterDraft 自动换带时间戳的键重试。
func createPurchaseRegisterDraft(ctx context.Context, cfg *config.Config, client *feishu.Client,
	registerCode string, info *purchaseInfo, total float64, uuid string) (string, error) {

	form, notes := buildPurchaseRegisterForm(cfg, info, total, time.Now())
	for _, n := range notes {
		fmt.Printf("  预填 %s\n", n)
	}
	applicant := strings.TrimSpace(info.ApplicantID)
	if applicant == "" {
		// 兜底：读不到采购提交人时退回登记人，至少别让这张单建不出来。
		fmt.Println("  ⚠ 读不到采购提交人 user_id → 流水登记单改用登记人作为发起人")
		applicant = cfg.RegisterUserID()
	}
	return createRegisterDraft(ctx, cfg, client, registerCode, form, uuid, applicant,
		fmt.Sprintf("请核对这笔采购的流水信息（%d 项明细，合计 %.2f 元）："+
			"类型/是否走流动资金/金额去向/转账日期已按采购审批预填，请勿修改；"+
			"补转账截图后点「提交」（不要点「撤回」）。"+
			"金额或预填项与采购审批不一致时，系统会自动退回。", len(info.Items), total))
}

// notifyPurchaseRegistrant 私信**采购提交人**：这笔采购的流水登记单已建好、待他提交。
//
// 2026-12-06 起流水登记单的发起人 = 采购提交人（不再是登记人肖瑞帆）；
// 登记人只在"自动校验退回 / 自动通过失败"时收到告警（见 registerguard.go）。
func notifyPurchaseRegistrant(ctx context.Context, cfg *config.Config, client *feishu.Client,
	info *purchaseInfo, code string, total float64) error {

	userID := strings.TrimSpace(info.ApplicantID)
	if userID == "" {
		userID = cfg.RegisterUserID()
	}
	if userID == "" {
		return fmt.Errorf("采购提交人与 flow_register.user_id 都为空，无法通知")
	}
	text := buildPurchaseRegisterNotice(cfg, info, code, total)
	if err := sendWithAdminFallback(ctx, cfg, client, userID, text,
		fmt.Sprintf("采购「%s」的流水登记单已创建，待提交", info.ProjectName)); err != nil {
		return err
	}
	fmt.Printf("  ✓ 已私信采购提交人 %s：1 张流水登记单待提交（合计 %.2f）\n", userID, total)
	return nil
}

// buildPurchaseRegisterNotice 是"一采购一张登记单"发给**采购提交人**的正文（纯函数）。
func buildPurchaseRegisterNotice(cfg *config.Config, info *purchaseInfo, code string,
	total float64) string {

	var b strings.Builder
	fmt.Fprintf(&b, "【流水登记】你的采购审批「%s」已通过（%d 项明细，合计 %.2f 元），"+
		"系统已用你的名义建好 1 张「27-流水登记」：\n", info.ProjectName, len(info.Items), total)
	if code != "" {
		fmt.Fprintf(&b, "   %s\n", buildApprovalApplink(cfg, code))
	} else {
		b.WriteString("   （代建后这里是登记单链接）\n")
	}
	b.WriteString("已按采购审批预填：类型=支出、是否走流动资金=是、金额去向=物资购买、" +
		"支出金额=明细合计、转账日期=建单当天。**这几项请勿修改**。\n")
	b.WriteString("你只需要：补「转账截图」→ 点「提交」。提交后系统校验一致的自动通过；" +
		"金额或预填项被改过会被自动退回。\n")
	b.WriteString("⚠ 请不要点「撤回」：撤回会作废整笔采购链路（流水行、发票单一起作废）。\n")
	b.WriteString("提示：这张单在飞书「待办」里显示待提交是正常的（= 已退回发起人）。" +
		"别点「再次提交」（那会另开一张新单）。")
	return b.String()
}

// notifyPendingRegister 是 notify 模式的核心动作：**不代建审批**，只把待登记内容
// 私信给登记人，由他自己在飞书里发一张「27-流水登记」。
//
// 为什么这么设计（用户 2026-09-22 选定）：「27-流水登记」的审批节点是「自动通过」，
// 用 API 代建的话实例会立刻 APPROVED（timeline 只有 START→AUTO_PASS），既没有待办
// 可退回（10112 no permission over task），登记人也拿不到可编辑的表单 ——
// "先填再撤回"落不了地。改成私信后：备注照抄即可，系统按**备注/金额**把登记数据
// 匹配回对应的流水行（见 matchLedgerRowForRegister）。
func notifyPendingRegister(ctx context.Context, cfg *config.Config, client *feishu.Client,
	info *purchaseInfo, ledgerIDs []string) error {

	userID := cfg.RegisterUserID()
	if userID == "" {
		return fmt.Errorf("config 缺 flow_register.user_id，无法通知登记人")
	}
	text := buildRegisterNotice(cfg, info)
	return sendWithAdminFallback(ctx, cfg, client, userID, text,
		fmt.Sprintf("采购「%s」通过后需要做 %d 笔流水登记（请提醒登记人）",
			info.ProjectName, len(info.Items)))
}

// buildRegisterNotice 是 notify 模式发给登记人的正文（纯函数，便于单测）：
// 每条明细给出金额与**要照抄的备注**（备注就是后面匹配流水行的键）。
func buildRegisterNotice(cfg *config.Config, info *purchaseInfo) string {
	var b strings.Builder
	fmt.Fprintf(&b, "【流水登记】采购审批「%s」已通过，请为下面 %d 笔流水各发一张「27-流水登记」：\n",
		info.ProjectName, len(info.Items))
	for i, it := range info.Items {
		fmt.Fprintf(&b, "\n%d. %s　金额 %.2f", i+1, it.Name, ledgerAmount(it))
		if it.Qty > 0 {
			// 金额已经是总价（2026-10-12 口径），数量只是补充信息，别写成"单价 × 数量"
			fmt.Fprintf(&b, "（数量 %s）", trimNum(it.Qty))
		}
		fmt.Fprintf(&b, "\n   备注请照抄：%s", ledgerNote(info, it))
	}
	fmt.Fprintf(&b, "\n\n采购审批：%s\n", buildApprovalApplink(cfg, info.InstanceCode))
	b.WriteString("\n填法：类型选「支出」，金额照上面填；转账日期填实际转账日；上传转账截图；" +
		"金额来源/金额去向按实际选。\n" +
		"提交即通过 —— 系统靠「备注」把这笔登记对到「27 - 收支表」对应行并覆盖，" +
		"该采购全部明细登记完成后会给采购提交人开「27发票收集」。")
	return b.String()
}

// definitionNeedsApprover 判断审批定义里是否存在**真实审批人节点**。
//
// 这是"能不能用 prefill+rollback 那条路"的硬前提：撤回（specified_rollback）是
// **任务级**操作、必须以用户身份对某个具体 task 执行（官方：退回审批任务），
// 而"自动通过"节点执行完没有任何归属人的任务 —— 实测回退报
// `10112 no permission over task`。所以定义里没有 need_approver 的节点时，
// 只能走"私信 + 人工发起"。
// ⚠ 不能用返回里的 `need_approver`：本租户实测**所有节点恒为 false**
// （连 27发票收集 那种有真实审批人的定义也是 false）。真正可靠的是**节点结构**：
// 「自动通过」节点不会出现在 node_list 里，只有真实处理节点（审批/或签/会签…）才会。
// 实测对照：改定义前 node_list = [结束, 发起]（建单即通过）；改定义后 = [审批, 结束, 发起]
// （建单后是 PENDING，任务在审批人手上）。
func definitionNeedsApprover(def *feishu.ApprovalDefinition) bool {
	if def == nil {
		return false
	}
	for _, n := range def.NodeList {
		switch strings.TrimSpace(n.Name) {
		case "", "发起", "提交", "结束", "抄送", "抄送人":
			continue // 结构性节点，不需要人审批
		}
		return true // 剩下的就是真实处理节点
	}
	return false
}

// ResolveRegisterMode 把 auto 解析成 draft / notify，并给出人可读的理由。
//
// 解析失败（读不到定义）时**保守选 notify**：宁可让登记人自己开单，
// 也不要建出一堆"建完就自动通过、没人能改"的作废单。
func ResolveRegisterMode(ctx context.Context, cfg *config.Config, client *feishu.Client) (mode, why string) {
	switch m := cfg.RegisterMode(); m {
	case "draft", "notify", "off":
		return m, "配置指定"
	}
	appr, ok := cfg.ApprovalByRole(config.RoleLedgerRegister)
	if !ok || appr.Code == "" {
		return "off", "没配 role=ledger_register 的审批"
	}
	def, err := client.GetApprovalDefinition(ctx, appr.Code)
	if err != nil {
		return "notify", "读审批定义失败（保守按 notify）: " + err.Error()
	}
	if definitionNeedsApprover(def) {
		return "draft", "审批定义里有真实审批人节点 → 可以代建后撤回给登记人补全"
	}
	return "notify", "审批定义里没有真实审批人节点（节点是自动通过，撤回不了）→ 只能私信登记人自己开单"
}

// PreviewRegisterNotice 只读预览：notify 模式下会发给登记人的那段文字
// （运维入口 cmd/purchase -notice <采购实例code>，用来核对格式/重发前看一眼）。
func PreviewRegisterNotice(ctx context.Context, cfg *config.Config, instanceCode string) (string, error) {
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	det, _, err := client.GetInstanceDetail(ctx, instanceCode)
	if err != nil {
		return "", fmt.Errorf("读采购实例 %s: %w", short(instanceCode), err)
	}
	info, err := parsePurchase(det)
	if err != nil {
		return "", err
	}
	mode, why := ResolveRegisterMode(ctx, cfg, client)
	var b strings.Builder
	fmt.Fprintf(&b, "流水登记模式 = %s（%s）\n\n", mode, why)
	switch mode {
	case "draft":
		b.WriteString("── draft：代建预填单并退回发起后，发给登记人的私信 ──\n")
		b.WriteString(buildRegisterDraftNotice(cfg, info, make([]string, len(info.Items))))
	default:
		b.WriteString("── notify：采购通过后，发给登记人的私信 ──\n")
		b.WriteString(buildRegisterNotice(cfg, info))
	}
	return b.String(), nil
}

// trimNum 打印数量/单价时不带多余小数位。
func trimNum(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// RunFlowRegister 处理一张**已通过**的「27-流水登记」：
// 覆盖流水行 → （该采购所有明细都登记完时）开票 + 通知提交人。
func RunFlowRegister(ctx context.Context, opts FlowRegisterOptions) error {
	cfgPath := opts.CfgPath
	if cfgPath == "" {
		p, err := config.FindConfigFile()
		if err != nil {
			return err
		}
		cfgPath = p
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if opts.Instance == "" {
		return fmt.Errorf("必须指定流水登记实例 code")
	}
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return fmt.Errorf("打开本地库失败: %w", err)
	}
	defer db.Close()
	flowBase, ok := cfg.Base(config.BaseFlow)
	ledgerTbl := cfg.Table(config.BaseFlow, "ledger")
	if !ok || ledgerTbl == "" || flowBase.AppToken == "" {
		return fmt.Errorf("配置缺少 flow base（feishu.bitable.bases.flow）")
	}
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)

	det, _, err := client.GetInstanceDetail(ctx, opts.Instance)
	if err != nil {
		return fmt.Errorf("读登记实例 %s: %w", short(opts.Instance), err)
	}
	if !strings.EqualFold(det.Status, "APPROVED") {
		return fmt.Errorf("登记实例 %s 状态是 %s（只处理 APPROVED）", short(opts.Instance), det.Status)
	}
	ws, err := feishu.ParseForm(det.Form)
	if err != nil {
		return fmt.Errorf("解析登记表单: %w", err)
	}
	ff := parseFlowForm(cfg, ws)
	ff.ApplicantID = det.UserID
	ff.ApplicantOID = det.OpenID
	ff.InstanceCode = det.InstanceCode

	// 目标流水行：① 本地映射 ②「流水审批ID」反查 ③ 备注精确匹配 ④ 金额匹配
	ledgerRecID, purchaseCode := "", ""
	regIdx := 0
	if r, ok, err := db.GetFlowRegister(ctx, opts.Instance); err == nil && ok {
		ledgerRecID, purchaseCode, regIdx = r.LedgerRecordID, r.PurchaseInstanceCode, r.ItemIndex
		if r.State == store.FlowRegisterApplied && !opts.Force {
			fmt.Printf("  = 登记单 %s 已经覆盖过流水行（%s），跳过\n", short(opts.Instance), ledgerRecID)
			return nil
		}
	}

	// ★ 2026-11-30 新口径：一笔采购只建一张登记单（ItemIndex=0、没有单行映射）。
	//   它的金额是整笔采购的**合计**，绝不能拿去覆盖某一行 —— 只回写共有信息到所有行。
	if purchaseCode != "" && regIdx <= 0 {
		var attach []map[string]string
		if len(ff.Screenshots) > 0 {
			var uerr error
			attach, uerr = uploadScreenshotsToBitable(ctx, client, flowBase.AppToken, ff.Screenshots, opts.Instance)
			if uerr != nil {
				fmt.Printf("  ⚠ 转账截图转存失败（不影响其它字段）: %v\n", uerr)
			} else {
				fmt.Printf("  ✓ 转账截图转存 %d 张\n", len(attach))
			}
		}
		return applyPerPurchaseRegister(ctx, cfg, client, db, ff, purchaseCode, opts.Instance,
			attach, flowBase.AppToken, ledgerTbl, opts.DryRun)
	}

	if ledgerRecID == "" && purchaseCode != "" {
		// 本地有映射但没记到行 → 按明细序号对采购的流水行
		if p, ok, _ := db.GetPurchase(ctx, purchaseCode); ok {
			if it, ok2, _ := db.GetFlowRegister(ctx, opts.Instance); ok2 {
				ledgerRecID = ledgerRecordIDAt(p.LedgerRecordIDs, it.ItemIndex-1)
			}
		}
	}
	how := ""
	if ledgerRecID == "" {
		// ★ notify 模式（登记人自己开单）没有本地映射，靠**备注/金额**认行：
		//   我们发私信时把要照抄的备注给到他，备注就是天然的对账键。
		id, h, err := matchLedgerRowForRegister(ctx, cfg, client, flowBase.AppToken, ledgerTbl, ff, opts.Instance)
		if err != nil {
			return err
		}
		ledgerRecID, how = id, h
	}
	if ledgerRecID != "" && purchaseCode == "" {
		if p, ok, _ := db.PurchaseByLedgerRecord(ctx, ledgerRecID); ok {
			purchaseCode = p.PurchaseInstanceCode
		}
	}
	fmt.Printf("▶ 流水登记 %s：类型=%s 金额=%.2f 来源=%s 去向=%s → 流水行 %s%s\n",
		short(opts.Instance), orDash(ff.Kind), ff.Amount(), orDash(ff.Source), orDash(ff.Destination),
		orDash(short(ledgerRecID)), func() string {
			if how == "" {
				return ""
			}
			return "（按" + how + "匹配）"
		}())

	// 转账截图 → 多维表格附件（临时直链 24h 失效，必须转存）
	var attach []map[string]string
	if len(ff.Screenshots) > 0 {
		attach, err = uploadScreenshotsToBitable(ctx, client, flowBase.AppToken, ff.Screenshots, opts.Instance)
		if err != nil {
			fmt.Printf("  ⚠ 转账截图转存失败（不影响其它字段）: %v\n", err)
		} else {
			fmt.Printf("  ✓ 转账截图转存 %d 张\n", len(attach))
		}
	}

	fields := ledgerOverwriteFields(cfg, ff, attach)
	if opts.DryRun {
		b, _ := json.Marshal(fields)
		fmt.Printf("  [dry-run] %s\n", trunc(string(b), 400))
		return nil
	}
	if ledgerRecID != "" {
		if err := client.UpdateBitableRecord(ctx, flowBase.AppToken, ledgerTbl, ledgerRecID, fields); err != nil {
			_ = db.SetFlowRegisterState(ctx, opts.Instance, store.FlowRegisterFailed, err.Error())
			return fmt.Errorf("覆盖流水行 %s 失败: %w%s", ledgerRecID, err,
				writeDeniedHint(ctx, client, cfg, flowBase.AppToken, err))
		}
		fmt.Printf("  ✓ 已按登记数据覆盖流水行 %s（%d 个字段）\n", ledgerRecID, len(fields))
	} else {
		// 不是采购派生的（登记人自己提的流水）→ 新建一行。
		// 这行没有采购提交人，所以「关联人」= 登记人自己（可归因）。
		if fid := cfg.Field("ledger", "related_user"); fid != "" && ff.ApplicantOID != "" {
			fields[fid] = []map[string]any{{"id": ff.ApplicantOID}}
		}
		recID, err := client.CreateBitableRecord(ctx, flowBase.AppToken, ledgerTbl, fields)
		if err != nil {
			_ = db.SetFlowRegisterState(ctx, opts.Instance, store.FlowRegisterFailed, err.Error())
			return fmt.Errorf("新建流水行失败: %w%s", err, writeDeniedHint(ctx, client, cfg, flowBase.AppToken, err))
		}
		ledgerRecID = recID
		fmt.Printf("  ✓ 已新建流水行 %s（登记人自建流水，无采购来源）\n", recID)
	}
	// ★ 2026-11-23：这次 upsert 必须带上"第几条明细"。
	//   以前漏传 ItemIndex，ON CONFLICT 会把建单时写好的序号刷成 0
	//   → 新口径的开票判据 item_index>0 不成立 → 登记完成后**一张发票单都不建**
	//   （实测 11-08 起 20 笔已登记完成的采购全都没发票单，用户报「关联人没收到发票单」）。
	//   序号来源：本地已有序号 > 按采购的流水行顺序还原。
	regIdx = 0
	if prevReg, found, rerr := db.GetFlowRegister(ctx, opts.Instance); rerr == nil && found {
		regIdx = prevReg.ItemIndex
	}
	if regIdx <= 0 {
		regIdx = deriveItemIndex(ctx, db, purchaseCode, ledgerRecID)
	}
	if err := db.UpsertFlowRegister(ctx, store.FlowRegisterSync{
		InstanceCode:         opts.Instance,
		PurchaseInstanceCode: purchaseCode,
		LedgerRecordID:       ledgerRecID,
		ItemIndex:            regIdx,
		State:                store.FlowRegisterApplied,
	}); err != nil {
		fmt.Printf("  ⚠ 本地留痕失败（不影响流水）: %v\n", err)
	}

	// 新采购：本明细登记完成就为它单独开票；老采购：该采购的全部明细都登记完了才开一张
	if purchaseCode != "" {
		if err := maybeCreateInvoices(ctx, cfg, client, db, purchaseCode); err != nil {
			return err
		}
	}
	fmt.Printf("✓ 流水登记 %s 处理完成（流水行 %s）\n", short(opts.Instance), ledgerRecID)
	return nil
}

// applyPerPurchaseRegister 把"一采购一张"的登记数据回写到该采购的**全部**流水行。
//
// 与逐明细口径的区别（用户 2026-11-30）：
//   - 登记单金额 = 该采购所有明细之和，**不能**覆盖任何一行的金额；
//   - 只写共有信息：收支方向 / 发生日期 / 金额来源 / 金额去向 / 转账截图 /
//     是否走流动资金 / 流水审批ID；
//   - 备注、科目、项目组、金额都是逐明细的，不动。
//
// 金额只做**一致性校验**：登记单合计 ≠ 各行之和时只告警（说明表被手工改过），
// 仍按登记数据回写共有字段，不因为对不上就整笔不回写。
func applyPerPurchaseRegister(ctx context.Context, cfg *config.Config, c *feishu.Client,
	db *store.DB, ff *flowForm, purchaseCode, instanceCode string,
	attach []map[string]string, appToken, ledgerTbl string, dryRun bool) error {

	p, ok, err := db.GetPurchase(ctx, purchaseCode)
	if err != nil {
		return fmt.Errorf("读采购留痕失败: %w", err)
	}
	if !ok || p == nil || len(p.LedgerRecordIDs) == 0 {
		return fmt.Errorf("采购 %s 本地没有流水行留痕，无法回写（一采购一张登记单需要知道它的全部流水行）",
			short(purchaseCode))
	}
	fmt.Printf("▶ 流水登记 %s（整采购口径）：类型=%s 合计=%.2f → 采购 %s 的 %d 行流水\n",
		short(instanceCode), orDash(ff.Kind), ff.Amount(), short(purchaseCode), len(p.LedgerRecordIDs))

	// 一致性校验：登记单金额 vs 各行金额之和（只告警）。
	if total := ff.Amount(); total > 0 {
		amtHdr := cfg.Field("ledger", "amount")
		sum, read := 0.0, 0
		for _, id := range p.LedgerRecordIDs {
			rec, rerr := c.GetBitableRecord(ctx, appToken, ledgerTbl, id)
			if rerr != nil {
				continue
			}
			sum += floatVal(rec.Fields[amtHdr])
			read++
		}
		if read > 0 && !sameMoney(sum, total) {
			fmt.Printf("  ⚠ 登记单合计 %.2f 与该采购 %d 行流水之和 %.2f 对不上（只告警，仍回写共有字段）\n",
				total, read, sum)
		}
	}

	fields := ledgerSharedFields(cfg, ff, attach)
	if dryRun {
		b, _ := json.Marshal(fields)
		fmt.Printf("  [dry-run] 将回写 %d 行：%s\n", len(p.LedgerRecordIDs), trunc(string(b), 400))
		return nil
	}
	failed := 0
	for _, id := range p.LedgerRecordIDs {
		if uerr := c.UpdateBitableRecord(ctx, appToken, ledgerTbl, id, fields); uerr != nil {
			failed++
			fmt.Printf("  ✗ 回写流水行 %s 失败: %v%s\n", id, uerr,
				writeDeniedHint(ctx, c, cfg, appToken, uerr))
		}
	}
	if failed > 0 {
		_ = db.SetFlowRegisterState(ctx, instanceCode, store.FlowRegisterFailed,
			fmt.Sprintf("%d 行流水回写失败", failed))
		return fmt.Errorf("回写流水行失败 %d/%d 行（可重跑本实例）", failed, len(p.LedgerRecordIDs))
	}
	fmt.Printf("  ✓ 已回写 %d 行流水的共有字段（%d 个字段；各行金额不动）\n",
		len(p.LedgerRecordIDs), len(fields))
	if err := db.UpsertFlowRegister(ctx, store.FlowRegisterSync{
		InstanceCode:         instanceCode,
		PurchaseInstanceCode: purchaseCode,
		LedgerRecordID:       "",
		ItemIndex:            0,
		State:                store.FlowRegisterApplied,
	}); err != nil {
		fmt.Printf("  ⚠ 本地留痕失败（不影响流水）: %v\n", err)
	}
	fmt.Printf("✓ 流水登记 %s 处理完成（整采购 %d 行）\n", short(instanceCode), len(p.LedgerRecordIDs))
	return nil
}

// ledgerSharedFields 是"整采购一张登记单"通过后回写到每一行的字段：
// 只含这笔采购共有的信息，**不含金额**（每行金额是各自明细的），也不碰备注/科目/项目组。
func ledgerSharedFields(cfg *config.Config, ff *flowForm, attach []map[string]string) map[string]any {
	F := func(k string) string { return cfg.Field("ledger", k) }
	f := map[string]any{}
	if ff.Kind != "" {
		if v := F("direction"); v != "" {
			f[v] = ff.Direction()
		}
	}
	if ff.DateMS > 0 {
		if v := F("occurred_at"); v != "" {
			f[v] = ff.DateMS
		}
	}
	if ff.Source != "" {
		if v := F("amount_source"); v != "" {
			f[v] = ff.Source
		}
	}
	if ff.Destination != "" {
		if v := F("amount_dest"); v != "" {
			f[v] = ff.Destination
		}
	}
	if len(attach) > 0 {
		if v := F("screenshots"); v != "" {
			f[v] = attach
		}
	}
	if ff.WorkingCapital != "" {
		if v := F("working_capital"); v != "" {
			f[v] = ff.WorkingCapital
		}
	}
	if v := F("flow_id"); v != "" {
		f[v] = map[string]string{
			"link": buildApprovalApplink(cfg, ff.InstanceCode),
			"text": "查看流水登记",
		}
	}
	return f
}

// FlowRegisterRejectOptions 是一次「流水登记被拒」清理的入参。
type FlowRegisterRejectOptions struct {
	CfgPath  string
	Instance string
	DryRun   bool
	Force    bool // 即使本地已标 rejected 也重跑
}

// IsRegisterRejected 判断原始状态是不是「已拒绝」。
//
// ★ 只认"拒绝"，**不**认撤回/取消/撤销（用户 2026-09-29 口径）：
// 登记人自己撤回多半是想改了重交，把它当成"个人垫付"是误伤。
func IsRegisterRejected(raw string) bool {
	return store.StateWord(raw) == "已拒绝"
}

// RejectFlowRegister 处理一张**被审批人拒绝**的「27-流水登记」（用户 2026-09-29 需求）：
//
//	① 删掉「27 - 收支表」里对应的流水行（这笔记账作废）
//	② 在「27采购申请表」里把该采购的**所有明细行**勾上「个人垫付」
//	③ 本地留痕标 rejected（终态），补漏扫描不再重放
//
// 业务口径：流水登记被拒 = 这笔不该走项目流水，等于由个人先垫付；
// 因此流水表不留这条账，采购表要留下"个人垫付"的标记。
//
// 幂等：本地 state=rejected 直接跳过；流水行已被删（RecordIdNotFound）也算成功。
func RejectFlowRegister(ctx context.Context, opts FlowRegisterRejectOptions) error {
	cfgPath := opts.CfgPath
	if cfgPath == "" {
		p, err := config.FindConfigFile()
		if err != nil {
			return err
		}
		cfgPath = p
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if opts.Instance == "" {
		return fmt.Errorf("必须指定流水登记实例 code")
	}
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return fmt.Errorf("打开本地库失败: %w", err)
	}
	defer db.Close()

	flowBase, ok := cfg.Base(config.BaseFlow)
	ledgerTbl := cfg.Table(config.BaseFlow, "ledger")
	if !ok || ledgerTbl == "" || flowBase.AppToken == "" {
		return fmt.Errorf("配置缺少 flow base（feishu.bitable.bases.flow）")
	}
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)

	ledgerRecID, purchaseCode, itemIdx := "", "", 0
	if r, found, err := db.GetFlowRegister(ctx, opts.Instance); err == nil && found {
		if r.State == store.FlowRegisterRejected && !opts.Force {
			fmt.Printf("  = 登记单 %s 已处理过（被拒，流水行已删）→ 跳过\n", short(opts.Instance))
			return nil
		}
		ledgerRecID, purchaseCode, itemIdx = r.LedgerRecordID, r.PurchaseInstanceCode, r.ItemIndex
	}

	// ★ 2026-11-30 新口径：一笔采购一张登记单 → 被拒时删掉**这笔采购的全部流水行**。
	//   老口径（按明细一张）仍只删自己那一行。
	perPurchase := purchaseCode != "" && itemIdx <= 0
	if perPurchase {
		p, ok, perr := db.GetPurchase(ctx, purchaseCode)
		if perr == nil && ok && p != nil && len(p.LedgerRecordIDs) > 0 {
			fid := cfg.Field("ledger", "flow_id")
			for _, id := range p.LedgerRecordIDs {
				if opts.DryRun {
					fmt.Printf("  [dry-run] 将删除流水行 %s（整采购口径）\n", id)
					continue
				}
				rec, gerr := client.GetBitableRecord(ctx, flowBase.AppToken, ledgerTbl, id)
				if gerr != nil {
					fmt.Printf("  ⚠ 流水行 %s 读不到（当作已删）: %v\n", id, gerr)
					continue
				}
				if fid != "" && !strings.Contains(string(rec.Fields[fid]), opts.Instance) {
					fmt.Printf("  ⚠ 流水行 %s 的「流水审批ID」不指向本登记单 → 不删\n", id)
					continue
				}
				if derr := client.DeleteBitableRecord(ctx, flowBase.AppToken, ledgerTbl, id); derr != nil {
					return fmt.Errorf("删除流水行 %s 失败: %w", id, derr)
				}
				fmt.Printf("  ✓ 已删除流水行 %s（这笔流水作废）\n", id)
			}
			ledgerRecID = ""
		} else {
			fmt.Printf("  ⚠ 采购 %s 本地没有流水行留痕，整采购口径无法删除\n", short(purchaseCode))
		}
	}

	// ① 找流水行：本地映射优先；没有就按「流水审批ID」里含本登记单 code 反查
	if !perPurchase && ledgerRecID == "" {
		ledgerRecID = findLedgerRowByFlowID(ctx, cfg, client, flowBase.AppToken, ledgerTbl, opts.Instance)
	}
	if ledgerRecID != "" && purchaseCode == "" {
		if p, ok, _ := db.PurchaseByLedgerRecord(ctx, ledgerRecID); ok {
			purchaseCode = p.PurchaseInstanceCode
		}
	}

	// ② 删除流水行（删前校验：这一行确实指向本登记单，绝不误删）
	switch {
	case perPurchase:
		// 整采购口径已在上面统一删除
	case ledgerRecID == "":
		fmt.Printf("  ⚠ 找不到该登记单对应的流水行（可能已删）—— 只做采购表标记\n")
	case opts.DryRun:
		fmt.Printf("  [dry-run] 将删除流水行 %s\n", ledgerRecID)
	default:
		rec, err := client.GetBitableRecord(ctx, flowBase.AppToken, ledgerTbl, ledgerRecID)
		fid := cfg.Field("ledger", "flow_id")
		switch {
		case err != nil:
			fmt.Printf("  ⚠ 流水行 %s 读不到（当作已删）: %v\n", ledgerRecID, err)
		case fid != "" && !strings.Contains(string(rec.Fields[fid]), opts.Instance):
			fmt.Printf("  ⚠ 流水行 %s 的「流水审批ID」不指向本登记单 → **不删**，只做标记\n", ledgerRecID)
		default:
			if err := client.DeleteBitableRecord(ctx, flowBase.AppToken, ledgerTbl, ledgerRecID); err != nil {
				return fmt.Errorf("删除流水行 %s 失败: %w", ledgerRecID, err)
			}
			fmt.Printf("  ✓ 已删除流水行 %s（这笔流水作废）\n", ledgerRecID)
		}
	}

	// ③ 采购表：整笔采购的所有明细行勾上「个人垫付」
	marked, markErr := markPersonalAdvance(ctx, cfg, client, db, purchaseCode, opts.DryRun)
	if markErr != nil {
		return markErr
	}
	if purchaseCode == "" {
		fmt.Printf("  ⚠ 找不到对应的采购实例（可能是登记人自建流水）→ 无人可标\n")
	}

	// ④ 本地留痕（终态）
	if !opts.DryRun {
		note := fmt.Sprintf("被拒绝：删除流水行 %s，采购表标记 %d 行", ledgerRecID, marked)
		if err := db.MarkFlowRegisterRejected(ctx, opts.Instance, note); err != nil {
			fmt.Printf("  ⚠ 本地留痕失败（不影响已完成的清理）: %v\n", err)
		}
	}
	fmt.Printf("✓ 流水登记 %s（被拒）清理完成\n", short(opts.Instance))
	return nil
}

// findLedgerRowByFlowID 在收支表里找「流水审批ID」指向该登记单的那一行（只读）。
func findLedgerRowByFlowID(ctx context.Context, cfg *config.Config, c *feishu.Client,
	appToken, tableID, instanceCode string) string {

	rows, err := listLedgerRows(ctx, cfg, c, appToken, tableID)
	if err != nil {
		fmt.Printf("  ⚠ 读收支表失败: %v\n", err)
		return ""
	}
	for _, r := range rows {
		if instanceCode != "" && strings.Contains(r.FlowID, instanceCode) {
			return r.RecordID
		}
	}
	return ""
}

// markPersonalAdvance 把该采购在「27采购申请表」里的**所有明细行**勾上「个人垫付」。
// 返回标记行数。
//
// 定位方式：按 SourceID（= 采购实例 code）搜表；搜不到再退回本地
// purchase_sync.request_record_ids。这样即使表被重建/行被换过也不会漏。
func markPersonalAdvance(ctx context.Context, cfg *config.Config, c *feishu.Client,
	db *store.DB, purchaseCode string, dryRun bool) (int, error) {

	if purchaseCode == "" {
		return 0, nil
	}
	prBase, ok := cfg.Base(config.BasePurchaseRequest)
	if !ok {
		fmt.Printf("  ⚠ 没配 purchase_request base → 跳过「个人垫付」标记\n")
		return 0, nil
	}
	tbl := cfg.Table(config.BasePurchaseRequest, "request")
	field := cfg.Field("purchase", "personal_advance")
	if tbl == "" || field == "" {
		return 0, fmt.Errorf("配置缺少 采购申请表 / 「%s」列（先跑 cmd/purchase-request-init）", field)
	}

	// 候选行：SourceID 匹配 + 本地留痕兜底
	var ids []string
	seen := map[string]bool{}
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	recs, err := c.SearchBitableRecordsAll(ctx, prBase.AppToken, tbl, feishu.SearchOptions{PageSize: 500})
	if err != nil {
		fmt.Printf("  ⚠ 读采购申请表失败（改用本地留痕）: %v\n", err)
	} else {
		srcField := cfg.Field("purchase", "source_id")
		for i := range recs {
			if sourceMatchesPurchase(textOfField(recs[i].Fields[srcField]), purchaseCode) {
				add(recs[i].RecordID)
			}
		}
	}
	if len(ids) == 0 {
		if p, ok, _ := db.GetPurchase(ctx, purchaseCode); ok {
			for _, id := range p.RequestRecordIDs {
				add(id)
			}
		}
	}
	if len(ids) == 0 {
		fmt.Printf("  ⚠ 采购申请表里找不到采购 %s 的行\n", short(purchaseCode))
		return 0, nil
	}
	if dryRun {
		fmt.Printf("  [dry-run] 将把 %d 行标为「个人垫付」: %v\n", len(ids), ids)
		return len(ids), nil
	}
	marked, failed := 0, 0
	for _, id := range ids {
		if err := c.UpdateBitableRecord(ctx, prBase.AppToken, tbl, id,
			map[string]any{field: true}); err != nil {
			failed++
			fmt.Printf("  ✗ 标记 %s 失败: %v\n", id, err)
			continue
		}
		marked++
	}
	fmt.Printf("  ✓ 已把 %d 行标为「个人垫付」%s（该采购全部明细）\n", marked,
		map[bool]string{true: fmt.Sprintf("，%d 行失败", failed), false: ""}[failed > 0])
	return marked, nil
}

// sourceMatchesPurchase 判断采购申请表的 SourceID 是否指向该采购实例。
// 服务写的是**裸实例 code**；历史导入行是 base64 复合串。
func sourceMatchesPurchase(sid, purchaseCode string) bool {
	sid = strings.TrimSpace(sid)
	if sid == "" || purchaseCode == "" {
		return false
	}
	if sid == purchaseCode || strings.HasPrefix(sid, purchaseCode) {
		return true
	}
	if c := instanceCodeFromSourceID(sid); c != "" {
		return c == purchaseCode || strings.HasPrefix(purchaseCode, c) || strings.HasPrefix(c, purchaseCode)
	}
	return false
}

// isDateRangeErr 判断建单失败是不是"日期超出表单允许范围"。
func isDateRangeErr(err error) bool {
	if err == nil {
		return false
	}
	m := err.Error()
	return strings.Contains(m, "out of range") || (strings.Contains(m, "date") && strings.Contains(m, "1390001"))
}

// dropFormField 从表单里去掉某个控件（用于"某项被表单拒了就退一步"）。
func dropFormField(form []map[string]any, id string) []map[string]any {
	if id == "" {
		return form
	}
	out := make([]map[string]any, 0, len(form))
	for _, f := range form {
		if v, _ := f["id"].(string); v == id {
			continue
		}
		out = append(out, f)
	}
	return out
}

// sameDay 判断两个时间是不是同一个自然日（本地时区）。
func sameDay(a, b time.Time) bool {
	return a.Year() == b.Year() && a.YearDay() == b.YearDay()
}

// ledgerOverwriteFields 组"按登记数据覆盖流水行"的字段。
//
// ★ 覆盖是显式的（不受 write_policy.only_fill_blank 限制）：用户明确"以登记数据为主"。
// 但**空值不覆盖** —— 登记人没填的项保持原样，否则会把采购写的好数据抹掉。
func ledgerOverwriteFields(cfg *config.Config, ff *flowForm, attach []map[string]string) map[string]any {
	F := func(k string) string { return cfg.Field("ledger", k) }
	f := map[string]any{}
	if ff.Kind != "" {
		if v := F("direction"); v != "" {
			f[v] = ff.Direction()
		}
	}
	if amt := ff.Amount(); amt != 0 {
		if v := F("amount"); v != "" {
			f[v] = amt
		}
	}
	if ff.DateMS > 0 {
		if v := F("occurred_at"); v != "" {
			f[v] = ff.DateMS
		}
	}
	if n := strings.TrimSpace(ff.Note); n != "" {
		if v := F("note"); v != "" {
			f[v] = n
		}
	}
	if ff.Source != "" {
		if v := F("amount_source"); v != "" {
			f[v] = ff.Source
		}
	}
	if ff.Destination != "" {
		if v := F("amount_dest"); v != "" {
			f[v] = ff.Destination
		}
	}
	if len(attach) > 0 {
		if v := F("screenshots"); v != "" {
			f[v] = attach
		}
	}
	if v := F("flow_id"); v != "" {
		f[v] = map[string]string{
			"link": buildApprovalApplink(cfg, ff.InstanceCode),
			"text": "查看流水登记",
		}
	}

	// ★ 「按类型二选一」（用户 2026-09-30，2026-10-12 收窄）：
	//   转入(收入) → 只该有「金额来源」；科目 / 项目组 / 金额去向 都该为空
	//   支出       → 只该有「金额去向」；**只有流动资金**的支出才清掉「金额来源」
	//
	// 为什么：科目/项目组是**采购/预算**的归属，只有支出才有意义；
	//   收入（学校报销、卖闲置、本金结余…）不属于任何项目组，挂着就是错的。
	//
	// ★ 2026-10-12 用户口径：「流水表如果不是流动资金采购，现在也需要写金额来源」。
	//   原来"支出就清金额来源"把**个人/老师先垫的钱**也抹掉了 —— 那正是要记的东西。
	//   判定沿用 rules.fund_source_map：映射到「流动资金」的（学校报销/竞赛经费/
	//   大创经费 = 队里账上的钱）才清；众筹资金（个人补贴）/指导老师垫付 保留。
	// ★ 只在类型**明确**时清理：Kind 为空时什么都不动，避免把数据误抹。
	// ★ 必须放在赋值**之后** —— 否则清掉的单元格会被上面的写入填回来。
	isIncome := ff.Kind == "转入"
	kindKnown := isIncome || ff.Kind == "支出"
	clear := func(key string) {
		if v := F(key); v != "" {
			f[v] = nil // 写 null = 清空该单元格
		}
	}
	if isIncome {
		clear("subject")
		clear("group")
		clear("amount_dest")
	} else if kindKnown { // 支出
		if cfg.Dict.Rules.FundSourceMap[ff.Source] == "流动资金" {
			clear("amount_source")
		}
	}
	return f
}

// ledgerRowView 是一条流水行里"认行"要用的几个值。
type ledgerRowView struct {
	RecordID  string
	FlowID    string  // 流水审批ID 原文（含登记单 code）
	Note      string  // 🔗 备注
	Amount    float64 // 🔗 金额
	Direction string  // 收支方向
	// ApplySerial 是「🔗 关联申请单ID」的**显示文本**。它只有在"文本本身就是采购
	// 申请编号"（如 202609180001）时才可信；服务代建的行写的是"查看采购审批"这类
	// 按钮文案。对不上时必须用 ApplyRaw 顺链接查真编号（见 applyident.go）。
	ApplySerial string
	// ApplyRaw 是「🔗 关联申请单ID」的原始 JSON（链接里带 instanceId）。
	ApplyRaw json.RawMessage
	// Progress 是「发票收集进度」当前值（已通过的行不用再写，保证回写幂等）。
	Progress string
	// InvoiceTask 是「🔗 关联发票任务」附件单元格的原文（判断"这一格是不是已经有人放了文件"）。
	InvoiceTask json.RawMessage
	// ProjectGroup 是「🔗 项目组」（品名兜底时用来对部门）。
	ProjectGroup string
}

// listLedgerRows 读全表（只读）。收支表是给人看的表，量级小（几十~几百行）。
func listLedgerRows(ctx context.Context, cfg *config.Config, c *feishu.Client,
	appToken, tableID string) ([]ledgerRowView, error) {

	recs, err := c.SearchBitableRecords(ctx, appToken, tableID, nil, 500)
	if err != nil {
		return nil, err
	}
	F := func(k string) string { return cfg.Field("ledger", k) }
	out := make([]ledgerRowView, 0, len(recs))
	for i := range recs {
		f := recs[i].Fields
		out = append(out, ledgerRowView{
			RecordID:     recs[i].RecordID,
			FlowID:       string(f[F("flow_id")]),
			Note:         textOfField(f[F("note")]),
			Amount:       floatVal(f[F("amount")]),
			Direction:    textOfField(f[F("direction")]),
			ApplySerial:  urlText(f[F("apply_link")]),
			ApplyRaw:     f[F("apply_link")],
			Progress:     textOfField(f[F("invoice_progress")]),
			InvoiceTask:  f[F("invoice_task")],
			ProjectGroup: textOfField(f[F("group")]),
		})
	}
	return out, nil
}

// matchLedgerRowForRegister 给一张（登记人自己开的）登记单找它该覆盖的流水行。
//
// 认行顺序（notify 模式下没有本地映射，必须靠数据本身）：
//
//	①「流水审批ID」里已经有这张登记单的 code（事件重放 / 上次部分成功）
//	② 备注**逐字相同**（我们私信里让他照抄的备注就是为此设计的）：唯一命中即用；
//	   多条命中 → 再用金额收敛
//	③ 金额相同 + 收支方向相同，且该行还没被登记过（流水审批ID 为空）：唯一命中即用
//	   （防"他改了备注"）
//	④ 都不中 → 返回空（调用方按"登记人自建流水"新建一行）
//
// 命中多条时**返回错误而不是随便挑一行**：宁可让人看一眼，也不要把钱记到错的行上。
func matchLedgerRowForRegister(ctx context.Context, cfg *config.Config, c *feishu.Client,
	appToken, tableID string, ff *flowForm, instanceCode string) (string, string, error) {

	rows, err := listLedgerRows(ctx, cfg, c, appToken, tableID)
	if err != nil {
		return "", "", fmt.Errorf("读收支表失败: %w", err)
	}
	return pickLedgerRow(rows, ff, instanceCode)
}

// pickLedgerRow 是 matchLedgerRowForRegister 的纯函数内核（便于单测）。
func pickLedgerRow(rows []ledgerRowView, ff *flowForm, instanceCode string) (string, string, error) {
	for _, r := range rows {
		if instanceCode != "" && strings.Contains(r.FlowID, instanceCode) {
			return r.RecordID, "流水审批ID", nil
		}
	}
	note := strings.TrimSpace(ff.Note)
	if note != "" {
		var hits []ledgerRowView
		for _, r := range rows {
			if strings.TrimSpace(r.Note) == note {
				hits = append(hits, r)
			}
		}
		if len(hits) == 1 {
			return hits[0].RecordID, "备注", nil
		}
		if len(hits) > 1 {
			// 同备注多条（同一笔采购多条明细、他复制了同样的备注）→ 用金额收敛
			var narrowed []ledgerRowView
			for _, r := range hits {
				if sameMoney(r.Amount, ff.Amount()) {
					narrowed = append(narrowed, r)
				}
			}
			if len(narrowed) == 1 {
				return narrowed[0].RecordID, "备注+金额", nil
			}
			return "", "", fmt.Errorf("备注「%s」匹配到 %d 条流水行（金额收敛后 %d 条），"+
				"无法确定该覆盖哪一行 —— 请人工核对（登记单 %s）",
				note, len(hits), len(narrowed), short(instanceCode))
		}
	}
	// 备注没命中：用"金额 + 方向 + 还没登记过"兜底
	var cands []ledgerRowView
	for _, r := range rows {
		if r.FlowID != "" && r.FlowID != "null" {
			continue // 已经被别的登记单覆盖过
		}
		if !sameMoney(r.Amount, ff.Amount()) {
			continue
		}
		if ff.Kind != "" && r.Direction != "" && r.Direction != ff.Direction() {
			continue
		}
		cands = append(cands, r)
	}
	if len(cands) == 1 {
		return cands[0].RecordID, "金额", nil
	}
	return "", "", nil
}

// sameMoney 金额比较（分位容差）。
func sameMoney(a, b float64) bool {
	d := a - b
	if d < 0 {
		d = -d
	}
	return d < 0.011
}

// allLedgerRowsRegistered 判断"这笔采购的流水行是否都**真的登记完**了"。
//
// ★ 2026-10-14 修一个实测出来的提前开票 bug：
//
//	旧判据是流水行的「流水审批ID」非空 —— 但那一列是**代建登记单的时候就写上去的**
//	（见 createFlowRegisterDraft），登记人一张都没提交，也会被判成"全部已登记"。
//	实测：采购 402453A8（3 条明细）刚代建出 3 张登记单，登记人只提交了第 3 张，
//	就被判成「3/3 行流水已登记」并给提交人开了发票单。
//
// 现在的判据：本地库 `flow_register.state == applied` —— 只有 RunFlowRegister
// 把登记数据**真的覆盖进流水行**之后才会置位。
// 老单（没有 `flow_register` 留痕，例如流水登记功能上线前处理的）退回旧判据，
// 否则它们永远开不出票。
func allLedgerRowsRegistered(ctx context.Context, cfg *config.Config, c *feishu.Client,
	db *store.DB, purchaseCode, appToken, tableID string, ledgerIDs []string) (bool, int, int, error) {

	if len(ledgerIDs) == 0 {
		return false, 0, 0, nil
	}
	total := len(ledgerIDs)

	// ① 优先看登记单留痕：每一张都得是 applied。
	if db != nil && purchaseCode != "" {
		if prev, ok, err := db.GetPurchase(ctx, purchaseCode); err == nil && ok {
			codes := prev.FlowRegisterCodes
			if len(codes) > 0 {
				applied := 0
				for _, code := range codes {
					if code == "" {
						continue
					}
					r, ok, err := db.GetFlowRegister(ctx, code)
					if err != nil {
						return false, applied, total, err
					}
					if ok && r.State == store.FlowRegisterApplied {
						applied++
					}
				}
				if len(codes) < total {
					// 还有明细没建出登记单 → 肯定没登记完
					return false, applied, total, nil
				}
				return applied == total, applied, total, nil
			}
		}
	}

	// ② 老单兜底：看流水行的「流水审批ID」非空（覆盖时会写上去）。
	rows, err := listLedgerRows(ctx, cfg, c, appToken, tableID)
	if err != nil {
		return false, 0, total, err
	}
	byID := map[string]ledgerRowView{}
	for _, r := range rows {
		byID[r.RecordID] = r
	}
	done, seen := 0, 0
	for _, id := range ledgerIDs {
		r, ok := byID[id]
		if !ok {
			continue // 行被人删了 → 不计入
		}
		seen++
		if strings.TrimSpace(r.FlowID) != "" && r.FlowID != "null" {
			done++
		}
	}
	return seen > 0 && done == seen, done, seen, nil
}

// uploadScreenshotsToBitable 把登记单的转账截图（临时直链）转存成多维表格附件。
func uploadScreenshotsToBitable(ctx context.Context, c *feishu.Client, appToken string,
	urls []string, tag string) ([]map[string]string, error) {

	var out []map[string]string
	for i, u := range urls {
		var buf bytes.Buffer
		res, err := c.DownloadTmpURL(ctx, u, &buf)
		if err != nil {
			return out, err
		}
		name := fmt.Sprintf("转账截图-%s-%d%s", short(tag), i+1, extByContentType(res.ContentType))
		tok, err := c.UploadMedia(ctx, appToken, "bitable_image", name, buf.Bytes())
		if err != nil {
			return out, err
		}
		out = append(out, map[string]string{"file_token": tok})
	}
	return out, nil
}

// maybeCreateInvoiceForPurchase 在**该采购的流水行都登记过**之后，给采购提交人
// 开「27发票收集」（预填 + 各登记单的付款截图），并私信通知。
//
// 判据：draft 模式看本地库 `flow_register.state == applied`（登记数据真的覆盖进流水行）；
// 老单退回看流水行的「流水审批ID」。为什么要等全部：发票单是按**整笔采购**开的
// （「名称」列是所有明细名），少一行就开票，金额/截图都会缺。
func maybeCreateInvoiceForPurchase(ctx context.Context, cfg *config.Config, client *feishu.Client,
	db *store.DB, purchaseCode string, opts invoiceBuildOpts) error {

	prev, ok, err := db.GetPurchase(ctx, purchaseCode)
	if err != nil {
		return err
	}
	if !ok {
		return nil // 不是本服务写的采购（人工录的），不掺和
	}
	if prev.InvoiceInstanceCode != "" {
		fmt.Printf("  = 发票单已代建过（%s），跳过\n", short(prev.InvoiceInstanceCode))
		return nil
	}
	// ★ 2026-10-26：级联作废过的采购（墓碑）不再开票。
	if prev.DraftState == "voided" {
		fmt.Printf("  ⊘ 采购 %s 已被级联作废 → 不再开票\n", short(purchaseCode))
		return nil
	}
	flowBase, hasFlow := cfg.Base(config.BaseFlow)
	ledgerTbl := cfg.Table(config.BaseFlow, "ledger")
	if !hasFlow || ledgerTbl == "" {
		return fmt.Errorf("配置缺少 flow base")
	}
	ready, done, total, err := allLedgerRowsRegistered(ctx, cfg, client, db,
		purchaseCode, flowBase.AppToken, ledgerTbl, prev.LedgerRecordIDs)
	if err != nil {
		return err
	}
	if !ready {
		fmt.Printf("  ⏳ 还有 %d/%d 行流水没登记 → 暂不开票\n", total-done, total)
		return nil
	}

	inv, ok := cfg.ApprovalByRole(config.RoleInvoiceCollect)
	if !ok || inv.Code == "" {
		return fmt.Errorf("配置里没有 role=invoice_collect 的审批")
	}
	det, _, err := client.GetInstanceDetail(ctx, purchaseCode)
	if err != nil {
		return fmt.Errorf("读采购实例 %s: %w", short(purchaseCode), err)
	}
	info, err := parsePurchase(det)
	if err != nil {
		return err
	}
	deptByName, _ := loadDepts(ctx, client, db, cfg)

	// 各登记单的「金额来源 / 是否走流动资金」→ 拿来预填发票单的「资金来源」。
	// ★ 2026-11-30：发票审批单已删除「付款记录」控件 → 转账截图不再转存/预填
	//   （写已删除的控件会让建单报 1390001）。付款凭证只留在收支表「🔗 付款/收款截图」。
	// 登记单 code 从流水行的「流水审批ID」里取。
	rows, err := listLedgerRows(ctx, cfg, client, flowBase.AppToken, ledgerTbl)
	if err != nil {
		return err
	}
	byID := map[string]ledgerRowView{}
	for _, r := range rows {
		byID[r.RecordID] = r
	}
	for _, id := range prev.LedgerRecordIDs {
		r, ok := byID[id]
		if !ok {
			continue
		}
		code := registerCodeFromFlowID(r.FlowID)
		if code == "" {
			continue
		}
		rdet, _, err := client.GetInstanceDetail(ctx, code)
		if err != nil {
			fmt.Printf("  ⚠ 读登记单 %s 失败（发票单的资金来源可能留空）: %v\n", short(code), err)
			continue
		}
		rws, err := feishu.ParseForm(rdet.Form)
		if err != nil {
			continue
		}
		rff := parseFlowForm(cfg, rws)
		// 「金额来源」只有登记单里有（采购审批表单没有这个控件）→ 拿来预填发票单的
		// 「资金来源」。多行流水取第一条非空值：同一笔采购的钱来源应当一致。
		if info.LedgerFundSource == "" && rff.Source != "" {
			info.LedgerFundSource = rff.Source
		}
		if info.WorkingCapital == "" && rff.WorkingCapital != "" {
			info.WorkingCapital = rff.WorkingCapital
		}
	}

	// 幂等键：老口径默认 = 采购实例号；"拒绝后重开"时加被拒实例的短 code 当后缀。
	invoiceCode, err := createInvoiceDraftWithKey(ctx, cfg, client, db, deptByName, inv.Code, info,
		nil, invoiceIdemKey(info.InstanceCode, opts.KeySuffix))
	if err != nil {
		_ = db.UpsertPurchase(ctx, store.PurchaseSync{
			PurchaseInstanceCode: purchaseCode, ApprovalCode: info.ApprovalCode,
			ApplicantUserID: info.ApplicantID, PurchaseStatus: info.Status,
			ProjectGroup: info.ProjectGroup, MirrorRecordID: prev.MirrorRecordID,
			LedgerRecordIDs: prev.LedgerRecordIDs, RequestRecordIDs: prev.RequestRecordIDs,
			FlowRegisterCodes:   prev.FlowRegisterCodes,
			InvoiceInstanceCode: invoiceCode, DraftState: "failed", LastError: err.Error(),
		})
		return fmt.Errorf("代建发票单失败: %w", err)
	}
	fmt.Printf("  ✓ 已代建发票单 %s 并退回发起人（%d/%d 行流水已登记）\n",
		short(invoiceCode), done, total)
	_ = db.UpsertPurchase(ctx, store.PurchaseSync{
		PurchaseInstanceCode: purchaseCode, ApprovalCode: info.ApprovalCode,
		ApplicantUserID: info.ApplicantID, PurchaseStatus: info.Status,
		ProjectGroup: info.ProjectGroup, MirrorRecordID: prev.MirrorRecordID,
		LedgerRecordIDs: prev.LedgerRecordIDs, RequestRecordIDs: prev.RequestRecordIDs,
		FlowRegisterCodes:   prev.FlowRegisterCodes,
		InvoiceInstanceCode: invoiceCode, DraftState: "awaiting_applicant",
	})
	// ★ 2026-11-23：老口径（整单一张）也要把单号写进每条明细流水行的「关联发票任务」。
	for _, rid := range prev.LedgerRecordIDs {
		if lerr := writeLedgerInvoiceTaskLink(ctx, cfg, client, invoiceCode, rid); lerr != nil {
			fmt.Printf("  ⚠ 写流水行 %s「关联发票任务」失败: %v\n", rid, lerr)
		}
	}
	_ = notifyApplicant(ctx, cfg, client, info, invoiceCode, opts.Note)
	return nil
}

// registerCodeFromFlowID 从流水行「流水审批ID」的值里取出登记单实例 code。
// 值形态是 [{"link":"...instanceId=<code>","text":"查看流水登记"}]。
func registerCodeFromFlowID(raw string) string {
	if raw == "" {
		return ""
	}
	// 优先从 applink 的 instanceId= 参数取
	for _, sep := range []string{"instanceId%3D", "instanceId="} {
		if i := strings.Index(raw, sep); i >= 0 {
			rest := raw[i+len(sep):]
			if j := strings.IndexAny(rest, "&\"\\"); j >= 0 {
				rest = rest[:j]
			}
			if len(rest) >= 8 {
				return rest
			}
		}
	}
	// 兜底：值里直接是实例 code（36 位 UUID）
	var m []string
	for _, seg := range strings.Split(raw, "\"") {
		if len(seg) == 36 && strings.Count(seg, "-") == 4 {
			m = append(m, seg)
		}
	}
	if len(m) > 0 {
		return m[0]
	}
	return ""
}

// downloadAndUploadApprovalFile 下载临时直链 → 上传到审批系统 → 返回 file code。
func downloadAndUploadApprovalFile(ctx context.Context, c *feishu.Client, url, name string) (string, error) {
	var buf bytes.Buffer
	res, err := c.DownloadTmpURL(ctx, url, &buf)
	if err != nil {
		return "", err
	}
	full := name + extByContentType(res.ContentType)
	return c.UploadApprovalFile(ctx, full, "attachment", buf.Bytes())
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}
