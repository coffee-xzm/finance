// Command invoice-backfill —— 给"手工转入"的流水行补开「27发票收集」（**一次性脚本**）。
//
// 背景（用户 2026-10-05 口径）：收支表里有一批行在表里、本地库里却没有记录
// （历史导入 / 手工补记），它们从没走过"采购通过 → 代建发票单"的链路。
// 这个脚本按**流水行**给它们各建一张预填好的「27发票收集」，建完立刻退回发起人
// （已撤回态），让人补齐发票 / 订单截图 / 付款记录后提交。
//
// 为什么不做成常驻功能：这是一次性历史补账，判据是"本地库差集"，没有长期语义；
// 常驻服务只该处理新发生的事件。脚本默认 **dry-run**，可以先把每一行要写什么、
// 选项映射成什么全部打出来过目。
//
// ★ 幂等：CreateInstance 的 uuid = invoice-backfill-<record_id>。
//
//	同一行重跑会被飞书以 60012 拒绝，脚本把它当"已经建过"跳过 —— 可安全重跑。
//
// 用法（在**机器人**上跑，因为判据要读生产本地库）：
//
//	# ① 先看计划（默认就是 dry-run，不写任何东西）
//	./invoice-backfill -limit 3
//
//	# ② 挑一行真跑
//	./invoice-backfill -only recXXXX -dry-run=false
//
//	# ③ 全量跑（附件也一起转存）
//	./invoice-backfill -dry-run=false -attachments
//
// 判据与映射规则见 internal/pipeline/invoicebackfill.go 的注释；
// 口径、生产 dry-run 证据与已知限制见 docs/archive/30-review/37。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coffee/finance-router/internal/pipeline"
)

func main() {
	var (
		cfgPath      = flag.String("config", "", "config.yml 路径（默认自动向上查找）")
		dryRun       = flag.Bool("dry-run", true, "只打印计划；要真建单请 -dry-run=false")
		only         = flag.String("only", "", "只处理这些 record_id（逗号分隔；先拿一行试跑用）")
		limit        = flag.Int("limit", 0, "最多处理多少行（0=不限制）")
		direction    = flag.String("direction", "支出", "只处理该收支方向的行；传空串=不按方向过滤")
		includeDone  = flag.Bool("include-done", false, "连「发票收集进度=已通过」的行也处理")
		includeKnown = flag.Bool("include-known", false, "连「本地库认得」的行也处理（默认跳过）")
		withAttach   = flag.Bool("attachments", false,
			"把表格附件转存进表单：🔗 付款/收款截图→付款记录、🔗 关联发票任务→发票（要逐张下载+上传）")
		submitAs        = flag.String("as", "", "覆盖提交人 user_id（默认用该行「关联人」换出来的 user_id）")
		groupFromLedger = flag.Bool("group-from-ledger", false,
			"「物资所属部门」只认收支表的「项目组」；默认优先用「27采购申请表」的（审批表单里选的原始值）")
		report = flag.String("report", "", "JSON 报告路径（默认 data/invoice-backfill/<时间戳>.json）")
	)
	flag.Parse()

	reportPath := *report
	if reportPath == "" {
		reportPath = filepath.Join("data", "invoice-backfill",
			time.Now().Format("20060102-150405")+".json")
	}

	var onlyIDs []string
	for _, s := range strings.Split(*only, ",") {
		if s = strings.TrimSpace(s); s != "" {
			onlyIDs = append(onlyIDs, s)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	err := pipeline.BackfillInvoices(ctx, pipeline.InvoiceBackfillOptions{
		CfgPath:         *cfgPath,
		DryRun:          *dryRun,
		Only:            onlyIDs,
		Limit:           *limit,
		Direction:       *direction,
		IncludeKnown:    *includeKnown,
		IncludeDone:     *includeDone,
		WithAttachments: *withAttach,
		SubmitAs:        *submitAs,
		GroupFromLedger: *groupFromLedger,
		ReportPath:      reportPath,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "\n✗ %v\n", err)
		os.Exit(1)
	}
}
