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
  - **扩展测试双栏**：糖果题显示识别答案与预期答案 21；鹈鹕图显示 SVG 缩略图、点击放大和下载。两者每小时抽测、仅展示、不停调
- **页脚**：检测库版本、免责声明

页面每 60 秒自动刷新，亮色/暗色主题自动跟随主站。

## 2. 架构

```
check.py (DSH 定时任务, 每 10 分钟)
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
- **历史点**：内嵌在快照的 `history` 字段中，按型号分组，最多 200 个点（12h 内只记录真实检测，无检测的轮次不产生点）
- **本地状态文件**：`/opt/sub2api-degrade-check/reports/public-history.json`（`{"history": {...}, "latest": {...}, "extras": {...}}`，脚本侧持久化，重启不丢）
- **清理**：原始报告、摘要、时间线、最新报告和扩展测试均只保留 12 小时；SVG 只在最近一次扩展结果中保存，不进入历史点
- **无数据库表、无 migration**

## 6. 后续扩展

糖果题与鹈鹕图已实现：每小时、每个公开型号抽 1 个近期活跃账号，直连 Responses API；糖果题仅接受最终答案 21，鹈鹕图保存最近一次清洗后的 SVG。两项只展示、不调用 guard、不停调。后续新增测试可继续扩展 `extra_tests`，无需数据库结构变更。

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
  - App-13 104.233.150.24 backup `20261220T061510Z`
  - App-14 186.244.211.15 backup `20261220T061535Z`
- 自定义菜单（管理员 API 写入 `custom_menu_items`）：`{"id":"model-integrity","label":"模型指纹智商检测","url":"/model-integrity","visibility":"user","sort_order":0,"hide_open_button":true}`
- 定时任务 `schedule-6c87285a-c200-4a8d-8080-50dbbb9ed031` 14:17 恢复 active；14:20 全量扫描已上报公开快照（total_pool=1、total_pass=1）。
- 本地隔离验证：独立 Compose 项目 `sub2api-local-verify-20261220`（127.0.0.1:18097）+ 临时 PostgreSQL 18 / Redis 8；验证后已清理。

## 9. 更新后的 DSH 定时任务提示词

> 旧版「只检测、只报告，不自动停调」提示词已被 degrade guard 取代；现行任务（schedule-6c87285a-c200-4a8d-8080-50dbbb9ed031）使用下面这版，新建 DSH 定时任务时可整段复制。

```text
OpenAI 文本模型降智守卫巡检（10 分钟）

执行：
python3 /opt/sub2api-degrade-check/check.py

脚本会：
- 每 10 分钟对已 held 的账号模型做复检；
- 每 10 分钟全量扫描最近 3 分钟有真实用户流量的目标账号模型（gpt-6.3-astra、gpt-6.2-sol、gpt-6.2-astra、gpt-6.1-sol、gpt-5.6-sol）；
- 每 60 分钟对近 24 小时被请求过、当前可调度的 gpt-6.3-astra / gpt-6.2-sol 账号做一次定时抽检（本轮已被实时流量或复检覆盖的型号不重复检测）；
- 每 60 分钟由主脚本在**后台子进程**启动糖果题与鹈鹕图（SVG 动画），每个公开型号各抽 1 个近期活跃账号；糖果题答案必须为 21，鹈鹕图由用户自行判断；答案与绘图仅展示、不停调；请求 4xx/5xx 最多重试到 3 次，3 次都失败且短请求也无法响应时，上报 report_unreachable 暂停该账号所有受监测型号的调度（受最低可用账号保护）并每 10 分钟复检；扩展结果在 /opt/sub2api-degrade-check/reports/latest-extra.json（后台运行，不阻塞指纹检测）；
- 直连账号上游用 Dubias CLI 做指纹检测，并按结果上报 sub2api openai_degrade_guard（检测到降智会自动停调、恢复会解除、达到最低可用保护会跳过）；
- 有检测结果的轮次把脱敏公开快照上报到「模型指纹智商检测」公开页（/model-integrity）；
- 自动清理 12 小时以前的原始报告、摘要和公开历史数据。
报告在 /opt/sub2api-degrade-check/reports/latest.json。

读取脚本 stdout JSON，用中文简洁汇报：
1. 本轮 scan_performed、idle_scan_performed、extra_tests_performed（true 表示已启动后台扩展测试，结果见 reports/latest-extra.json）、active_pairs、idle_pairs、recheck_pairs、tested_pairs；
2. 每个指纹结果：账号 ID/名称、目标模型、candidate_origin（initial=实时流量、idle=定时抽检、recheck=复检）、判定（expected=同模型、known_degraded=疑似降智、other_model=其他模型、inconclusive=不确定）、top 候选及概率、有效样本数、guard action；
3. 若本轮 extra_tests_performed=true，可读取 /opt/sub2api-degrade-check/reports/latest-extra.json 简要汇报扩展结果（型号、candy/pelican、state、answer、attempts、held）；不要粘贴完整 SVG；
4. 若有 skipped 或 error，一并说明；若 stderr 出现 [model-integrity] 或 [extra-tests] 失败信息，也一并说明。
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
- 四台顺序更新（App-2 `20261220T065859Z`、App-11 `065919Z`、App-13 `070016Z`、App-14 `070037Z`）：running/healthy、restarts 0、页面 JS 语法 OK。

## 12. 页面与脚本调整（2026-12-20 下午）

> 本节描述当时版本；2026-12-20 晚间的 10 分钟调度、60 分钟空闲抽检、12 小时清理与扩展测试见 §15。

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


## 14. 与上游 main 合并的冲突处理指南

本功能是二开功能，改到了上游也会改的文件（wire、router、handler 注册、设置校验、前端 embedded-url 等）。**每次 `git merge origin/main` 后即使没有 Git 冲突，也必须按本节逐项检查**；有冲突时按“上游最新逻辑为基础 + 重新接入本功能”的原则处理，不要整段选任一方。

### 14.1 本功能涉及的提交（dev-main，均在 cbf6e002f 之后）

```text
074d48d09 feat(openai): add model integrity public page for fingerprint detection results
1009c2e72 docs: record model integrity page rollout
fac9d81f2 docs: add updated DSH task prompt for model integrity page
54e22531b docs: note custom menu cache behavior
cd6a3d9b3 fix(openai): fix duplicate top declaration in model integrity page script
c2be23ca3 docs: record model integrity page JS hotfix
e50a91991 feat(openai): refine model integrity page (public models only, real detections only)
c41aee05d feat(openai): show detection trigger (live traffic / scheduled / recheck) in timeline tooltip
fd51b14b2 feat(openai): show detection trigger on model card and neutral empty-state wording
8aced3215 docs: record model integrity page refinements and deployments
4d3175191 feat(openai): add hourly candy and pelican tests to public integrity page
f30887571 feat(openai): stop accounts that stay unreachable after repeated extra-test failures
```

### 14.2 新增文件（一般无冲突，冲突时保留本功能文件）

```text
backend/internal/service/model_integrity_service.go
backend/internal/service/model_integrity_service_test.go
backend/internal/service/model_integrity_svg.go
backend/internal/service/openai_degrade_guard_unreachable_test.go
backend/internal/repository/temp_unsched_cache_model_integrity.go
backend/internal/handler/model_integrity_handler.go
backend/internal/server/routes/model_integrity.go
backend/internal/server/embed_model_integrity.go
backend/internal/server/static/model-integrity.html
deploy/MODEL_INTEGRITY_PAGE_CHANGELOG_CN.md
```

### 14.3 修改过的上游文件（冲突重点）

