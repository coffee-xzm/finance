// Command serve 是常驻服务：通过**长连接**接收飞书审批事件，并自动触发处理。
//
// 架构定位（docs/archive/20-synthesis/02-architecture-v0.1.md §4.8）：
//   - 事件走**出站长连接**（WebSocket），**无需公网 IP / 域名 / 内网穿透**；
//   - 长连接是**集群模式不广播**（多实例只有一个收到）→ 消费端**必须单实例**；
//   - 回调须 **3 秒内返回** → 处理函数只做"落库 + 入队"，重活交给 worker。
//
// 幂等与乱序保护：
//   - `event_id` 落库主键（飞书是"至少一次"投递，同一事件会重复到达）；
//   - 状态机白名单（事件可能乱序，晚到的旧事件不能把终态打回）。
//
// 处理链路（一个新审批被首次看到时）：
//
//	extract（下载 → PDF转PNG → 识别 → 本地入库）
//	  → sync（落到多维表格「报销核对」）
//	  → notify（需人工的行发消息给管理员）
//
// 用法：
//
//	go run ./cmd/serve                # 前台运行
//	go run ./cmd/serve -no-subscribe  # 不自动订阅（只收事件）
//	go run ./cmd/serve -dry-run       # 只收事件，不做处理
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	larkdispatcher "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkapproval "github.com/larksuite/oapi-sdk-go/v3/service/approval/v4"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
	"github.com/coffee/finance-router/internal/pipeline"
	"github.com/coffee/finance-router/internal/store"
)

// 版本信息：由构建时的 -ldflags 注入（见 scripts/deploy.sh）。
// 「机器上跑的到底是哪一版」必须能一句话问出来，否则热更新就是盲的。
var (
	version   = "dev"
	buildTime = "unknown"
)

// fakeEventObj 构造一个用于自测的事件对象（不经过网络）。
//
// approvalCode 必须由调用方传入（取自 config），**不要在这里写死**：
// 仓库是公开的，任何真实的审批定义 Code 都不该被编译进二进制。
func fakeEventObj(approvalCode, eventID, instanceCode, status string) *larkapproval.P2InstanceStatusChangedV4 {
	ac := approvalCode
	return &larkapproval.P2InstanceStatusChangedV4{
		EventV2Base: &larkevent.EventV2Base{
			Header: &larkevent.EventHeader{
				EventID: eventID, EventType: "approval_instance",
			},
		},
		Event: &larkapproval.P2InstanceStatusChangedV4Data{
			ApprovalCode: &ac, InstanceCode: &instanceCode, Status: &status,
		},
	}
}

// job 是一个待处理任务。
type job struct {
	InstanceCode string
	EventID      string
	Status       string
	// Role 是审批角色（invoice_collect / purchase），决定走哪条链路。
	Role string
}

type service struct {
	cfg    *config.Config
	client *feishu.Client
	db     *store.DB

	queue  chan job
	dryRun bool

	// 计数（原子，供退出时打印）
	received, dup, ignored, failed, processed atomic.Int64
}

