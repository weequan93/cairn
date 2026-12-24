# Linux 文件采集

应用将日志写入本地文件时，可用 Cairn 提供的 Vector 配置采集。需要带 systemd 的 Linux AMD64 或 ARM64 主机、可读取的日志目录、持久化磁盘和访问下载站点及 Cairn 的网络。

## 安装前检查

1. 在 **数据源** 中选择 **服务器**。确认 Service，只给该服务分配密钥。保存向导生成的 `CAIRN_URL`、`CAIRN_SERVICE` 和 `CAIRN_WRITE_TOKEN` 到受保护的环境。
2. 下载采集配置，设置日志的绝对路径。新文件从头读取，先选一个小的测试目录，避免意外导入历史数据。
3. 先用 `--render` 渲染配置，核对路径和目标地址。确认后再执行安装命令，它会创建专用账号，更新配置并启动系统服务。

```sh
export CAIRN_LOG_PATH='/var/log/myapp/*.log'
curl -fsSL "$CAIRN_URL/console/downloads/cairn-vector.tar.gz" | tar -xz
bash cairn-vector/install.sh --render "$PWD/collector-preview"
sudo --preserve-env=CAIRN_URL,CAIRN_SERVICE,CAIRN_WRITE_TOKEN,CAIRN_LOG_PATH \
  bash cairn-vector/install.sh
```

## 验证

给 `cairn-vector` 账号授予日志目录的遍历权限和目标文件的读取权限。让应用向匹配的文件写入一条新行，如 `checkout file check`。在 **日志** 中按服务过滤，搜索这段文字。再检查采集服务状态。

```sh
systemctl is-active cairn-vector.service
journalctl -u cairn-vector.service -n 30 --no-pager
```

## 排查

- 预览目录必须是新目录。日志路径不得包含相对父路径。采集器和应用的轮换配置都要保留读取权限。
- 检查末尾换行符。多行规则会将缩进堆栈和异常原因合并到上一条消息。
- 网络中断时保留源文件和 `/var/lib/cairn-vector` 下的检查点，恢复后核对积压。建议每次轮换都使用唯一文件名。同一路径、相同偏移和相同内容会复用日志 ID。可选磁盘队列的设置与延迟见[缓冲选择](10-collectors.md)。
- 轮换后更新 `/etc/cairn-vector/secrets/cairn_token` 的内容，保持原有权限并重启采集服务。

[全部接入方式](10-collectors.md) · [运行与恢复](09-operations.md) · [接口与错误处理](12-api.md)
