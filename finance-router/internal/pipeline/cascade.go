// cascade.go —— 「任一阶段作废 → 整条链路一起作废」。
//
// 用户 2026-10-26 口径：
//
//	「现在对于采购、流水、发票，如果有任何一个阶段被人撤回，就撤回所有，
//	  并删掉表格中的相关字段。」
//
// 一条链路 = 采购审批实例 → N 张「27-流水登记」（一条费用明细一张）→ 1 张「27发票收集」。
// 成员关系记在本地 `purchase_sync`（ledger/request/flow_register/invoice），见 store/purchase.go。
//
// 作废一个阶段时按下面的顺序做：
//
//	① 找出链路成员（采购实例 / 其它登记单 / 发票单）；
//	② 把**还活着**（审批中，含"退回待重提"）的成员统统**撤回**
//	   —— 飞书只允许**发起人**撤自己的单，所以用各实例详情里的 user_id 调 CancelInstance；
//	③ 删掉我们写过的表行：收支表 + 采购申请表（采购侧）、报销核对 + 报销整合（发票侧）；
//	④ 清本地留痕：submission/evidence、flow_register、purchase_sync。
//
// 撤不回的情况：飞书不允许撤回**已通过**的实例。那种只能删表行，审批实例会留在
// "已通过" —— 日志里会明确说一句，不装作撤成功了。
//
// 为什么要级联：三个阶段本来就是一件事（一笔采购的记账 → 报销）。只撤一个的话，
// 后面每一个下游都还"活着"：流水行还挂在收支表里、发票单还占着发票号码、核对表里
// 还留着一行等着人处理 —— 人会以为这笔还作数。
package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
	"github.com/coffee/finance-router/internal/store"
)

// CascadeMember 是链路里的一个审批实例。
type CascadeMember struct {
	Code  string
	Role  string // config.RolePurchase / RoleLedgerRegister / RoleInvoiceCollect
	Label string // 人读：采购 / 流水登记 / 发票收集
}

// CascadePlan 是一条链路的成员清单（Origin 是触发作废的那个）。
//
// Invoices 是这笔采购名下**所有**发票单：老口径一采购一张，新口径一明细一张，可能有多张。
type CascadePlan struct {
	Origin      string // 触发作废的实例 code
	OriginRole  string
	Purchase    string
	Invoices    []string
	Registers   []string
	PurchaseRow *store.PurchaseSync // 原始留痕（删行前要用它的 record_id 清单）
}

// Members 返回除 Origin 之外的其它成员（要去撤回的那批）。
func (p CascadePlan) Members() []CascadeMember {
	var out []CascadeMember
	if p.Purchase != "" && p.Purchase != p.Origin {
		out = append(out, CascadeMember{Code: p.Purchase, Role: config.RolePurchase, Label: "采购"})
	}
	for _, r := range p.Registers {
		if r == "" || r == p.Origin {
			continue
		}
		out = append(out, CascadeMember{Code: r, Role: config.RoleLedgerRegister, Label: "流水登记"})
	}
	for _, inv := range p.Invoices {
		if inv == "" || inv == p.Origin {
			continue
		}
		out = append(out, CascadeMember{Code: inv, Role: config.RoleInvoiceCollect, Label: "发票收集"})
	}
	return out
}

// planCascade 拼出链路成员（纯函数，便于单测）。
//
// purchase 为空 = 自建发票单/自建登记单，没有采购链路 → 只清它自己。
//
// invoices 是这笔采购名下的全部发票单（明细口径），可为 nil；老口径的整单发票单取自 p 本身。
func planCascade(role, origin string, p *store.PurchaseSync, regs []store.FlowRegisterSync,
	invoices []string) CascadePlan {
	pl := CascadePlan{Origin: origin, OriginRole: role, PurchaseRow: p}
	if p == nil {
		return pl
	}
	pl.Purchase = p.PurchaseInstanceCode
	invSeen := map[string]bool{}
	for _, c := range append([]string{p.InvoiceInstanceCode}, invoices...) {
		if c == "" || invSeen[c] {
			continue
		}
		invSeen[c] = true
		pl.Invoices = append(pl.Invoices, c)
	}
	seen := map[string]bool{}
	for _, r := range regs {
		if r.InstanceCode == "" || seen[r.InstanceCode] {
			continue
		}
		seen[r.InstanceCode] = true
		pl.Registers = append(pl.Registers, r.InstanceCode)
	}
	// 兜底：本地 flow_register 表可能被清过，purchase_sync 上还记着一份 code 清单。
	for _, code := range p.FlowRegisterCodes {
		if code == "" || seen[code] {
			continue
		}
		seen[code] = true
		pl.Registers = append(pl.Registers, code)
	}
	return pl
}