func main() {
	var (
		cfgPath     = flag.String("config", "", "config.yml 路径")
		noSubscribe = flag.Bool("no-subscribe", false, "启动时不调用订阅接口")
		dryRun      = flag.Bool("dry-run", false, "只收事件与落库，不做实际处理")
		queueSize   = flag.Int("queue", 256, "待处理队列长度")
		once        = flag.String("once", "", "处理指定实例后退出（不走长连接；用于回填与自测）")
		fakeV1      = flag.String("fake-v1", "",
			"构造一个 **v1.0 协议**的假事件（原始 JSON 路径），格式 <instance_code>[:STATUS]。用于验证 v1 解析")
		fakeEvent = flag.String("fake-event", "",
			"构造一个假事件走完整事件路径，格式 <instance_code>[:STATUS]，可重复用逗号分隔。用于自测幂等与状态机")
		pidfilePath = flag.String("pidfile", defaultPidfile,
			"pidfile 路径（单实例守卫用；空字符串=关闭）")
		forceStart = flag.Bool("force", false, "忽略 pidfile 里已有的实例，强制启动")
		showVer    = flag.Bool("version", false, "打印版本后退出")
		task       = flag.String("task", "",
			"跑一次性运维任务后退出（机器人上没有 Go，只能靠这个二进制）：\n"+
				"  refresh-meta  从审批单刷新表单元信息（归属组/是否支付宝/…）\n"+
				"  regroup       用库里已有证据重算分组\n"+
				"  sync          按「一张发票一行」落表（可配 -instance 只跑一单）\n"+
				"  archive       把「通过」的行归档进整合表\n"+
				"  notify        给「待审」的行发私信\n"+
				"  remind        周期提醒（待提交发票催提交人 / 收支表缺字段汇总）\n"+
				"  sync-progress 对账补写：发票单已通过 → 流水行「发票收集进度」=已通过\n"+
				"  balance-notice 补发「项目组余额」私信（需 -instance；配 -to 只发给自己测试）\n"+
				"  purge-all     ★危险★ 清空本地库 + 核对/整合表的全部行（先自动备份）\n"+
				"  unsuppress    配合 -instance：忘掉「这单的核对行被人删过」，下次 sync 会重建\n"+
				"  reconcile     对账：人工改动留痕 + 校验哈希链（默认写链；不回写表格）\n"+
				"  review-history 配合 -instance/-row：打印某行/某实例的版本历史\n"+
				"  rebuild-review ★灾难复原★ 用链头把核对表写回（默认只打印，-task-apply 才真写）")
		taskForce = flag.Bool("task-force", false, "配合 -task regroup：连已有分组一起重算")
		taskDry   = flag.Bool("task-dry", false, "配合 -task：只打印，不写库/不写表")
		taskApply = flag.Bool("task-apply", false, "配合 -task rebuild-review：真的把链头写回表格")
		// balance-notice 专用（机器人上没有 Go，只能靠这个二进制补发/自测）
		taskInstance = flag.String("instance", "", "配合 -task balance-notice：采购实例 code")
		taskTo       = flag.String("to", "",
			"配合 -task balance-notice：收件人覆盖（user_id，测试用；改发时不写留痕）")
	)
	flag.Parse()

	if *showVer {
		fmt.Printf("serve %s (built %s)\n", version, buildTime)
		return
	}

	if *cfgPath == "" {
		p, err := config.FindConfigFile()
		if err != nil {
			fmt.Fprintf(os.Stderr, "✗ %v\n", err)
			os.Exit(1)
		}
		*cfgPath = p
	}
	// 一次性运维任务：**在开库之前**分流，避免同时开两个连接。
	// 机器人上没装 Go，这些运维动作只能由这个二进制自己提供。
	if *task != "" {
		if err := runTask(*task, *cfgPath, *taskForce, *taskDry, *taskApply, *taskInstance, *taskTo); err != nil {
			fmt.Fprintf(os.Stderr, "\n✗ %v\n", err)
			os.Exit(1)
		}
		return
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "✗ %v\n", err)
		os.Exit(1)
	}
	if cfg.Feishu.AppID == "" || cfg.Feishu.AppSecret == "" {
		fmt.Fprintln(os.Stderr, "✗ 配置缺少 feishu.app_id / app_secret")
		os.Exit(1)
	}

	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		fmt.Fprintf(os.Stderr, "✗ 打开本地库失败: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	s := &service{
		cfg:    cfg,
		client: feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret),
		db:     db,
		queue:  make(chan job, *queueSize),
		dryRun: *dryRun,
	}

	// 优雅退出：收到 SIGINT/SIGTERM 时取消 ctx，长连接会关闭
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// ── 自测入口 1：直接处理一个实例（不走事件）──
	if *once != "" {
		fmt.Println("══ 单次处理模式 ══")
		s.process(ctx, job{InstanceCode: *once, Status: "MANUAL"})
		s.printSummary()
		return
	}

	// ── 自测入口 1.5：注入 v1.0 协议的假事件（走原始 JSON 解析路径）──
	if *fakeV1 != "" {
		fmt.Println("══ v1.0 假事件注入模式 ══")
		code, status := *fakeV1, "APPROVED"
		if i := strings.LastIndex(*fakeV1, ":"); i > 0 {
			code, status = (*fakeV1)[:i], (*fakeV1)[i+1:]
		}
		body := fmt.Sprintf(`{"uuid":"fakev1_%s_%s_%d","event":{"type":"approval_instance","approval_code":"%s","instance_code":"%s","status":"%s","operate_time":"%d"}}`,
			code, status, time.Now().UnixNano(), s.cfg.Feishu.ApprovalCode, code, status, time.Now().UnixMilli())
		req := &larkevent.EventReq{Body: []byte(body)}
		if err := s.handleV1Event(ctx, "approval_instance", req); err != nil {
			fmt.Printf("  ✗ %v\n", err)
		}
		select {
		case j := <-s.queue:
			s.process(ctx, j)
		default:
		}
		s.printSummary()
		return
	}

	// ── 自测入口 2：注入假事件，走完整事件路径（幂等 + 状态机 + 处理）──
	if *fakeEvent != "" {
		fmt.Println("══ 假事件注入模式（不连飞书）══")
		for _, spec := range strings.Split(*fakeEvent, ",") {
			spec = strings.TrimSpace(spec)
			if spec == "" {
				continue
			}
			code, status := spec, "PENDING"
			if i := strings.LastIndex(spec, ":"); i > 0 {
				code, status = spec[:i], spec[i+1:]
			}
			// 用「实例号+状态+时间戳」造一个唯一 event_id；重复注入同一状态可测幂等
			eid := fmt.Sprintf("fake_%s_%s_%d", code, status, time.Now().UnixNano())
			if err := s.handleInstanceEvent(ctx,
				fakeEventObj(s.cfg.Feishu.ApprovalCode, eid, code, status)); err != nil {
				fmt.Printf("  ✗ %v\n", err)
			}
			// 排空队列（worker 在长连接分支才启动，这里手动处理）
			select {
			case j := <-s.queue:
				s.process(ctx, j)
			default:
			}
		}
		s.printSummary()
		return
	}

	fmt.Println("══ 财务常驻服务 ══")
	fmt.Printf("配置      : %s\n", *cfgPath)
	fmt.Printf("本地库    : %s\n", cfg.Paths.DB)

	// ★ 启动即校验"绑的到底是哪张表单"。
	//
	// 租户里有多个审批定义（实测 4 个）。config 里 approval_code 填错不会有任何报错：
	// 只会静默地收不到事件，或收到别的表单的数据。所以这里把 code 解析成**名字**打出来，
	// 并在配置了 approval_name_expect 时做硬校验 —— 对不上直接拒绝启动（fail closed）。
	// ★ 角色化审批绑定（docs/archive/30-review/33 §5.1）：invoice_collect + purchase。
	// 旧配置只有单个 approval_code 时退化成"一个发票收集角色"。
	// 这份列表同时被补漏扫描（catchup.go）使用，所以走同一个方法。
	approvals := s.approvalRoles()
	if len(approvals) == 0 {
		fmt.Println("审批定义  : ⚠ 未配置 feishu.approvals / approval_code")
	}
	for _, a := range approvals {
		def, derr := s.client.GetApprovalDefinition(ctx, a.Code)
		if derr != nil {
			fmt.Printf("审批定义  : [%s] %s\n            ⚠ 解析名称失败: %v\n", a.Role, a.Code, derr)
			continue
		}
		fmt.Printf("审批定义  : [%s] %s  (%s)\n", a.Role, def.ApprovalName, def.Status)
		if a.NameExpect != "" && !strings.Contains(def.ApprovalName, a.NameExpect) {
			fmt.Printf("\n✗ 拒绝启动：角色 %s 期望名称含 %q，实际是 %q\n", a.Role, a.NameExpect, def.ApprovalName)
			fmt.Println("  改 config.yml 的 feishu.approvals，或先看有哪些表单：go run ./cmd/approvals")
			os.Exit(1)
		}
	}
	fmt.Printf("处理模式  : %v\n", map[bool]string{true: "dry-run（不处理）", false: "正常"}[*dryRun])

	// 先订阅审批定义。**不调这一步，一条事件都收不到。**
	if !*noSubscribe {
		if len(approvals) == 0 {
			fmt.Println("⚠ 未配置审批定义，跳过订阅")
		}
		for _, a := range approvals {
			err := s.client.SubscribeApproval(ctx, a.Code)
			switch {
			case err == nil:
				fmt.Printf("✓ [%s] 已订阅该审批定义的实例事件\n", a.Role)
			case strings.Contains(err.Error(), "subscription existed") ||
				strings.Contains(err.Error(), "1390007"):
				fmt.Printf("✓ [%s] 该审批定义已是订阅状态（subscription existed）\n", a.Role)
			default:
				// 其它失败不退出：可能只是缺 approval:approval 权限，
				// 若管理员已在审批后台订阅过，事件仍会到达。
				fmt.Printf("⚠ [%s] 订阅调用失败（若已在审批后台订阅过可忽略）: %v\n", a.Role, err)
			}
			// 「27-流水登记」这一步是走"代建预填+撤回"还是"私信让登记人自己开单"，
			// 由审批定义决定（有没有真实审批人节点）。启动时先说清，省得事后猜。
			if a.Role == config.RoleLedgerRegister {
				m, why := pipeline.ResolveRegisterMode(ctx, s.cfg, s.client)
				fmt.Printf("           流水登记模式 = %s（%s）\n", m, why)
			}
		}
	}

	// 启动 worker（**单个**：串行处理，避免 manifest.jsonl 与飞书写入竞争）
	go s.worker(ctx)

	// ★ 补漏扫描（断网/断电/重启期间漏掉的事件不会补推，只能主动扫）：
	//   到点才扫（默认每 2 天一次，节拍存本地库、重启不重置），把"该做还没做"的实例补进队列。
	go s.catchUpLoop(ctx)

	// 启动自检：要写的收支表列还在不在（改名会静默失效，见函数注释）
	s.warnMissingLedgerColumns(ctx)
	// 启动自检：采购申请表的列 + 「商品图片」必须是附件类型
	//（2026-09-29 之后这列被改成 URL，四批采购的商品图片全部静默写失败）
	s.warnPurchaseRequestColumns(ctx)

	// ★ 周期提醒（用户 2026-10-05：每 7 天）
	//   ① 发票单停在"待提交" → 催提交人；② 收支表里不是服务写的行缺字段 → 汇总给责任人。
	//   节拍存在本地库（task_state），所以重启不会把 7 天重置成"立刻重发"。
	go s.remindLoop(ctx)

	// ★ 每小时对账一次「发票收集进度」（发票单已通过 → 流水行已通过）
	go s.progressLoop(ctx)

	// 启动后台备份
	//
	// 为什么必须有：**本地库是"唯一性"的权威**（飞书没有任何唯一索引）。
	// 库一丢，"防重复报销"就失效 —— 同一张发票能再次进库。
	// 实测教训：测试期间反复重建库，导致同一张发票被提交三次都没拦住。
	go s.backupLoop(ctx)

	// ★ 单实例守卫：长连接不广播，两个 serve 会让事件被随机分走。
	//   在建立连接**之前**抢占 pidfile，抢不到就不启动。
	if err := acquirePidfile(*pidfilePath, *forceStart); err != nil {
		fmt.Fprintf(os.Stderr, "\n✗ 拒绝启动：%v\n", err)
		os.Exit(1)
	}
	defer releasePidfile(*pidfilePath)
	if *pidfilePath != "" {
		fmt.Printf("pidfile   : %s（PID %d）\n", *pidfilePath, os.Getpid())
	}

	// 长连接 + 事件分发
	dispatcher := newDispatcher(s)
	wsClient := larkws.NewClient(cfg.Feishu.AppID, cfg.Feishu.AppSecret,
		larkws.WithEventHandler(dispatcher),
		larkws.WithLogLevel(larkcore.LogLevelInfo),
		larkws.WithAutoReconnect(true),
	)

	fmt.Println("\n正在建立长连接…（无需公网 IP；长连接不广播，故必须单实例）")
	runErr := make(chan error, 1)
	go func() { runErr <- wsClient.Start(ctx) }()

	select {
	case <-ctx.Done():
		fmt.Println("\n收到退出信号，正在关闭…")
	case err := <-runErr:
		if err != nil && !errors.Is(err, context.Canceled) {
			fmt.Fprintf(os.Stderr, "\n✗ 长连接结束: %v\n", err)
		}
	}

	// 给 worker 一点时间排空队列
	time.Sleep(500 * time.Millisecond)
	s.printSummary()
}