| 文件 | 本功能改动（必须保留） | 冲突处理 |
|---|---|---|
| `backend/internal/service/wire.go` | 新增 `ProvideModelIntegrityService(tempUnschedCache TempUnschedCache) *ModelIntegrityService`（紧跟 `ProvideRateLimitService` 后）；`ProviderSet` 里加 `ProvideModelIntegrityService,`（紧跟 `ProvideRateLimitService,`） | 保留上游的 ProviderSet 条目，把这两个也加回去；确认 `tempUnschedCache.(modelIntegrityStore)` 类型断言仍是 `TempUnschedCache` 的可选扩展 |
| `backend/internal/handler/wire.go` | `ProvideHandlers` 参数在 `batchImageHandler` 后加 `modelIntegrityHandler *ModelIntegrityHandler`；返回值加 `ModelIntegrity: modelIntegrityHandler`；新增 `ProvideModelIntegrityHandler(svc *service.ModelIntegrityService) *ModelIntegrityHandler`；`ProviderSet` 加 `ProvideModelIntegrityHandler,` | 上游若改了 `ProvideHandlers` 参数列表/顺序：把参数插到原 `batchImageHandler` 后并同步改 `wire_gen.go` 的调用；`ProvideModelIntegrityHandler` 必须保留 |
| `backend/cmd/server/wire_gen.go` | ① `rateLimitService := ...` 后加 `modelIntegrityService := service.ProvideModelIntegrityService(tempUnschedCache)`；② `handlers := handler.ProvideHandlers(...)` 前加 `modelIntegrityHandler := handler.ProvideModelIntegrityHandler(modelIntegrityService)` 并把 `modelIntegrityHandler` 插到参数里 `batchImageHandler` 后 | 该文件是 Wire 生成文件。能从 `wire.go` 重新生成就重新生成；不能生成就按上面两处手工补齐（缺一行会编译失败）。不要留过期参数 |
| `backend/internal/handler/handler.go` | `Handlers` struct 的 `BatchImage *BatchImageHandler` 后加 `ModelIntegrity *ModelIntegrityHandler` | 保留上游新增字段，再加 `ModelIntegrity` |
| `backend/internal/server/router.go` | ① `routes.RegisterOpenAIDegradeGuardRoutes(v1, h)` 后加 `routes.RegisterModelIntegrityRoutes(r, v1, h)`；② `handler.RegisterPageRoutes(...)` 后加注入块：`if h.ModelIntegrity != nil && h.Admin != nil && h.Admin.Account != nil { h.ModelIntegrity.SetTokenGetter(func(c *gin.Context) string { return h.Admin.Account.OpenAIDegradeGuardAPIToken(c) }); h.ModelIntegrity.SetPageHTML(modelIntegrityPageHTML) }` | 保留上游全部路由；这两处任何一处丢了页面/接口就 404 或空页面；`modelIntegrityPageHTML` 在 `backend/internal/server/embed_model_integrity.go` |
| `backend/internal/service/openai_degrade_guard.go` | ① 文件末尾加导出方法 `func (s *RateLimitService) OpenAIDegradeGuardAPIToken(ctx context.Context) string { return s.openAIDegradeGuardSettings(ctx).APIToken }`；② 请求体加 `reason` / `attempts`；③ 新增 action `report_unreachable` → `handleOpenAIDegradeGuardUnreachable`（独立 scope 停调、最低可用保护、dry_run）与失败短码白名单 `sanitizeOpenAIDegradeGuardUnreachableCode` | 上游若重构 degrade guard 配置或 action 分支：保留 `report_unreachable` 分支与两个导出/白名单函数；不要把它改成写 `schedulable` |
| `backend/internal/handler/admin/account_handler.go` | `SetOpenCodeGoUsageService` 后加 `func (h *AccountHandler) OpenAIDegradeGuardAPIToken(c *gin.Context) string`（转调 `h.rateLimitService.OpenAIDegradeGuardAPIToken`） | 保留上下游 handler 方法；缺了 `router.go` 的 tokenGetter 会为空 → 内部上报 403 |
| `backend/internal/handler/admin/setting_handler_update.go` | 自定义菜单 URL 校验里 `md:` 分支后、原 `else` 前加 `else if strings.HasPrefix(urlTrimmed, "/")` 分支（只校验长度上限） | 保留上游新增校验，同时保留相对路径分支，否则 `/model-integrity` 菜单 URL 保存报 "must be an absolute http(s) URL" |
| `backend/internal/web/embed_on.go` | `shouldBypassEmbeddedFrontend(path)` 的 `strings.HasPrefix(trimmed, "/api/") \|\|` 后加 `trimmed == "/model-integrity" \|\|` | 上游改该函数时把这一项加回，否则 `/model-integrity` 被 SPA 前端接管返回 404 |
| `frontend/src/utils/embedded-url.ts` | `buildEmbeddedUrl` 在 `if (!baseUrl) return baseUrl` 后加 `if (baseUrl.startsWith('/')) { ... new URL(baseUrl, window.location.origin) ... theme/lang/ui_mode ... return url.toString() }` 分支（不拼 user_id/token） | 保留上游对绝对 URL 的参数拼接；相对路径分支必须在 `new URL(baseUrl)` 之前，且不能给相对路径拼 token |
| `frontend/src/views/user/CustomPageView.vue` | `isValidUrl` 返回值加 `\|\| url.startsWith('/')` | 保留上游判断，只加这一个条件 |

### 14.4 合并后必须存在的符号 / 行为

```text
ModelIntegrityService / NewModelIntegrityService
normalizeAndValidateSnapshot
ModelIntegrityHandler / NewModelIntegrityHandler / SetTokenGetter / SetPageHTML
modelIntegrityPageHTML
RegisterModelIntegrityRoutes
ProvideModelIntegrityService / ProvideModelIntegrityHandler
OpenAIDegradeGuardAPIToken
```

- 路由：`GET /model-integrity`（同源 HTML，200）、`GET /api/v1/public/model-integrity`、`POST /api/v1/internal/model-integrity`。
- Redis `model_integrity:snapshot` 的 schema：`model-integrity/v1`；快照字段 `idle_interval_min`、`window_hours`、`models[].origin`、`history[].origin/pool_fail/pool_error` 等。
- `backend/internal/server/static/model-integrity.html` 的脚本能被 `node --check` 解析（用 `<script>` 抽出来）。
- 无数据库表、无 migration；不要因合并改 schema 或 `schema_migrations`。
- 扩展测试的答案与绘图只展示，不调用 guard；仅当请求连续 3 次失败且短请求探测也失败时，才调用 guard `report_unreachable`。糖果题只接受 21，鹈鹕图由用户自行判断。
- `ModelIntegrityExtraTest` 的 `answer` / `expected_answer` / `output` / `svg` / `finished_at` / `duration_ms` / `output_tokens` / `attempts` / `held` 与 `validatePublicSVG` 必须保留；SVG 以 `<img>` 渲染，不得改成未净化 `v-html`。
- 当前频率：调度/复检/实时指纹 10 分钟，空闲指纹与糖果/鹈鹕 60 分钟，数据窗口与清理 12 小时。
- 公开页只展示 `gpt-6.3-astra` 和 `gpt-6.2-sol` 是 check.py 里的 `PUBLIC_MODELS` 过滤（服务端不做此过滤，不要把这两个名字硬编码进 Go 后端）。
- `check.py` 不在 Git 仓库：`/opt/sub2api-degrade-check/check.py`（本地）。上游合并不会碰它；若误被覆盖，从 `/tmp/check.py.bak-20261220` 或本文档描述重新对齐。它依赖 `/opt/sub2api-degrade-check/degrade_guard_client.json` 的 same token 与 `reports/public-history.json`。

### 14.5 合并后验证命令

```bash
cd backend
go build ./...
go test ./internal/service/ -run 'TestNormalize|TestReport|TestGetPublic|TestRedisStore|TestClamp|TestNormalizePublicState' -count=1
go vet ./internal/service/ ./internal/handler/ ./internal/server/...

cd ../frontend
npx vitest run src/views/user/__tests__/CustomPageView.spec.ts src/utils/__tests__/embedded-url.spec.ts

# 页面脚本语法检查
python3 - <<'EOF'
s=open('../backend/internal/server/static/model-integrity.html').read()
i=s.index('<script>')+len('<script>'); j=s.index('</script>')
open('/tmp/mi-check.js','w').write(s[i:j])
EOF
node --check /tmp/mi-check.js
```

部署验证：`curl -s -o /dev/null -w '%{http_code}' http://<server>:8080/model-integrity` 应为 200 且页面含「模型指纹智商检测」；`curl http://<server>:8080/api/v1/public/model-integrity` 返回 `models` 只有两个公开型号（有数据时）。


## 15. 频率、12 小时清理与扩展测试（2026-12-20 晚间）

### 15.1 当前频率

- DSH 调度、实时流量指纹检测、held 账号复检：每 **10 分钟**。
- 无实时流量时的公开型号定时抽检：每 **60 分钟**。
- 糖果题与鹈鹕图：每 **60 分钟**，每个公开型号各抽 1 个近 24 小时有真实请求且当前可调度的账号（按最近请求时间选择）。
- 公开时间线和报告窗口：**12 小时**。原始报告、摘要、公开历史和扩展结果自动清理 12 小时前数据。

### 15.2 糖果题

- 使用用户指定题目；解析显式「最终答案」、boxed 或末尾数字。
- 最终答案 **21** → `pass`；其他数字/无法识别 → `fail`；请求异常 → `error`。
- 页面显示识别答案、预期答案、回答末尾摘要、耗时和输出 token 数。
- 仅展示，不写入 guard、不暂停账号。

### 15.3 鹈鹕图

- 使用用户指定提示词，直连 Responses API 生成完整 SVG。
- 脚本端 ElementTree 白名单清洗；Go 服务端 `validatePublicSVG` 再做 XML token 白名单验证。
- 禁止脚本、事件属性、foreignObject、外部 URL 和非本地资源引用；最大 512 KiB。
- 页面通过 `<img src="data:image/svg+xml;base64,...">` 渲染，不使用未净化 HTML；支持缩略图、点击放大和下载。
- 不自动评分、不停调，由用户判断绘制质量。

### 15.4 三项测试的布局

每个公开型号一张卡片：上半部分是指纹判定、账号池、时间线与可展开鉴定报告；下方「扩展测试」双栏分别显示糖果题和鹈鹕图。窄屏自动改为单列。扩展测试保留各自最近一次结果，不会被后续指纹轮次覆盖。

### 15.5 验证

- Go 服务测试通过，含糖果字段保留、info 状态、SVG 安全/危险样本。
- 页面 `node --check` 与 jsdom 渲染通过：2 个型号、4 张扩展卡片、糖果答案 21、SVG 预览与放大弹窗。
- 真实上游（gpt-6.2-sol，2026-12-20）：糖果题 `answer=21` / `pass` / 282269ms / 593 output tokens；鹈鹕图 `info` / 336165ms / 3283 output tokens / 清洗后 SVG 7381 字节。
- 本地隔离验证：临时 PostgreSQL/Redis + 新镜像，内部上报和公开回读均保留 candy/pelican 字段与 SVG，敏感字段扫描通过；验证后清理。
- DSH 任务 `schedule-6c87285a-c200-4a8d-8080-50dbbb9ed031` 已改为每 10 分钟，提示词见 §9；本地 `/opt/sub2api-degrade-check/README.md` 已同步。

### 15.6 部署

