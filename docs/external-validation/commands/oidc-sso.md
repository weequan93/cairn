# OIDC SSO 命令模板

OIDC provider、测试 client 和测试用户必须由身份平台管理员创建。client secret 只通过受保护环境变量注入。

```sh
set -Eeuo pipefail
mkdir -p "$VALIDATION_EVIDENCE_DIR/results"
curl -fsS "$OIDC_ISSUER/.well-known/openid-configuration" \
  | python3 -c 'import json,sys; d=json.load(sys.stdin); print(json.dumps({k:d.get(k) for k in ("issuer","authorization_endpoint","token_endpoint","jwks_uri")}, sort_keys=True))' \
  > "$VALIDATION_EVIDENCE_DIR/results/oidc-discovery-summary.json"
curl -fsS "$OIDC_ISSUER/.well-known/jwks.json" -o "$VALIDATION_EVIDENCE_DIR/results/jwks-summary.json" || true
```

在目标浏览器打开 `/api/v1/login/oidc`，完成一次正常登录并记录脱敏的 HTTP 状态、租户和角色。然后使用测试工具或身份平台分别生成错误 issuer、错误 audience、过期授权码和错误 nonce，确认服务拒绝它们。不要保存 ID token、access token 或 client secret。
