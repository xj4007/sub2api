# Sub2API 数据库表大小排查与清理记录

> 适用场景：PostgreSQL 数据库变大、dump 文件变大、迁移前需要压缩数据、或者后台日志表影响磁盘空间时使用。
>
> 当前正式数据库服务器：`43.153.78.42`
>
> 当前数据库目录：`/opt/1panel/apps/sub2api-db`

---

## 1. 先查看数据库总体大小

```bash
docker exec sub2api-db-postgres psql -U sub2api -d sub2api -c \
"SELECT pg_size_pretty(pg_database_size('sub2api')) AS database_size;"
```

查看宿主机目录大小：

```bash
du -sh /opt/1panel/apps/sub2api-db/postgres_data
df -hT /opt/1panel/apps/sub2api-db/postgres_data
```

---

## 2. 查看各表大小排行

```bash
docker exec sub2api-db-postgres psql -U sub2api -d sub2api -c "
SELECT
  c.relname AS table_name,
  pg_size_pretty(pg_total_relation_size(c.oid)) AS total_size,
  pg_size_pretty(pg_relation_size(c.oid)) AS heap_size,
  pg_size_pretty(pg_indexes_size(c.oid)) AS indexes_size,
  pg_size_pretty(COALESCE(pg_total_relation_size(c.reltoastrelid),0)) AS toast_size,
  COALESCE(s.n_live_tup,0) AS live_rows,
  COALESCE(s.n_dead_tup,0) AS dead_rows
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
LEFT JOIN pg_stat_user_tables s ON s.relid = c.oid
WHERE n.nspname = 'public'
  AND c.relkind = 'r'
ORDER BY pg_total_relation_size(c.oid) DESC
LIMIT 25;
"
```

字段解释：

- `total_size`：表总大小，包含 heap、索引、TOAST。
- `heap_size`：普通表数据大小。
- `indexes_size`：索引大小。
- `toast_size`：大字段（TEXT / JSONB 等）外置存储大小。
- `live_rows`：估算有效行数。
- `dead_rows`：估算死元组数量。

---

## 3. 常见大表与清理策略

### 3.1 `ops_error_logs`

用途：运维错误日志，只记录错误请求，包含错误详情和用于重试的 `request_body`。

特点：

- `request_body` 可能非常大。
- 大字段会进入 TOAST。
- 页面入口较深，通常在 Admin Ops / 错误详情相关页面。
- 没有数据库级外键，主要是逻辑关联字段：`user_id`、`api_key_id`、`account_id`、`group_id`、`request_id`。

建议：

- 常规生产只保留最近 3-7 天。
- 如果只想保留摘要，可清空旧记录的 `request_body`，但当前实际操作更简单：按时间删除旧记录。

只保留最近 3 天：

```sql
DELETE FROM ops_error_logs
WHERE created_at < now() - interval '3 days';
```

只保留最近 7 天：

```sql
DELETE FROM ops_error_logs
WHERE created_at < now() - interval '7 days';
```

释放空间：

```sql
VACUUM FULL ops_error_logs;
ANALYZE ops_error_logs;
```

### 3.2 `usage_logs`

用途：请求用量明细、账单明细、历史用量查询。

影响：

- 删除后会影响历史明细查询。
- 不建议删除太近的数据。

当前推荐保留：30 天。

```sql
DELETE FROM usage_logs
WHERE created_at < now() - interval '30 days';

VACUUM FULL usage_logs;
ANALYZE usage_logs;
```

### 3.3 `usage_billing_dedup`

用途：请求计费去重，防止重复计费。

影响：

- 太早的数据通常没有继续去重价值。
- 如果存在很长时间后的重放 / 补偿请求，需要相应拉长保留周期。

当前推荐保留：30 天。

```sql
DELETE FROM usage_billing_dedup
WHERE created_at < now() - interval '30 days';

VACUUM FULL usage_billing_dedup;
ANALYZE usage_billing_dedup;
```

### 3.4 `ops_system_metrics`

用途：系统监控快照，如 QPS、TPS、延迟、资源使用等。

影响：

- 删除后只影响历史监控图表。
- 风险较低。

当前推荐保留：7 天。

```sql
DELETE FROM ops_system_metrics
WHERE created_at < now() - interval '7 days';

VACUUM FULL ops_system_metrics;
ANALYZE ops_system_metrics;
```

### 3.5 `scheduler_outbox`

