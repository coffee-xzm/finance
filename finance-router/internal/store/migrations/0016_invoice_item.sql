-- 0016_invoice_item.sql —— 「一个明细 = 一张发票单」的开票留痕（2026-11-03 用户定）
--
-- 旧口径：一笔采购全部流水登记完成后只开一张「27发票收集」，关联锚点是
-- purchase_sync.invoice_instance_code（一采购一个）。
-- 新口径（只对 purchase_sync.created_at >= purchase_to_invoice.per_item_since 的新采购生效）：
--   每条费用明细的流水登记 applied 之后，单独为该明细开一张发票单。
--
-- 为什么另开一张表而不改 purchase_sync：一采购会有 N 张发票单，锚点必须按明细存；
-- 老采购仍用 purchase_sync.invoice_instance_code，两者并存，互不干扰。
--
-- 主键 (purchase_instance_code, item_index)：一采购每个明细最多一张有效发票单。
-- 撤回/清关联时只把 invoice_instance_code 置空，行保留，便于追查。
CREATE TABLE IF NOT EXISTS invoice_item (
    purchase_instance_code TEXT NOT NULL,            -- 来源采购
    item_index             INTEGER NOT NULL,         -- 第几条费用明细（从 1 开始，与 flow_register.item_index 同序）
    ledger_record_id       TEXT NOT NULL DEFAULT '', -- 该明细对应的「27-收支表」行 id
    invoice_instance_code  TEXT NOT NULL DEFAULT '', -- 该明细代建的发票单实例 code（清关联后为空）
    state                  TEXT NOT NULL DEFAULT '', -- awaiting_applicant / failed
    last_error             TEXT NOT NULL DEFAULT '',
    created_at             TEXT NOT NULL,
    updated_at             TEXT NOT NULL,
    PRIMARY KEY (purchase_instance_code, item_index)
) STRICT;

CREATE INDEX IF NOT EXISTS idx_invoice_item_invoice ON invoice_item(invoice_instance_code);
