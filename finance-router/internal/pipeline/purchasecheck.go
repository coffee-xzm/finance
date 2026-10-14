// purchasecheck.go —— 采购审批的**表单形态检查**：不合格的直接退回发起人。
//
// 用户 2026-10-14 口径：
//
//	「将商品图片和明细绑定，一个明细只能填一张，如果一个明细填了多张图片直接退回。」
//
// 表单已经把「商品图片（只能填一张）」挪进「费用明细」（每条明细一个附件控件），
// 但附件控件本身**允许选多张**，所以要服务侧兜住：
//
//	提交后（PENDING、还没到审批人手上）检查每条明细的图片张数，
//	>1 张就 specified_rollback 退回到发起人，并私信说清哪几条、各几张。
//
// 为什么在 PENDING 就退回：审批一旦通过就不可退回（没有可退的待办），
// 那时候只能人工处理；而且下游（流水/采购申请表/登记/开票）都建立在
// "一条明细一张图"的假设上。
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

// BouncePurchaseMultiImages 检查这张采购单，有明细填了多张商品图片就退回发起人。
//
// 幂等/防骚扰：
//   - 实例不是 PENDING（已通过/已拒绝/已撤回）→ 什么都不做；
//   - 实例已经处于"退回待重提"状态（Reverted）→ 不重复退（等他改完再提交）；
//   - 退回失败（例如审批节点是自动通过、没有可退的待办）→ 报错让人工接手。
//
// 返回 error 只用于"该打日志"，调用方不该因此中断事件处理。
func BouncePurchaseMultiImages(ctx context.Context, cfg *config.Config, instanceCode string) error {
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
	over := CheckItemImageOverflow(info)
	if len(over) == 0 {
		return nil
	}

	var lines []string
	for _, o := range over {
		lines = append(lines, fmt.Sprintf("  · %s：%d 张", o.Name, o.Count))
	}
	reason := fmt.Sprintf("每条费用明细只能填 1 张商品图片；这张单有 %d 条明细填了多张：\n%s\n"+
		"请把多余的图片删掉（每条明细只留 1 张）后重新提交。", len(over), strings.Join(lines, "\n"))
	fmt.Printf("  ⊘ 采购 %s：%d 条明细的商品图片多于 1 张 → 退回发起人\n",
		short(instanceCode), len(over))
	if err := rollbackToStart(ctx, client, instanceCode, reason); err != nil {
		return fmt.Errorf("退回发起人失败（需人工退回）: %w", err)
	}
	_ = sendWithAdminFallback(ctx, cfg, client, detail.UserID, "【采购单被退回】"+reason, reason)
	fmt.Printf("  ✓ 已退回发起人 %s（明细图片只能填一张）\n", detail.UserID)
	return nil
}
