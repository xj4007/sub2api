# 模型指纹智商检测公开页（model integrity）

2026-12-20 新增。在 sub2api 的 `系统设置 → 自定义菜单页面` 中配置一个菜单项，
即可让用户在站内看到模型指纹检测的实时结果，类似 Uptime Kuma 的时间线 +
鉴定报告展开。

## 1. 用户视角

- 菜单名称：`模型指纹智商检测`
- 页面 URL：`/model-integrity`（同源相对路径，直连和 HTTPS 都能用）
- 可见角色：`user`（所有登录用户可见）

页面内容：
- **汇总栏**：本次抽检账号池 N 个 · M 个符合 · K 个不符（不符时显示"不符账号已自动暂停调度"）
- **型号卡片**：每个被监测的 OpenAI 型号一张卡片，显示：
  - 判定标签（特征一致/特征不符/证据不足/检测失败）
  - 申报型号 → 识别首选、置信度、有效样本数
  - 账号池聚合（N 个 · M 符合 · K 不符）
  - **近 24h 时间线**（绿色=符合，红色=不符，灰色=证据不足，黄色=检测失败），悬停显示每次结果摘要
  - **展开鉴定报告**：候选排名 Top5、分维度证据（指纹身份/模型家族/回显型号）、采样明细、响应特征
- **页脚**：检测库版本、免责声明

页面每 60 秒自动刷新，亮色/暗色主题自动跟随主站。

## 2. 架构

```
check.py (DSH 定时任务, 每 5 分钟)
  │
  ├─ 检测 + 停调（已有逻辑，不变）
  │
  └─ 生成脱敏公开快照 → POST /api/v1/internal/model-integrity (token 认证)
       │                    ↑ 复用 degrade guard 的 api_token + app host localhost curl
       ▼
  ModelIntegrityService
    │  白名单重建（二次脱敏） + 写 Redis (model_integrity:snapshot, TTL 8天)
    ▼
  公开接口（无需登录）
    GET /api/v1/public/model-integrity  → JSON 快照
    GET /model-integrity                → HTML 页面（同源 iframe 嵌入）
```

### 隐私边界

公开快照中**绝不出现**：
- 账号 ID、账号名称、base_url、分组 ID、API key、上游 IP
- 检测提示词、原始回复正文
- 任何可用于反推账号身份的字段

服务端在接收上报时做**白名单重建**（不是黑名单过滤），即使脚本被篡改也无法把敏感字段带进公开接口。读取时再做一次白名单重建，防止历史脏数据泄露。

### 与 degrade guard 的关系

- 完全解耦：guard 负责"自动停调"，本功能负责"公开展示"
- 复用同一个 `api_token` 和同一个内部通道（app host localhost curl）
- 上报失败**不影响**检测与停调流程（best-effort）

## 3. 配置方法

在 `系统设置 → 自定义菜单页面` 中添加：

| 字段 | 值 |
|------|-----|
| 菜单名称 | 模型指纹智商检测 |
| 可见角色 | user |
| 页面 URL | `/model-integrity` |
| 隐藏打开按钮 | 建议开启（同源页面不需要"新标签页打开"） |

保存后，用户侧边栏会出现"模型指纹智商检测"菜单项，点击即可查看。

## 4. 新增/修改的文件

### 后端（Go）

