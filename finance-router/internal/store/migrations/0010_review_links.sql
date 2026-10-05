-- 0010_review_links.sql —— 核对表需要的两个"关联/身份"字段（2026-10-05）
--
-- 背景（用户 2026-10-05 的两个问题）：
--   ① 核对表的「发起人」取的是**表单里的「购买人」**，提交人若没填购买人，
--      这一行就没有提交人；而且线上「发起人」是**人员字段**，代码却写姓名字符串，
--      飞书直接回 1254066 UserFieldConvFail —— **整条记录被拒**（自 9/30 起新行写不进去）。
--      → 存下**审批实例提交人的 open_id**，落表时按人员字段写 ID 数组。
--   ② 发票收集单看不出"对应哪笔采购审批"。
--      → 存下解析出来的**采购审批号**（申请编号，如 202609070001），落到核对表新列
--        「关联采购审批号」。
ALTER TABLE submission ADD COLUMN applicant_oid TEXT NOT NULL DEFAULT '';
ALTER TABLE submission ADD COLUMN purchase_approval_no TEXT NOT NULL DEFAULT '';