// CascadeVoid 把一个阶段作废扩散到整条链路（见文件头）。
//
// 幂等：第二次跑时链路留痕已经清掉（或成员都是终态），只会打日志、不会重复删/撤。
func CascadeVoid(ctx context.Context, cfg *config.Config, role, instanceCode string) error {
	if instanceCode == "" {
		return nil
	}
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return fmt.Errorf("打开本地库失败: %w", err)
	}
	defer db.Close()

	// ── ① 找出链路成员 ──
	var p *store.PurchaseSync
	switch role {
	case config.RolePurchase:
		if v, ok, e := db.GetPurchase(ctx, instanceCode); e == nil && ok {
			p = v
		}
	case config.RoleInvoiceCollect:
		if v, ok, e := db.PurchaseByInvoice(ctx, instanceCode); e == nil && ok {
			p = v
		}
	case config.RoleLedgerRegister:
		if fr, ok, e := db.GetFlowRegister(ctx, instanceCode); e == nil && ok && fr.PurchaseInstanceCode != "" {
			if v, ok2, e2 := db.GetPurchase(ctx, fr.PurchaseInstanceCode); e2 == nil && ok2 {
				p = v
			}
		}
	}
	var regs []store.FlowRegisterSync
	var invs []string
	if p != nil && p.PurchaseInstanceCode != "" {
		if rs, e := db.FlowRegistersOfPurchase(ctx, p.PurchaseInstanceCode); e == nil {
			regs = rs
		}
		invs, _ = db.InvoiceCodesOfPurchase(ctx, p.PurchaseInstanceCode)
	}
	pl := planCascade(role, instanceCode, p, regs, invs)
	fmt.Printf("  ⊖ 级联作废：%s %s（链路：采购=%s 发票=%s 流水登记=%d 张）\n",
		roleLabel(role), short(instanceCode), dashOr(pl.Purchase), joinOrDash(pl.Invoices), len(pl.Registers))

	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)

	// ── ② 撤回还活着的成员（已通过/已作废的撤不了，也不该撤）──
	var withdrawn, unstuck []string
	for _, m := range pl.Members() {
		approval, ok := cfg.ApprovalByRole(m.Role)
		if !ok || approval.Code == "" {
			continue
		}
		det, _, derr := client.GetInstanceDetail(ctx, m.Code)
		if derr != nil {
			unstuck = append(unstuck, fmt.Sprintf("%s %s（读不到详情：%v）", m.Label, short(m.Code), derr))
			continue
		}
		if store.IsRejectedState(det.Status) {
			continue // 已经是终态，不用撤
		}
		if !strings.EqualFold(det.Status, "PENDING") && store.StateWord(det.Status) != "审批中" {
			unstuck = append(unstuck, fmt.Sprintf("%s %s（%s，撤不回来）",
				m.Label, short(m.Code), store.StateWord(det.Status)))
			continue
		}
		if cerr := client.CancelInstance(ctx, approval.Code, m.Code, det.UserID); cerr != nil {
			unstuck = append(unstuck, fmt.Sprintf("%s %s（撤回失败：%v）", m.Label, short(m.Code), cerr))
			continue
		}
		withdrawn = append(withdrawn, fmt.Sprintf("%s %s", m.Label, short(m.Code)))
		fmt.Printf("    ← 已撤回%s %s（发起人 %s）\n", m.Label, short(m.Code), det.UserID)
	}
	for _, u := range unstuck {
		fmt.Printf("    ⚠ 没撤成：%s\n", u)
	}

	// ── ③④ 删表行 + 清本地留痕 ──
	var errs []string
	deleted := 0
	// 要清的发票单：链路上的全部发票单（一明细一张或老口径一张）；作废的若是发票单本身，它也要清。
	invoiceCodes := append([]string{}, pl.Invoices...)
	if role == config.RoleInvoiceCollect && !containsCode(invoiceCodes, instanceCode) {
		invoiceCodes = append(invoiceCodes, instanceCode)
	}
	// ★ 顺序有讲究：先清**发票侧**（它的 record_id 只能从 purchase_sync 反查），
	//   发票侧清干净了再清采购侧 —— 因为 PurgePurchase 会把 purchase_sync 一起删掉，
	//   要是先删了它、发票那边又失败，就再也找不到那张发票了（只能人工翻表）。
	invoicePurged := true
	for _, invoiceCode := range invoiceCodes {
		if n, e := PurgeInstance(ctx, cfg, invoiceCode); e != nil {
			errs = append(errs, fmt.Sprintf("清发票 %s 的行: %v", short(invoiceCode), e))
			invoicePurged = false
			continue
		} else {
			deleted += n
			if n > 0 {
				fmt.Printf("    ⊖ 发票 %s：删掉 %d 行（报销核对 + 报销整合）\n", short(invoiceCode), n)
			}
			// 本地留痕：证据/分组/提交（PurgeInstance 只管表，不管本地库）。
			if e := db.DeleteInstance(ctx, invoiceCode); e != nil {
				errs = append(errs, fmt.Sprintf("清发票 %s 本地留痕: %v", short(invoiceCode), e))
			}
			// 发票单已删：把采购侧指向它的关联（老口径与明细口径）一并清掉。
			if _, e := db.ClearInvoiceLink(ctx, invoiceCode); e != nil {
				errs = append(errs, fmt.Sprintf("清发票 %s 的采购关联: %v", short(invoiceCode), e))
			}
		}
	}
	if pl.Purchase != "" {
		if !invoicePurged {
			// 发票还没清掉 → 保留采购留痕，等补漏扫描重跑这一单（那时才拿得到发票 id）。
			errs = append(errs, fmt.Sprintf("采购 %s 的表行暂未清理（发票侧没清成功，留着链路等重试）",
				short(pl.Purchase)))
		} else if n, e := PurgePurchase(ctx, cfg, pl.Purchase); e != nil {
			errs = append(errs, fmt.Sprintf("清采购 %s 的行: %v", short(pl.Purchase), e))
		} else {
			deleted += n
			if n > 0 {
				fmt.Printf("    ⊖ 采购 %s：删掉 %d 行（收支表 + 采购申请表）\n", short(pl.Purchase), n)
			}
			// ★ 立个墓碑：purchase_sync 不能就这么消失。
			//   否则**补漏扫描**（cmd/serve/catchup.go）下次扫到这张"已通过但本地没处理过"
			//   的采购，会把流水行/申请行/登记单重新建出来 —— 刚作废的东西又活了（实测风险，
			//   扫描窗口是最近若干天）。
			if e := db.UpsertPurchase(ctx, store.PurchaseSync{
				PurchaseInstanceCode: pl.Purchase,
				PurchaseStatus:       "VOIDED",
				DraftState:           "voided",
				LastError: fmt.Sprintf("级联作废：%s %s 被撤回（%s）",
					roleLabel(role), short(instanceCode), joinOrDash(invoiceCodes)),
			}); e != nil {
				errs = append(errs, fmt.Sprintf("写作废墓碑: %v", e))
			}
		}
	}
	for _, r := range pl.Registers {
		if e := db.DeleteFlowRegister(ctx, r); e != nil {
			errs = append(errs, fmt.Sprintf("清流水登记 %s 本地留痕: %v", short(r), e))
		}
	}

	// ── 留一笔账：级联作废是"人做的决定"，写进链里可回溯 ──
	if len(withdrawn) > 0 || deleted > 0 {
		note := fmt.Sprintf("级联作废：%s %s 作废 → 撤回 %d 个下游（%s）、删表行 %d 行",
			roleLabel(role), instanceCode, len(withdrawn), strings.Join(withdrawn, "、"), deleted)
		if len(unstuck) > 0 {
			note += fmt.Sprintf("；另有 %d 个撤不回：%s", len(unstuck), strings.Join(unstuck, "；"))
		}
		detail, _ := json.Marshal(map[string]any{
			"note":              note,
			"kind":              "cascade_void",
			"origin":            instanceCode,
			"origin_role":       role,
			"withdrawn":         withdrawn,
			"withdraw_failed":   unstuck,
			"rows_deleted":      deleted,
			"purchase_instance": pl.Purchase,
			"invoice_instance":  strings.Join(invoiceCodes, ","),
			"registers":         pl.Registers,
		})
		if _, e := db.AppendAuditNote(ctx, "system", string(detail)); e != nil {
			fmt.Printf("    ⚠ 写链说明失败（不影响作废）: %v\n", e)
		}
		// 级联作废会删掉已经进过账的行 —— 这么"重"的动作必须让管理员当场知道，
		// 而不是等人某天发现收支表少了一笔。
		if admin := cfg.Feishu.AdminUserID; admin != "" {
			msg := fmt.Sprintf("【级联作废】%s %s 作废\n· 已撤回下游：%s\n· 已删表行：%d 行\n· 撤不回来：%s\n（采购=%s 发票=%s）",
				roleLabel(role), instanceCode, joinOrDash(withdrawn), deleted, joinOrDash(unstuck),
				dashOr(pl.Purchase), joinOrDash(invoiceCodes))
			if e := client.SendTextMessage(ctx, "user_id", admin, msg); e != nil {
				fmt.Printf("    ⚠ 通知管理员失败（不影响作废）: %v\n", e)
			}
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// roleLabel 把角色名翻成人话（日志/通知用）。
func roleLabel(role string) string {
	switch role {
	case config.RolePurchase:
		return "采购"
	case config.RoleLedgerRegister:
		return "流水登记"
	case config.RoleInvoiceCollect:
		return "发票收集"
	}
	return role
}

func dashOr(s string) string {
	if s == "" {
		return "—"
	}
	return short(s)
}

// cascadeTimeout 给一次级联作废留够时间（要挨个读详情 + 撤回 + 删行）。
const cascadeTimeout = 5 * time.Minute

// CascadeVoidWithTimeout 是给常驻服务用的包装：单次级联别占满事件处理的时间预算。
func CascadeVoidWithTimeout(ctx context.Context, cfg *config.Config, role, instanceCode string) error {
	ctx2, cancel := context.WithTimeout(ctx, cascadeTimeout)
	defer cancel()
	return CascadeVoid(ctx2, cfg, role, instanceCode)
}

// joinOrDash 把列表拼成人读的一行；空列表给个破折号（日志/通知里不留空白）。
func joinOrDash(items []string) string {
	if len(items) == 0 {
		return "—"
	}
	return strings.Join(items, "、")
}

// containsCode 判断 code 是否已在列表里。
func containsCode(list []string, code string) bool {
	for _, c := range list {
		if c == code {
			return true
		}
	}
	return false
}

// DescribeCascade 是 `serve -task cascade -instance <code>`（默认 dry-run）：
// 把"如果现在级联作废，会撤回谁、会删哪些行"打印出来 —— **不做任何修改**。
//
// 为什么需要：级联作废是破坏性的（发票单一被撤回，连采购写过的流水行/申请行一起没）。
// 上线后要能先看清楚再动手，也方便出事时复盘。
func DescribeCascade(ctx context.Context, cfg *config.Config, instanceCode string) error {
	if instanceCode == "" {
		return fmt.Errorf("要指定 -instance（采购 / 流水登记 / 发票收集 任一实例 code）")
	}
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return fmt.Errorf("打开本地库失败: %w", err)
	}
	defer db.Close()

	// 角色与留痕（与真正的级联共用同一套解析，避免两处口径漂移）。
	role := guessCascadeRole(ctx, cfg, instanceCode)
	var p *store.PurchaseSync
	switch role {
	case config.RolePurchase:
		if v, ok, _ := db.GetPurchase(ctx, instanceCode); ok {
			p = v
		}
	case config.RoleLedgerRegister:
		if fr, ok, _ := db.GetFlowRegister(ctx, instanceCode); ok && fr.PurchaseInstanceCode != "" {
			if v, ok2, _ := db.GetPurchase(ctx, fr.PurchaseInstanceCode); ok2 {
				p = v
			}
		}
	default: // 发票收集
		if v, ok, _ := db.PurchaseByInvoice(ctx, instanceCode); ok {
			p = v
		}
	}
	var regs []store.FlowRegisterSync
	var invs []string
	if p != nil && p.PurchaseInstanceCode != "" {
		regs, _ = db.FlowRegistersOfPurchase(ctx, p.PurchaseInstanceCode)
		invs, _ = db.InvoiceCodesOfPurchase(ctx, p.PurchaseInstanceCode)
	}
	pl := planCascade(role, instanceCode, p, regs, invs)

	fmt.Printf("== 级联作废预演（只读）==\n")
	fmt.Printf("触发作废：%s %s\n", roleLabel(role), instanceCode)
	fmt.Printf("链路成员：采购=%s  发票=%s  流水登记=%s\n",
		dashOr(pl.Purchase), joinOrDash(pl.Invoices), joinOrDash(pl.Registers))

	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	if ms := pl.Members(); len(ms) > 0 {
		fmt.Println("\n会被撤回的成员：")
		for _, m := range ms {
			det, _, derr := client.GetInstanceDetail(ctx, m.Code)
			if derr != nil {
				fmt.Printf("  · %s %s  读不到详情：%v\n", m.Label, short(m.Code), derr)
				continue
			}
			switch {
			case store.IsRejectedState(det.Status):
				fmt.Printf("  · %s %s  已是「%s」→ 跳过\n", m.Label, short(m.Code), store.StateWord(det.Status))
			case !strings.EqualFold(det.Status, "PENDING") && store.StateWord(det.Status) != "审批中":
				fmt.Printf("  · %s %s  是「%s」→ **撤不回来**（只删它的行）\n",
					m.Label, short(m.Code), store.StateWord(det.Status))
			default:
				fmt.Printf("  · %s %s  审批中 → 会以发起人 %s 的名义撤回\n",
					m.Label, short(m.Code), det.UserID)
			}
		}
	} else {
		fmt.Println("\n没有其它成员要撤回（自建单，或链路里还没有下游实例）。")
	}

	fmt.Println("\n会被删掉的行：")
	if p != nil {
		fmt.Printf("  · 收支表：%s\n", joinOrDash(p.LedgerRecordIDs))
		fmt.Printf("  · 采购申请表：%s\n", joinOrDash(p.RequestRecordIDs))
	} else {
		fmt.Println("  · 采购侧：无（没有采购链路）")
	}
	if len(pl.Invoices) > 0 {
		for _, code := range pl.Invoices {
			fmt.Printf("  · 报销核对 + 报销整合：实例 %s 的全部行（运行时先查再删）\n", short(code))
		}
	} else if role == config.RoleInvoiceCollect {
		fmt.Printf("  · 报销核对 + 报销整合：实例 %s 的全部行（运行时先查再删）\n", short(instanceCode))
	} else {
		fmt.Println("  · 发票侧：无")
	}
	fmt.Println("\n（只读预演，什么都没改。要真做：同一条命令加 -task-apply）")
	return nil
}

// CascadeTask / DescribeCascadeTask 是给 `-task cascade` 用的薄包装（自己找配置、开库）。
func CascadeTask(cfgPath, instanceCode string) error {
	cfg, err := loadCfgOrFind(cfgPath)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), cascadeTimeout)
	defer cancel()
	return CascadeVoid(ctx, cfg, guessCascadeRole(ctx, cfg, instanceCode), instanceCode)
}

// DescribeCascadeTask 只读预演。
func DescribeCascadeTask(cfgPath, instanceCode string) error {
	cfg, err := loadCfgOrFind(cfgPath)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	return DescribeCascade(ctx, cfg, instanceCode)
}

// guessCascadeRole 按三个留痕表反查这个实例在链路里的角色（运维预演/补跑用）。
func guessCascadeRole(ctx context.Context, cfg *config.Config, instanceCode string) string {
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return config.RoleInvoiceCollect
	}
	defer db.Close()
	if _, ok, _ := db.GetPurchase(ctx, instanceCode); ok {
		return config.RolePurchase
	}
	if _, ok, _ := db.GetFlowRegister(ctx, instanceCode); ok {
		return config.RoleLedgerRegister
	}
	return config.RoleInvoiceCollect
}