| 文件 | 说明 |
|------|------|
| `backend/internal/service/model_integrity_service.go` | 快照类型、白名单校验、Redis 读写 |
| `backend/internal/service/model_integrity_service_test.go` | 单元测试（12 个用例） |
| `backend/internal/repository/temp_unsched_cache_model_integrity.go` | Redis 存储实现 |
| `backend/internal/handler/model_integrity_handler.go` | HTTP handler（公开页 + 公开 JSON + 内部上报） |
| `backend/internal/server/routes/model_integrity.go` | 路由注册 |
| `backend/internal/server/embed_model_integrity.go` | `go:embed` 嵌入 HTML |
| `backend/internal/server/static/model-integrity.html` | 公开页面（单文件，内联 CSS+JS） |
| `backend/internal/server/router.go` | 注册路由 + 注入 tokenGetter/pageHTML |
| `backend/internal/handler/handler.go` | Handlers struct 加 `ModelIntegrity` 字段 |
| `backend/internal/handler/wire.go` | 加 `ProvideModelIntegrityHandler` provider |
| `backend/cmd/server/wire_gen.go` | 手动更新（Wire 生成） |
| `backend/internal/service/wire.go` | 加 `ProvideModelIntegrityService` provider |
| `backend/internal/service/openai_degrade_guard.go` | 加 `OpenAIDegradeGuardAPIToken()` 导出方法 |
| `backend/internal/handler/admin/account_handler.go` | 加 `OpenAIDegradeGuardAPIToken()` 导出方法 |
| `backend/internal/handler/admin/setting_handler_update.go` | 自定义菜单 URL 校验支持相对路径 |
| `backend/internal/web/embed_on.go` | `shouldBypassEmbeddedFrontend` 加 `/model-integrity` 豁免 |

### 前端（Vue/TS）

| 文件 | 说明 |
|------|------|
| `frontend/src/utils/embedded-url.ts` | `buildEmbeddedUrl` 对相对路径不拼接 token |
| `frontend/src/views/user/CustomPageView.vue` | `isValidUrl` 接受相对路径 |

### 本地脚本（Python）

| 文件 | 说明 |
|------|------|
| `/opt/sub2api-degrade-check/check.py` | 新增 `build_public_snapshot()` + `report_public_snapshot()` |

## 5. 数据存储

- **Redis key**：`model_integrity:snapshot`（String，JSON）
- **TTL**：8 天（每次上报刷新）
- **历史点**：内嵌在快照的 `history` 字段中，按型号分组，最多 96 个点（24h × 每 15 分钟）
- **本地历史文件**：`/opt/sub2api-degrade-check/reports/public-history.json`（脚本侧持久化，重启不丢）
- **无数据库表、无 migration**

## 6. 后续扩展

快照 schema 预留了 `extra_tests` 数组，后续添加鹈鹕图、糖果题等检测项时：
1. 在 `check.py` 中新增检测逻辑
2. 在快照的 `extra_tests` 中追加结果项
3. 页面会自动渲染（已有 `renderExtraTests` 函数）

不需要修改后端代码或数据库结构。

## 7. 安全考虑

- 公开 JSON 接口无需登录，但数据已双重脱敏（脚本 + 服务端白名单重建）
- 公开 HTML 页面设置了 `X-Frame-Options: SAMEORIGIN` + `frame-ancestors 'self'`，只能被同源 iframe 嵌入
- 内部上报接口使用与 degrade guard 相同的 `api_token` 校验
- 页面 CSP 限制了脚本来源为 `'self' 'unsafe-inline'`（内联 JS），无外部依赖
- 自定义菜单的相对路径 URL 不会拼接用户 token 到查询参数中

## 8. 部署记录（2026-12-20）

- 代码提交：`074d48d093a68b4e7fa36c4f119f2d89268a9fec` `feat(openai): add model integrity public page for fingerprint detection results`
- 镜像 Tag：`dev-main-074d48d093a6-20261220T055922Z`
- 镜像 Digest：`sha256:98172227fbd3da98f42e9ae3f121bfdfa900a3b43b043a90c4df508a320523b8`
- 构建：`/tmp/Dockerfile.sub2api-deploy-20261220` + `GOLANG_IMAGE=local/golang:1.27.2-alpine` + `ALPINE_IMAGE=alpine:3.21` + `NODE_IMAGE=node:24-alpine`；首次 push 超时，重试成功。
- 五台已逐台更新并核对（before 均为 `sha256:4a9142bb...`，after 均为上列 digest；running/healthy、restarts 0、本机与公网 health 200、`/model-integrity` 200）：
  - App-2 43.173.102.239 backup `20261220T061326Z`
  - App-11 154.21.198.41 backup `20261220T061356Z`
  - App-12 107.149.99.122 backup `20261220T061445Z`
  - App-13 104.233.150.24 backup `20261220T061510Z`
  - App-14 186.244.211.15 backup `20261220T061535Z`
