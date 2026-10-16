# 44 · 采购审批换成「多维表格关联」控件：所属项目组 / 项目名称 / 项目审批负责人

> 触发：用户 2026-10-13 晚：
> 「原先的项目组、项目名称变成了三个多维表格关联：所属项目组、项目名称、项目审批负责人。
> 前两个相互对应，多加后一个。要同步到表单中。」
>
> 用户当场补的两条口径（本次按此执行）：**「项目审批负责人」同步到 27采购申请表（人员列，
> 写 open_id）**；**采购申请表里的「项目组」列改名成「所属项目组」**。

## 1. 线上表单实际变成了什么

`GET /approval/v4/approvals/<purchase_code>`（只读）看到的定义：

| 控件 | 类型 | 备注 |
|---|---|---|
| 说明 1 | text | 不变 |
| 采购类别 | radioV2 | 不变（静态选项） |
| **所属项目组** | radioV2 + `bitableConfig` | 原「项目组」改名并换成关联控件（控件 id 也换了） |
| **项目名称** | radioV2 + `bitableConfig` | 原来是 input，现在也是关联下拉 |
| **项目审批负责人** | contact（`multi:true, range:[1]`） | 新增 |
| 费用明细 | fieldList | 子控件改名（见 §3） |
| 商品图片 | attachmentV2 | ~~不变~~ → **次日就变了**：2026-10-14（docs/47）顶层「商品图片」控件被删、挪进「费用明细」子控件并与明细绑定 |

（控件 id 见 `internal/config/dict.go` 的 `Controls[purchase]`，这里不抄真实值 —— 仓库是公开的。）

三个新控件都带 `bitableConfig`，指向**同一张关联表**（一个 project 维度表：
`所属项目组 + 项目名称` 是一对，第三列是该项目的审批负责人）。

★ 我们**无权读那张关联表**（`GET …/fields` → HTTP 403 code=91403 Forbidden），
所以三个值只能从**审批实例的表单**里读 —— 这也是"不要把关联表当成数据源"的原因。

★ 「前两个相互对应」= 关联表里一行就是一个项目：`所属项目组 + 项目名称` 是一对，
第三列是该项目的审批负责人。所以前两个的语义与旧的「项目组 / 项目名称」完全一致，
只有第三个是新的。

## 2. 采购申请表（服务写的那张表）改了哪两处

线上「27采购申请表」（wiki，table id 见 config.yml）：

| 动作 | 结果 |
|---|---|
| 改名 | `项目组`（单选）→ **`所属项目组`**，11 个选项原样保留（含「宣管组」） |
| 新增 | **`项目审批负责人`**（**人员 type=11**） |

脚本：`go run ./.scratch/prschema [-apply]`（只读打印 → 真写；改名时把原 property 一起回传，
避免把单选选项洗掉）。

## 3. 差点踩到的坑：费用明细子控件改名

同一版表单把「费用明细」里的子控件也改了名：

```
名称 → 名称（标注数量，如：轴承*3）
金额 → 金额（总价）
```

`parseFieldList` 原来是**全等匹配** `case "名称"` / `case "金额"`：改成新表单后
**名称与金额都会静默读空**（行不报错，金额写成 0、名称空着），比抛错更难发现。
现在改成"包含"匹配（新旧实例都认），并且：

- 「**数量**」只认**全等** —— 因为「名称（标注数量，如：轴承*3）」里也含「数量」二字，
  用 Contains 会让数量凭空冒出来（2026-10-12 起数量口径已下线，这里更不能让它复活）。

## 4. 代码改动

- `internal/config/dict.go`
  - `fields.purchase.group` = **所属项目组**（原「项目组」）、新增 `fields.purchase.approver` = **项目审批负责人**；
  - `Controls[RolePurchase]` 三个控件 id 全部换成新定义里的 id，并新增 `approver`；
  - `Options[RolePurchase]`：`项目组` → `所属项目组`（+宣管组）。**静态 option value 已随旧控件失效**，
    关联控件建单时直接传单元格文本（旧的 `mu7u7m62-…` 会让建单报 1390001）。