- 功能提交：`4d31751915bcaf18b26bb0b6379c0c539b84c56d`。
- 镜像 Tag：`dev-main-4d31751915bc-20261220T110001Z`；Digest：`sha256:26a4e9373a7d38f2788c0ea545268d9607f40b40b7b6773c732a5ac9dd94f4ca`。
- 四台逐台更新成功：App-2 backup `20261220T111348Z`、App-11 `111403Z`、App-13 `111449Z`、App-14 `111517Z`；均 running/healthy、restarts 0。
- 首轮生产扩展测试（19:16–19:29）：两个公开型号糖果题均 `answer=21` / `pass`；gpt-6.2-sol 鹈鹕图成功，公开 SVG 11475 字节；gpt-6.3-astra 鹈鹕图上游 HTTP 524，页面如实显示检测失败，下一小时自动重试。本轮没有指纹结果、guard action 为空。
- 五台与两个域名公开快照一致（`generated_at=2026-12-20T19:29:05+08:00`），均包含 candy/pelican；真实生产快照 jsdom 渲染无错误，SVG 预览与放大正常，敏感字段扫描通过。


## 16. 请求失败重试与账号不可达停调（2026-12-20 晚间）

### 16.1 行为

- 糖果题、鹈鹕图请求遇到 4xx/5xx 或网络错误时最多请求 **3 次**（1 次 + 2 次重试，间隔 2 秒）；缺少密钥、地址无效等不可重试错误只请求 1 次。
- 3 次都失败后，先向同一账号发一个短请求（`Reply with the single word: ok`，最多 64 输出 token，同样最多 3 次）确认账号是否真的不可达：
  - **短请求正常**：判定为长生成失败（常见于上游网关 524 超时），不暂停账号，页面显示检测失败并注明「短请求正常，仅长生成失败，未暂停账号」。
  - **短请求也连续 3 次失败**：判定账号不可达，向 guard 上报 `report_unreachable`，暂停该账号**所有受监测型号**的调度。
- 开关 `UNREACHABLE_REQUIRE_PROBE = True`（`check.py`）；改为 `False` 即字面规则「3 次失败即停调」。
- 答案错误（糖果题非 21）或绘图质量差不暂停账号；已在 guard 暂停中的账号不会被选作扩展测试对象。

### 16.2 后端

- `OpenAIDegradeGuardRequest` 新增 `reason` / `attempts`；新 action `report_unreachable`。
- 停调写入既有独立 scope `accounts.extra.model_rate_limits["openai_degrade_guard:<model>"]`，reason 形如 `openai_degrade_guard:unreachable;attempts=3;last=HTTP 524`。
- 沿用指纹守卫的最低可用账号保护（`count - 1 < min_available` → `skipped_min_available`，不写状态）、dry_run 和已暂停刷新逻辑。
- 失败短码白名单：`HTTP <3 位数字>`、`timeout`、`connection`、`non_json`、`too_large`、`bad_response`、`error`；其他一律收敛为 `error`，不把上游文案或密钥写进账号状态。
- 恢复路径：已暂停账号每 10 分钟由指纹复检；`expected` 即释放；复检仍 `error` 时脚本刷新不可达停调，避免 24h TTL 到期后把不可用账号放回号池。

### 16.3 页面与脚本

- 公开扩展结果新增 `attempts` / `held`；页面显示「请求 N 次」和「⏸ 已暂停该账号调度」，并更新顶部说明与副标题。
- 脚本新增 `ExtraRequestError`、`_request_extra_once`、`request_extra_test(..., max_attempts)`、`run_reachability_probe`、`report_account_unreachable`；`run_scheduled_extra_tests` 跳过已暂停账号、并发上限 4。
- 失败信息全部脱敏（不含账号 ID、上游地址、密钥）。

### 16.4 验证

- Go：新增 `openai_degrade_guard_unreachable_test.go`（停调、最低可用跳过、刷新、dry_run、鉴权、参数校验、原因白名单）全部通过。
- Python：重试成功/耗尽、不可重试、探测成功不暂停、探测失败上报全部受监测型号、最低可用跳过、`--no-guard` 均通过；结果无敏感字段。
- 页面 jsdom：失败卡片显示请求次数与「已暂停该账号调度」。
- 本地隔离：新镜像上报含 `attempts=3, held=true` 的快照，公开回读保留；guard 路由鉴权与参数校验正常；验证后清理。
- 生产路由只读验证：用不存在的账号调用 `report_unreachable` 返回 `ACCOUNT_NOT_FOUND`，无副作用；未对真实账号触发停调。

### 16.5 部署

- 功能提交：`f308875717d82d1fa6bf8f1b88b13b2a5d832da5`。
- 镜像 Tag：`dev-main-f308875717d8-20261220T120856Z`；Digest：`sha256:228f03c141f7159b291c0841269091203a8b599a2305145242568a2ac1903189`。
- 四台逐台更新成功：App-2 backup `20261220T122127Z`、App-11 `122143Z`、App-13 `122225Z`、App-14 `122244Z`；均 running/healthy、restarts 0。
- DSH 任务提示词与本地 `/opt/sub2api-degrade-check/README.md` 已同步。


## 17. 扩展测试后台化与首轮真实失败路径（2026-12-20 20:5x）

### 17.1 为什么改成后台子进程

重试 3 次 + 短请求探测在单个上游挂起时最长约 20–25 分钟。首轮真实执行（20:25）耗时 1533 秒，阻塞了 10 分钟一次的指纹检测与 held 复检。改为：

- 主脚本到点只负责 `spawn_extra_tests_child()`（`start_new_session=True`，日志 `reports/extra-tests.log`）并立即返回；`scan_state.json.last_extra_tests_at` 记录启动时间。
- 子进程入口 `--only-extra-tests`：只跑糖果题/鹈鹕图，写 `reports/summary-extra-<run>.json` 与 `reports/latest-extra.json`，然后上报公开快照；不写 `latest.json`、不动 `scan_state.json`。
- `reports/extra-tests.lock`：子进程运行期间持有；主脚本发现仍在运行则本次不再启动。
- `reports/public-state.lock`：`build_public_snapshot` + 上报在同一把 `flock` 下执行，主进程与子进程不会互相覆盖历史点或扩展结果。
- 主脚本 stdout：`extra_tests_performed` 表示是否已启动后台任务，`extra_tests_mode=background`，`extra_test_results` 为空。

### 17.2 首轮真实失败路径（20:25 轮）

- gpt-6.3-astra 鹈鹕图：`HTTP 524` × 3 次 → 短请求探测正常 → **未暂停账号**，页面显示「短请求正常，仅长生成失败，未暂停账号」。
- gpt-6.3-astra / gpt-6.2-sol 糖果题：均 `answer=21`（1 次成功）；gpt-6.2-sol 鹈鹕图成功。
- 数据库无 `openai_degrade_guard:*` 停调记录；未对真实账号触发停调。

### 17.3 后台模式生产验证（20:53）

- 主脚本 `--force-extra-tests --extra-test-type candy --models gpt-6.2-sol --no-guard` 5 秒返回并启动子进程；子进程约 5 分钟完成糖果题（`answer=21`），写 `latest-extra.json` 并上报快照（`generated_at=2026-12-20T20:58:22+08:00`）。
- 公开快照：gpt-6.3-astra 糖果题 pass/1 次、鹈鹕图 error/3 次；gpt-6.2-sol 糖果题 pass/1 次、鹈鹕图 info/1 次。


## 18. 524 根因定位与流式改造（2026-12-20 21:1x）

### 18.1 账号确认

两轮扩展测试中 `gpt-6.3-astra` 与 `gpt-6.2-sol` 选中的都是**同一账号 1123 `1-tcboys-0.08-sos`**（上游 `tcboys.de`）：选择规则是每个公开型号取近 24 小时最后请求时间最晚、当前可调度的 apikey 账号；按 `usage_logs` 回放，19:16 与 20:25 两个时刻两个型号的最后请求都落在 1123。

### 18.2 根因

- 21:0x 单独复现 `gpt-6.3-astra` 鹈鹕图（非流式）：394 秒后 `HTTP 524`，响应头 `Server: cloudflare`，正文「源站在 120 秒 Proxy Read Timeout 窗口内没有返回完整响应」。
- 同一账号上 `gpt-6.2-sol` 鹈鹕图 348 秒正常返回；两型号糖果题均约 290 秒正常。
- 结论：账号可用，524 是 tcboys 前置 Cloudflare 对**长时间非流式生成**的读超时；`gpt-6.3-astra` 推理更重，生成更慢。短请求探测正常也印证了这一点。

### 18.3 改造

- 扩展测试改为 **流式 Responses 请求**（`stream: true`，`Accept: text/event-stream`），解析 SSE：`response.output_text.delta` 累积文本，`response.completed` / `response.incomplete` 取最终响应，`response.failed` / `error` 视为失败。
- 单次总时限：糖果题 420 秒、鹈鹕图 600 秒；流式空闲超时 240 秒；鹈鹕图 `max_output_tokens` 12000 → 16000。
- 验证：1123 / `gpt-6.3-astra` 流式鹈鹕图 466.6 秒完成，输出 10939 tokens，清洗后 SVG 27382 字节。
- 本地 `reports/raw/<run>/extra-*.json` 新增 `_local.account_id / account_name / upstream_host / request_model`，仅用于排查，不进入 stdout、`latest-extra.json` 或公开快照。
- 重试（3 次）+ 短请求探测 + `report_unreachable` 停调逻辑保持不变，作为真正不可达时的兜底。


## 19. 其他分组按请求检测（2026-12-20 晚间）

### 19.1 用户选择

