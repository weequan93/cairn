# 生产等价成本基线命令模板

这项验收需要真实或等价的 30 天负载。不要把短时本地样本标记为生产证据。

```sh
set -Eeuo pipefail
mkdir -p "$VALIDATION_EVIDENCE_DIR/daily"
# Run once per day in the target environment. Keep payloads and credentials out of the output.
PYTHONPATH=scripts python3 scripts/local_cost_baseline.py \
  --runs 3 --seconds 1800 --batch-size 500 \
  --prices "$COST_PRICE_FILE" \
  --output "$VALIDATION_EVIDENCE_DIR/daily/$(date -u +%F).json"

PYTHONPATH=scripts python3 scripts/cost_baseline.py --aggregate \
  "$VALIDATION_EVIDENCE_DIR/daily" \
  --output "$VALIDATION_EVIDENCE_DIR/cost-baseline.json"
```

把对象存储指标和账单导出保存为脱敏摘要，至少包含区域、计价周期、折扣和税费假设。对账结果应列出写入、查询、归档、网络、备份和副本字节，并关联每日样本哈希。