- `internal/pipeline/purchase.go`
  - `parsePurchase`：新增 `审批负责人` 分支（顺序在最前，因为它的名字里也含「项目」）；
    三个关联控件的取值一律走 `firstString`（见下）；
  - `purchaseInfo` 新增 `ProjectApproverID / ApproverOpenID / ProjectApproverName`；
  - 新增 `resolveApproverOpenID`：contact 控件给的是 **user_id**（8 位短 ID，实测），
    人员列只认 **open_id** → 写表前用 `/contact/v3/users/:id`（按实际 ID 类型查）换一次，
    换不到留空 + 告警（**绝不把 user_id 写进人员列**）；`RunPurchase` 与
    `ResyncPurchaseRequest` 各调一次；
  - `buildRequestFields`：`info.ApproverOpenID` 非空时写 `[]map{{"id": open_id}}`。
- `internal/pipeline/extract.go`：新增 `firstString`（`personValue` 改为它的包装）——
  认纯字符串 / 数字 / `[{"text":…}]` / `[{"name":…}]` / `[{"open_id":…}]` / `["ou_…"]`，
  以及再包一层的情况（`{"value":[{"text":…}]}`、`{"options":[{"name":…}]}`，最多递归 3 层）；
  关联控件的值形态尚未实测过，先兜住。
- `internal/feishu/client.go`：新增 `GetUserIdentity`（一次拿到 open_id/user_id/name），
  `GetUserName` 改为它的包装。
- `internal/bitable/schema.go`：契约里「项目组」→「所属项目组」，新增「项目审批负责人」(TypeUser)；
  `RealProjectGroups` 补上线上已有的「宣管组」。
- `cmd/serve/main.go`：`warnPurchaseRequestColumns` 增加一条类型告警 ——
  「项目审批负责人」列**不是人员（type≠11）**时大声说出来（写 open_id 进文本列会变乱码）。
- `cmd/approvalprobe/main.go`：`-create-purchase` 按新表单建单（关联控件传文本、
  新增必填的 `-purchase-approver`，默认用提交人自己，contact 的值形态是 `[]string{user_id}`）。

## 5. 验证

- 单测：`TestParsePurchaseNewLinkedForm`（新表单解析 + 负责人必须用 open_id 写）、
  `TestParseFieldListNewChildNames`（新子控件名 + 数量不复活）、`TestFirstString`（值形态）、
  `TestPurchaseGroupOptionsComplete`（含宣管组）；`go test ./internal/...` 全绿。
- 线上字段：改写后 20 列，`所属项目组(3)` / `项目审批负责人(11)` 都在（见 §2 表）。
- **端到端只能等下一张真单**：2026-10-13 21:30 为止，**没有任何实例是新表单建的** ——
  当天 16:00/16:42 的单仍是旧的「项目组/项目名称」快照（飞书把表单快照存进实例，
  改定义不会改历史实例）。下一张走新表单的采购通过后，核对：
  1. 采购申请表新行的「所属项目组」「项目名称」有值；
  2. 「项目审批负责人」是**人**（头像+姓名），不是 `ou_…` 乱码；
  3. 服务日志里有 `项目审批负责人=<姓名>`。

若第 1 条读空（日志会出现"没有读到「所属项目组」"），说明关联控件给的值形态比
`firstString` 认的还怪 —— 用 `go run ./.scratch/instprobe -codes <code> -form -raw`
把那张单的原始 JSON 打出来，照着补一个分支即可（**只读**，不动线上数据）。

## 6. 教训

1. **改表单定义不会改历史实例**：判断"线上有没有切到新表单"，必须看**实例的 form**
   （或控件 id），不能只看定义；反过来，按**控件名**匹配的解析对历史实例仍然有效 ——
   这是这次"新旧都能读"的原因。
2. **子控件改名 = 静默读空**：全等匹配是脆的；表头/子控件名一改，值就悄悄没了。
   凡"按名字取值"的地方，宁可"包含匹配 + 具体断言"，并配一条单测锁住。
3. **contact 控件给 user_id，人员字段要 open_id**：两种 ID 长得完全不同，
   写错不会报错、只会空着或乱码 —— 中间必须有一次显式解析。
4. 关联表的权限**不在我们手里**（91403）：它只是"填单时的下拉来源"，
   服务侧的数据源永远是审批实例表单。