- 频率与显示：每个「分组 × 型号」有人请求时最多每 **60 分钟**测一次；分组最近 **30 分钟**内有人请求才显示，否则隐藏。
- OpenAI 固定板块：保持现状（检测全部 OpenAI 流量），标题显示组 5 的名称 `Codex(95%以上缓存)`（每次从数据库读取，改名自动跟随）。
- 可见范围：所有有人请求的分组都显示（不需要登录态）。
- 非 OpenAI 的糖果题/鹈鹕图 token 上限放大（糖果 8000 / 鹈鹕 16000）。
- **其他分组不停调**：不调用 guard，指纹不符、答案错、请求失败都只展示。

### 19.2 实现

- 脚本：新增 `query_group_activity`、`safe_group_activity`、`select_group_pairs`、`run_group_fingerprint`（Dubias CLI `-a cc`）、`_chat_endpoint` / `_read_chat_stream` / `_request_chat_once` / `request_chat_test`（chat completions 流式）；公开状态改为按分组 `{"groups": {gid: {name, platform, fixed, history, latest, extras, last_run, last_request_at}}}`，旧格式自动迁移到组 5。
- 后台子进程 `--only-group-tests`（`reports/group-tests.lock` 防重叠、`reports/public-state.lock` 串行状态更新），不阻塞 10 分钟指纹任务。
- 快照：`groups[]`（`id` / `name` / `platform` / `fixed` / `last_request_at` / `models` / `history`），`group_visible_minutes`；顶层 `models` / `history` 保留为固定分组，兼容旧页面。
- 后端：`ModelIntegrityGroup` 白名单（分组 ≤ 20、每组型号 ≤ 32、每型号历史 ≤ 200），总数只统计固定分组；型号未带平台时继承分组平台。
- 页面：按分组分区渲染（固定板块带汇总栏，其他板块标注「有人请求时才检测 · 仅展示 · 不停调」和最近请求时间），旧快照回退为单个 OpenAI 板块；扩展卡片状态「未完成」。
- 指纹申报型号对应（实测）：`deepseek-flash`→`deepseek-v4.1-flash-1214`（中转 99.9% / 官方 96.4%）、`kimi-k3.1-pro`→`kimi-k3.1-pro`（约 50%）、`minimax-m4`→`minimax-m4`（99.99%）；不在指纹库的型号显示「不在指纹库」。
- 当前只探测 `api_protocol=chat_completions`（或空）的账号；Anthropic/Gemini 原生协议分组暂不支持。

### 19.3 实测与已知限制

- 首轮（22:46）：分组 21/26/28 指纹全部一致；糖果题 21、26、28 分别 pass(21) / fail(8000 token 用尽) / pass(21)；鹈鹕图均未得到完整 SVG。
- 根因：默认推理强度下，推理模型把 token 额度全部用在思考上（官方 DeepSeek 16000 token 全部是 `reasoning_content`，无正文）。
- 调整：分组测试使用 `reasoning_effort=low`（上游 400 时自动去掉）；流式字节上限 4 MiB → 32 MiB；输出被截断时显示「未在上限内给出答案 / 未生成完整 SVG」（unknown），不判不通过。
- 低强度实测：中转 DeepSeek 糖果题 21（35.6s）/ 鹈鹕图成功（39.1s）；官方 DeepSeek 糖果题 21（286.8s）/ 鹈鹕图仍超 16000；MiniMax 中转糖果题与鹈鹕图均超上限（约 250s 被上游截断）。
- 已知限制：官方 DeepSeek 鹈鹕图、MiniMax 鹈鹕图在 16000 token 内通常拿不到完整 SVG，页面会如实显示「未在上限内生成完整 SVG」；如需提高成功率需再放大上限（成本随之增加）。

### 19.4 部署

- 提交：`4a0c6d7807c0a0cb7d15b1ec466c11cb6cc08bce`（分组板块）、`656c42384dc2`（未完成状态文案）。
- 镜像 Tag：`dev-main-656c42384dc2-20261220T154704Z`；Digest `sha256:066579feb490031c0a5c858661c119820b84d77e549507000bc179e5fb3d91ef`；五台 backup `20261221T000211Z / 000227Z / 000305Z / 000323Z / 000348Z`（前一版 `4a0c6d7807c0` Digest `sha256:b3eb2ce9…`，backup `20261220T151030Z / 151046Z / 151122Z / 151138Z / 151203Z`）。
- 第二轮分组实测（23:57–00:03，`reasoning_effort=low`）：分组 21/26/28 指纹全部一致（0.9935 / 0.956 / 0.99995）；糖果题 21 通过、26 未在 8000 token 内给出答案、28 未在上限内给出答案；鹈鹕图三组均未在 16000 token 内得到完整 SVG，页面显示「未完成」。
- 公开快照 `groups[]` 含固定板块 + 21/26/28 三个分组；生产页面 jsdom 渲染 4 个分区、无错误。
- DSH 任务提示词已增加 `group_tests_performed` 与 `reports/latest-group.json`。


## 20. 放大分组测试上限、SSH 重试与一次脚本事故（2026-12-21 00:2x–00:4x）

### 20.1 用户决定

- 分组测试上限放大，目标是“只要能生成图”：糖果题 `GROUP_CANDY_MAX_TOKENS=32000`、鹈鹕图 `GROUP_PELICAN_MAX_TOKENS=64000`；单次总时限 1200s / 2400s；流式字节上限 64 MiB。OpenAI 固定板块上限不变（2400 / 16000）。
- 停调逻辑不改：1122 的停调是用户手动清理，逻辑正确。
- SSH 偶发不可达只能靠重试。

### 20.2 SSH 通道修正与重试

- `degrade_guard_client.json` 之前把 App-13 写成端口 22（实际为 61093），该机从未成为 guard 通道；已改为正确端口，并新增 App-11（10265，密码文件 `db-ssh-app11.pass`，600）。当前 5 台业务服务器都是通道。
- `guard_api_call` 与公开快照上报：整轮重试 `SSH_MAX_ROUNDS=3`（间隔 2s），并加 SSH ControlMaster 复用连接（`/tmp/sub2api-degrade-check-ssh-mux`，ControlPersist 120s），减少新建连接数。

### 20.3 脚本事故与恢复（如实记录）

- 00:23 左右我在给 `check.py` 打“SSH 重试”补丁时，替换模式误命中 `guard_api_call` 内的循环，删掉了脚本中段（`main`、`classify`、`run_detection`、`guard_report_for_result`、快照构建等）。00:25 的 DSH 定时任务因此失败（`NameError: name 'main' is not defined`）。
- 00:31 从 `/tmp/check.py.bak-20261220-groups` 恢复，并逐段重放分组改动（常量/查询、chat 传输与分组指纹、扩展测试通用化、报告构建、按分组状态与快照、分组后台子进程、SSH 重试），每段校验函数完整性与编译；全部假数据单测通过后，00:31 真实运行验证（指纹 + 含分组的快照上报成功）。
- 经验：对该脚本做大段替换前先备份；替换循环时用唯一锚点并校验 `s.count(old) == 1`，替换后检查函数清单。

### 20.4 放大上限后的实测（00:33–00:40）

| 分组 / 账号 | 指纹 | 糖果题 | 鹈鹕图 |
|---|---|---|---|
| 21 DeepSeek官转1折 / 1067 opencode-go | 特征一致 0.9998 | 通过 21（8864 token，137s） | 已生成（17499 token，172s，SVG 8512 字节） |
| 28 MiniMax官转 / 1116 小浣熊 | 特征一致 1.0 | 通过 21（9908 token，153s） | 已生成（40051 token，442s，SVG 24353 字节） |
| 26 DeepSeek官Key7折 / 1013 官方（单独验证） | — | — | 已生成（22067 token，397s，SVG 8301 字节） |

- 公开快照（00:40:41）：固定板块 + 21 + 28，各分组糖果题通过、鹈鹕图均有 SVG。
- 成本提示：MiniMax 鹈鹕图单次约 4 万 token；分组测试每「分组 × 型号」每小时最多一次。


## 21. 分组并排布局 + 糖果题/鹈鹕图 12 小时历史（2026-12-21 09:3x–11:2x）

### 21.1 用户需求

1. 页面按分组并排显示，不用往下滚才能看到其他分组。
2. 糖果题与鹈鹕图的答案保留 12 小时，用户可以回看这 12 小时的结果；内容多时异步渲染，鹈鹕图做分页或类似处理（先分析最优方式）。
3. 用户确认的三项选择：横向单行 + 左右滚动；鹈鹕图用缩略图胶片条 + 大图切换；糖果题保留答案 + 结果 + 输出末尾 400 字。

### 21.2 分析结论（实测数据）

- 最近 12 小时：糖果题 42 次、鹈鹕图 42 次（36 张成功）；SVG 单张 7–32 KB，中位约 10 KB，合计 561 KB；当时公开快照 172 KB（5 张内联 SVG 约 75 KB）。
- 12 小时全部内联会让单次页面加载涨到 0.7 MB+、脚本每 10 分钟经 SSH 推 0.7 MB，分组多时（上限 20 组 × 8 型号）会到几十 MB。
- 结论：快照只放元数据，鹈鹕图 SVG 单独存 Redis，页面按需加载；每个「分组 × 型号」每小时最多 1 张，12 小时最多 12 张，不需要服务端分页。

### 21.3 后端（`model-integrity/v1` 扩展）

