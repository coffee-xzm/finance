// purchasecheck.go —— 采购审批的**表单形态检查**：不合格的直接退回发起人。
//
// 用户口径：
//
//	2026-10-14「将商品图片和明细绑定，一个明细只能填一张，如果一个明细填了多张图片直接退回。」
//	2026-10-22「采购审批多加了一个选项：是否多张订单，他如果选的和明细填的不符，就直接打回。」
//
// 表单已经把「商品图片（只能填一张）」挪进「费用明细」（每条明细一个附件控件），
// 但附件控件本身**允许选多张**；「是否有多张订单」是 radio 控件，只能靠人填对。
// 两者都要服务侧兜住：
//
//	提交后（PENDING、还没到审批人手上）检查：
//	  · 每条明细的图片张数 > 1；
//	  · 「是否有多张订单」与费用明细条数不一致（多条明细 ⇔ 多张订单）；
//	有问题就 specified_rollback 退回到发起人，并私信说清是哪几条、怎么改。
//
// 为什么在 PENDING 就退回：审批一旦通过就不可退回（没有可退的待办），
// 那时候只能人工处理；而且下游（流水/采购申请表/登记/开票）都建立在
// "一条明细 = 一个订单 = 一张图"的假设上。
package pipeline

import (
	"context"
	"fmt"
	"strings"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
)

// ItemImageOverflow 是一条"商品图片填多了"的明细。
type ItemImageOverflow struct {
	Index int    // 第几条明细（从 1 起，按表单顺序）
	Name  string // 明细名称（人读）
	Count int    // 实际张数
}

// CheckItemImageOverflow 找出填了多张商品图片的明细（空 = 合规）。
//
// 只认**明细级**的「商品图片」（新表单）；老实例那种整单一个控件的形态不在这里判
// （它按整单的旧口径挂在第一行）。
func CheckItemImageOverflow(info *purchaseInfo) []ItemImageOverflow {
	if info == nil {
		return nil
	}
	var out []ItemImageOverflow
	for i, it := range info.Items {
		if n := len(it.Images); n > 1 {
			name := strings.TrimSpace(it.Name)
			if name == "" {
				name = fmt.Sprintf("第 %d 条明细", i+1)
			}
			out = append(out, ItemImageOverflow{Index: i + 1, Name: name, Count: n})
		}
	}
	return out
}

// CheckMultiOrderMismatch 判断「是否有多张订单」与费用明细条数是否**自相矛盾**；
// 矛盾时返回一句给提交人看的话，一致（或老单没有这个控件）时返回空串。
//
// 口径：本系统"一条费用明细 = 一个订单"（一条明细一行流水、一张商品图片、
// 一张流水登记单、一次付款）→ 多条明细只能是"多张订单"；只有一条明细只能是"否"。
// 所以这个控件是**自我声明**，服务拿它跟明细条数对账：对不上就是填错了。
func CheckMultiOrderMismatch(info *purchaseInfo) string {
	if info == nil || len(info.Items) == 0 {
		return "" // 读不出明细 → 不在这里判（交给后面的链路报错）
	}
	decl := strings.TrimSpace(info.MultiOrder)
	if decl == "" {
		return "" // 老实例（2026-10-22 之前）没有这个控件，不判
	}
	want := "否"
	if len(info.Items) > 1 {
		want = "是"
	}
	if decl == want {
		return ""
	}
	if want == "是" {
		return fmt.Sprintf("「是否有多张订单」选的是「否」，但费用明细填了 %d 条 —— "+
			"多张订单应选「是」；如果其实是同一张订单里的多件商品，请合并成一条明细", len(info.Items))
	}
	return "「是否有多张订单」选的是「是」，但费用明细只有 1 条 —— " +
		"请把每张订单各填一条明细（各自填金额和商品图片）；只有一张订单的话，请把该选项改成「否」"
}

// CheckPurchaseForm 列出这张采购单的全部表单问题（空 = 合规）。
//
// 每一条都是一句**能直接发给提交人看**的话（说清哪里不对、怎么改）。
func CheckPurchaseForm(info *purchaseInfo) []string {
	var out []string
	for _, o := range CheckItemImageOverflow(info) {
		out = append(out, fmt.Sprintf("明细「%s」填了 %d 张商品图片 —— 每条明细只能填 1 张", o.Name, o.Count))
	}
	if reason := CheckMultiOrderMismatch(info); reason != "" {
		out = append(out, reason)
	}
	return out
}

// BouncePurchaseFormChecks 检查这张采购单，表单自相矛盾/不合规就退回发起人（一次说清全部问题）。
//
// 幂等/防骚扰：
//   - 实例不是 PENDING（已通过/已拒绝/已撤回）→ 什么都不做；
//   - 实例已经处于"退回待重提"状态（Reverted）→ 不重复退（等他改完再提交）；
//   - 退回失败（例如审批节点是自动通过、没有可退的待办）→ 报错让人工接手。
//
// 返回 error 只用于"该打日志"，调用方不该因此中断事件处理。
func BouncePurchaseFormChecks(ctx context.Context, cfg *config.Config, instanceCode string) error {
	if instanceCode == "" {
		return nil
	}
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	detail, _, err := client.GetInstanceDetail(ctx, instanceCode)
	if err != nil {
		return fmt.Errorf("读采购实例 %s: %w", short(instanceCode), err)
	}
	if !strings.EqualFold(strings.TrimSpace(detail.Status), "PENDING") {
		return nil // 已经走完的单子不在这儿处理
	}
	if detail.Reverted {
		return nil // 已经退回、正等提交人改，不重复退
	}
	info, err := parsePurchase(detail)
	if err != nil {
		// 读不出表单（比如新表单又多/少了控件）→ 不拦，交给后面的链路报错
		return nil
	}
	problems := CheckPurchaseForm(info)
	if len(problems) == 0 {
		return nil
	}

	var lines []string
	for i, p := range problems {
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, p))
	}
	reason := fmt.Sprintf("这张采购单有 %d 处填写问题，请修改后重新提交：\n%s",
		len(problems), strings.Join(lines, "\n"))
	fmt.Printf("  ⊘ 采购 %s：表单检查不通过（%d 处）→ 退回发起人\n",
		short(instanceCode), len(problems))
	for _, p := range problems {
		fmt.Printf("      · %s\n", p)
	}
	if err := rollbackToStart(ctx, client, instanceCode, reason); err != nil {
		return fmt.Errorf("退回发起人失败（需人工退回）: %w", err)
	}
	_ = sendWithAdminFallback(ctx, cfg, client, detail.UserID, "【采购单被退回】"+reason, reason)
	fmt.Printf("  ✓ 已退回发起人 %s（请按上面的说明改完再提交）\n", detail.UserID)
	return nil
}
