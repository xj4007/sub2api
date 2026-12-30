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

- 最终镜像：`xj4007/sub2api:dev-main-deepseek-tools-20261230T020453Z`
  digest `sha256:63a79cfcd639a0637321d101f00c317ad74b828c5e0e23a560ae68a73f3335a0`
  （提交 `30046b8d3`，含 12 小时文件保留、清理实测说明、公开说明页、文件归属、去折扣标签、文件硬钉、块价修复）
- 历史镜像（勿部署）：`sha256:80f3...`（块价 bug）、`sha256:f7fcd4...`（归属仅 Messages）、
  `sha256:507c8d...`（归属 30 天过期）、`sha256:b88f8a...`（归属永久）、
  `sha256:2568d2...`（无 12 小时策略）、`sha256:bf06d2...`（无清理实测说明）。
- 已更新并验证：App-2 / App-11 / App-13 / App-14 / App-15 + 构建机本地实例，
  全部 `healthy`，公网 `/health` 200。
- 广场 `#26` 返回 6 条工具价目，ASR 0.78 / TTS 3.0 仅显示刊例价，不再返回折扣字段；
  其他分组均为 0 条。
- 文件归属端到端验证：
  - 上传 PNG（无 expires_after）→ Redis 绑定 `用户ID|账号ID|platform`，`TTL=-1`（永久）；
  - 上传带 `expires_after[seconds]=3600` → 响应带 `expires_at`，归属 TTL 约 4195s；
  - Chat `content[].type=file`、Responses `input_image` 均返回 200 且 usage_log
    account_id 为上传账号 1150；
  - `GET /v1/files/:id` 200；`DELETE` 返回 `deleted=true` 并清理归属；
    删除后再 GET 返回 400“未绑定，请重新上传”；未绑定 file_id 的 Chat 返回 400 同款提示；
  - 1 页 PDF 解析记账 `0.0015 × 0.75 = 0.001125`。
- 新增公开说明页 `GET /deepseek-tools`（自包含 HTML，不经过 SPA），域名
  `https://sub2api.xhm.sarl/deepseek-tools` 返回 200，标题与正文正常，SafeLine 未拦截。
- WAF（sub2api.xhm.sarl → App-15 SafeLine）验证：
  - model-plaza / files / tools/search / tools/fetch / models / messages / chat / responses
    均正常返回业务码（200/401/400），无 `sl-waiting-state` 挑战；
  - 30 次 plaza + 20 次 /v1/models 连发无 465/挑战；
  - 攻击路径 `/.git/config` 仍被 403 拦截，SafeLine 检测日志正常。

## 文件保留策略调整（第四轮，2026-12-29）

- `/v1/files` 上传统一保留 **12 小时**：
  - 未传 `expires_after`：网关自动补 `expires_after[anchor]=created_at`、
    `expires_after[seconds]=43200`；
  - 客户端传 1 小时～12 小时：保留客户端值；
  - 客户端传超过 12 小时：压到 43200 秒，避免长期占用上游账号配额。
- 归属缓存 TTL 与 `expires_at` / `expires_after` 对齐（另加 10 分钟宽限），
  到期后 Redis 键与上游文件都由各自机制清理。
- 公开说明页 `https://sub2api.xhm.sarl/deepseek-tools` 的“文件有效期”章节已同步。
- 1 小时过期实测（已确认自动清理）：OpenAI 形状 / Anthropic 形状各 1 个文件
  （`file-api-6b9ccfb8-c0fa-4da5-a1c8-c921e7df558e`、
  `file-api-f6467564-2579-450a-b284-220dd07b1807`），创建于 2026-12-29 23:47:40，
  预计 2026-12-30 00:47:40 过期。2026-12-30 10:03 复查：
  - OpenAI `/v1/files` 列表返回 0 个文件，Anthropic `/anthropic/v1/files` 列表同样为 0；
  - 两个 ID 直接 GET 均返回 400 `file_id does not exist or is not created under your account`；
  - 网关 Redis 归属键 `EXISTS=0`（TTL 已到期）；
  - 网关 `GET /v1/files/:id` 返回 400“未绑定，请重新上传”，文件列表为空。
  结论：DeepSeek 会按 `expires_at` 自动清理，OpenAI 形状与 Anthropic 形状都生效，无需手动删除。
- 12 小时策略验证（2026-12-30 00:05 左右，本地实例）：
  - 不传 `expires_after`：响应 `expires_at - created_at = 43200` 秒，Redis TTL ≈ 43795；
  - 传 `expires_after[seconds]=3600`：保留 1 小时，TTL ≈ 4193；
  - 传 `expires_after[seconds]=2592000`（30 天）：被压到 43200 秒；
  - Anthropic 形状不返回 `expires_at`，Redis TTL 仍为 12 小时 + 10 分钟宽限 ≈ 43792。
