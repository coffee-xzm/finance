// catchup 负责"断网 / 断电 / 进程重启之后把漏掉的审批补上"。
//
// 为什么必须要有：飞书审批事件走**出站长连接**，而长连接是"集群模式不广播、
// 离线不补推"——服务没在听的那一刻，事件就永久丢了。实测教训：2026-09-19 21:38
// 通过的采购单 `529A9208` 因为当时本机没有服务在跑，流水行 / 采购申请表 /
// 代建发票单**一个都没生成**，而且事后没有任何机制会去补。
//
// 所以：启动时先看"距上次补漏够不够 catchUpInterval"，此后每小时看一次是否到点；
// 到点才扫，按**幂等锚点**判断"该做还没做"。节拍存本地库（TaskLastRun "catchup"），
// 重启不重置 —— 否则机器人每天 07:00 的重启会把补漏变成一天一次。
package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
	"github.com/coffee/finance-router/internal/pipeline"
	"github.com/coffee/finance-router/internal/store"
)

// sweepSeen 记"已经入队处理过的终态实例"，避免每轮重复入队、刷日志。
//
// 只对**终态**打标（已通过 / 已拒绝 / 已剔除）：这些状态不会再变，
// 忘了也不会漏；而"表单附件变过、还没重抽"这种**不打标**，
// 因为它要一直重试到真的重抽入库为止（见 hasUncollectedAttachments）。
// 进程重启后重新清空 —— 代价只是重启后多扫一轮。
var (
	sweepSeenMu sync.Mutex
	sweepSeen   = map[string]bool{}
)

// sweepFirstSeen 报告该实例是否是本次进程生命周期内第一次被扫到（并记下）。
func sweepFirstSeen(code string) bool {
	sweepSeenMu.Lock()
	defer sweepSeenMu.Unlock()
	if sweepSeen[code] {
		return false
	}
	sweepSeen[code] = true
	return true
}

const (
	// catchUpWindow 每轮回看多久。断电/断网一般不超过这个量级；
	// 更久以前的历史用人工补跑（cmd/purchase / cmd/reviewflow）。
	catchUpWindow = 72 * time.Hour
	// catchUpInterval 补漏扫描间隔。
	//
	// ★ 2026-12-12 用户口径：「补漏两天一次都行」——事件长连接是主链路，补漏只是
	// 断网/停机期间的兜底；原来 10 分钟一次，一天光补漏就有一万多 API 调用。
	// 注意：节拍存在本地库，重启不重置（机器人每天 07:00 重启，否则会变成一天一次）。
	catchUpInterval = 48 * time.Hour
	// catchUpCheckEvery 多久检查一次"到点没有"（只读本地库，不产生 API 调用）。
	catchUpCheckEvery = time.Hour
)

// catchUpDue 判断补漏是否到点（抽出来便于单测）。
func catchUpDue(last, now time.Time, interval time.Duration) bool {
	if last.IsZero() {
		return true // 从没跑过 → 立刻扫一次
	}
	return !now.Before(last.Add(interval))
}

