// balance.go —— 采购审批通过后，把该采购「所属项目组」的**可用余额**私信给提交人。
//
// 用户 2026-10-13 要求：每次采购审批通过后，按「所属项目组」去一张人工维护的
// 「项目组可用余额」多维表格里查该组的可用余额，私信发给**提交人**。
//
// 这张表不是我们写的（我们只读），结构：
//
//	🔗 项目组（单选，主字段）= 与采购的「所属项目组」同名
//	可用余额（公式）          = 要报给提交人的数（可能为负 = 超支）
//
// 三条纪律：
//
//	① 这是**附赠信息**：没配表 / 读不到 / 没有这个项目组 —— 全部只告警，
//	   **绝不影响采购链路**（流水、采购申请表、登记单照旧）；
//	② 幂等：同一个采购实例只私信一次（留痕在 reminder_log，kind=purchase_balance），
//	   事件重放/补漏重跑都不会重复发；
//	③ 金额用**表里的原值**报，不做四舍五入之外的加工 —— 私信与表对不上会让人怀疑数据。
package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
	"github.com/coffee/finance-router/internal/store"
)

// balanceMaxScan 一次最多扫多少行余额表。
//
// 这张表是"一行一个项目组"（十几个组），100 足够；真超了会在日志里提示，
// 免得"没找到这个组"变成一个说不清的现象。
const balanceMaxScan = 100

// NotifyPurchaseBalance 查该采购所属项目组的可用余额并私信提交人。
//
// 返回 error 只用于"该报的日志"，调用方**不该**因为它中断采购链路 ——
// RunPurchase 只打印告警。
func NotifyPurchaseBalance(ctx context.Context, cfg *config.Config, client *feishu.Client,
	db *store.DB, info *purchaseInfo) error {

	if info == nil || !cfg.PurchaseBalanceOn() {
		return nil // 没配 = 功能关闭（静默）
	}
	if info.ProjectGroup == "" {
		fmt.Println("  ⚠ 项目组余额：这笔采购没有「所属项目组」，跳过")
		return nil
	}
	// ② 幂等：同一个采购实例只发一次。
	if at, err := db.LastReminderAt(ctx, store.ReminderPurchaseBalance, info.InstanceCode); err == nil && !at.IsZero() {
		fmt.Printf("  = 项目组余额已私信过（%s），跳过\n", at.Format("2006-01-02 15:04"))
		return nil
	}

	groupField := cfg.PurchaseBalanceGroupField()
	balanceField := cfg.PurchaseBalanceField()
	recs, err := client.SearchBitableRecords(ctx, cfg.PurchaseBalance.AppToken,
		cfg.PurchaseBalance.Table, nil, balanceMaxScan)
	if err != nil {
		return fmt.Errorf("读「项目组可用余额」表失败: %w", err)
	}
	if len(recs) >= balanceMaxScan {
		fmt.Printf("  ⚠ 项目组余额表扫到 %d 行（已达上限），可能有更靠后的行没看到\n", len(recs))
	}

	var balance float64
	found := false
	var groups []string
	for _, r := range recs {
		g := strings.TrimSpace(firstString(r.Fields[groupField]))
		if g == "" {
			continue
		}
		groups = append(groups, g)
		if g == strings.TrimSpace(info.ProjectGroup) {
			balance = firstNumber(r.Fields[balanceField])
			found = true
			break
		}
	}
	if !found {
		// 找不到不静默：把表里实际有哪些组打出来（对不上时一眼看出是改名还是漏建行）。
		return fmt.Errorf("「项目组可用余额」表里没有项目组 %q（表里是：%s）",
			info.ProjectGroup, strings.Join(groups, "/"))
	}

	text := purchaseBalanceText(cfg, info, balance)
	link := buildApprovalApplink(cfg, info.InstanceCode)
	if err := sendWithAdminFallback(ctx, cfg, client, info.ApplicantID, text,
		fmt.Sprintf("采购「%s」已通过，%s 的可用余额是 %.2f 元，请转告他（私信提交人失败）：\n%s",
			info.ProjectName, info.ProjectGroup, balance, link)); err != nil {
		return fmt.Errorf("私信提交人余额失败: %w", err)
	}
	// ② 发成功才留痕（失败时下一轮/下次事件还能再试）。
	if err := db.RecordReminder(ctx, store.Reminder{
		Kind:    store.ReminderPurchaseBalance,
		Target:  info.InstanceCode,
		Subject: info.SerialNumber,
		Detail:  fmt.Sprintf("%s 可用余额 %.2f", info.ProjectGroup, balance),
	}); err != nil {
		fmt.Printf("  ⚠ 余额私信留痕失败（不影响已发出的消息）: %v\n", err)
	}
	fmt.Printf("  ✓ 已私信 %s：%s 可用余额 %.2f 元\n", info.ApplicantID, info.ProjectGroup, balance)
	return nil
}

// purchaseBalanceText 组装私信正文。
//
// 只报**表里的原值**（可用余额）；为负时加一句人话提醒，免得提交人以为看错了。
func purchaseBalanceText(cfg *config.Config, info *purchaseInfo, balance float64) string {
	var b strings.Builder
	fmt.Fprintf(&b, "【采购已通过】%s\n", orDash(info.ProjectName))
	fmt.Fprintf(&b, "单号：%s\n", orDash(info.SerialNumber))
	fmt.Fprintf(&b, "所属项目组：%s\n", orDash(info.ProjectGroup))
	fmt.Fprintf(&b, "该组可用余额：%.2f 元\n", balance)
	if balance < 0 {
		fmt.Fprintf(&b, "（⚠ 这个组的可用余额已经是负数 = 超支，后续采购请先跟项目负责人确认）\n")
	}
	if link := buildApprovalApplink(cfg, info.InstanceCode); link != "" {
		fmt.Fprintf(&b, "采购单：%s\n", link)
	}
	return b.String()
}

// firstNumber 从一个多维表格字段值里取出数字。
//
// 实测形态（同一张表里都有）：
//
//	1500                                  -- 数字字段
//	"1500"                                -- 文本里写的数
//	{"type":2,"value":[1500]}             -- **公式**字段（可用余额/已用都是这种）
//	[1500] / {"value":1500}
//
// 取不到返回 0 —— 调用方自己决定 0 是"真的是 0"还是"读不到"（余额表里 0 是合法值）。
func firstNumber(raw json.RawMessage) float64 {
	if len(raw) == 0 || string(raw) == "null" {
		return 0
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil {
		return f
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if v, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			return v
		}
		return 0
	}
	// 对象：{"type":2,"value":[…]}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil {
		if v, ok := obj["value"]; ok {
			return firstNumber(jsonOfAny(v))
		}
	}
	// 数组：[1500] / [{"value":1500}]
	var arr []json.RawMessage
	if json.Unmarshal(raw, &arr) == nil && len(arr) > 0 {
		return firstNumber(arr[0])
	}
	return 0
}

// jsonOfAny 把 any 重新编码成 json.RawMessage（firstNumber 递归用）。
//
// 不复用别处的同名帮手：包内已有一个 mustJSON（测试/登记链路用），语义不同。
func jsonOfAny(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}