// printSummary 打印本次运行的事件统计。
func (s *service) printSummary() {
	fmt.Println("\n── 本次运行统计 ──")
	fmt.Printf("  收到事件   : %d\n", s.received.Load())
	fmt.Printf("  重复（幂等）: %d\n", s.dup.Load())
	fmt.Printf("  忽略       : %d\n", s.ignored.Load())
	fmt.Printf("  已处理实例 : %d\n", s.processed.Load())
	fmt.Printf("  处理失败   : %d\n", s.failed.Load())
}

// handleInstanceEvent 是事件回调。
//
// ★ 必须 3 秒内返回 —— 这里只做"落库 + 入队"，不做下载/识别。
func (s *service) handleInstanceEvent(ctx context.Context, ev *larkapproval.P2InstanceStatusChangedV4) error {
	if ev == nil || ev.Event == nil {
		return nil
	}
	e := ev.Event

	eventID := ""
	if ev.EventV2Base != nil && ev.EventV2Base.Header != nil {
		eventID = ev.EventV2Base.Header.EventID
	}
	_ = eventID
	instance := deref(e.InstanceCode)
	approvalCode := deref(e.ApprovalCode)
	status := deref(e.Status)

	s.received.Add(1)

	return s.handleInstanceFields(ctx, eventID, "approval_instance",
		approvalCode, instance, status, deref(e.OperateTime))
}

// v1Event 是 v1.0 协议事件的外层结构。
//
// 与 v2 的两点差异（重要）：
//   - **幂等键是顶层 `uuid`**，不是 header.event_id；
//   - 业务字段平铺在 `event` 对象里（v2 在 header + event 两层）。
type v1Event struct {
	Schema string `json:"schema"`
	UUID   string `json:"uuid"`
	Type   string `json:"type"`
	Event  struct {
		Type         string `json:"type"`
		ApprovalCode string `json:"approval_code"`
		InstanceCode string `json:"instance_code"`
		TaskID       string `json:"task_id"`
		Status       string `json:"status"`
		OperateTime  string `json:"operate_time"`
	} `json:"event"`
}

// handleV1Event 处理 v1.0 协议事件（原始 JSON 自己解析）。
//
// 只有 approval_instance 参与主流程；approval_task / approval_cc 收下留痕即可
// —— 但**必须返回 nil**，否则会被当作失败回调并触发飞书重推。
func (s *service) handleV1Event(ctx context.Context, eventType string, req *larkevent.EventReq) error {
	var ev v1Event
	if err := json.Unmarshal(req.Body, &ev); err != nil {
		fmt.Printf("  ⚠ %s 解析失败: %v\n", eventType, err)
		return nil
	}
	// v1 用 uuid 做幂等键
	id := ev.UUID
	if id == "" {
		id = ev.Event.InstanceCode + "_" + eventType + "_" + ev.Event.OperateTime
	}

	// 防御：解析不出关键字段时把原始 JSON 打出来，便于核对 v1 结构
	if ev.Event.InstanceCode == "" {
		fmt.Printf("  ⚠ %s 未解析出 instance_code，原始 JSON: %s\n",
			eventType, truncateStr(string(req.Body), 400))
		return nil
	}

	if eventType != "approval_instance" {
		return s.handleOtherEvent(ctx, eventType, nil,
			ev.Event.ApprovalCode, ev.Event.InstanceCode, ev.Event.Status, ev.Event.OperateTime)
	}
	return s.handleInstanceFields(ctx, id, eventType,
		ev.Event.ApprovalCode, ev.Event.InstanceCode, ev.Event.Status, ev.Event.OperateTime)
}

// handleInstanceFields 是事件处理的公共主体（v1 与 v2 共用）。
func (s *service) handleInstanceFields(ctx context.Context, eventID, eventType,
	approvalCode, instance, status, operateTime string) error {

	s.received.Add(1)

	// ① 只处理配置里绑定的审批定义；按角色路由（发票收集 / 采购）
	role := s.roleFor(approvalCode)
	if role == "" {
		s.ignored.Add(1)
		fmt.Printf("  − 跳过其它审批定义 %s（实例 %s）\n", short(approvalCode), short(instance))
		_, _, _ = s.db.RecordEvent(ctx, store.Event{
			EventID: eventID, EventType: eventType,
			ApprovalCode: approvalCode, InstanceCode: instance, Status: status,
		}, store.EventIgnored, "非本项目的审批定义")
		return nil
	}
	if instance == "" {
		s.ignored.Add(1)
		return nil
	}

	// ② 幂等
	res, first, err := s.db.RecordEvent(ctx, store.Event{
		EventID: eventID, EventType: eventType,
		ApprovalCode: approvalCode, InstanceCode: instance,
		Status: status, OperateTime: operateTime,
	}, store.EventAccepted, "")
	if err != nil {
		s.failed.Add(1)
		fmt.Printf("  ✗ 事件落库失败: %v\n", err)
		return nil
	}
	if !first || res == store.EventDuplicate {
		s.dup.Add(1)
		fmt.Printf("  ↺ 重复事件（幂等跳过） event=%s 实例=%s\n", short(eventID), short(instance))
		return nil
	}

	// ③ 状态机（乱序保护）
	tr, err := s.db.ApplyState(ctx, instance, status, "feishu", "事件 "+short(eventID))
	if err != nil {
		fmt.Printf("  ⚠ 状态跃迁失败: %v\n", err)
	} else if tr.Applied {
		fmt.Printf("  → 状态 %s%s（实例 %s）\n",
			prefixIf(tr.From != "", tr.From+" → "), tr.To, short(instance))
	} else {
		fmt.Printf("  ⊘ 状态未变: %s（实例 %s）\n", tr.Reason, short(instance))
	}

	// ④ 入队（队列满则丢弃，交给下一轮补漏扫描重试 —— 见 catchup.go）
	if !s.enqueue(job{InstanceCode: instance, EventID: eventID, Status: status, Role: role}) {
		fmt.Printf("     （也可手动补跑：go run ./cmd/extract -instance %s）\n", instance)
	}
	return nil
}