- `ModelIntegrityExtraRound` + 型号报告的 `extra_history`（窗口内全部轮次，最新在前，最多 48 条/型号）；字段与 `extra_tests` 相同，另加 `svg_bytes`、`svg_url`；`svg_url` 必须是站内固定前缀 `/api/v1/public/model-integrity/pelican/<id>.svg`，否则丢弃；糖果题输出按 1200 字节（约 400 汉字）截断；历史里不存 SVG 正文。
- 新增公开接口 `GET /api/v1/public/model-integrity/pelican/:id`（id 为 16–64 位小写十六进制，查询时统一转小写）：返回 `image/svg+xml`，响应头 `Cache-Control: public, max-age=3600`、`Content-Security-Policy: default-src 'none'; style-src 'unsafe-inline'; img-src data:; font-src data:; sandbox`、`Content-Disposition: inline`。写入与读取都再跑一次 `validatePublicSVG`；不存在、已过期、内容被篡改统一 404。
- Redis：`model_integrity:artifact:<id>`，TTL 13 小时；上报请求体新增 `artifacts[]`（`id` / `kind=pelican_svg` / `content`），单次最多 64 张，先写图片再写快照；单张写失败只记日志。内部上报请求体上限 16 MB。
- 兼容：旧页面继续用 `extra_tests`（最近一次，可带内联 SVG）；旧后端会忽略 `extra_history` 与 `artifacts`。
- 测试：`TestNormalizeExtraHistoryKeepsMetadataAndSafeURL`、`TestNormalizeExtraHistoryCapsRounds`、`TestReportSnapshotStoresArtifacts`、`TestGetPublicArtifactRejectsUnsafeOrMissing`（miniredis 验证 TTL 13 小时）。

### 21.4 页面

- 分组改为横向列（flex）：每列一个分组、列内独立纵向滚动、列头吸顶；固定 OpenAI 分组列更宽（basis 460px，其他 340px）；列数超出时左右滚动，顶部出现「共 N 个分组 · 可左右滚动」与左右箭头按钮；图例只在固定分组显示。
- 扩展测试区：糖果题每行一次记录（时间 / 答案 / 结果 / tokens / 耗时，点开看输出摘要），默认最近 6 条；鹈鹕图缩略图胶片条（`loading="lazy"`，默认最近 4 张，未生成的轮次显示占位），「查看全部 N 次」按需展开；点缩略图进大图查看器，一次只渲染 1 张，←/→ 或按钮切换，可下载；图片 404 时显示「已过期」。
- 数据没变时不重渲染（60 秒自动刷新不会打断正在看的列表，也不会重新加载图片）；重渲染时保留每列滚动位置与展开状态。
- 修掉一个原有小问题：顶部「立即刷新」按钮的内联 `onclick` 之前找不到 `loadData`（函数在 IIFE 里），已挂到 `window`。

### 21.5 检测脚本（`/opt/sub2api-degrade-check/check.py`）

- 公开状态 `extras[型号][candy|pelican]` 由「最近一次」改为轮次列表（最新在前，最多 24 轮），不保存 SVG 正文；旧的单 dict 状态自动迁移（内联 SVG 落盘成 artifact）。
- 鹈鹕图 id = `sha1(分组|型号|题目|完成时间)` 前 32 位；SVG 存 `reports/artifacts/<id>.svg`（12 小时清理）；`reports/pushed-artifacts.json` 记录已成功推送的 id，每次上报只带未推送的图片。
- 糖果题公开输出由末尾 800 字改为末尾 400 字（`PUBLIC_CANDY_OUTPUT_CHARS`）。
- 备份：`/tmp/check.py.bak-20261221-12h`（改动前）。

### 21.6 实测与验证

- 本地端到端（临时 PG 18 + Redis 8）：上报含 2 张合法图 + 1 张含 `<script>` + 1 个非法 id + 1 个错误 kind → 只有 2 张入库；公开快照历史无 `svg`、外链 `svg_url` 被丢弃、糖果题输出 600 字截到 400；图片接口 200 且响应头正确；大写 id 归一化；不存在/被篡改 404；TTL 46800 秒；错误 token 403。
- 页面：jsdom 回归（新快照 / 旧快照回退 / 无数据、展开、大图切换、过期占位、数据不变不重渲染）+ 无头 Chromium 截图（4–5 个分组并排、懒加载）。
- 生产（11:16 快照，297 KB）：5 个分组（固定 + 21 / 23 / 26 / 28），固定型号各 24 轮（12 糖果 + 12 鹈鹕，12 张都有图）；抽查 6 个图片地址全部 200；快照内除 SVG 命名空间外没有任何 http(s) 地址，无账号/密钥字段。

### 21.7 部署

- 镜像：`xj4007/sub2api:dev-main-0ccc61b72-12h-20261221T021806Z`，Digest `sha256:18b16311cfddee462b829beacc335e322187caa7cde0e085afaa8cea4a3923d8`（从 HEAD `0ccc61b72` 的干净 worktree + 本次 6 个文件构建，不含工作区里其他未提交的改动）。
- 五台逐台备份 → 拉取 → 写新 Digest override → 只重建 `sub2api` → 核对：全部 `running/healthy`、重启 0、`/health` 200。backup：`20261221T030108Z / 030119Z / 030151Z / 030208Z / 030227Z`。
- 前一版（回滚用）：`xj4007/sub2api@sha256:066579feb490031c0a5c858661c119820b84d77e549507000bc179e5fb3d91ef`。

### 21.8 过程中的两次失误（如实记录）

1. 部署脚本把完整镜像引用又拼了一次仓库名（`xj4007/sub2api:xj4007/sub2api:...`），前两轮五台都 `PULL_FAILED`。因为脚本设计成「拉取成功后才写 override」，五台没有被改动、仍在跑旧镜像；修正后第三轮全部成功。
2. 一次性回填脚本在持有 `public_state_lock` 的 `with` 块里又调用了会自己取同一把锁的 `report_public_snapshot`，自己等自己，把 11:05 的定时主任务也堵在锁上约 11 分钟（11:03–11:16）。发现后终止回填进程，主任务随即继续并于 11:16 推送成功（41 张图片），没有丢检测数据；回填脚本已改为锁外上报。
3. 10:56 那轮上报发生在后端更新前，旧后端忽略了 `artifacts`，但脚本已把 10 个 id 记为「已推送」；已清空 `pushed-artifacts.json` 让它们重新推送。


## 22. 采样明细泄露上游名称的修复 + 采样区改版（2026-12-21 22:3x–23:1x）

### 22.1 用户反馈

- 「采样明细」里的「回显」把上游回显的型号名公开了（例如 `workbuddy/deepseek-v4.1-flash`），要求所有分组都不能显示上游真实名字。
- 用户看不懂「采样明细」是什么，希望换一种更好理解的方式体现（实在不行可以屏蔽）。

### 22.2 排查（扫描线上快照的全部字符串值）

- 泄露点 2 处：`samples[].response_model`（采样明细的「回显」）与 `evidence[].detail`（「回显型号: xxx」，不一致时带原始名称）。
- 涉及分组与前缀：21 `opencode-go/`、23 `codebuddy/` 与 `group/`、28 `raccoon/`（此前还有 `workbuddy/`）。
- 账号名、上游主机名、网址、邮箱均未出现在快照里；带 `/` 的其余字符串只有 schema、指纹库显示名 `gpt-6-astra/6.1-sol` 和 `svg_url`。

### 22.3 三层修复

- 脚本（`check.py`）：
  - `_build_public_samples` 不再输出 `response_model`；
  - `_build_public_evidence` 的「回显型号」只比较回显名的最后一段，文案固定为三句安全句式之一；判断规则：完全一致 / 去掉分隔符后与申报或上游型号互相包含（上游自定义前缀、版本后缀）→ 一致；确实是别的型号 → 不一致（名称不公开）；
  - 新增 `_redact_public_text`：扩展测试的 `summary` / `detail` 抹掉网址、域名、邮箱；
  - 新增 `_scrub_public_report`：型号卡片出口处再清洗一次（状态文件里的旧报告也走这里）。
- 后端（白名单，脚本被篡改也挡得住）：`ModelIntegritySample` 去掉 `ResponseModel` 字段；「回显型号」证据文案只接受固定安全句式，其余按状态改写；`sanitizePublicText` 增加网址 / 域名 / 邮箱抹除。
- 页面：采样区改为「一句人话摘要 + 默认折叠的每题明细 + 原理说明」，不再渲染回显字段；`TTFT` 改为「首字」。

### 22.4 验证

- 脚本自测：回显 `workbuddy/deepseek-v4.1-flash`、`raccoon/sn-minimax-m4`、`group/auto-glm-5-3-flash` → 一致（带前缀/后缀）；`gpt-6-luna`（申报 astra）→ 不一致且不含名称；旧报告清洗后不含 `response_model` 与旧文案；域名 / 邮箱被抹除。
- Go 单测：`TestNormalizeSnapshotDropsUpstreamEchoNames`、`TestSanitizePublicTextRedactsHostsKeepsModelNames`（含指纹库显示名 `gpt-6-astra/6.1-sol` 必须保留）。
- 本地端到端（新镜像 + 临时 PG/Redis）：故意上报带 `response_model`、旧式回显文案、域名、邮箱的快照 → 公开输出全部不含。
- 生产：快照重扫无上游前缀 / 域名 / 账号名；无头浏览器确认采样区显示「本次检测给模型出了 3 道随机指纹题，3 道答完；首字响应平均 7.1s（最慢 9.0s）」，页面 DOM 不含 `response_model`、`TTFT` 与任何上游前缀，控制台无报错。

### 22.5 部署