用途：调度缓存 outbox 队列。业务会从数据库读取 outbox 事件，同步到 Redis 调度缓存，并把已处理到的最大 ID 写入 Redis watermark。

风险：

- 不能简单按时间全删。
- 必须只删“已经被处理过”的事件。

已处理完成判定：

```text
scheduler_outbox.id <= Redis 中 sched:outbox:watermark 的值
```

查看 watermark：

```bash
docker exec sub2api-db-redis redis-cli --raw GET sched:outbox:watermark
```

只删除已处理且 30 天前的事件：

```bash
wm=$(docker exec sub2api-db-redis redis-cli --raw GET sched:outbox:watermark | tr -d '\r')
docker exec sub2api-db-postgres psql -U sub2api -d sub2api -c \
"DELETE FROM scheduler_outbox WHERE id <= ${wm:-0} AND created_at < now() - interval '30 days';"
```

释放空间：

```sql
VACUUM FULL scheduler_outbox;
ANALYZE scheduler_outbox;
```

---

## 4. 清理前必须做的统计

清理前先看要删多少：

```bash
docker exec sub2api-db-postgres psql -U sub2api -d sub2api -c "
SELECT 'usage_logs' AS table_name, count(*) AS total_rows, min(created_at), max(created_at),
       count(*) FILTER (WHERE created_at < now() - interval '30 days') AS rows_to_delete
FROM usage_logs
UNION ALL
SELECT 'usage_billing_dedup', count(*), min(created_at), max(created_at),
       count(*) FILTER (WHERE created_at < now() - interval '30 days')
FROM usage_billing_dedup
UNION ALL
SELECT 'ops_system_metrics', count(*), min(created_at), max(created_at),
       count(*) FILTER (WHERE created_at < now() - interval '7 days')
FROM ops_system_metrics
UNION ALL
SELECT 'ops_error_logs', count(*), min(created_at), max(created_at),
       count(*) FILTER (WHERE created_at < now() - interval '3 days')
FROM ops_error_logs;
"
```

---

## 5. 推荐清理顺序

1. `ops_error_logs`
2. `ops_system_metrics`
3. `usage_logs`
4. `usage_billing_dedup`
5. `scheduler_outbox`（必须基于 Redis watermark）

每张表清理后执行：

```sql
VACUUM FULL <table_name>;
ANALYZE <table_name>;
```

说明：

- 普通 `VACUUM` 只让 PostgreSQL 内部可复用空间，不一定把磁盘文件变小。
- `VACUUM FULL` 会重写表并真正释放空间，但会锁表，建议低峰期执行。

---

## 6. 清理后验证

查看数据库大小：

```bash
docker exec sub2api-db-postgres psql -U sub2api -d sub2api -c \
"SELECT pg_size_pretty(pg_database_size('sub2api')) AS database_size;"
```

查看大表大小：

```bash
docker exec sub2api-db-postgres psql -U sub2api -d sub2api -c "
SELECT
  c.relname AS table_name,
  pg_size_pretty(pg_total_relation_size(c.oid)) AS total_size,
  pg_size_pretty(pg_relation_size(c.oid)) AS heap_size,
  pg_size_pretty(pg_indexes_size(c.oid)) AS indexes_size,
  COALESCE(s.n_live_tup,0) AS live_rows,
  COALESCE(s.n_dead_tup,0) AS dead_rows
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
LEFT JOIN pg_stat_user_tables s ON s.relid = c.oid
WHERE n.nspname = 'public'
  AND c.relkind = 'r'
ORDER BY pg_total_relation_size(c.oid) DESC
LIMIT 20;
"
```

查看服务健康：

```bash
docker compose -f /opt/1panel/apps/sub2api-db/docker-compose.yml ps
```

在业务服务器上：

```bash
docker inspect -f '{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{end}}' sub2api
curl -fsS http://127.0.0.1:8080/health
```

---

## 7. 最近一次清理结果记录

### 2026-05-08 / 2026-05-09

在 `43.153.78.42` 上执行过：

- `ops_error_logs`：先保留 7 天并 `VACUUM FULL`，后续旧库保留 3 天再迁移。
- `usage_logs`：保留 30 天。
- `usage_billing_dedup`：保留 30 天。
- `ops_system_metrics`：保留 7 天。
- `scheduler_outbox`：删除 `id <= sched:outbox:watermark` 且 30 天前的事件。

清理后 `sub2api` 数据库大小约：

```text
535 MB
```

后续如果数据再次增长，可按本文档重复执行。