// markEvent 回填事件处理结果。
//
// 补漏扫描（catchup.go）构造的任务没有 event_id（不是事件驱动的），
// 空 id 直接跳过 —— 否则每个补漏任务都会刷一条"留痕失败"。
func (s *service) markEvent(ctx context.Context, eventID string, r store.EventResult, detail string) {
	if eventID == "" {
		return
	}
	_ = s.db.UpdateEventResult(ctx, eventID, r, detail)
}

// roleFor 按 approval_code 找到配置里的角色；找不到返回空（=不是我们的审批）。
func (s *service) roleFor(approvalCode string) string {
	for _, a := range s.cfg.Feishu.Approvals {
		if a.Code != "" && a.Code == approvalCode {
			return a.Role
		}
	}
	if s.cfg.Feishu.ApprovalCode != "" && approvalCode == s.cfg.Feishu.ApprovalCode {
		return config.RoleInvoiceCollect
	}
	return ""
}

// progressLoop 每小时对一次「发票收集进度」（用户 2026-10-05：保持两态，但同步要持续更新）。
//
// 为什么需要独立一条：实时链路是"审批通过事件 → 回写"，但事件可能漏（停机/断网超过
// 补漏扫描的 72 小时窗口），而"本人自建的发票单"根本没有本地链路 —— 只能靠周期性对账。
// 幂等且便宜：已是「已通过」的行在读的时候就排除掉了。
func (s *service) progressLoop(ctx context.Context) {
	const every = time.Hour
	do := func() {
		if _, err := pipeline.SyncInvoiceProgressQuiet(ctx, s.cfg.Path); err != nil {
			fmt.Printf("  ⚠ 发票进度对账失败（下一轮再试）: %v\n", err)
		}
	}
	do()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			do()
		}
	}
}

// remindLoop 周期提醒：每 remindCheckEvery 检查一次"距上次跑够不够一个周期"。
//
// 为什么不直接用 time.NewTicker(7*24h)：那样每次重启都会把节拍清零，
// 重启频繁时要么永远等不到、要么一重启就重发。判定放本地库才稳。
func (s *service) remindLoop(ctx context.Context) {
	const remindCheckEvery = 30 * time.Minute
	interval := s.cfg.RemindInterval()

	due := func() bool {
		last, err := s.db.TaskLastRun(ctx, "remind")
		if err != nil {
			fmt.Printf("  ⚠ 读提醒节拍失败: %v\n", err)
			return false
		}
		if last.IsZero() {
			return true // 从没跑过 → 跑一次
		}
		return time.Since(last) >= interval
	}
	run := func() {
		if !due() {
			return
		}
		fmt.Printf("  ⟳ 周期提醒（间隔 %d 天）…\n", int(interval.Hours()/24))
		if _, err := pipeline.RunRemind(ctx, pipeline.RemindOptions{CfgPath: s.cfg.Path}); err != nil {
			fmt.Printf("  ⚠ 周期提醒失败（下一轮重试）: %v\n", err)
		}
	}
	run()
	t := time.NewTicker(remindCheckEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			run()
		}
	}
}

// warnMissingLedgerColumns 启动时校验"我们要写的收支表列"是否还在。
//
// 为什么需要：2026-10-05 实测用户在表里把「发票收集进度（待配置）」改成了
// 「发票收集进度」—— 改名在飞书侧完全无声，我们字典里还是旧名，
// 于是**进度写入与读取全部静默落空**（表里看着像"这一列没人管"）。
// 这里发现字典里的列在线上不存在就大声告警，别让人靠"数据看起来不对"去发现。
func (s *service) warnMissingLedgerColumns(ctx context.Context) {
	base, ok := s.cfg.Base(config.BaseFlow)
	if !ok || base.AppToken == "" {
		return
	}
	tbl := s.cfg.Table(config.BaseFlow, "ledger")
	if tbl == "" {
		return
	}
	fields, err := s.client.ListBitableFields(ctx, base.AppToken, tbl)
	if err != nil {
		return // 读不到不阻塞启动（权限/网络问题由 doctor 管）
	}
	live := map[string]bool{}
	for _, f := range fields {
		live[f.FieldName] = true
	}
	var missing []string
	for key, name := range s.cfg.Dict.Fields["ledger"] {
		if name != "" && !live[name] {
			missing = append(missing, fmt.Sprintf("%s(=%s)", key, name))
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		fmt.Printf("  ⚠ 收支表里找不到这些列（改名了？相关写入会静默失效）：%s\n",
			strings.Join(missing, ", "))
		fmt.Println("     ↳ 在飞书里把列名改回，或改 config.yml 的 fields.ledger.* 覆盖")
	}
}

// warnPurchaseRequestColumns 启动时校验「27采购申请表」的列在不在、类型对不对。
//
// 两件实测教训：
//  1. 列改名/删列 → 我们写的字段名不存在，**整行创建失败**（不是只少一列）；
//  2. 「商品图片」线上是 **URL 类型**时，我们按附件写会被 1254068 URLFieldConvFail 拒，
//     而代码只打一行 ⚠ 继续 —— 2026-09-30 / 10-05 / 10-06 / 10-07 四批采购
//     的商品图片就这样全丢了（见 docs/archive/30-review/41 §5）。类型不对就大声说。
func (s *service) warnPurchaseRequestColumns(ctx context.Context) {
	base, ok := s.cfg.Base(config.BasePurchaseRequest)
	if !ok || base.AppToken == "" {
		return
	}
	tbl := s.cfg.Table(config.BasePurchaseRequest, "request")
	if tbl == "" {
		return
	}
	fields, err := s.client.ListBitableFields(ctx, base.AppToken, tbl)
	if err != nil {
		return
	}
	live := map[string]feishu.BitableField{}
	for _, f := range fields {
		live[f.FieldName] = f
	}
	var missing []string
	for key, name := range s.cfg.Dict.Fields["purchase"] {
		if name != "" && live[name].FieldName == "" {
			missing = append(missing, fmt.Sprintf("%s(=%s)", key, name))
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		fmt.Printf("  ⚠ 采购申请表里找不到这些列（改名了？相关写入会静默失效）：%s\n",
			strings.Join(missing, ", "))
	}
	// 「商品图片」必须是附件（type 17），否则附件写不进去。
	img := s.cfg.Field("purchase", "image")
	if f, ok := live[img]; ok && f.Type != 17 {
		fmt.Printf("  ⚠ 采购申请表的「%s」列是 %s（type=%d），不是附件 —— 商品图片会写不进去。\n"+
			"     ↳ 在飞书里把该列改成「附件」，或把 config.yml 的 fields.purchase.image 指向一个附件列\n",
			img, f.UIType, f.Type)
	}
	// 「项目审批负责人」必须是人员（type 11）：我们写的是 open_id，写进文本列会
	// 变成一串 ou_… 乱码（2026-10-13 随采购审批新表单新增这一列）。
	if name := s.cfg.Field("purchase", "approver"); name != "" {
		if f, ok := live[name]; ok && f.Type != 11 {
			fmt.Printf("  ⚠ 采购申请表的「%s」列是 %s（type=%d），不是人员 —— 项目审批负责人写进去会是 ID 乱码。\n"+
				"     ↳ 在飞书里把该列改成「人员」\n", name, f.UIType, f.Type)
		}
	}
}

// backupLoop 启动时备份一次，此后每 backupEvery 一次。
func (s *service) backupLoop(ctx context.Context) {
	const backupEvery = 24 * time.Hour

	do := func() {
		path, err := s.db.Backup(ctx, s.cfg.Paths.BackupDir, s.cfg.Paths.BackupKeep)
		if err != nil {
			fmt.Printf("  ⚠ 备份失败: %v\n", err)
			return
		}
		fmt.Printf("  ✓ 已备份本地库 → %s\n", path)
	}
	do()

	t := time.NewTicker(backupEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			do()
		}
	}
}

// worker 串行消费队列。
//
// 为什么单实例：manifest.jsonl 是每次运行整体重写的，
// 并发处理会互相覆盖；且飞书写入本来就要求串行（同表禁止并发写）。
func (s *service) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-s.queue:
			s.process(ctx, j)
		}
	}
}