- 镜像：`xj4007/sub2api:dev-main-f3c70348a-echo-20261221T145401Z`，Digest `sha256:f33c11667c2961cc4fef4079dc733aafe609f0a9352b91fe64ed03e168b9771c`；基于 HEAD `f3c70348a`（含缓存守卫 v2）的干净 worktree + 本次 3 个文件构建。
- 五台逐台备份 → 拉取 → 写新 Digest override → 只重建 `sub2api` → 核对：全部 `running/healthy`、重启 0、`/health` 200。backup：`20261221T150818Z / 150837Z / 150901Z / 150922Z / 150947Z`。
- 回滚用前一版（含 v2）：`xj4007/sub2api@sha256:d9dfbd086a8ae50dfa3f85270c763326e0f7cdbfdc40240f210b975767be60a5`。
- 脚本备份：`/tmp/check.py.bak-20261221-echo`；页面备份：`/tmp/model-integrity.html.bak-20261221-samples`。


## 23. 其他分组并入 10 分钟主巡检 + #26 糖果题停调（2026-12-23 21:4x–22:3x）

### 23.1 用户确认的规则

1. 其他非 OpenAI 分组与 #5 同频：每 10 分钟主任务用相同的「最近 3 分钟有真实成功请求」窗口，窗口内被请求到的**所有账号**都测，三项全做（指纹 + 糖果题 + 鹈鹕图）。
2. 取消其他分组的 60 分钟冷却与独立小时触发。
3. 仅 `DeepSeek官Key7折` #26：糖果题**明确答错**（有答案且 ≠21）→ 暂停该账号 × `deepseek-flash` 的调度；之后每 10 分钟只复检糖果题，答 21 即恢复（unknown/error 不算停调）；不设最低可用账号保护。
4. 除 #26 外其他分组仍仅展示、不停调；页面「30 分钟内有请求才显示该分组」的显示规则不变。

### 23.2 代码

- `check.py`：删掉 `GROUP_TEST_COOLDOWN_SECONDS` 与 `select_group_pairs`；新增 `group_tests_due(window_minutes)`、`build_group_test_jobs(window_minutes)`——按 `query_group_activity(--window-minutes)`（默认 3 分钟，和 #5 同窗）的每个 (group, account, model) 生成 fingerprint/candy/pelican 三个 job（不再只挑 1 个账号、不再冷却）；主任务 `do_scan` 轮调用 `group_tests_due(args.window_minutes)` 后 spawn，并把 `--window-minutes` 传给子进程。
- #26 糖果题守卫（脚本侧）：`query_candy_guard_held()` 读 `accounts.extra.model_rate_limits` 的 `model_integrity_candy_guard:<model>`；`apply_candy_guard_result()` 正常轮 state==fail 且有 answer → `report_candy` verdict=fail；state==pass → verdict=pass/释放；复检轮非 pass 也发 fail 刷新；unknown/error 正常轮不调用。已 held 的 #26 账号从三项里排除，只生成 candy recheck job（`_candy_recheck=True`）。
- #26 糖果题守卫（后端）：新文件 `backend/internal/service/model_integrity_candy_guard.go`，scope `model_integrity_candy_guard:<model>`；`modelRateLimitKeysForRequest` 对所有平台 append 该 scope（deepseek 账号的 `IsSchedulableForModelWithContext` 也命中）；`HandleOpenAIDegradeGuardRequest` 新 case `report_candy` → `handleModelIntegrityCandyGuardReport`：verdict fail → SetModelRateLimit TTL=cfg.HoldTTLSeconds、reason `model_integrity_candy_guard:answer!=21`（已 held 刷新）；pass → ClearModelRateLimit（released）。不设最低可用账号保护；dry_run / 开关 / token 复用 openai_degrade_guard 配置。
- 新 Go 测试 `model_integrity_candy_guard_test.go`（scope 只挡 deepseek-flash、hold/refresh/release、dry-run、无最低可用保护）；脚本离线测试 `/tmp/test_check_group10.py`。

### 23.3 验证

- `go test ./internal/service -count=1` 全量通过（171.7s）；`go build ./...`、`go vet ./internal/service/` 通过。
- 本地镜像端到端（临时 PG/Redis + 新镜像）：`report_candy` fail → account extra `model_rate_limits["model_integrity_candy_guard:deepseek-flash"]`，reset 24 小时后；pass → 清空；错 token 403。
- 22:16 轮（新脚本已生效、后端未部署）：分组 21 同一轮跑完整三项（fingerprint + candy + pelican），确认新 10 分钟窗口选择生效。
- 22:35 轮（新镜像部署后）：同一轮出现 3 个账号的三项任务——分组 21 的 1006 / 1115 两个账号（旧逻辑只会挑 1 个）与分组 26 的 1132（三项全跑）；分组 26 糖果题 pass 21，`candy_guard` 返回 noop。
- 生产 `report_candy` 现场：account 1132 fail → `hold_applied`，`query_candy_guard_held()` 出现 `(1132, deepseek-flash, model_integrity_candy_guard:answer!=21)`；pass → `released`，held 清空。
- 22:45 轮（线上真触发）：分组 26 的 1067/1132/1136 三个请求账号三项全跑（全账号）；1132 糖果题答 29 → `candy_guard.action=hold_applied`，`query_candy_guard_held()` = `(1132, deepseek-flash, model_integrity_candy_guard:answer!=21)`。23:02 轮：1132 只出现 candy recheck（未再跑指纹/鹈鹕图），答 21 → `released`，held 清空 → 恢复调度。

### 23.4 部署

- 镜像：`xj4007/sub2api:dev-main-2e26af600-group10-20261223T140224Z`，Digest `sha256:880867894bfcd9d2e2e01505c66e0e6caf0914cb18d665fd7094a5a4ab3e98ee`；从 HEAD `2e26af600` 的干净 worktree + 本次 4 个文件构建。
- 前一版（回滚）：`xj4007/sub2api@sha256:3d36976a8bb51bc5e93d043a94db6e8cd9a45017e11de44ce163c3366ba8af9f`（text guard v4）。
- 逐台：App-2 backup `20261223T142133Z`、App-11 `142200Z`、App-13 `142252Z`、App-14 `142330Z` 成功，均 running/healthy、restarts 0、`/health` 200。其余节点当时不可达，未纳入本轮。
- 脚本备份：`/tmp/check.py.bak-20261223-group10`；README 备份 `/tmp/README.md.bak-20261223-group10`。


## 24. #26 卡片暂停调度提示（2026-12-24 10:2x–10:5x）

### 24.1 需求

用户看到 #26 有多轮糖果题答案 29，但检测页没有像 #5 那样的「暂停调度」提示，要求在卡片上补上。

### 24.2 改动

- 脚本 `check.py`：`build_public_snapshot` 在构建出 out_groups 后、保存状态前，若可见分组含 #26，就调用 `query_candy_guard_held()`，把当前仍被停调的型号在对应型号报告上置 `held = true`（只给 boolean，不暴露账号）；已恢复的置 `false`；查询失败只记 stderr 并沿用上一轮值。
- 页面：原来只对固定分组显示的 `m.held` 标记改为对所有分组生效；#26 卡片显示「⏸ 已有账号暂停调度（糖果题复测答 21 后恢复）」，分组顶部在有任何型号 held 时显示红色提示条「⏸ 当前有账号因糖果题未答 21 被暂停调度；每 10 分钟复测糖果题，答对 21 后自动恢复。」
- 文案修正：#26 分组 meta 改为「有人请求时才检测 · 糖果题答错暂停该型号调度 · 复测答 21 后恢复」；#26 扩展测试标题/底部说明改为糖果题停调口径；顶部说明补上 #26 例外。其它分组仍显示「仅展示 · 不停调」。
- 后端白名单未改（沿用已有 `held` 字段，不需要新字段）。

### 24.3 验证

- 脚本单测 `/tmp/test_candy_heldflag.py`：mock `query_candy_guard_held()` 有 hold → #26 型号 `held=true`；无 hold → `held=false`；公开输出不含 `account_id`；查询失败沿用上一轮。
- 页面单测 `/tmp/test_page_held.js` + 无头 Chromium 截图：held 时组级红色提示条、卡片红字、分组 meta 与扩展测试说明均出现；非 #26 组不显示停调提示；无 hold 时不显示。
- 既有 `/tmp/test_check_group10.py`、`/tmp/test_check_12h.py`、`/tmp/test_page_12h.js` 均通过。

### 24.4 部署

- 页面在 Go embed 内，已重建镜像：`xj4007/sub2api:dev-main-0839643e7-held-20261224T023540Z`，Digest `sha256:f13f14ca7c8399b58f4ad7bc6059c9fc2e181cca4bb60f0c4fc880274ea1ec9f`；提交 `0839643e7`。前版 `sha256:880867894bfcd9d2e2e01505c66e0e6caf0914cb18d665fd7094a5a4ab3e98ee`。
- 逐台：App-2 backup `20261224T024414Z`、App-11 `024429Z`、App-13 `024511Z`、App-14 `024538Z` 成功，running/healthy、restarts 0、`/health` 200、页面 HTML 含 `guard-hold-note` 与新文案；其余节点当时不可达，未更新。
- 生产实测：临时在 1132 上 `report_candy fail` → 推送快照得到 #26 型号 `held=true`，页面显示红色提示条「当前有账号因糖果题未答 21 被暂停调度…」及卡片红字；随后 `report_candy pass` → 推送后 `held=false`，页面提示消失。测试已释放，无残留停调。


## 25. #26 顶部说明改分组名称（2026-12-24 12:0x）

