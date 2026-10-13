// Command remind —— 周期提醒（每 N 天）：催"待提交"的发票单 + 汇总收支表缺字段的行。
//
// 与常驻服务里的定时器**同一份实现**（pipeline.RunRemind）：
// serve 内建每 7 天自动跑一次；这个命令是给"人工补跑 / 先看计划"用的门。
//
// 用法：
//
//	go run ./cmd/remind                 # 只是打印计划？不 —— 默认**真发**
//	go run ./cmd/remind -dry-run        # ★ 先看计划（不发消息、不写留痕）
//	go run ./cmd/remind -force          # 忽略"7 天内已提醒过/不足 7 天"
//	go run ./cmd/remind -only invoices  # 只跑发票那一半（ledger / all）
//
// 测试用（只给自己发一条，看通知长什么样）：
//
//	go run ./cmd/remind -only invoices -force -to <你的 user_id> -dry-run=false
//	# -to 会自动把 limit 设成 1，并且**不写提醒留痕** —— 真实周期不受影响
//
// 在机器人上跑（读生产本地库）：
//
//	cd /home/wdr/finance/finance-router && ./bin/serve -task remind -task-dry   # 先看
//	cd /home/wdr/finance/finance-router && ./bin/serve -task remind             # 真发
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/coffee/finance-router/internal/pipeline"
)

func main() {
	var (
		cfgPath = flag.String("config", "", "config.yml 路径（默认自动向上查找）")
		dryRun  = flag.Bool("dry-run", true, "只打印计划（默认 true；要真发请 -dry-run=false）")
		force   = flag.Bool("force", false, "忽略提醒间隔与最小挂单天数（人工补跑用）")
		only    = flag.String("only", "all", "all | invoices | ledger")
		to      = flag.String("to", "", "★测试用：把发票提醒改发给这个 user_id（默认发该单的提交人）；"+
			"不写提醒留痕，真实周期不受影响")
		limit = flag.Int("limit", 0, "每类提醒最多发几条（0=不限；-to 自测时默认 1，防刷屏）")
	)
	flag.Parse()

	// ★ 测试用：改发给自己时，默认只发 1 条 —— 否则 20 个候选全会砸到自己私信里。
	if *to != "" && *limit == 0 {
		*limit = 1
		fmt.Println("（-to 测试模式：默认只发 1 条，且不写提醒留痕；要更多请显式 -limit N）")
	}

	opts := pipeline.RemindOptions{
		CfgPath:      *cfgPath,
		DryRun:       *dryRun,
		Force:        *force,
		ToUserID:     *to,
		LimitPerKind: *limit,
	}
	switch *only {
	case "all", "":
	case "invoices":
		opts.OnlyInvoices = true
	case "ledger":
		opts.OnlyLedger = true
	default:
		fmt.Fprintf(os.Stderr, "✗ -only 只支持 all | invoices | ledger，收到 %q\n", *only)
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	if _, err := pipeline.RunRemind(ctx, opts); err != nil {
		fmt.Fprintf(os.Stderr, "\n✗ %v\n", err)
		os.Exit(1)
	}
}