// process 处理一个实例：已有数据就跳过，否则跑完整链路。
func (s *service) process(ctx context.Context, j job) {
	if s.dryRun {
		fmt.Printf("  [dry-run] 将处理实例 %s（role=%s）\n", short(j.InstanceCode), j.Role)
		return
	}

	// ★ 采购链路：只在「已通过」时动手（写流水 + 代建发票单）
	//
	// ★ 2026-10-12 用户口径：**已通过、事后又被撤回/拒绝**的采购，它写过的
	//   流水行 + 采购申请表行也要清掉（原来那句"非已通过 → 不处理"会让它们永远留着）。
	//   只删我们写过的行（本地 purchase_sync 记着 record_id），不碰别人写的。
	if j.Role == config.RolePurchase {
		// ★ 2026-10-14 用户口径：**一个明细只能填一张商品图片**，多了直接退回。
		//   时点必须在"提交后、审批人处理前"（PENDING、且还没被我们退过）——
		//   一旦通过就退不回去了。
		if strings.EqualFold(j.Status, "PENDING") {
			// ★ 2026-10-22 起同一个入口还检查「是否有多张订单」与明细条数是否一致。
			if err := pipeline.BouncePurchaseFormChecks(ctx, s.cfg, j.InstanceCode); err != nil {
				fmt.Printf("  ⚠ 采购 %s 表单检查失败（不拦截，交人工）: %v\n",
					short(j.InstanceCode), err)
			}
		}
		if !strings.EqualFold(j.Status, "APPROVED") {
			// ★ 2026-10-26 用户口径：**被撤回 → 整条链路一起作废**
			//   （撤回下游的采购/登记/发票实例 + 删掉各表里我们写过的行）。
			//   以前这里只清采购自己写的行，登记单/发票单还"活着"。
			//   「已拒绝」不算：那是审批人否了这笔采购，只清采购自己写的行（老口径）。
			if store.IsWithdrawnState(j.Status) {
				if err := pipeline.CascadeVoidWithTimeout(ctx, s.cfg, j.Role, j.InstanceCode); err != nil {
					fmt.Printf("  ⚠ 采购实例 %s 已撤回，但级联作废没做完（可稍后重跑）: %v\n",
						short(j.InstanceCode), err)
				}
				s.processed.Add(1)
				s.markEvent(ctx, j.EventID, store.EventAccepted, "采购被撤回：已级联撤回下游并删行")
				return
			}
			if store.IsRejectedState(j.Status) {
				if n, err := pipeline.PurgePurchase(ctx, s.cfg, j.InstanceCode); err != nil {
					fmt.Printf("  ⚠ 采购实例 %s 已被拒，但清理它写的行失败（可稍后重跑）: %v\n",
						short(j.InstanceCode), err)
				} else if n > 0 {
					fmt.Printf("  ⊖ 采购实例 %s 已被拒 → 删掉它写的 %d 行（流水/采购申请表）\n",
						short(j.InstanceCode), n)
				}
				s.processed.Add(1)
				s.markEvent(ctx, j.EventID, store.EventAccepted, "采购被拒：已删除它写的行")
				return
			}
			fmt.Printf("  − 采购实例 %s 状态 %s，非已通过 → 不处理\n",
				short(j.InstanceCode), store.StateWord(j.Status))
			// 注意：这里**不能 return** —— 下面还有"退回/拒绝/撤回 → 本地剔除"要跑。
		} else {
			if err := pipeline.RunPurchase(ctx, pipeline.PurchaseOptions{
				CfgPath: s.cfg.Path, Instance: j.InstanceCode,
			}); err != nil {
				s.failed.Add(1)
				s.markEvent(ctx, j.EventID, store.EventError, err.Error())
				fmt.Printf("  ✗ 采购处理失败: %v\n", err)
				return
			}
			s.processed.Add(1)
			s.markEvent(ctx, j.EventID, store.EventAccepted, "采购处理完成")
			fmt.Printf("  ✓ 采购实例 %s 处理完成\n", short(j.InstanceCode))
			return
		}
	}

	// ★ 流水登记链路：登记单通过 → 用登记数据**覆盖**流水行（用户：以登记数据为准），
	//   并在该采购所有明细都登记完成后给提交人开「27发票收集」。
	//   ★ 必须放在"退回剔除"之前：登记单的状态机与发票单完全不同（无审批人、提交即通过）。
	if j.Role == config.RoleLedgerRegister {
		// ★ 被审批人**拒绝** → 删掉收支表里对应的流水行，并在采购表把该采购
		//   所有明细行勾上「个人垫付」（用户 2026-09-29）。这是终态，必须放在
		//   "非已通过 → 不处理"之前，否则拒绝事件会被静默丢掉。
		//   ★ 只认「已拒绝」：撤回/取消不算（见 pipeline.IsRegisterRejected）。
		if pipeline.IsRegisterRejected(j.Status) {
			if err := pipeline.RejectFlowRegister(ctx, pipeline.FlowRegisterRejectOptions{
				CfgPath: s.cfg.Path, Instance: j.InstanceCode,
			}); err != nil {
				s.failed.Add(1)
				s.markEvent(ctx, j.EventID, store.EventError, err.Error())
				fmt.Printf("  ✗ 流水登记被拒清理失败: %v\n", err)
				return
			}
			s.processed.Add(1)
			s.markEvent(ctx, j.EventID, store.EventAccepted, "流水登记被拒：已删流水行并标记个人垫付")
			fmt.Printf("  ✓ 流水登记 %s（被拒）处理完成\n", short(j.InstanceCode))
			return
		}
		// ★ 2026-12-06 新口径：登记单提交后先过"守卫"——
		//   支出金额与 4 个预填项都和采购审批一致 → 扮演登记人自动同意；
		//   不一致 → 退回发起人；非肖瑞帆手动提交且无采购来源 → 退回。
		//   PENDING 里还包含"已退回发起人待提交"（守卫自己会跳过，见 registerguard.go）。
		if strings.EqualFold(j.Status, "PENDING") {
			if err := pipeline.GuardPurchaseRegister(ctx, pipeline.RegisterGuardOptions{
				CfgPath: s.cfg.Path, Instance: j.InstanceCode,
			}); err != nil {
				s.failed.Add(1)
				s.markEvent(ctx, j.EventID, store.EventError, err.Error())
				fmt.Printf("  ✗ 流水登记守卫失败: %v\n", err)
				return
			}
			s.processed.Add(1)
			s.markEvent(ctx, j.EventID, store.EventAccepted, "流水登记守卫已执行")
			return
		}
		if !strings.EqualFold(j.Status, "APPROVED") && store.StateWord(j.Status) != "已通过" {
			// ★ 2026-10-26 用户口径：登记单被**撤回/取消**（不是被审批人拒绝，那种走上面
			//   的「个人垫付」分支）→ 整条链路一起作废。
			if store.IsWithdrawnState(j.Status) {
				if err := pipeline.CascadeVoidWithTimeout(ctx, s.cfg, j.Role, j.InstanceCode); err != nil {
					fmt.Printf("  ⚠ 流水登记 %s 已作废，但级联作废没做完（可稍后重跑）: %v\n",
						short(j.InstanceCode), err)
				}
				s.processed.Add(1)
				s.markEvent(ctx, j.EventID, store.EventAccepted, "流水登记作废：已级联撤回下游并删行")
				return
			}
			fmt.Printf("  − 流水登记 %s 状态 %s，非已通过 → 不处理\n",
				short(j.InstanceCode), store.StateWord(j.Status))
			return
		}
		if err := pipeline.RunFlowRegister(ctx, pipeline.FlowRegisterOptions{
			CfgPath: s.cfg.Path, Instance: j.InstanceCode,
		}); err != nil {
			s.failed.Add(1)
			s.markEvent(ctx, j.EventID, store.EventError, err.Error())
			fmt.Printf("  ✗ 流水登记处理失败: %v\n", err)
			return
		}
		s.processed.Add(1)
		s.markEvent(ctx, j.EventID, store.EventAccepted, "流水登记已覆盖流水行")
		fmt.Printf("  ✓ 流水登记实例 %s 处理完成\n", short(j.InstanceCode))
		return
	}

	// ★ 退回/拒绝/撤回类状态 → 把该单从本地库整体剔除。
	//
	// 需求：「被退回的就剔除掉」——原来那个多维表格只记录在审与通过的原数据。
	//
	// 这一步必须在"已处理过 → 跳过"**之前**：一单通常是先以"审批中"被处理入库，
	// 之后才被驳回；若先撞上"已处理过"就直接 return，退回永远清不掉，
	// 而且它占用的发票号码会一直锁着，队员改正后重交会被误判成重复报销。
	// ★ 2026-10-26 用户口径：**被撤回 → 整条链路一起作废**（这一支主要处理发票单，
	//   采购/登记在上面各自的分支里已经处理过）：撤回还活着的下游实例 +
	//   删掉采购侧/发票侧表里我们写过的行 + 清本地留痕。
	if store.IsWithdrawnState(j.Status) {
		if err := pipeline.CascadeVoidWithTimeout(ctx, s.cfg, j.Role, j.InstanceCode); err != nil {
			fmt.Printf("  ⚠ 实例 %s 已撤回，但级联作废没做完（可稍后重跑）: %v\n",
				short(j.InstanceCode), err)
		}
		fmt.Printf("  ⊖ 实例 %s 被撤回 → 已级联作废（释放它占用的发票号码）\n", short(j.InstanceCode))
		s.processed.Add(1)
		s.markEvent(ctx, j.EventID, store.EventAccepted, "被撤回：已级联撤回下游并删行")
		return
	}
	if store.IsRejectedState(j.Status) {
		// 「已拒绝」= 审批人觉得这单有问题，改完能重开票 → 只清自己 + 清采购↔发票关联（老口径）。
		if err := s.db.DeleteInstance(ctx, j.InstanceCode); err != nil {
			fmt.Printf("  ✗ 剔除失败: %v\n", err)
			s.failed.Add(1)
			return
		}
		// 本地库清了还不够：核对表里的行也得删，否则被退回的单会一直挂在
		// 人工待办里，而且它占的那张发票看起来仍"在审"。
		if n, err := pipeline.PurgeInstance(ctx, s.cfg, j.InstanceCode); err != nil {
			fmt.Printf("  ⚠ 本地已剔除，但清理核对表失败（可稍后重跑）: %v\n", err)
		} else if n > 0 {
			fmt.Printf("  ⊖ 已从「报销核对」删除 %d 行\n", n)
		}
		// ★ 如果作废的是**服务代建的发票单**：把采购那侧的关联也清掉。
		//   否则 purchase_sync.invoice_instance_code 这个"已开过票"的锚点会一直留着，
		//   等流水登记全部完成后 maybeCreateInvoiceForPurchase 只会说"已代建过，跳过" ——
		//   这张采购就再也开不出票了（实测：发票单被撤回后正是如此）。
		if p, ok, _ := s.db.PurchaseByInvoice(ctx, j.InstanceCode); ok && p != nil {
			// 先把流水行上指向这张被拒单的「关联发票任务」清掉（必须在 ClearInvoiceLink 之前：
			// 之后 invoice_item 的关联就没了，解析不到行）。
			if cerr := pipeline.ClearLedgerInvoiceTask(ctx, s.cfg, j.InstanceCode); cerr != nil {
				fmt.Printf("  ⚠ 清流水行「关联发票任务」失败（不影响重开）: %v\n", cerr)
			}
			if n, err := s.db.ClearInvoiceLink(ctx, j.InstanceCode); err != nil {
				fmt.Printf("  ⚠ 清采购 %s 的发票单关联失败: %v\n", short(p.PurchaseInstanceCode), err)
			} else if n > 0 {
				fmt.Printf("  ⊖ 已清掉采购 %s 与这张发票单的关联\n", short(p.PurchaseInstanceCode))
			}
			// ★ 2026-11-23 用户口径：审批人**拒绝**发票单 = 要发起人整改；
			//   拒绝后自动按当前口径**重开一张**（退回申请人并私信），别让这张票永远消失、
			//   也别让人再手工补开。幂等键带被拒实例的短 code，事件重放不会重开两次。
			if j.Role == config.RoleInvoiceCollect {
				if rerr := pipeline.RecreateInvoiceAfterReject(ctx, s.cfg,
					p.PurchaseInstanceCode, j.InstanceCode); rerr != nil {
					fmt.Printf("  ⚠ 拒绝后自动重开发票单失败（可跑 ledger-invoice / invoice-missing 补）: %v\n", rerr)
				} else {
					fmt.Printf("  ↻ 已按当前口径为采购 %s 重开发票单（退回申请人）\n",
						short(p.PurchaseInstanceCode))
				}
			}
		}
		fmt.Printf("  ⊖ 实例 %s 状态为「%s」→ 已从本地库剔除（释放其占用的发票号码）\n",
			short(j.InstanceCode), store.StateWord(j.Status))
		return
	}

	// 是否已抽取入库
	hasSub := false
	if e, err := s.db.HasSubmission(ctx, j.InstanceCode); err == nil {
		hasSub = e
	}
	approved := strings.EqualFold(j.Status, "APPROVED") || store.StateWord(j.Status) == "已通过"

	// ★ 审批「已通过」= 新状态机的终点（docs/archive/30-review/33 §4）：
	//   把该实例所有行标为「通过」并归档。**不再**在每次新审批时扫全表。
	if approved {
		// 少见但可能：只收到 APPROVED（漏了 PENDING）→ 先补齐抽取+落表。
		// ★ 还有一类：代建空单被本人补齐附件后**直接通过**（审批人一同意就结束），
		//   本地只有那次"空单抽取"的证据 —— 也要重抽，否则这一单永远是"缺件"。
		if !hasSub || s.hasUncollectedAttachments(ctx, j.InstanceCode) {
			if err := s.ingest(ctx, j); err != nil {
				return
			}
		}
		if err := pipeline.FinalizeApproved(ctx, s.cfg, j.InstanceCode); err != nil {
			s.failed.Add(1)
			fmt.Printf("  ⚠ 审批通过后的回写/归档失败: %v\n", err)
			return
		}
		s.processed.Add(1)
		s.markEvent(ctx, j.EventID, store.EventAccepted, "审批通过，已归档")
		fmt.Printf("  ✓ 实例 %s 审批通过处理完成\n", short(j.InstanceCode))
		return
	}

	// ★ 2026-12-08 用户口径：发票单是服务代建、退回到**发起人待提交**的 —— 本人还没重新
	//   提交，表里没有他交的材料，此时不能算「缺件」，更不能给管理员发缺件通知。
	//   等本人补齐后重新提交（事件/10 分钟补漏发现附件变化）再抽取、判定。
	if s.invoiceAwaitingApplicant(ctx, j.InstanceCode) {
		fmt.Printf("  · 实例 %s 仍是「发起人待提交」（本人未重新提交）→ 不抽取、不通知缺件\n",
			short(j.InstanceCode))
		s.processed.Add(1)
		s.markEvent(ctx, j.EventID, store.EventAccepted, "待提交：等本人补齐后重提")
		return
	}

	// 已经处理过（本地库里有该实例）→ 不重复下载与识别。
	//
	// ★ 例外（2026-10-05 修，2026-10-16 改判据）：**代建单被本人补齐后重提**。
	//   代建（预填 + 退回到发起）时就会来一次事件，那时单里只有预填的付款截图，
	//   抽取结果可能是"缺件"；本人补齐发票后重提**又来一次事件**，
	//   若在这里一律跳过，那一行永远停在缺件（实测踩到 2 行）。
	//   判据与补漏扫描同一套：**表单附件指纹与上次抽取时不同**（见 formfp.go）。
	if hasSub && !s.hasUncollectedAttachments(ctx, j.InstanceCode) {
		fmt.Printf("  = 实例 %s 已处理过，跳过\n", short(j.InstanceCode))
		return
	}
	if hasSub {
		fmt.Printf("  ⟳ 实例 %s 表单附件与上次抽取时不同 → 重新抽取\n", short(j.InstanceCode))
	}

	fmt.Printf("  ▶ 处理实例 %s（%s）…\n", short(j.InstanceCode), store.StateWord(j.Status))
	if err := s.ingest(ctx, j); err != nil {
		return
	}
	// 通知"有问题"的行（存疑/缺件）
	if err := pipeline.RunNotify(pipeline.NotifyOptions{CfgPath: s.cfg.Path, MaxSend: 3}); err != nil {
		fmt.Printf("  ⚠ 通知失败: %v\n", err)
	}
	// ★ 2026-11-06 起由 AutoDecide 统一决策：全部一致 → 自动同意；
	//   有"明确该退回"的问题（缺件/重复/购买方不符/多张发票）→ 退回发起人；
	//   只有「存疑」→ 什么都不做，留给人审批。
	if err := pipeline.AutoDecide(ctx, s.cfg, j.InstanceCode); err != nil {
		fmt.Printf("  ⚠ 自动判定（同意/退回）失败: %v\n", err)
	}

	s.processed.Add(1)
	s.markEvent(ctx, j.EventID, store.EventAccepted, "处理完成")
	fmt.Printf("  ✓ 实例 %s 处理完成\n", short(j.InstanceCode))
}

