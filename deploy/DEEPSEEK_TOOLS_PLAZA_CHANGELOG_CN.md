# DeepSeek 官方工具接口接入与模型广场展示（2026-12-29）

## 背景

合入上游 PR #8817（DeepSeek 全家桶应用 API：`/v1/tools/*` 与 `/v1/files*`），并在
`Deepseek官Key(浮动倍率6至75折) #26` 分组展示工具接口价目、按官方口径计费。

## 工具接口与官方价（内部计价单位与人民币 1:1）

| 接口 | 计费方式 | 官方价 | 说明 |
|---|---|---|---|
| `POST /v1/tools/search` | 按次（每千次） | 5 元/千次 | 仅 200 且 results 非空计费 |
| `POST /v1/tools/fetch` | 按次（每千次） | 5 元/千次 | 仅 200 且返回正文计费 |
| `POST /v1/tools/ocr` | 按页（每千页） | 1.5 元/千页 | 按 `page_count` 计费 |
| `POST /v1/tools/asr` | 按时长（每小时） | 0.78 元/小时（刊例） | 按秒向上取整；官方限时 5 折 0.39，本平台按刊例价 |
| `POST /v1/tools/tts` | 按字符（每万字符） | 3 元/万字符（刊例） | 汉字算 2 字符；官方限时 5 折 1.5，本平台按刊例价 |
| `POST /v1/files`（文档解析） | 按页（每千页） | 1.5 元/千页 | `purpose=text_recognition/rich_layout_recognition` 才计费；`user_data` 免费 |

文档解析页数由网关本地统计（官方上传响应不带页数）：PDF 用解析器（失败回退页面对象扫描）；
DOCX 读 `docProps/app.xml` 的 `<Pages>`（缺失按分页符+1）；PPTX 数幻灯片；图片与旧版
Office 按 1 页保守计费。

## 分组配置（只影响配置了的分组；当前仅 #26）

写入 `groups.model_pricing`（JSONB，无需迁移）。伪模型名固定，价目单位由代码约定：

```json
[
  {"platform":"deepseek","models":["deepseek-tools-search"],"billing_mode":"per_request","per_request_price":5},
  {"platform":"deepseek","models":["deepseek-tools-fetch"],"billing_mode":"per_request","per_request_price":5},
  {"platform":"deepseek","models":["deepseek-tools-ocr"],"billing_mode":"per_request","per_request_price":1.5},
  {"platform":"deepseek","models":["deepseek-tools-asr"],"billing_mode":"per_request","per_request_price":0.78},
  {"platform":"deepseek","models":["deepseek-tools-tts"],"billing_mode":"per_request","per_request_price":3.0},
  {"platform":"deepseek","models":["deepseek-tools-file-parse"],"billing_mode":"per_request","per_request_price":1.5}
]
```

实际扣费 = 配置价 × 分组/用户生效倍率（与 token 计费同一倍率）。未配置时回退官方默认价。

## 账号能力

调度只把工具请求发给 `base_url=api.deepseek.com` 的官方账号；第三方中转默认跳过。
可用账号 `extra.deepseek_tools_mode` 强制覆盖：

- `force_supported`：强制允许（第三方中转确实支持时使用）
- `force_unsupported`：强制跳过（官方账号余额不足/暂时不可用，或中转仅部分支持）

2026-12-29 实测分组 #26：1001/1013/1072/1150 为官方域（工具端点存在），其中 1013、1072
余额为负会返回 402；其余中转无工具接口（1133 仅 search/tts、1134 仅 files）。

## 计费口径

- 对话内 `usage.server_tool_use` 自官方 2026-11-18 起不再计费，本版本已从按次通道移除。
- Search/Fetch 只有 200 且结果非空才计费；ASR 秒数向上取整。
- 每次工具调用生成唯一计费请求 ID（不再按 payload 指纹 5 分钟去重），与官方“按次”一致。
- 分组 model_pricing 的 `per_request_price` 是“每千页 / 每小时 / 每万字符”的块价，
  DeepSeek 工具回执携带页数/秒数/字符数，计费必须换算到实际单位（`/1000`、`/3600`、
  `/10000`）。首版曾误走通用 per_request 通道，把块价直接乘页数（1000 倍多收）；
  已修复并加回归测试 `TestCalculateOpenAIRecordUsageCostDeepseekToolsUsesBlockPrice`。

## 发布记录（2026-12-29）

- 最终镜像：`xj4007/sub2api:dev-main-deepseek-tools-20261229T095257Z`
  digest `sha256:507c8dd332c2c4361853a86679fca53eb3d667bf5edddcc085a58105e098cb1a`
  （提交 `e4e96771d`，含文件归属硬钉、折扣标签移除、块价修复）
- 历史镜像（勿部署）：`sha256:80f3...`（块价 bug）、`sha256:f7fcd4...`（文件归属仅 Messages）。
- 已更新并验证：App-2 / App-11 / App-13 / App-14 / App-15 + 构建机本地实例，
  全部 `healthy`，公网 `/health` 200。
- 广场 `#26` 返回 6 条工具价目，ASR 0.78 / TTS 3.0 仅显示刊例价，不再返回折扣字段；
  其他分组均为 0 条。
- 文件归属端到端验证（本地 + 生产 App-11）：
  - 上传 PNG/PDF 后 Redis 绑定 `用户ID|账号ID|platform`，TTL 约 30 天；
  - Chat `content[].type=file` 与 Responses `input_image` 均返回 200，usage_log
    的 account_id 为上传账号 1150；
  - `GET /v1/files/:id` 200；`DELETE` 返回 `deleted=true` 且清理绑定；
    删除后再 GET 返回 400“未绑定，请重新上传”；
  - 未绑定 file_id 的 Chat 请求返回 400 同款提示；
  - 1 页 PDF 解析记账 `0.0015 × 0.75 = 0.001125`。

## 文件归属永久绑定（第三轮，2026-12-29）

- 官方 Files API：不传 `expires_after` 时文件**永久有效**；传了则按 1 小时～30 天过期
  （响应带 `expires_at`）。同一账号下的所有 API Key 共享文件，**账号之间不互通**。
- 本次把归属缓存对齐官方语义：
  - 上传未带 `expires_after` 且响应无 `expires_at` → Redis 归属键**不设过期**（永久）；
  - 带 `expires_after[seconds]` 或响应有 `expires_at` → 归属键按实际过期时间 + 10 分钟
    宽限设置 TTL；
  - 仍以 `DELETE /v1/files/:id` 删除成功后清理归属。
- 因此「用户上传到某个有余额且未停用的 DS 账号」的文件，只要未被删除，网关能一直找回
  归属并硬钉回该账号；账号停用/余额不足时返回“请重新上传绑定”的提示。
- 官方配额（单账号）：最多 10,000 个文件、25 GiB；可在 DeepSeek 控制台或
  `GET /v1/files` 查看与清理。网关不会自动删除文件。
- WAF 验证（sub2api.xhm.sarl，App-15 SafeLine）：
  - API 端点（plaza / tools/* / files / chat / messages / models / responses）正常返回
    200/400/401，无 `sl-waiting-state` 挑战；
  - 攻击路径 `/.git/config` 仍被 403 拦截（SafeLine 检测日志正常）；
  - 30 次 plaza + 20 次 /v1/models 连发无 465/挑战；
  - 源站 8080 与域名 443 行为一致。
