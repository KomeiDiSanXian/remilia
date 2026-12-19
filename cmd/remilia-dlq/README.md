# remilia-dlq

`remilia-dlq` 用于人工查看/重新入队 **Redis outbox** 死信流（`{a:<account>}:ob:dlq`）与
**文件型 egress DLQ**（`--egress-dir`）；参数与行为保持向后兼容（#446/#237/#553）。

```bash
# Redis outbox DLQ 列表 / requeue
remilia-dlq --redis=redis://127.0.0.1:6379/0 \
  --account=default/onebot/10001 --list [--from <stream-id>] [--limit 50]
remilia-dlq --redis=redis://127.0.0.1:6379/0 \
  --account=default/onebot/10001 --requeue=<stream-id>

# 文件型 egress DLQ 列表 / requeue（requeue 写入 <subscription>.requeue.jsonl）
remilia-dlq -egress-dir data/v2/egress/dlq -egress-subscription audit -egress-list
remilia-dlq -egress-dir data/v2/egress/dlq -egress-subscription audit -egress-requeue <delivery-id>
```

退出码：`0` 成功；`1` 运行/数据错误；`2` 参数/用法错误。

## 与 handler DLQ 的区别

handler 失败死信（`dlq.enabled` 写入 `handler.jsonl`，默认
`data/<tenant>/<platform>/<account>/dlq/handler.jsonl`）由主程序的
[`remilia dlq handlers`](../remilia/README.md#handler-死信检查与重投553-remilia-dlq-handlers)
提供流式脱敏 `list` 与带确定性 fresh receipt、原 pending supersede、租约保护和审计的
`redrive`，详见 [`docs/04-operations/DLQ.md`](../../docs/04-operations/DLQ.md)。两套 DLQ
目录不要混用；本工具不处理 handler DLQ 文件。