// ingest 抽取 + 落表（不归档、不决定审批）。失败时记 failed。
func (s *service) ingest(ctx context.Context, j job) error {
	if err := pipeline.Run(pipeline.Options{
		CfgPath:  s.cfg.Path,
		Instance: j.InstanceCode,
		Limit:    1,
		OutDir:   "data/extract",
		Quiet:    true,
	}); err != nil {
		s.failed.Add(1)
		s.markEvent(ctx, j.EventID, store.EventError, err.Error())
		fmt.Printf("  ✗ 抽取失败: %v\n", err)
		return err
	}
	if err := pipeline.RunSync(pipeline.SyncOptions{
		CfgPath: s.cfg.Path,
		Only:    j.InstanceCode,
		Update:  true,
	}); err != nil {
		s.failed.Add(1)
		fmt.Printf("  ⚠ 落表失败（本地已入库，可稍后重跑 sync）: %v\n", err)
	}
	return nil
}

// handleOtherEvent 收下"我们不参与处理"的事件：留痕后返回 nil。
//
// 为什么不直接忽略：这些事件在控制台被订阅了，飞书会真的推过来。
// 若没有处理器，SDK 会返回错误，等于把正常投递变成失败回调。
// 收下 + 返回 nil 才是正确的"确认收到"。
func (s *service) handleOtherEvent(ctx context.Context, eventType string, base *larkevent.EventV2Base,
	approvalCode, instanceCode, status, operateTime string) error {

	eventID := ""
	if base != nil && base.Header != nil {
		eventID = base.Header.EventID
	}
	// 非本项目的审批定义直接忽略（连痕迹都不留）。
	// 例外：「27-流水登记」的 approval_task 事件要拿来**尽快**触发"提交后守卫"
	// （申请人重新提交后马上自动通过/退回，不用等 10 分钟补漏；事件丢了也有补漏兜底）。
	role := s.roleFor(approvalCode)
	if role == "" {
		return nil
	}
	if role != config.RoleLedgerRegister && s.cfg.Feishu.ApprovalCode != "" &&
		approvalCode != s.cfg.Feishu.ApprovalCode {
		return nil
	}

	// ★ 有些事件（实测 approval_task 的 v2 事件）**不带 event_id**，而留痕表用
	//   event_id 做幂等键 —— 硬写只会刷一行"留痕失败"，噪音盖住真问题。
	//   但登记单的任务事件即使没有 event_id 也要触发守卫，所以放在这里分流。
	if eventID == "" {
		if role == config.RoleLedgerRegister && instanceCode != "" {
			s.enqueueRegisterGuard(instanceCode, "", "PENDING")
		}
		return nil
	}
	res, first, err := s.db.RecordEvent(ctx, store.Event{
		EventID: eventID, EventType: eventType,
		ApprovalCode: approvalCode, InstanceCode: instanceCode,
		Status: status, OperateTime: operateTime,
	}, store.EventIgnored, "仅留痕，不参与处理")
	if err != nil {
		fmt.Printf("  ⚠ %s 留痕失败: %v\n", eventType, err)
		return nil
	}
	if first {
		fmt.Printf("  · %s 收到并留痕（实例 %s，状态 %s）\n", eventType, short(instanceCode), status)
	}
	_ = res
	if role == config.RoleLedgerRegister && instanceCode != "" {
		s.enqueueRegisterGuard(instanceCode, eventID, "PENDING")
	}
	return nil
}

