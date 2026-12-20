# 浏览器与部署兼容性命令模板

在每个目标浏览器和真实触屏设备执行同一套脱敏流程。记录浏览器版本、操作系统、代理版本、TLS 证书引用和结果，不记录 cookie、令牌或完整日志。

```sh
set -Eeuo pipefail
mkdir -p "$VALIDATION_EVIDENCE_DIR/results" "$VALIDATION_EVIDENCE_DIR/screenshots"
curl -fsS "$BROWSER_BASE_URL/readyz" > "$VALIDATION_EVIDENCE_DIR/results/readyz.txt"
curl -fsSI "$BROWSER_BASE_URL/console/" > "$VALIDATION_EVIDENCE_DIR/results/console-headers.txt"
```

人工流程：登录、OIDC 回调、创建数据源、发送测试日志、搜索、查看原文、创建只读 key、删除测试数据、注销、移动键盘和响应式布局。另在目标代理后执行一次升级和回滚，记录健康检查、迁移结果和恢复查询。每个浏览器保存一份脱敏结果摘要即可。
