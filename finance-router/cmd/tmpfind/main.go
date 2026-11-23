// 临时只读探针：按审批编号在「27发票收集」今天的实例里找 code。
package main

import (
	"context"
	"flag"
	"fmt"
	"time"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
)

func main() {
	serial := flag.String("serial", "", "审批编号")
	code := flag.String("code", "", "直接给实例 code：打印详情/表单/时间线")
	flag.Parse()
	p, _ := config.FindConfigFile()
	cfg, err := config.Load(p)
	if err != nil {
		panic(err)
	}
	inv, ok := cfg.ApprovalByRole(config.RoleInvoiceCollect)
	if !ok {
		panic("no invoice_collect approval")
	}
	c := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	if *code != "" {
		det, _, err := c.GetInstanceDetail(context.Background(), *code)
		if err != nil {
			panic(err)
		}
		fmt.Printf("实例 %s 编号=%s 名称=%s 状态=%s 提交人=%s\n", det.InstanceCode, det.SerialNumber, det.ApprovalName, det.Status, det.UserID)
		ws, _ := feishu.ParseForm(det.Form)
		for _, w := range ws {
			v := string(w.Value)
			if len(v) > 120 {
				v = v[:120] + "…"
			}
			fmt.Printf("  控件 %-30s type=%-12s value=%s\n", w.Name, w.Type, v)
		}
		fmt.Println("-- tasks")
		for _, t := range det.TaskList {
			fmt.Printf("  %s node=%s user=%s id=%s\n", t.Status, t.NodeName, t.UserID, t.ID)
		}
		fmt.Println("-- timeline")
		for _, t := range det.Timeline {
			fmt.Printf("  %s node=%s user=%s task=%s\n", t.Type, t.NodeKey, t.UserID, t.TaskID)
		}
		return
	}

	now := time.Now()
	items, err := c.QueryInstances(context.Background(), feishu.InstanceQueryRequest{
		ApprovalCode: inv.Code, From: now.Add(-72 * time.Hour), To: now, UserIDType: "user_id",
	})
	if err != nil {
		panic(err)
	}
	fmt.Printf("近 72h 发票单 %d 个\n", len(items))
	for _, it := range items {
		if it.Instance.SerialID == *serial {
			fmt.Printf("HIT %s\t%s\t%s\n", it.Instance.SerialID, it.Instance.Code, it.Instance.Status)
			return
		}
	}
	fmt.Println("没找到")
}
