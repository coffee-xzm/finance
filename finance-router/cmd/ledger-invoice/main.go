// Command ledger-invoice —— 把「27发票收集」的**单号**补进收支表的「🔗 关联发票任务」列。
//
// 背景（用户 2026-11-09 要求）：这一列要像「🔗 关联申请单ID」那样**关联审批单号**
// （2026-11-09 已从附件列改成超链接列），但服务的链路从来没写过它 —— 实测 100% 空，
// 打开收支表看不到这笔流水对应哪张发票任务。
//
// 常驻服务已经在发票收集单**审批通过**时自动写这一列（见
// internal/pipeline/ledgerinvoice.go）；本脚本负责两件事：
//
//	① 一次性回填：历史发票单通过时还没有这个功能，那些行的单号一直是空的；
//	② 补漏：某次写表失败 / 网络抖了，重跑一次把它补上。
//
// 幂等：格子里已经有单号就跳过（绝不覆盖人填的），可以反复跑。
// **默认 dry-run**，先看计划再 -dry-run=false 真写。
//
// 用法（在机器人上跑，因为流水行映射要读生产本地库）：
//
//	./ledger-invoice                 # 只打印计划
//	./ledger-invoice -limit 3        # 先看 3 张单
//	./ledger-invoice -dry-run=false  # 真写
package main

import (
	"context"
	"flag"
	"strings"
	"time"

	"github.com/coffee/finance-router/internal/pipeline"
)

func main() {
	var (
		cfgPath = flag.String("config", "", "config.yml 路径（默认自动向上查找）")
		dryRun  = flag.Bool("dry-run", true, "只打印计划；要真写请 -dry-run=false")
		only    = flag.String("only", "", "只处理这些发票实例 code（逗号分隔；先拿一张试跑用）")
		limit   = flag.Int("limit", 0, "最多处理多少张发票单（0=不限制）")
		oneInv  = flag.String("invoice", "", "只写这一张发票单的单号（配 -ledger）")
		oneRow  = flag.String("ledger", "", "只写这一条流水行（配 -invoice）")
	)
	flag.Parse()

	var onlyCodes []string
	for _, s := range strings.Split(*only, ",") {
		if s = strings.TrimSpace(s); s != "" {
			onlyCodes = append(onlyCodes, s)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
	defer cancel()

	if *oneInv != "" || *oneRow != "" {
		if *oneInv == "" || *oneRow == "" {
			panic("-invoice 与 -ledger 必须一起给")
		}
		if err := pipeline.WriteLedgerInvoiceTaskLink(ctx, *cfgPath, *oneInv, *oneRow); err != nil {
			panic(err)
		}
		return
	}

	if err := pipeline.BackfillLedgerInvoiceTasks(ctx, pipeline.LedgerInvoiceTaskOptions{
		CfgPath: *cfgPath,
		DryRun:  *dryRun,
		Only:    onlyCodes,
		Limit:   *limit,
	}); err != nil {
		panic(err)
	}
}