- 自定义菜单（管理员 API 写入 `custom_menu_items`）：`{"id":"model-integrity","label":"模型指纹智商检测","url":"/model-integrity","visibility":"user","sort_order":0,"hide_open_button":true}`
- 定时任务 `schedule-6c87285a-c200-4a8d-8080-50dbbb9ed031` 14:17 恢复 active；14:20 全量扫描已上报公开快照（total_pool=1、total_pass=1）。
- 本地隔离验证：独立 Compose 项目 `sub2api-local-verify-20261220`（127.0.0.1:18097）+ 临时 PostgreSQL 18 / Redis 8；验证后已清理。

## 9. 更新后的 DSH 定时任务提示词

> 旧版「只检测、只报告，不自动停调」提示词已被 degrade guard 取代；现行任务（schedule-6c87285a-c200-4a8d-8080-50dbbb9ed031）使用下面这版，新建 DSH 定时任务时可整段复制。

```text
OpenAI 文本模型降智守卫巡检（5 分钟）

执行：
python3 /opt/sub2api-degrade-check/check.py

脚本会：
- 每 5 分钟对已 held 的账号模型做复检；
- 每 10 分钟全量扫描最近 3 分钟有真实用户流量的目标账号模型（gpt-6.3-astra、gpt-6.2-sol、gpt-6.2-astra、gpt-6.1-sol、gpt-5.6-sol）；
- 每 30 分钟对近 24 小时被请求过、当前可调度的 gpt-6.3-astra / gpt-6.2-sol 账号做一次定时抽检（本轮已被实时流量或复检覆盖的型号不重复检测）；
- 直连账号上游用 Dubias CLI 检测，并按结果上报 sub2api openai_degrade_guard（检测到降智会自动停调、恢复会解除、达到最低可用保护会跳过）；
- 有检测结果的轮次把脱敏公开快照上报到「模型指纹智商检测」公开页（/model-integrity）。
报告在 /opt/sub2api-degrade-check/reports/latest.json。

读取脚本 stdout JSON，用中文简洁汇报：
1. 本轮 scan_performed、idle_scan_performed、active_pairs、idle_pairs、recheck_pairs、tested_pairs；
2. 每个结果：账号 ID/名称、目标模型、candidate_origin（initial=实时流量、idle=定时抽检、recheck=复检）、判定（expected=同模型、known_degraded=疑似降智、other_model=其他模型、inconclusive=不确定）、top 候选及概率、有效样本数、guard action；
3. 若有 skipped 或 error，一并说明；若 stderr 出现 [model-integrity] 上报失败信息，也一并说明。
不要自行重发检测请求；不要直接修改数据库、sub2api 配置或本任务；不要打印/记录 API Key、api_token 或 SSH 密码。
```

## 10. 菜单配置与缓存注意（2026-12-20）

- 已通过管理员 API 写入 `custom_menu_items`：`id=model-integrity`、`label=模型指纹智商检测`、`url=/model-integrity`、`visibility=user`、`sort_order=0`、`hide_open_button=true`。
- 管理员侧边栏显示在「我的账户」区块（`visibility=user` 的项走 `personalNavItems`，不是管理菜单）；普通用户侧边栏最下方可见；点击进入 `/custom/model-integrity` → iframe 加载 `/model-integrity`。
- 缓存注意：settings 更新只调用**当前进程**的 `SetOnUpdateCallback` → 只失效那一台的 HTMLCache。必须在其余四台各自执行一次相同的 admin settings PUT（或重启）刷新首页 HTML 内嵌的 `__APP_CONFIG__`。2026-12-20 已对 App-11~14 分别 PUT 并确认五台首页 HTML 均含菜单项。
- 浏览器仍显示旧菜单时 Ctrl+F5 强制刷新或退出重登（public settings 是页面加载时注入的）。

## 11. 热修：页面 JS SyntaxError（2026-12-20）