// catchUpLoop 启动时检查是否到点，此后每小时检查一次；到点才扫。
func (s *service) catchUpLoop(ctx context.Context) {
	due := func() bool {
		last, err := s.db.TaskLastRun(ctx, "catchup")
		if err != nil {
			fmt.Printf("  ⚠ 读补漏节拍失败: %v\n", err)
			return false
		}
		return catchUpDue(last, time.Now(), catchUpInterval)
	}
	run := func() {
		if !due() {
			return
		}
		if s.catchUpSweep(ctx) {
			// 扫完（各审批定义都查成功）才记节拍；失败的话下一小时再试。
			_ = s.db.SetTaskLastRun(ctx, "catchup", "sweep ok")
		} else {
			fmt.Println("  ⚠ 补漏扫描未完全成功（一小时后重试）")
		}
	}
	run()
	t := time.NewTicker(catchUpCheckEvery)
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

// catchUpSweep 扫一遍最近 catchUpWindow 内两个审批定义的实例，把"该做还没做"的补进队列。
//
// 判定全部落在**幂等锚点**上，所以重复扫描安全（不会重复记账、不会重复建单）：
//
//	采购：本地 purchase_sync 已有记录 → 跳过；只处理 APPROVED。
//	发票：APPROVED → 补跑（归档/回写本身幂等）；
//	      审批中但**表单里已有附件而本地一条证据都没有** → 重新抽取
//	      （覆盖两种漏法：离线期间本人补齐并提交；代建空单被本人补齐后重提）。
//
// 只入队、不直接处理：worker 是单实例串行的（manifest.jsonl 整体重写 + 飞书同表禁并发写）。
//
// 返回 false 表示至少有一个审批定义的实例列表没查到（网络/权限问题）——
// 调用方据此决定"这轮不算补漏完成、不记节拍"。
func (s *service) catchUpSweep(ctx context.Context) bool {
	roles := s.approvalRoles()
	if len(roles) == 0 {
		return true // 没配审批定义 = 没什么可补的
	}
	ok := true
	now := time.Now()
	from := now.Add(-catchUpWindow)
	queued := 0
	// 一次扫描里 QueryInstances 可能返回重复页，PENDING 登记单要按 code 去重
	// （否则每轮会重复入队同几张单）。
	pendingRegisterSeen := map[string]bool{}
	for _, a := range roles {
		items, err := s.client.QueryInstances(ctx, feishu.InstanceQueryRequest{
			ApprovalCode: a.Code, From: from, To: now, UserIDType: "user_id",
		})
		if err != nil {
			// 扫描失败不能影响服务本身（可能就是刚断网）：下一轮再试。
			ok = false
			fmt.Printf("  ⚠ 补漏扫描 [%s] 失败（下一轮重试）: %v\n", a.Role, err)
			continue
		}
		for _, it := range items {
			code := it.Instance.Code
			if code == "" {
				continue
			}
			status := it.Instance.Status
			approved := strings.EqualFold(status, "APPROVED") || store.StateWord(status) == "已通过"

			switch {
			case a.Role == config.RolePurchase:
				if !approved {
					// ★ 2026-10-26：**作废（撤回/拒绝）的采购**也要补跑级联作废 ——
					//   断网/停机期间漏掉的作废事件靠这里补；本地没有 purchase_sync
					//   = 我们从没写过行，没什么可清，直接跳过。
					if store.IsRejectedState(status) {
						if _, ok, _ := s.db.GetPurchase(ctx, code); !ok {
							continue
						}
						if !sweepFirstSeen(code) {
							continue
						}
						if store.IsWithdrawnState(status) {
							fmt.Printf("  ⟳ 补漏：采购 %s（%s）→ 补跑级联作废\n",
								short(code), store.StateWord(status))
						} else {
							fmt.Printf("  ⟳ 补漏：采购 %s（%s）→ 补跑删行\n",
								short(code), store.StateWord(status))
						}
						break
					}
					continue
				}
				if prev, ok, _ := s.db.GetPurchase(ctx, code); ok {
					// 幂等锚点：处理过就别再碰。**例外**：上次"建单失败"
					// （draft_state=failed，多为网络/表单瞬时报错）要重试；
					// 但 blocked（单建出来了、退回失败 = 审批定义问题）**不自动重试**，
					// 否则每轮就多建一张作废单，等人工改完定义手动补跑。
					if prev.DraftState != "failed" {
						continue
					}
					if !sweepFirstSeen(code) {
						continue
					}
					fmt.Printf("  ⟳ 补漏：采购 %s 上次处理失败（%s）→ 重试\n",
						short(code), truncateStr(prev.LastError, 60))
					break
				}
				if !sweepFirstSeen(code) {
					continue // 已入队过，等 worker 落库后由上面的锚点接管
				}
				fmt.Printf("  ⟳ 补漏：采购 %s 已通过但本地没处理过 → 补跑\n", short(code))

			case a.Role == config.RoleLedgerRegister:
				// ★ 被审批人拒绝：删流水行 + 采购表标「个人垫付」（用户 2026-09-29）。
				//   幂等锚点：本地已标 rejected 就跳过；否则补跑 —— 覆盖断网/停机
				//   期间漏掉的拒绝事件（否则那条流水会一直留在收支表里）。
				if pipeline.IsRegisterRejected(status) {
					if r, ok, _ := s.db.GetFlowRegister(ctx, code); ok && r.State == store.FlowRegisterRejected {
						continue
					}
					if !sweepFirstSeen(code) {
						continue
					}
					fmt.Printf("  ⟳ 补漏：流水登记 %s（%s）→ 补跑被拒清理\n",
						short(code), store.StateWord(status))
					break
				}
				// ★ 2026-10-26：撤回/取消（不是审批人拒绝）→ 整条链路级联作废。
				if store.IsRejectedState(status) {
					if _, ok, _ := s.db.GetFlowRegister(ctx, code); !ok {
						continue
					}
					if !sweepFirstSeen(code) {
						continue
					}
					fmt.Printf("  ⟳ 补漏：流水登记 %s（%s）→ 补跑级联作废\n",
						short(code), store.StateWord(status))
					break
				}
				// ★ 2026-12-06：审批中的登记单 → 跑"提交后守卫"（金额/预填项校验
				//   → 一致自动通过、不一致退回）。只扫建单时间 ≥ auto_guard_since 的：
				//   上线前积压的在途单（发起人还是肖瑞帆）仍由人工收尾。
				//   不按"已扫过"打标：申请人重新提交后状态还是 PENDING，必须能再扫到。
				if strings.EqualFold(status, "PENDING") {
					if since, ok := s.cfg.AutoGuardSince(); ok && it.Instance.StartTime != "" {
						if ms, perr := strconv.ParseInt(strings.TrimSpace(it.Instance.StartTime), 10, 64); perr == nil &&
							ms >= since.UnixMilli() && !pendingRegisterSeen[code] {
							pendingRegisterSeen[code] = true
							fmt.Printf("  ⟳ 补漏：流水登记 %s 审批中 → 跑提交后守卫\n", short(code))
							break
						}
					}
					continue
				}
				if !approved {
					continue
				}
				// 幂等锚点：本地已记 applied 就不用再覆盖一遍
				if r, ok, _ := s.db.GetFlowRegister(ctx, code); ok && r.State == store.FlowRegisterApplied {
					continue
				}
				if !sweepFirstSeen(code) {
					continue
				}
				fmt.Printf("  ⟳ 补漏：流水登记 %s 已通过但还没覆盖流水行 → 补跑\n", short(code))

			default: // invoice_collect
				switch {
				case approved:
					if !sweepFirstSeen(code) {
						continue
					}
					fmt.Printf("  ⟳ 补漏：发票单 %s 已通过 → 补跑归档/回写\n", short(code))
				case store.IsRejectedState(status):
					// 已拒绝/撤回/撤销类：worker 会把它从本地库与核对表剔掉，
					// 之后本地就没痕迹了（所以不能靠本地库当锚点），只能靠这里打标。
					if !sweepFirstSeen(code) {
						continue
					}
					fmt.Printf("  ⟳ 补漏：发票单 %s（%s）→ 补跑剔除\n",
						short(code), store.StateWord(status))
				case s.hasUncollectedAttachments(ctx, code):
					fmt.Printf("  ⟳ 补漏：发票单 %s（%s）表单附件与上次抽取时不同 → 重新抽取\n",
						short(code), store.StateWord(status))
				default:
					continue
				}
			}
			if s.enqueue(job{InstanceCode: code, Status: status, Role: a.Role}) {
				queued++
			}
		}
	}
	if queued > 0 {
		fmt.Printf("  ⟳ 补漏扫描完成：入队 %d 个实例\n", queued)
	}
	return ok
}

// hasUncollectedAttachments 判断某张发票单值不值得重新抽取：
// **表单里的附件与上次抽取时记下的指纹不一样**（= 本人补过/换过附件）。
//
// 用于补上"代建空单 → 本人补齐后重提"这条路：代建时已经入过一次库，事件再来会被
// "已处理过"挡掉，只能靠这里重抽。
//
// ★ 2026-10-16 改判据（原来判"本地一条证据都没有"）：
//
//	代建单**预填过付款截图**（= 本地已经有 1 条证据）时，本人补齐发票后永远命不中，
//	那张单在「报销核对」里就永远是「缺件」、发票格永远空着 —— 实测踩到 2 行
//	（202609300003 有发票+订单截图却标缺件）。指纹判据与"能不能抽出东西"解耦：
//	重复拦截、老师垫付跳过付款记录这些"抽不出证据"的情况也不会被反复重抽。
func (s *service) hasUncollectedAttachments(ctx context.Context, instanceCode string) bool {
	det, _, err := s.client.GetInstanceDetail(ctx, instanceCode)
	if err != nil {
		return false
	}
	ws, err := feishu.ParseForm(det.Form)
	if err != nil {
		return false
	}
	// ★ 2026-12-08：还停在"发起人待提交"（本人没重新提交）的单子不重抽 ——
	//   代建时预填的附件不算本人提交的材料，等本人重提后指纹自然会变
	//   （见 invoiceAwaitingApplicant；这条判据与 7 天催提交提醒共用）。
	if strings.EqualFold(det.Status, "PENDING") {
		if uid, _ := pipeline.PendingSubmitter(det); uid != "" {
			return false
		}
	}
	current := pipeline.FormFingerprint(ws)
	if current == "" {
		return false // 表单里没有附件：没什么可抽的
	}
	stored, _, err := s.db.FormFingerprintOf(ctx, instanceCode)
	if err != nil {
		return false // 查不到就当"抽过了"，宁可漏一次也别每轮重下一遍图
	}
	return pipeline.NeedReextract(stored, current)
}

// invoiceAwaitingApplicant 判断这张发票单是否还停在"发起人待提交"（服务代建后等本人补材料）。
//
// 判据与 7 天催提交提醒一致（pipeline.PendingSubmitter）：有 PENDING 且挂在
// START / 「提交」节点上的任务。用于"本人还没重新提交 → 不抽取、不通知缺件"
// （用户 2026-12-08 口径：缺件检查只针对本人重新提交过的表单）。
func (s *service) invoiceAwaitingApplicant(ctx context.Context, instanceCode string) bool {
	det, _, err := s.client.GetInstanceDetail(ctx, instanceCode)
	if err != nil {
		return false // 读不到就当"不是待提交"，走原流程（宁可照旧，也别静默吞掉真问题）
	}
	if !strings.EqualFold(det.Status, "PENDING") {
		return false
	}
	uid, _ := pipeline.PendingSubmitter(det)
	return uid != ""
}

// enqueue 非阻塞入队；队列满则记一次失败（下一轮补漏会重试）。
func (s *service) enqueue(j job) bool {
	select {
	case s.queue <- j:
		return true
	default:
		s.failed.Add(1)
		fmt.Printf("  ⚠ 队列已满，暂不入队 %s（下一轮补漏会重试）\n", short(j.InstanceCode))
		return false
	}
}

// approvalRoles 与启动时校验/订阅用的是**同一份**角色列表（含旧配置的单审批退化）。
func (s *service) approvalRoles() []config.ApprovalRole {
	if len(s.cfg.Feishu.Approvals) > 0 {
		return s.cfg.Feishu.Approvals
	}
	if s.cfg.Feishu.ApprovalCode != "" {
		return []config.ApprovalRole{{
			Role: config.RoleInvoiceCollect, Code: s.cfg.Feishu.ApprovalCode,
			NameExpect: s.cfg.Feishu.ApprovalNameExpect,
		}}
	}
	return nil
}