// enqueueRegisterGuard 把"登记单任务/实例变化"转成一次提交后守卫任务。
// 队列满时丢弃，由 10 分钟补漏扫描重试（与其它入队点同样的降级策略）。
func (s *service) enqueueRegisterGuard(instanceCode, eventID, status string) {
	if !s.enqueue(job{InstanceCode: instanceCode, EventID: eventID, Status: status,
		Role: config.RoleLedgerRegister}) {
		fmt.Printf("     （队列已满，流水登记守卫交给 10 分钟补漏扫描）\n")
	}
}

// ── 小工具 ────────────────────────────────────────────────────

func newDispatcher(s *service) *larkdispatcher.EventDispatcher {
	d := larkdispatcher.NewEventDispatcher("", "")
	d.OnP2InstanceStatusChangedV4(func(ctx context.Context, ev *larkapproval.P2InstanceStatusChangedV4) error {
		return s.handleInstanceEvent(ctx, ev)
	})
	// ★ 控制台订阅了几个事件，就必须给几个注册处理器。
	//   否则 SDK 会打印 "event type: xxx, not found handler" 并**返回错误**，
	//   等于把"我们不关心的事件"变成了失败回调（可能触发飞书重推）。
	//   这两个我们**不参与处理**，但要收下、留痕、返回 nil。
	d.OnP2TaskStatusChangedV4(func(ctx context.Context, ev *larkapproval.P2TaskStatusChangedV4) error {
		var ac, ic, st, ot string
		if e := ev.Event; e != nil {
			ac, ic, st, ot = deref(e.ApprovalCode), deref(e.InstanceCode),
				deref(e.Status), deref(e.OperateTime)
		}
		return s.handleOtherEvent(ctx, "approval_task", ev.EventV2Base, ac, ic, st, ot)
	})
	d.OnP2ApprovalUpdatedV4(func(ctx context.Context, ev *larkapproval.P2ApprovalUpdatedV4) error {
		return s.handleOtherEvent(ctx, "approval_updated", ev.EventV2Base, "", "", "定义已更新", "")
	})

	// ★ v1.0 旧协议的事件：SDK v3 **没有内置处理器**（它只有 v2 的
	//   approval.instance.status_changed_v4 等）。若控制台订阅的是 v1.0
	//   （事件名 approval_instance / approval_task / approval_cc），
	//   就必须用 OnCustomizedEvent 自己接住，否则 SDK 会报
	//   "event type: approval_task, not found handler" 并把它当成失败回调。
	for _, et := range []string{"approval_instance", "approval_task", "approval_cc"} {
		eventType := et
		d.OnCustomizedEvent(eventType, func(ctx context.Context, req *larkevent.EventReq) error {
			return s.handleV1Event(ctx, eventType, req)
		})
	}
	return d
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func short(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

func truncateStr(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func prefixIf(cond bool, s string) string {
	if cond {
		return s
	}
	return ""
}

// 保留 lark 包引用：后续加"消息卡片按钮"回调时用得到（卡片回调支持长连接）。
var _ = lark.NewClient

// runTask 跑一次性运维任务。
//
// 为什么放在 serve 里：机器人上**没有 Go**，只有这个编译好的二进制。
// 没有这条路径，任何回填（分组规则改了、元信息列后加）都只能靠
// "把库拷回来改完再拷回去"，既麻烦又容易出错。
func runTask(task, cfgPath string, force, dry, apply bool, instance, to string) error {
	switch task {
	case "refresh-meta":
		return pipeline.RefreshMeta(cfgPath, dry)
	case "regroup":
		return pipeline.Regroup(cfgPath, force, dry)
	case "sync":
		return pipeline.RunSync(pipeline.SyncOptions{
			CfgPath: cfgPath, DryRun: dry, Update: true, Only: instance,
		})
	case "archive":
		return pipeline.RunArchive(pipeline.ArchiveOptions{CfgPath: cfgPath, DryRun: dry})
	case "archive-repair":
		// 补图：给整合表里「发票/订单截图/付款记录」缺格的行补传（本地 + 核对表源行两路）。
		return pipeline.RunArchive(pipeline.ArchiveOptions{CfgPath: cfgPath, DryRun: dry, Repair: true})
	case "notify":
		return pipeline.RunNotify(pipeline.NotifyOptions{CfgPath: cfgPath, DryRun: dry, MaxSend: 5})
	case "sync-progress":
		c, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
		defer cancel()
		return pipeline.SyncInvoiceProgress(c, pipeline.SyncInvoiceProgressOptions{
			CfgPath: cfgPath, DryRun: dry,
		})
	case "remind":
		c, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		_, err := pipeline.RunRemind(c, pipeline.RemindOptions{
			CfgPath: cfgPath, DryRun: dry, Force: force,
		})
		return err
	case "balance-notice":
		c, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		return pipeline.RunBalanceNotice(c, pipeline.BalanceNoticeOptions{
			CfgPath: cfgPath, Instance: instance, ToUserID: to, DryRun: dry,
		})
	case "purge-all":
		return pipeline.PurgeAll(cfgPath, dry)
	case "unsuppress":
		return pipeline.UnsuppressReviewRows(cfgPath, instance, dry)
	case "reconcile":
		return pipeline.RunReviewReconcile(cfgPath, instance, dry)
	case "review-history":
		return pipeline.RunReviewHistory(cfgPath, instance, 200)
	case "rebuild-review":
		return pipeline.RebuildReview(cfgPath, instance, apply)
	case "purchase-no":
		return pipeline.BackfillPurchaseNo(pipeline.PurchaseNoBackfillOptions{
			CfgPath: cfgPath, DryRun: dry, Force: force,
		})
	case "invoice-missing":
		// 补开"流水登记已完成、但发票单没建出来"的采购（加 -task-dry 只预演）。
		c, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
		defer cancel()
		var only []string
		if strings.TrimSpace(instance) != "" {
			only = append(only, instance)
		}
		return pipeline.BackfillMissingInvoices(c, pipeline.MissingInvoiceOptions{
			CfgPath: cfgPath, DryRun: dry, Only: only,
		})
	case "audit-note":
		return pipeline.AnnotateFalseHumanEdits(cfgPath, dry)
	case "repair-images":
		// 默认只体检（只读）；加 -task-apply 才重新上传并回写。
		return pipeline.RepairImageNames(cfgPath, instance, dry || !apply)
	case "cascade":
		// 默认只预演（只读）；加 -task-apply 才真的撤回 + 删行。
		if !apply {
			return pipeline.DescribeCascadeTask(cfgPath, instance)
		}
		return pipeline.CascadeTask(cfgPath, instance)
	default:
		return fmt.Errorf("未知任务 %q（可选：refresh-meta | regroup | sync | archive | archive-repair | notify | purge-all | unsuppress | purchase-no | invoice-missing | audit-note | cascade | repair-images）", task)
	}
}
