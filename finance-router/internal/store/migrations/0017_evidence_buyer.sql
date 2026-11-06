-- 0017_evidence_buyer.sql —— 证据行补上「购买方信息」（2026-11-06）
--
-- 用途：给「发票抬头必须是 合肥工业大学 / 12100000400016984P」的校验提供数据。
-- 这两个值**只从票面读**（精确通道优先，读不到再用模型 OCR），不拿表单里的
-- 「购买人」来补 —— 那是报销人，与发票抬头是两回事，混用会造出假阳性。
--
-- 为什么加在 evidence 而不是 submission：抬头是**单张发票**的票面信息，
-- 一个实例可以有多张发票，只有落到证据行上才能逐张核对。
--
-- 默认空串而不是 NULL：与其它文本列口径一致（空串 = 没读到），
-- 历史行也无需回填 —— 老数据本来就没读过购买方，空就是事实。
ALTER TABLE evidence ADD COLUMN buyer_name TEXT NOT NULL DEFAULT '';
ALTER TABLE evidence ADD COLUMN buyer_tax_id TEXT NOT NULL DEFAULT '';
