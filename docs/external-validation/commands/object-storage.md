# 对象存储命令模板

先 source 受保护的 `validation.env`，并确认 bucket 与 prefix 是临时资源。以下命令展示检查顺序，具体写入和故障注入由目标环境的存储管理员执行。

```sh
set -Eeuo pipefail
mkdir -p "$VALIDATION_EVIDENCE_DIR/results"
printf '%s\n' "$CAIRN_S3_TYPE $CAIRN_S3_ENDPOINT $CAIRN_S3_BUCKET $CAIRN_S3_PREFIX" \
  | sed -E 's#(CAIRN_S3_)?(ACCESS_KEY|SECRET_KEY|SESSION_TOKEN)=.*#REDACTED#' \
  > "$VALIDATION_EVIDENCE_DIR/results/storage-config-summary.txt"

# Start Cairn with CAIRN_S3_* injected by the protected environment.
./cairn serve -data "$ARM64_DATA_DIR/data" > "$VALIDATION_EVIDENCE_DIR/results/cairn-storage.log" 2>&1 &
CAIRN_PID=$!
trap 'kill "$CAIRN_PID" 2>/dev/null || true' EXIT
curl -fsS http://127.0.0.1:4318/readyz > "$VALIDATION_EVIDENCE_DIR/results/readyz.txt"

# Send a known event, then run cold read, Range read, compaction, backup and verify.
curl -fsS -H "Authorization: Bearer $CAIRN_WRITE_TOKEN" \
  -H 'Content-Type: application/x-ndjson' \
  --data '{"timestamp":"2026-01-01T00:00:00Z","service":"external-validation","message":"redacted-test-event","trace_id":"external-validation-trace"}' \
  http://127.0.0.1:4318/ingest/ndjson > "$VALIDATION_EVIDENCE_DIR/results/write.json"
./cairn verify -data "$ARM64_DATA_DIR/data" > "$VALIDATION_EVIDENCE_DIR/results/verify.txt"
```

管理员随后应撤销一次 Put 和一次 Get，保存脱敏错误码、请求计数、传输字节和对象字节。不得把 access key、secret key、完整响应正文或生产对象名写入证据。
