# 告警 Webhook 命令模板

使用能控制响应状态的临时 HTTPS receiver。secret 只通过受保护环境变量注入。

```sh
set -Eeuo pipefail
mkdir -p "$VALIDATION_EVIDENCE_DIR/results"
curl -fsS "$BROWSER_BASE_URL/readyz" > "$VALIDATION_EVIDENCE_DIR/results/readyz.txt"

# Create a test rule through an authenticated, tenant-scoped control session.
curl -fsS -X POST "$BROWSER_BASE_URL/api/v1/alerts" \
  -H "Authorization: Bearer $CAIRN_ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  --data "$(python3 - <<'PY'
import json, os
print(json.dumps({"name":"external-validation","metric":"ingest_events","window_minutes":1,"threshold":1,"recovery":0,"cooldown_minutes":1,"severity":"warning","webhook_url":os.environ["ALERT_WEBHOOK_URL"],"webhook_secret":os.environ["ALERT_WEBHOOK_SECRET"]}))
PY
)" > "$VALIDATION_EVIDENCE_DIR/results/alert-create.json"
```

让接收器依次返回 2xx、5xx、超时和重定向，保存请求时间、状态、`X-Cairn-Signature` 校验结果和 `/alerts/events` 中的最终状态。服务端不应跟随重定向。证据中不得出现 webhook secret 或完整事件载荷。