- 现象：打开「模型指纹智商检测」一直「加载中」，控制台 `Uncaught SyntaxError: Identifier 'top' has already been declared (at model-integrity?...:757:9)`。
- 原因：`model-integrity.html` 的 `showTooltip()` 内 `const top = el.dataset.top` 与 `let top = rect.top - ...` 同作用域重名。
- 修复提交：`cd6a3d9b3b42` `fix(openai): fix duplicate top declaration in model integrity page script`；变量改名为 `topModel` / `topPos`，`node --check` + jsdom 渲染验证通过。
- 镜像：Tag `dev-main-cd6a3d9b3b42-20261220T064756Z`；Digest `sha256:bc4e548e892046e142448b28a0dcbacbe3ac87f634d4e4cd561501b13953257f`。
- 五台顺序更新（App-2 `20261220T065859Z`、App-11 `065919Z`、App-12 `065956Z`、App-13 `070016Z`、App-14 `070037Z`）：running/healthy、restarts 0、页面 JS 语法 OK。

## 12. 页面与脚本调整（2026-12-20 下午）

按用户反馈做了四项调整：

1. **只展示两个型号**：脚本 `PUBLIC_MODELS = ["gpt-6.3-astra", "gpt-6.2-sol"]`，其余型号照常检测与停调，但不在公开页出现。
2. **时间线只显示真实检测**：没有检测的轮次不再产生「证据不足」色块；每个色块 = 一次真实检测。某型号近 24 小时没有检测时显示中性的「暂无检测记录」卡片，并保留上一次真实检测的报告与时间。
3. **30 分钟定时抽检**（合并进 5 分钟脚本，不新建脚本）：
   - `IDLE_SCAN_INTERVAL_SECONDS = 1800`、`IDLE_SCAN_WINDOW_MINUTES = 1440`；
   - 只在全量扫描轮次触发，且只补本轮没有被实时流量/held 复检覆盖的公开型号；
   - 账号范围：近 24 小时被真实请求过、且当前 `type=apikey / schedulable / status=active / 未删除` 的账号；
   - 空闲检测与实时检测一样受 guard `can_screen` 最低可用保护约束；
   - 状态记录在 `scan_state.json` 的 `last_idle_scan_at`。
4. **页面提示语**：新增说明「检测对象：用户实际请求过的账号……一段时间内没有请求时，每 30 分钟对近期使用过的账号做一次定时抽检」；卡片与悬停提示显示触发方式（实时流量触发 / 定时抽检 / 暂停账号复检）。

其他改动：

- 账号×模型检测改为并发（`DETECT_PARALLEL = 3`，`--detect-parallel 1` 可恢复串行）；实测 3 个账号并发一轮约 47 秒（串行约 130 秒）。
- 同一轮多账号时，报告取最严重结果的账号作为代表（fail > error > unknown > pass；同级取最保守的置信度）。
- 公开状态文件改为 `{"history": {...}, "latest": {...}}`，`latest` 保存每个型号最近一次真实检测的完整报告；`python3 check.py --rebuild-public-history` 可从 `summary-*.json` 重建。
- 后端：历史点上限 96 → 200，新增 `pool_fail` / `pool_error` / `origin` 与快照 `idle_interval_min`。

## 13. 追加部署记录（2026-12-20 下午）

| 版本 | 提交 | 镜像 Digest | 说明 |
|---|---|---|---|
| v2 | `e50a91991a85` + `c41aee05dcba` | `sha256:b699a9d05ab2b2f1a3eb43f048497fc3740cf27e64b4f8ee8cc8e76fcbcf169b` | 上述四项调整 + 触发方式；五台 backup `075459Z / 075517Z / 075551Z / 075611Z / 075631Z` |
| v3（当前） | `fd51b14b2179` | `sha256:911f15ebdfbd7bea82959990b96da32477345782cd0590273c56351f7513f08c` | 卡片显示触发方式、空状态文案中性化；五台 backup `081128Z / 081144Z / 081212Z / 081229Z / 081249Z` |

- 空闲抽检实测：`python3 check.py --force-idle-scan --window-minutes 1 --models gpt-6.2-sol` → `idle_pairs=3 tested=3 duration=47s`，3 个账号全部 `expected`、guard `noop`，公开快照 gpt-6.2-sol 的 `origin=idle`、账号池 3/3 符合。
- DSH 任务提示词已同步为第 9 节版本。
