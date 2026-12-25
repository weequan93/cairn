# 上传文件与历史回填

浏览器可上传 32 MiB 以内的 UTF-8 文本、NDJSON 或 JSON Lines 文件。更大的文件、gzip、Zstd、Parquet 和 S3 输入前缀可用 CLI。CLI 随 Cairn 安装包提供；使用托管服务时请将大文件分成多个，或用 [HTTP](connect-http.md) 分批发送。导入前请确认事件日期、服务范围、留存期和可用空间。

## 导入小文件

1. 在 **数据源** 中选择 **文件上传**，设置服务名 `payments`，安全保存写入密钥。
2. 将以下两行保存到本地的 `check.ndjson`。每行一个 JSON 对象。进入验证步骤，选择文件和 **JSON 对象**，点击 **开始导入**。
3. 使用 CLI 时，将源地址和密钥注入 `CAIRN_URL` 和 `CAIRN_WRITE_TOKEN`。下方命令与浏览器上传任选一种即可。

```ndjson
{"service":"payments","message":"checkout import check 1","trace_id":"import-check"}
{"service":"payments","message":"checkout import check 2","trace_id":"import-check"}
```

```sh
./cairn upload -service payments -id payments-check-1 ./check.ndjson
```

## 验证

确认新增两条、拒绝零条。在 **日志** 按服务搜索 `checkout import check`，进入详情查看同一 Trace。实际回填时按文件中事件的原始时间选择查询范围。

## 排查

- 提示日志早于保留期时，这些行没有导入，也不计用量。核对文件中的日期。需要保留更久时，先更换套餐或调整保留期，再用相同的文件和导入 ID 重新导入，已写入的行不会重复。
- 解析失败时核对编码和格式。普通逐行文本请选 **原始文本**，CLI 用 `-format text`。
- 导入可能只完成部分批次。核对已写入和重复条数。重试相同批次时保持内容、顺序和导入 ID 一致。大批量回填要分段记录进度。
- S3 前缀先用 `-dry-run` 检查对象数量和体积。请使用独立输入前缀，已有 Cairn 归档请按[恢复流程](09-operations.md#备份-验证与恢复)处理。

[全部接入方式](10-collectors.md) · [运行与恢复](09-operations.md) · [接口与错误处理](12-api.md)