- 用户指出顶部说明「其中 #26 的糖果题答错会暂停该型号调度」里的 #26 要改为分组名称。
- 页面：顶部说明改为 `<span id="candyGuardGroupName">该分组</span>`，新增 `updateCandyGuardGroupName()` 在每次快照加载后从 `snapshot.groups` 中 id=26 的 `name` 填名字（改名自动跟随；快照无该分组时显示「该分组」）。
- 验证：jsdom `test_page_held.js` 确认顶部说明显示分组名（测试快照名 `DeepSeek官Key7折`）、不再出现 `#26`；`test_page_12h.js` 通过。
- 镜像：`xj4007/sub2api:dev-main-b162049e1-gname-20261224T040559Z`，Digest `sha256:00fe4f90d6a717fd1265359afbd221adb0deb53cd8c782729c5c5634f5d95915`，提交 `b162049e1`；前版 `sha256:f13f14ca7c8399b58f4ad7bc6059c9fc2e181cca4bb60f0c4fc880274ea1ec9f`。
- 已更新 App-2 backup `20261224T041325Z`、App-11 `041349Z`、App-13 `041426Z`、App-14 `041446Z`，running/healthy、restarts 0、`/health` 200。
- 生产验证：页面顶部显示「其中 Deepseek官Key 6折 的糖果题答错会暂停该型号调度…」，不再出现 `#26`（分组名由快照 `groups[].name` 动态填入）。


## 26. #26 糖果题守卫暂停 + #26 今日不再检测的修复（2026-12-28 12:0x–12:3x）

### 26.1 用户需求

1. 暂停 #26（当时名 `Deepseek官Key(浮动倍率6至75折)`）的「糖果题≠21 暂停调度」逻辑，现在只检测展示。
2. 今天 #26 在检测页不再检测 / 不再显示，排查原因。

### 26.2 原因（#26 不再检测）

- 分组 26 今天唯一有真实请求的账号是 1150（`闲鱼憨憨de夏萝`，12-28 00:48 新增，`https://api.deepseek.com`，`extra.openai_responses_mode=force_responses`），其 `credentials.api_protocol=adaptive`。
- `check.py` 的 `build_group_test_jobs` 之前只接受 `api_protocol` 为空 / `chat_completions` / `openai`，`adaptive` 被当成不支持协议跳过，于是窗口内没有生成任何 1150 的任务；12-27 晚间还在用的 `chat_completions` 账号（1133/1134 等）今天没有流量。
- 因为没有新检测，状态里 26 的 `latest` 超过 12 小时被清空，公开页按「有 latest 才显示」的规则把该分组隐藏了（`last_request_at` 仍刷新为最新）。
- 修复：协议白名单加入 `adaptive`。`adaptive` 在 sub2api 里表示「按入站协议分流，供应商支持入站协议原生端点就走同协议，否则回落 Chat Completions」，所以入站 chat completions 的直连测试可用。12:10 轮已实测账号 1150：指纹 `expected`/deepseek-v4.1-flash-1214/0.9996，糖果题 21 通过（302s），鹈鹕图已生成，三项都成功。

### 26.3 守卫暂停

- `check.py` 新增开关 `CANDY_GUARD_ENABLED = False`（用户要求先暂停；改回 True 即恢复）：
  - `apply_candy_guard_result` 直接返回，不调用 `report_candy`；
  - `group_tests_due` / `build_group_test_jobs` 不再读取 held、不再跳过被停调账号、不生成只复检糖果题的 recheck 任务；
  - `build_public_snapshot` 强制 #26 型号 `held=false`，不再查询 held；
  - 糖果题文案在 #26 上改为「仅展示，不暂停账号」；
  - 快照顶层新增 `candy_guard_enabled`，页面据此显示/隐藏 #26 停调文案。
- 后端 `ModelIntegritySnapshot` 新增 `candy_guard_enabled`（bool，白名单保留；无该字段时按 false）。
- 页面：顶部说明的 #26 停调句包进 `#candyGuardClause`，分组 meta、扩展测试标题/说明、卡片 red badge 与红色提示条均只在 `candy_guard_enabled=true` 时显示；开关关闭时 #26 显示「仅展示 · 不停调」。分组名仍从快照动态读取（当前 `Deepseek官Key(浮动倍率6至75折)`）。
- 当前数据库无任何 `model_integrity_candy_guard:*` 停调记录（暂停前 1132 等的停调都已释放）。

### 26.4 验证

- 脚本：离线用例通过（守卫关闭时 `apply_candy_guard_result` 不调 guard、不读 held；`adaptive` 行可生成 3 个 job；守卫开启的旧用例仍通过）；12:10 轮真实结果：26 三项成功、糖果题 21、`held=false`、无 `candy_guard` 调用。
- 后端：`go build ./...`、`go vet ./internal/service/`、`go test ./internal/service/ -run ModelIntegrity` 通过（新增 `TestNormalizeSnapshotKeepsCandyGuardFlag`）。
- 页面：`test_page_held.js`（新增 guard off 场景：无提示条、无卡片红字、中性文案、顶部停调句隐藏）、`test_page_12h.js` 通过；生产页面无头浏览器实测分组 26 重新出现（deepseek-flash 特征一致；糖果题 12/28 12:15 21 通过），meta 为「仅展示 · 不停调」，顶部停调句 display none。

### 26.5 部署

- 镜像：`xj4007/sub2api:dev-main-d13e4e8d8-guardoff-20261228T041528Z`，Digest `sha256:f95570021beb94865440eb0ecf55ec463f2893857ed98b714ccd37ffaba4486a`；提交 `d13e4e8d8`；前版 `sha256:80584967b9933fc726fd52f584b84d6bde4434096076d9aaa1d6162120a74d20`。
- 五台（App-2/11/13/14/15）逐台备份 → 拉取 → 写 Digest override → 只重建 sub2api → 核对：全部 running/healthy、restarts 0、`/health` 200。backup：`20261228T042423Z / 042442Z / 042507Z / 042529Z / 042559Z`。
- 脚本改动（check.py）不需要重建镜像；已立即生效。

## 27. #5 固定分组糖果题答错停调（2026-12-30 16:0x）

### 27.1 需求

`Codex(95%以上缓存)` #5 固定分组：除指纹不符停调外，糖果题答案明确不等于 21 也要暂停该账号该型号的调度。

### 27.2 实现

- 复用已有 `report_candy` 守卫动作与 `model_integrity_candy_guard:<model>` 的 account × model scope；`modelRateLimitKeysForRequest` 已对所有平台追加该 scope，因此 OpenAI 账号同样会被调度器挡住。
- `check.py` 新增 `FIXED_CANDY_GUARD_ENABLED = True`：
  - 固定分组糖果题明确答错（有答案且 ≠21）→ `report_candy fail` 停调该账号该型号；unknown/未答完不停；
  - 新的 `query_openai_candy_guard_held()` 查询固定分组当前 held 账号；
  - `run_scheduled_extra_tests` 每次运行都先跑这些 held 账号的「只复检糖果题」job，答 21 释放；并把这些账号从每小时常规抽测候选中排除；
  - 主任务检测到固定分组糖果题 held 时，即使未到每小时扩展测试时间，也会启动扩展测试子进程，且用 `--only-candy-recheck` 保证只复检糖果题、不额外跑常规抽测；
  - `main` 上报新增 `fixed_candy_recheck_pairs` 便于巡检汇报；`--no-extra-tests` 下不会因 held 启动。
  - `build_public_snapshot` 构建固定分组时同时查指纹与糖果题两个 held 来源，更新固定型号的 `held`，页面 #5 卡片会显示「⏸ 已暂停调度」；释放后自动消失。
- #26 的 `CANDY_GUARD_ENABLED` 保持 `False`，不受影响。

### 27.3 验证

- 脚本离线用例 `/tmp/test_fixed_candy.py`：明确答错/无答案/unknown/复检/pass 的语义；常规抽测 + held 复检同时存在；`--only-candy-recheck` 只跑 held；固定分组与 #26 结果互不影响，全部通过。
- Go 单测新增 `TestModelIntegrityCandyGuardScopeMakesOpenAIModelUnschedulable`：OpenAI 账号的 `gpt-6.3-astra` 被 candy scope 挡住、`gpt-6.2-sol` 不受影响；`go test ./internal/service -run ModelIntegrityCandyGuard` 通过。
- 生产接口实测（临时）：账号 1154 / gpt-6.3-astra `report_candy fail` → `hold_applied`，`query_openai_candy_guard_held()` 可见；随后 `pass` → `released`，已清除，无残留。
- 快照页面标记：mock `query_openai_fixed_hold_models` 为 `{gpt-6.3-astra}` 时快照中该型号 `held=true`，释放后恢复 false。
- 现有 `test_check_group10.py`、`test_check_12h.py` 均通过。

### 27.4 部署

- 本次只改 `/opt/sub2api-degrade-check/check.py` 与测试/文档，后端接口未改，不需要重建镜像；脚本立即生效。

## 28. DeepSeek / GLM 渠道别名与中性展示（2026-12-30 20:4x–21:3x）

### 28.1 需求

- `deepseek-flash` 识别为 `deepseek-v4.1-flash-1017` / `deepseek-v4.1-flash-1214` 等版本号都合理；后续新版本（如 `deepseek-v4.2-flash`）也应合理。
- `glm-5.3-flash` 识别为 `glm-5.3-flashx` 是同一模型、特征相符。
- 只有 OpenAI 特殊：`gpt-6.3-astra` / `gpt-6.2-sol` 会被降级路由到 luna，所以 OpenAI 检测保持严格，仍显示「特征不符」。
- 修改另外两个渠道（`platform=deepseek` / `zhipu`）的显示逻辑，不显示「特征不符」。

