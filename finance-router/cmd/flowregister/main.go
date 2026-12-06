// Command flowregister 手动触发「27-流水登记」这一步（docs/archive/30-review/33 §12.15）：
//
//	-settle <登记实例code>   按登记数据覆盖流水行（+ 全部明细登记完则开票）
//	-reject <登记实例code>   **被拒**的收尾：删掉收支表里的流水行，
//	                         并把该采购在「27采购申请表」的所有明细行标「个人垫付」
//	-guard  <登记实例code>   提交后守卫：金额/预填项一致 → 自动通过；不一致 → 退回
//
// 常驻服务在登记单「已通过 / 已拒绝」事件到达时自动跑同一份代码；这个命令用于
// 手动补跑 / 演练 / 排错（例如事件在断网期间丢了）。
//
// 用法：
//
//	go run ./cmd/flowregister -settle <登记实例code> -dry-run   # 只看要覆盖什么
//	go run ./cmd/flowregister -settle <登记实例code>            # 真写
//	go run ./cmd/flowregister -reject <登记实例code> -dry-run   # 被拒：只看要删/标什么
//	go run ./cmd/flowregister -reject <登记实例code>            # 被拒：真删真标
//	go run ./cmd/flowregister -guard <登记实例code> -dry-run    # 提交后守卫：只看会通过还是退回
//	go run ./cmd/flowregister -guard <登记实例code>             # 提交后守卫：真跑
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/pipeline"
)

func main() {
	cfgPath := flag.String("config", "", "config.yml 路径")
	settle := flag.String("settle", "", "流水登记实例 code：覆盖流水行")
	reject := flag.String("reject", "", "流水登记实例 code：被拒收尾（删流水行 + 采购表标「个人垫付」）")
	guard := flag.String("guard", "", "流水登记实例 code：提交后守卫（校验 → 自动通过 / 退回）")
	dryRun := flag.Bool("dry-run", false, "只打印不写入")
	force := flag.Bool("force", false, "即使本地已标 rejected 也重跑")
	flag.Parse()

	p := *cfgPath
	if p == "" {
		f, err := config.FindConfigFile()
		if err != nil {
			fmt.Fprintf(os.Stderr, "✗ %v\n", err)
			os.Exit(1)
		}
		p = f
	}
	given := 0
	for _, s := range []string{*settle, *reject, *guard} {
		if s != "" {
			given++
		}
	}
	if given == 0 {
		fmt.Fprintln(os.Stderr, "✗ 必须给 -settle / -reject / -guard <流水登记实例code>")
		os.Exit(1)
	}
	if given > 1 {
		fmt.Fprintln(os.Stderr, "✗ -settle / -reject / -guard 只能给一个")
		os.Exit(1)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	var err error
	if *guard != "" {
		err = pipeline.GuardPurchaseRegister(ctx, pipeline.RegisterGuardOptions{
			CfgPath: p, Instance: *guard, DryRun: *dryRun,
		})
	} else if *reject != "" {
		err = pipeline.RejectFlowRegister(ctx, pipeline.FlowRegisterRejectOptions{
			CfgPath: p, Instance: *reject, DryRun: *dryRun, Force: *force,
		})
	} else {
		err = pipeline.RunFlowRegister(ctx, pipeline.FlowRegisterOptions{
			CfgPath: p, Instance: *settle, DryRun: *dryRun,
		})
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "\n✗ %v\n", err)
		os.Exit(1)
	}
}
