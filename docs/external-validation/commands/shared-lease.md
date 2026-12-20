# 共享租约故障切换命令模板

在两个节点分别执行以下模板。两个节点必须使用同一个真实挂载路径和 `LEASE_FILE`，数据目录、端口和证据目录应保持独立。

```sh
set -Eeuo pipefail
mkdir -p "$VALIDATION_EVIDENCE_DIR/results"
mount | grep -E 'nfs|cifs|fuse|cloud' > "$VALIDATION_EVIDENCE_DIR/results/mounts.txt" || true
./cairn serve -data "$LEASE_DATA_A" -lease-file "$LEASE_FILE" \
  -wal-mirror "${WAL_MIRROR_A:-}" > "$VALIDATION_EVIDENCE_DIR/results/node-a.log" 2>&1 &
echo $! > "$VALIDATION_EVIDENCE_DIR/results/node-a.pid"
```

在节点 B 使用 `LEASE_DATA_B` 启动同样的命令。记录 `/readyz`、租约指标和每个 epoch。停止持有租约的节点，等待超过配置的 TTL，再让候选节点接管。恢复旧节点并尝试写入，保存被拒绝的旧 epoch 结果。最后对接管目录运行 `verify`，查询已知 Trace 并核对唯一性。

```sh
./cairn verify -data "$LEASE_DATA_B" > "$VALIDATION_EVIDENCE_DIR/results/verify-after-takeover.txt"
sha256sum "$VALIDATION_EVIDENCE_DIR/results"/* > "$VALIDATION_EVIDENCE_DIR/results.sha256"
```