### 28.2 实现（仅 `/opt/sub2api-degrade-check/check.py`）

- 新增 `model_matches_declared(target, bank_model)`：
  - 先查精确白名单 `GROUP_MODEL_ACCEPTED`（`deepseek-flash` 现含 v4.1/v4 各版本；`glm-5.3-flash` 含 `glm-5.3-flash` / `glm-5.3-flashx`）；
  - 再查 `GROUP_MODEL_ALIAS_FAMILIES`：`deepseek-flash` 匹配 `deepseek-*` 且含 `-flash`；`glm-5.3-flash` 匹配 `glm-*` 且含 `-flash`；排除 `-pro` / `-lite` / `-air` / `-mini`。
  - OpenAI 无别名规则，保持精确白名单。
- `run_group_fingerprint`：用别名匹配从 bank 中取 `accepted_in_bank` 再交给 `classify`；别名命中时 verdict 正常为 `expected`，不再误判 `other_model`，也不再报「不在指纹库」。
- 公共状态映射：新增 `RELAXED_MISMATCH_PLATFORMS = {"deepseek", "zhipu"}`。
  - `_verdict_to_public_state(verdict, relaxed=True)`：`known_degraded` / `other_model` → 中性 `unknown`；`expected` → `pass`。
  - `_build_model_report`：relaxed 平台 unknown 且 verdict 为 other_model/known_degraded 时 headline 为「识别为其他型号」。
  - `_build_public_evidence(..., relaxed=True)`：身份/家族不符的项改为 `info`（仅记录），文案不再出现「不符」，无红色证据；relaxed 平台候选 `is_declared` 用别名规则。
  - `_aggregate_results`、`build_public_snapshot` 按平台传入 `relaxed`。
- 旧数据兼容：
  - `_relax_group_state` 在 `_clean_group_state`（非固定分组）与 `build_public_snapshot` 补齐 platform 时执行；
  - `_relax_report`：旧报告 top 命中别名且样本足够（`used_outputs >= expected_output`）→ pass/expected/特征一致；其他家族旧 fail → unknown/识别为其他型号，证据改 info，pool 计数改为未知；
  - `_relax_history_point`：只重解释 `other_model` / `known_degraded` 的旧点，`inconclusive` 保持中性，避免样本不足被升级。
- 下游未改：后端、页面、镜像均无需变更；页面 `unknown` 显示灰色「证据不足」，卡片标题用 headline「识别为其他型号」。
- README 增加别名规则说明；新增离线测试 `/tmp/test_check_aliases.py`。

### 28.3 验证

- 离线：`/tmp/test_check_aliases.py` 覆盖别名矩阵（v4.1-1017/1214/v4.2-flash、glm flashx、pro/lite 排除、OpenAI 严格）、relaxed 证据与计数、旧报告/历史迁移、OpenAI 固定分组不迁移；与 `test_check_12h.py`、`test_check_group10.py`、`test_fixed_candy.py`、`test_candy_heldflag.py` 全部通过。
- 真实数据：原始 21 组 v4.1-1214 与 1006/v4.1-flash 的 fpd 结果在新规则下都是 `expected`；23 组 19:59 的 `glm-5.3-flashx` 原始结果也为 `expected`，旧报告迁移后为 pass/特征一致。
- 线上快照：21 组 deepseek-flash 已为 pass/expected/特征一致（top `deepseek-v4.1-flash-1017`，identity 证据写明「属于申报型号 deepseek-flash 的同系列/等价型号」）；26 组仍 pass；23 组最近多次 fpd 超时（error/检测失败），无新别名结果可展示，历史中的其他家族结果已转为中性。
- 修复映后问题：旧历史迁移最初会把 `inconclusive` 也重解释，已限制为 `other_model`/`known_degraded`；池计数改为保留 error 数。

### 28.4 部署

- 本次只改本地脚本、测试与文档，后端/页面未改，不需要重建镜像；脚本已即时生效，下一次 10 分钟轮询自动推送新快照。
- 备注：GLM 账号 1153 的 fpd 在 21:0x–21:3x 连续多次 360 秒超时，属上游/工具侧超时，不是别名逻辑问题；后续成功轮次会按新规则展示。

## 29. 修复 gpt-6.2-sol 一直显示「证据不足」（2026-12-31 22:3x–23:1x）

### 29.1 现象与根因

- 公开页 OpenAI 固定分组 `gpt-6.2-sol` 从 12-31 15:41 起连续 40+ 轮显示「证据不足」（unknown/inconclusive），`gpt-6.3-astra` 正常。
- 根因：账号 1155（`1-anzhiyu-0.06-6165-sos `）在 12-31 14:41 被判定降智（top `gpt-5.6-luna`）后由 `openai_degrade_guard` 停调；15:41:44 该账号被软删除（`accounts.deleted_at` 非空），但 `model_rate_limits["openai_degrade_guard:gpt-6.2-sol"]` 的 hold 仍保留。
- `check.py` 的 `query_held_degrade_guard` 没有过滤软删除账号，每 10 分钟仍把 1155 作为 recheck 候选；指纹探测直接得到 `HTTP 401: API key is disabled`，`classify` 判 `inconclusive`（0 个有效样本），guard 记 `noop_inconclusive`，于是公开页最新一次检测一直是「证据不足」。
- 同时该账号的 401 让「已 held 复检」每轮占一个候选，但不再影响其他账号；`gpt-6.2-sol` 的定时抽检因 `covered_models` 已被 1155 覆盖而被跳过（即使窗口内 1047/1130/1154/1158 有真实请求）。

### 29.2 修复（仅 `/opt/sub2api-degrade-check/check.py`）

- `query_held_degrade_guard` 增加 `AND a.deleted_at IS NULL`（degrade guard hold 查询跳过软删除账号）。
- `query_candy_guard_held` 同样增加 `AND a.deleted_at IS NULL`。
- `query_active_pairs` 的公共条件增加 `a.deleted_at IS NULL`（原先只有 `only_schedulable` 分支有），避免任何模式探测软删除账号。
- 不改数据库里的旧 hold；也不重建镜像。

### 29.3 验证

- 修复后 `query_held_degrade_guard(["gpt-6.2-sol"])` 为空（1155 被过滤）；`query_active_pairs(24h)` 不含 1155；1155 的数据库 hold 仍在但不再被检测。
- 离线用例 `/tmp/test_deleted_accounts.py`（3 条 SQL 均包含 `a.deleted_at IS NULL`、only_schedulable 不重复）通过；原有 5 个离线测试全部通过。
- 23:07 手动定向 `--force-idle-scan --account-id 1154 --models gpt-6.2-sol`：账号 1154 指纹 `expected`/`gpt-6.2-sol`/3 样本，guard `noop`；公开快照 `gpt-6.2-sol` 变为 `pass/expected/特征一致`、`held=false`。
- 23:10 自动轮询不再出现 1155 的 recheck；`gpt-6.3-astra` 正常（1158 `expected`）。
- 说明：公开页 12 小时时间线里 15:41–23:00 的灰色「证据不足」点保留（当时确实因 401 无有效样本），之后新点恢复绿色。

### 29.4 部署

- 只改本地脚本与文档，后端/页面未改，不需要重建镜像；脚本已即时生效。

## 30. OpenAI 巡检范围收窄为 4 个模型（2027-01-01 12:0x）

### 30.1 需求

用户要求定时脚本的 OpenAI 渠道只检测 `gpt-6.3-astra`、`gpt-6.2-sol`、`gpt-6.2-astra`、`gpt-6.1-sol` 这 4 个模型。

### 30.2 实现

- `check.py` `DEFAULT_MODELS` 移除 `gpt-5.6-sol`，只剩 4 个模型；`--models` 默认值随之为这 4 个。
- `MODEL_ACCEPTED` 仍保留 `gpt-5.6-sol`，仅供手动 `--models gpt-5.6-sol` 排查历史数据，不影响默认巡检。
- `KNOWN_DEGRADED_MODELS` 不变（`gpt-6-luna` / `gpt-5.6-luna`），因为其他 4 个模型仍可能被路由到 luna 系列。
- `PUBLIC_MODELS` 不变（公开页仍展示 `gpt-6.3-astra` / `gpt-6.2-sol`）。
- 定时任务提示词同步：显式写死 4 个型号，并要求汇报 `target_models`、禁止自行加回 `gpt-5.6-sol`。
- 注意：`gpt-5.6-sol` 不再参与实时扫描、60 分钟定时抽检与 held 复检；若该型号此前有 held 记录，其 scope 不再被自动复检清理（当前数据库中无该型号的 held 记录）。

### 30.3 验证

- `check.py --help` / `parse_args` 默认 `--models` 输出 `gpt-6.3-astra,gpt-6.2-sol,gpt-6.2-astra,gpt-6.1-sol`。
- 12:10 自动轮次 `summary-20270101-121012.json` 的 `target_models` 已只剩 4 个，检测结果正常（1130 gpt-6.3-astra expected、1154 gpt-6.2-sol expected）。
- 新增 `/tmp/test_model_scope.py`；原有 6 个离线测试全部通过。
- 已更新 DSH 定时任务 `schedule-98644f90-1591-4afd-aed3-70a13830dce4` 的提示词；旧任务 `schedule-6c87285a-...` 保持 paused。

### 30.4 部署

- 只改本地脚本、定时任务提示词与文档，后端/页面/镜像均无改动。
