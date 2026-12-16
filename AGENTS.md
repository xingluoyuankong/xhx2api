# 维护约定

## 发版

push 到 `main` 即自动发版（`.github/workflows/release.yml`）：

1. 读最近一个 `v*` tag，patch +1；
2. 跑测试 → 交叉编译 6 个平台；
3. 打 tag、建 Release（附件是 `xhx2api_<version>_<os>_<arch>.tar.gz/.zip`）；
4. 把新版本写回 `internal/version/version.go` 并提交，提交信息带 `[skip release]`
   防止「bump → 新 push → 再发版」无限循环。

镜像由 `.github/workflows/docker-ghcr.yml` 推 `ghcr.io/<owner>/xhx2api`，
tag 与 `latest`（默认分支）。版本号注入（面板侧栏/顶栏显示 `v0.1.x`）：
- tag ref → `VERSION=<tag>`；
- `[skip release]` 的 bump 提交 → 读 `internal/version/version.go`（已是刚发布的版本号）；
- 普通 main 提交 → `dev-<sha>`；同一 push 的 release 完成后，release.yml 末尾用
  GitHub API **dispatch docker 工作流在 tag ref 上构建**（GITHUB_TOKEN 推的 tag 不会
  触发 `on.push.tags`），该次构建以 `vX.Y.Z` 与 `sha-<commit>` 推送，**覆盖**此前 main
  push 产出的 `sha-<commit>` 镜像——部署按 sha 拉到的就带正式版本号。release.yml 因此
  需要 `permissions: actions: write`，dispatch 放最后且失败不影响 tag/Release。

补发某个版本：`workflow_dispatch` 时填 `tag`（须已存在）。

## 代码约定

- 注释写「为什么」，不写「做了什么」——后者代码自己会说；
- 任何判错逻辑改动都要同时补 `internal/upstream` 的分类测试：误伤账号的代价
  远高于漏判（见 `TestClassifyDoesNotBlameAccountForParams`）；
- 错误分类只在 `upstream.Classify` 与 `classifyErrorText` 两处，别在 handler 里
  另写一份文案匹配；
- **删配置项不能只删结构体字段**：`ParseConfig` 是 `DisallowUnknownFields`，老配置
  带着已删的键会在启动时直接报「配置项错误」——升级即停机。删字段的同一次改动里
  还要：登进 `cmd/server/config.go` 的 `deprecatedConfigKeys`（严格解析前摘掉、
  保存时从磁盘抹掉）、补一条「老配置能解析 + 未知键仍报错」的测试
  （见 `TestParseConfigAcceptsDeprecatedImagesModel`）；
- **公开错误体只放网关卡自己写的固定文案**：上游原文（可能带账号、内部域名、
  请求 ID、半截报文）只能进日志、面板请求明细（`trace.errMsg`）与账号 `last_error`。
  三个出口都要守：`errorResponse`（非流式 / 首包前失败）、`publicStreamError`
  （流已开始后的 error 帧）、`writeOpenAIError/writeAnthropicError` 的 message。
  别做「替换密钥后回显」——局部替换挡不住别的敏感字段。测试
  `TestErrorBodyDoesNotLeakUpstreamText`；**服务端三处要存上游完整原文**：
  不再按 200/300/500 字截断（`capErrorText` 仅保留 64 KiB 安全上限），流内
  错误帧的 `StreamError.Msg` 也带 raw，pool `last_error` 不再截断。测试
  `TestChatStreamHTTPErrorKeepsFullBody`、`TestFailedRequestKeepsFullUpstreamError`；
- **账号池积分不足（`plan_limit`，上游 400 + `code=1000007`）对外统一 429**
  （`type=rate_limit_error` / `code=insufficient_quota`），三个协议一致，**不透传
  上游的 400**（会被当成请求参数错）也不用 500：按 OpenAI 契约的
  `429 | rate_limit_error | insufficient_quota` 表达。流内 error 帧（HTTP 200 已发出）
  同样是 `insufficient_quota` / `rate_limit_error`。测试
  `TestPlanLimitPublicErrorIs429`、`TestPlanLimitStreamErrorFrameIsRateLimit`；
  `quotaSignal` 认业务码 `1000007` 而不只认中文文案；
- **上游敏感词审核单列 `upstream.ErrContentFilter`（`content_filter`，2026-12-16 线上实测）**：
  上游回 HTTP 400 + `{"biz_code":"COMMON_SENSITIVE_WORDS","code":100041,"message":"sensitive_words_error","details":"content has sensitive words"}`。
  判据 `sensitiveWordsSignal` 认业务码 `"code":100041`（带引号字段，不裸匹配子串）与
  `sensitive_word`/`sensitive words`/`敏感词`/`内容审核`；在 `Classify` 与 `classifyErrorText`
  里都排在通用 `ErrClient` 之前。对外（`errorResponse`、`publicStreamError`）统一
  400 + `code=content_filter` + `type=invalid_request_error` + 固定文案「请求内容包含敏感词，
  被上游内容审核拒绝，请修改内容后重试」，**不落进通用 client 的「参数不合法」**（调用方会去改参数）。
  不换号、不罚号，`pool.release` 对 `content_filter` 与 `client` 一样只留 `last_error`、
  不计入账号 Total/Fail（否则一次用户发敏感词就把好号降权）。测试
  `TestClassify`、`TestPublicStreamErrorContentFilter`、`TestSensitiveWordsPublicErrorIsContentFilter`；
- **上下文超限单列 `upstream.ErrContextLimit`（`context_length_exceeded`，2026-12-16 线上实测）**：
  上游回 HTTP 400，实测多套文案（不同上游后端）：`Input exceeds the context limit (1048568 tokens)`、
  `Range of input length should be [1, 1048576]`、`ContextWindowExceededError: ... maximum context
  length is 1048576 tokens ... reduce the length of the messages`；另有 413
  `Exceeded limit on max bytes to request body : 16777216` 归 `request_too_large`。超大
  `/v1/responses` 输入（sn-deepseek-v4-1-flash-1214，5~20MB 请求体）的 400 要等 5.4~154 秒才回。
  `contextLimitSignal` 在 `Classify` 与 `classifyErrorText` 里判，排在通用 `ErrClient` 之前；
  不换号、不罚号，`pool.release` 同 `client` 一样只留 `last_error`、不进账号 Total/Fail/FailCount。
  对外三个协议统一 400 + `code=context_length_exceeded` + `type=invalid_request_error` + 固定文案
  「请求输入超过模型的上下文上限，请缩短输入或减少对话历史后重试」，不回显上游原文/阈值。
  **选号前快速拒绝**：目录 `context_length` 已知时，`chatCompletions` 用
  `estimateChatInputTokens`（`server/context_limit.go`：字母/空白约 /4、数字标点约 /2.5、
  非 ASCII ×0.6，只数 messages/tools 文本，跳过图片 data URI）估输入，加上请求的输出额度
  `outboundMaxTokens`（先按目录 `max_output_tokens` 钳回，避免误伤会被上游钳回成功的请求）；
  `input 估算 + 输出额度 > 目录 context_length` 直接 400，不调用上游、不动账号池。阈值用目录
  上限（1.0 倍，不再乘 1.2 余量）：目录值是公开契约，上游真实硬上限 1,048,576 比目录
  1,000,000 略宽，超过目录先拒只是边界（1.0~1.048M 区间）可能提前拒、不会误伤公开窗口内请求；
  估值对代码/数字类文本偏低估，漏放的仍由上游拒绝并走上面的分类。`reqlog.Event` 记
  `request_bytes`/`estimated_input_tokens` 供校准阈值。测试 `TestClassify`、
  `TestPublicStreamErrorContextLimit`、`TestContextLimitPublicErrorIsContextLengthExceeded`、
  `TestContextLimitFastFail`、`TestEstimateChatInputTokensSkipsImageData`、
  `TestContextLimitReleaseDoesNotPunish`、`TestContextLimitMaxOutputBudget`、
  `TestUpstreamRequestTooLargePublicError`；
- **额度冷却自动解冻只认「余额比冷却基线高」（`pool.State.PlanBaseline`）**：
  `plan_limit` 是「本次请求预估消耗 > 余额」，被冷却号余额往往仍为正数（几十分残值），
  按「余额 > 0」解冻会让它在每次重启/余额刷新被放出来再撞 1000007、重算 12h 冷却
  （2026-12-15 21:35 重启后 7 个号集体被放出来 6~15 分钟后再次全灭）。冷却时记录
  余额基线，`scheduler.RefreshBalances` 仅在 `Remain > 基线`（每日 300/奖励到账）时
  调 `pool.RevivePlanLimit`（只清额度冷却，不动人工禁用/暂停/熔断/登录态）；
  老 state.json 在 `Restore` 时把已知余额迁移成基线；成功/人工 Revive 清基线。
  测试 `TestPlanLimitBaselineAndRevivePlanLimit`、`TestRestoreLegacyPlanLimitRecordsBaseline`、
  `TestRefreshBalancesRevivesPlanLimitOnlyAfterCreditIncrease`；
- **前缀缓存统计只有一份口径**（`upstream.UsageCacheTokens`）：5 个别名取最大
  值（兼容别名常写 0，不能信第一个非空）、字段显式 0 视为可观测的整段未命中、
  只有 miss 时按 prompt-miss 反推命中；文本对话请求上游没给缓存维度时按整段
  未命中进分母（否则只报命中的上游会把缓存率抬成 100%），图片不参与。`usage.Event`
  与 `reqlog.Event` 都记 `cache_hit_tokens`/`cache_miss_tokens`，面板用量页 KPI
  与明细算 `hit/(hit+miss)`；`/v1/messages` 透传 `cache_read_input_tokens`、
  `/v1/responses` 透传 `input_tokens_details.cached_tokens`。新增协议出口/面板
  指标必须复用该函数，别在 handler 里再写一份解析。测试
  `TestUsageCacheTokens`、`TestRequestLogAndUsageRecordCacheTokens`、
  `TestMessagesAndResponsesExposeCacheTokens`；
- **错误分布（`/panel/api/errors`）与「最近请求」重启不丢**：二者是请求归档的聚合视图，
  `reqlog.New` 在配置了 `ArchiveDir` 时启动重放 `requests-*.jsonl` 重建——失败事件进
  `errorGroups`/`errorTotal`（`ErrorSnapshot.TotalFailures` 用独立 `errorTotal`，不再借
  `metrics.Failure`：后者只统计本次进程，重启会把恢复的错误分布拉回 0），所有事件回填最近
  `RingSize` 条 ring（请求记录不再重启清空，错误模板的 `last_request_id` 重启后仍能点开）；
  不另写聚合快照（每条事件发生时已同步落盘，重放无写窗口，75MB/15 万条约 0.4s）。
  重置写 `requests/` 下的 `error-reset.json`（`reset_at`，原子写；重置不清归档——
  归档同时用于排障），重放只取 `ev.Time > reset_at` 的事件，否则已重置的错误重启又冒出来。
  坏行跳过（一行解析失败不丢整份历史）；启动先按保留策略 prune 再重放，避免旧文件被重放。
  归档关闭（`logging.request_archive_enabled=false`）时不写也不重放，错误分布照旧随重启清空。
  测试 `TestArchiveRestoresErrorStatsAndRecentAcrossRestart`、`TestArchiveRestoreRingKeepsNewestAndRespectsRingSize`、
  `TestResetMarkerPersistsAcrossRestart`、`TestArchiveReplaySkipsCorruptLines`；
- 配置/凭证/池状态的落盘统一是「写 `.tmp` → rename」：**配置只能目录挂载**
  （`./conf:/app/conf` + `-config /app/conf/config.json`）。挂成单文件
  `./config.json:/app/config.json` 时，`rename` 的目标是 bind mount 的 mountpoint，
  内核直接 `EBUSY`，面板「配置」页永远存不进去（2026-10-29 ai-prod 实测）。改挂载
  或 `-config` 路径时三处 compose 一起改：根、`deploy/`、`deploy/ai-prod/`；
- 面板改动后跑一次 `node --check internal/panel/app.js` 与 `node --check internal/panel/mobile.js`，
  并至少用无头 Chrome 验证「账号池 / 用量 / 错误分布 / 积分 / 模型 / 配置 / 运行日志」七页能渲染、明暗两套各看一遍。
  壳层/令牌/组件与 workbuddy2api 面板严格对齐：`.shell/.nav/.topbar/.view/.box/.stats/.kpis/.acc/.acc-tools/.fbar/.vtabs/.veil/.dlg/.tst`，
  左侧 208px 分组导航（运营：账号池；观测：用量、错误分布、积分；配置：模型、配置、运行日志），`#view-*` + hash 路由；
  移动端在 `mobile.css`（≤760px 抽屉 + 表格卡片化）与 `mobile.js`（表头文本 → `td[data-l]`）；
  `favicon.svg` / `mobile.css` / `mobile.js` 已 embed，新增静态资源要同步 `index.go` 的 go:embed 与 `panel.go` 路由。
  **页面「结构在」不等于样式生效**：CSS 解析错误会让整块规则被静默丢弃。
  2026-11-02 实测踩过——注释里出现「星号紧跟斜杠」的字符组合，提前闭合注释，
  `:root { … }` 整块令牌被浏览器丢掉；表现是浅色下所有卡片背景透明，
  而深色一切正常（`[data-theme="dark"]` 排在后面侥幸活下来），极易误判成
  「浅色主题写错了」。验证必须落到计算样式：
  `getComputedStyle(document.documentElement).getPropertyValue('--surface')` 非空、
  `.box` / `.stat` 的 `backgroundColor` 不是 `rgba(0, 0, 0, 0)`，明暗各看一遍；
  390 视口还要确认 `scrollWidth <= innerWidth`（`.shell` 在移动端必须退成单列，否则主区只剩 390-208=182px）。
  同理，注释里不要写「星号紧跟斜杠」相邻的字符组合。
- 账号表走「行签名 + 增量更新」（`accRowSig` / `renderAccounts`），不要退回
  `innerHTML = list.map(...)`：5 秒轮询整表重建会丢滚动位置、hover tooltip 和
  正在选中的文本。**新增会显示在行里的字段必须同时进签名**，否则会出现
  「数据变了但那一行没重绘」。行的顺序变化用 `insertBefore` 移动节点，保留节点身份。
- 账号表的筛选/排序/分页全在内存里做（数据源是 overview 快照），顺序固定为
  「过滤 → 排序 → 分页」；先分页会让「第 2 页」的含义随排序漂移。状态口径只有
  `accStatus()` 一处，筛选、异常汇总条、统计条、排序分组共用它——后端 `counts.cooling`
  会把暂停号也算进冷却，统计条数字必须按 `accounts` 用 `accStatus()` 现算，不能直接用后端计数。
- 配置表单由 `CONFIG_SCHEMA` 生成（字段仍带 `data-path`/`data-type`），保存语义见下条。
- 配置保存有**两种语义**，别混：`SaveConfig` 走合并（表单只提交它管的键，
  没提交的键保持磁盘旧值），`ReplaceConfig` 以提交为准（JSON 编辑器提交整份，
  没提到的已知键就是删除）。合并语义天然「只能加不能删」，所以集合型配置段
  （`setSectionKeys`，目前是 `aliases` 与 `models.redirect`）必须整段替换——否则面板里删掉一行、
  保存后又冒出来。`models.redirect` 是点分路径：`mergeMaps` 递归时按 `prefix.key`
  命中，嵌套 map 段同样不能深合并。`?mode=replace` 由前端 JSON 视图带上；replace 模式会拒空对象、
  且漏掉 `api_key` 时沿用旧值（否则会重新随机生成，全客户端 401）。
- 模型重定向 = `models.redirect`（请求名 → 上游 id，热改）+ 兼容 `aliases`，在
  `applyHotConfig` / 初始快照里用 `livecfg.MergeAliases` 合并（redirect 优先、键值裁空白）。
  `/v1/models` 把映射表展开成条目（`alias_of` 指回上游 id、继承目标能力/上下文；与目录同名、
  被隐藏、或目标被隐藏的不列）；`resolveModel` 对隐藏目标同样 403（不能靠别名绕过黑名单）。
  面板配置表单的 map 字段每行支持 `:` / `=` / `->` / `→`，读取渲染成 `key: value`。
  模型页（`#models`）顶部另有「模型重定向」行编辑器（`#mdRedirectRows`，请求名 → 上游 id，
  上游 id 挂 `#mdModelIds` datalist 从目录自动补全；保存走 `POST /panel/api/config` 合并语义
  只提交 `models.redirect`，保存后重拉 `/panel/api/models` 刷新别名标签）。

## 模型目录与模型名（2026-12-15）

- 官方桌面端模型目录接口就是 `GET /api/web/llm/v2/model_catalog`（抓包/asar：登录后、切换模型
  作用域、每小时自动拉；当前模型被下线会自动换目录默认模型）。网关目录缓存同样按
  `upstream.CatalogTTL`（10 分钟）保鲜：`main.go` 的 `startCatalogRefresher` 启动即刷 + 定时刷
  （增删记 `[models] 目录已刷新` 日志），`/v1/models` 过期时**同步**刷新再返回（以前是后台刷、
  当次给旧表），`POST /panel/api/models/refresh` 返回 `added`/`removed`/`refreshed_at`。
- 请求点名目录里没有的 `sn-*`/`raccoon-*`：`Handler.modelAvailable` 先调
  `upstream.RefreshModelsThrottled`（30s 窗口、串行单飞、失败也节流）在线刷新一次；刷新后仍在
  新鲜目录里查不到就 400 `model_not_found`。上游**下线/改名模型**后旧 id 不再放进请求链路
  （以前 sn- 前缀放行 → 上游 404 → `not_found` 冷却换号 3 次 → 502，2026-12-15 线上
  sn-kimi-k3 实测）；目录过期且刷新失败时仍保留旧放行行为，避免目录接口故障误杀新模型。
- 上游 404 `model not found` 单独归 `upstream.ErrModelMissing`（`model_missing`）：不罚号、
  不换号、公开 400 `model_not_found`（重定向目标不按目录校验——允许指向目录未列但可用的 id，
  死目标靠这条兜底）；`pool.applyPenaltyLocked` 的 `model_missing` 分支直接 return。
  分类测试在 `upstream_test.go` 的 `TestClassify`。
- `/v1/models` **不列目标不在当前目录的别名**（`CatalogAge` 非零即目录已加载）：上游下线后遗留
  的死重定向不再广告给客户端；显式调用别名仍可用（见上条兜底）。面板模型页仍把这些目标列成
  「目录外」行并提示已下线风险；默认模型不在目录时 `mdNote` 标红提示。
- 生产 `conf/` 目录必须归容器用户 `10001:10001` 所有：只 chown 单文件不够，面板保存要写
  `config.json.tmp` 再 rename，目录不可写会报 `open /app/conf/config.json.tmp: permission denied`
  （2026-12-15 ips-3 实测，已 `chown 10001:10001 /opt/xhx2api/conf`）。
- 默认配置（`cmd/server/config.go` 的 `defaults()` / `config.example.json`）与 ips-3 生产配置已
  对齐当前目录：`default_model=raccoon-090dd3`，`gpt-*`/`claude-*`/`o3`/`o4-mini` 别名打向
  `raccoon-090dd3`，`kimi-k3 → sn-kimi-k3-1-pro`（旧 `raccoon-8c4485` / `raccoon-chat-ml-5-5` /
  `sn-kimi-k3` 已不在上游目录）；`sn-kimi-k3 → sn-kimi-k3-1-pro` 作为旧名兼容别名保留，
  旧客户端写死旧 id 也能直接用（ips-3 已热更新）。

## 上游实测记录（改代码前先读）

2026-10-26 用真实账号（uid 7772869）跑 `cmd/livecheck` 得出的结论，
与公开参考实现有出入的地方都已修进代码：

| 现象 | 结论 | 落点 |
|---|---|---|
| `max_tokens:16/512` 正文回空、`finish_reason=length` | 思考 token 算在输出额度里；**网关不再抬最低额度/自动加额**（2026-12-16 改为对齐官网调用方式：原样透传，输出输入对上） | `server/bodyfix.go`、`upstream/sse.go#Aggregate` |
| body 里带 `title` → HTTP 500 `Unexpected keyword argument 'title'` | `raccoon-*` 对未知字段严格校验（`sn-*` 会忽略）；title 只能走 Header | `server/bodyfix.go` `stripTurnTitle` |
| 参数类错误以 5xx 返回 | 必须先判文案再判状态码，否则一次参数错误就熔断好号 | `upstream.Classify` 的 `paramErrorSignal` |
| 等响应头超时曾被当成「连不上」 | 一律记 server → handler 换号重试 3 次，一次请求白耗 360s，还给 3 个无辜账号各记一次失败。现按 `isTimeoutErr` 判成 gateway：504、不换号、不罚号 | `client.go` 的 `isTimeoutErr` / `timeoutMessage` |
| 流内空闲没有上限 | `upstream.idle_timeout_seconds` 一直是死配置（`IdleTimeout()` 无人调用），上游卡住不吐字节时请求能挂 877s，全程占着连接和在途名额 | `client.go` 的 `idleBody` 看门狗 |
| 单账号 + 首次 5xx 后返回「没有可用账号」 | 换号无候选时不要用 no_account 盖掉真实错误 | `handler.go` 的 `lastErr` 保留 |
| 桌面端 `agent/config/auth.json` 只有 `access_token`（IAM 票，30 天，无 refresh） | 「客户端目录」导入走这条路；覆盖导入必须继承旧 `refresh_token` + 余额/签到快照，否则账号会降级（`panel.mergeExisting`，测试 `TestMergeExistingKeepsSnapshot`） | `internal/clientdir`、`panel.mergeExisting` |
| 手机号登录三件套 `send_sms` / `login_with_sms` / `user_info` | phone/password 必须 AES-128-CFB 加密（`base64(iv‖ct)`，密钥 `senseraccoon2023`）；明文 → `params_encryted_error` | `upstream.EncryptCredential`、`authapi.go` |
| `send_sms` 的 `captcha_param` | 阿里云验证码（`scene=1pkmy0x3`/`prefix=hk1r5l`/`region=cn`），假票 → `100006 captcha_verify_error`，**绕不开**；面板 CSP 必须放行 `*.alicdn.com`，否则控件 `onError`（实测 o/g/x 三个 CDN 域名都要） | `panel.setSecurityHeaders`、`index.html#mode-sms` |
| 两条登录通道验证码不通用 | IAM（`/api/iam/v1/sms/send` + `/auth/login/sms`）与桌面端（`/api/web/auth/v1/send_sms` + `login_with_sms`）各发各的码；**发码与验码必须同通道**，混用报 `sms_code_verify_error`（实测：用户填对了也失败） | `upstream.SendSmsCode` 的 `preferLegacy`、`panel.smsPending` |
| 手机号登录拿到的 IAM 票是**未确认态** | 登录本身成功（有 access_token），但之后 `user_info` / `chat` 一律 HTTP 400 `{"code":200901,"message":"iam_confirm_required"}`。网页端在每个受保护请求前先 `POST /api/web/auth/v1/iam/confirm`（body `{}`，Bearer 票），拿到 `{"code":0}` 才继续；幂等，重复调用仍 code 0。不补这一步：`GetUserInfo` 会静默回落到 JWT 里的 `pu-…` 主体，账号看着导入成功、uid 是 `pu-…`、每个请求都 400（2026-10-29 真实号踩到） | `upstream.ConfirmIAM`、`LoginWithSms` 的 IAM 分支、`GetUserInfo` 的补确认重试 |
| uid 还是 `pu-…` = 资料没取到 | office 域 uid 是纯数字；`pu-` 前缀是 IAM 主体，说明 `user_info` 没通（未确认票/票过期），别当正常账号用 | 同上 |
| 「无续期令牌」不是坏号 | 只是没有 `refresh_token`（客户端目录 / 手机号导入的 IAM 票都只有 access_token，约 30 天）。号能正常用，到期前必须重新登录/导入 | `panel/app.js` 的 `has_refresh` 标签、`auth.Auth.RefreshToken` |
| 邀请归因字段：旧 `inviter_user_id` vs 新 `invite_code` | **都不在登录 body 里生效**：官方 1.3.2 把 `?invite_code=`（及 utm 等）构造成归因快照，在首次 `POST /api/web/auth/v1/iam/confirm`（200901 要求确认时）作为 JSON body 提交：`{registration_entry:"register",invite_code?,inviter_user_id?,registration_attribution:{registration_source:"web",…}}`。旧 `inviter_user_id` 仅桌面端 `login_with_sms` 认，实测不落库也不给分 | `upstream.confirmIAM` / `registrationAttribution`、`panel` 短信登录「邀请码」 |
| 账号密码登录（社区站 / 官网登录页「密码登录」） | 走 IAM：`POST /api/iam/v1/auth/login/password/phone`，body `{nation_code, phone(密文), password(密文)}`；phone/password 都走同一个 `encryptCredential`（AES-128-CFB + `senseraccoon2023` + `base64(iv‖ct)`）；**不带 Authorization、不需要验证码**；成功 `data.access_token`，失败 401 `AUTH_ACCOUNT_OR_PASSWORD_INVALID`（假号 13900000001 实测）/ `AUTH_ACCOUNT_DISABLED` / 429 `COMMON_RATE_LIMITED`。桌面端旧通道 `/api/web/auth/v1/login_with_password` 仍在，但网页/社区走 IAM。拿票后与短信 IAM 分支完全同路（`iam/confirm` → `user_info` → 补绑设备）。前提：账号 `password_status=set` | `upstream.LoginWithPassword`、面板「添加账号 → 账号密码」`POST /panel/api/login/password`；测试 `TestLoginWithPasswordEncryptsCredentials`、`TestLoginWithPasswordCredentialError`、`TestIamPasswordErrors` |
| 给接码号设登录密码 | 接码注册的号 `password_status` 可能为 `unset`；有有效 IAM 票时可 `PUT /api/iam/v1/account/password/set`，body `{password: 密文}`，Bearer 票鉴权（口径来自 xiaohuanxiong.com/account 账号页 `setPassword(encryptCredential(...))`）。规则：8–32 位非空格 ASCII（0x21–0x7e），大写/小写/数字/特殊字符至少三类；本地先校验（`ErrPasswordWeak`）。**设密/改密会让该号所有旧 access_token 立即失效**（实测 401 AUTH_AUTHORIZATION_VERIFY_FAILED）：所以面板接口**先把新密码落盘**（`auth.Data` 的 `phone/nation/password/password_set_at`，账号文件 0600，日志不写密码）再调上游、失败回滚；成功后若有手机号立即用新密码 `LoginWithPassword` 重登换新票（`relogged`）。密码只在内存不落盘 = 设成功后账号永久失联（2026-12-16 实测丢过 1 个号 8248713）。`auth.Parse`/`mergeExisting` 也必须保留这些字段，否则任何一次整份重写都会洗掉密码 | `upstream.SetPassword`/`validateNewPassword`、`panel.accountSetPassword`/`passwordLogin`、`auth.SetLoginPassword`；测试 `TestSetPasswordEncryptsAndSendsBearer`、`TestAccountSetPasswordPersistsBeforeUpstreamCall`、`TestAccountSetPasswordRollsBackOnUpstreamFailure`、`TestAccountSetPasswordReloginsWithNewPassword`、`TestSaveLoadPreservesLoginPassword` |
| IAM 票临期自动续期（2026-12-16） | 无 `refresh_token` 的号（短信/密码登录都是 IAM 票，30 天）由保活任务 `keepaliveAll` 接管：到期前 `schedule.token_renew_days`（默认 3）天内触发 `scheduler.RenewAccountToken`——有密码直接 `LoginWithPassword`；无密码先用当前有效票 `SetPassword` 自动设一个随机 20 位密码（**先 `SetLoginPassword`+`SaveAtomic` 落盘再调上游**，失败回滚），随即用新密码重登换票；过期且无密码只能 failed 提示重登。换票原地更新 `*auth.Auth`（`SetTokens`，不替换对象→在途请求立刻见新票、保留 phone/password），uid 不一致拒绝替换；失败退避（密码类 24h、其它 1h）。成功后 `pool.NoteTokenRenewed` 只清 session_dead 计数与 `AutoDisabled`（只由 3 次 session_dead 置位，人工禁用/暂停/熔断不动）。面板账号表新增「到期」列（`expires_at` 毫秒 → 日期 + 剩余天数，≤3 天 warn），账号副标题标续期方式（`has_password`/`has_phone`） | `scheduler/renew.go`、`pool.NoteTokenRenewed`、`auth.CredentialLoginParts`、`panel/app.js` 的 `expiryCell`/`expSig`；测试 `TestKeepaliveRenewsExpiringAccountWithPassword`、`TestRenewWithoutPasswordAutoSetsAndPersists`、`TestRenewWithoutPasswordRollsBackWhenSetFails`、`TestNoteTokenRenewedClearsOnlyAutoDisable`、`TestTokenRenewConfig` |
| 邀请好友活动「邀请好友，赚积分」（2026-12-15 上线） | `GET /api/web/points/v1/tasks` 的 `data.invite`：`invite_code`、`register_reward_points:3000`、`granted_points`、`registered_invitee_count`、`remaining_reward_invitees:20`。邀请人：好友注册得 1500 + 好友完成后续任务再得 1500（每人最高 3000，20 人上限 60000）；被邀请新用户最高 12000（注册 3000 + 桌面端 3000 + 移动端 3000 + 7 日活跃 3 天 1000 + 30 日首次有效付费 2000）。落地页 `https://xiaohuanxiong.com/events/refer?code=<invite_code>`；旧的 `/invite` 组织邀请与积分无关 | `panel` 短信登录 `invite_code`、`upstream.registrationAttribution` |
| 积分来源 / 任务面板（2026-12-15 实测） | 任务页 <https://xiaohuanxiong.com/events/tasks> 的权威接口是 `GET /api/web/points/v1/tasks`：`new_user_task_states`（`register_pack`/`desktop_login`/`mobile_login`）、`invitee_task_states`（受邀专属 `active_7d` 带 `active_days`/`deadline`、`first_payment`）、`invite`（`invite_code`/`register_reward_points`/`granted_points`/`registered_invitee_count`/`remaining_reward_invitees`）。**金额与任务集合都会变**：12-14 新加受邀任务，12-15 页面「赛事加码·双倍积分」把邀请注册奖励从 1500 翻倍成 3000（接口直接回 `register_reward_points:3000`）⇒ 网关不写死清单：已知 key 映射中文名/积分，未知 key 与状态原样透传，面板自动跟随。限时活动另有两项：冬季 21 天打卡（网关自动）、AI 真任务挑战赛（投稿评奖，人工） | `upstream.Tasks`、`upstream.PointAudit.Tasks`（接 `panel` 积分页「任务 / 邀请」列）；测试 `TestTasksParsesKnownAndUnknown`、`TestPointAuditCarriesTasksAndDailyClaim`、`TestPointAuditDegradesWhenTasksUnavailable` |
| 新号起始额度 | **9000 分**（注册礼 3000 自动 + 桌面端 3000 + 移动端 3000，后两笔入池即领；桌面端首次可能回 500，调度器按小时幂等重试直到两笔都确认） | `panel.claimWelcome`、`scheduler.ensureWelcomeGrants` |
| 移动端奖励别等签到 | 实测注册当天就能领（6000→9000）；以前只挂在签到流程里，新号要等下一个时段 | `panel.claimWelcome` |
| 积分自动领取闭环（2026-12-15） | 调度器 `pointsAutoAll` 启动即跑 + 每小时（签到时段由 `checkinAll` 覆盖）：新人桌面端/移动端两笔幂等补领（失败下轮重试，成功后进程内 settled；404 当已结算）+ 每日 300（`claimable` 才开浏览器，成功当天记 done，失败当天最多 6 次）；`beginClaim` 按 uid 互斥，避免签到与补领同时开两个浏览器。面板积分页 60s 自动静默刷新，失败保留旧表。测试 `TestPointsAutoRetriesWelcomeGrantsUntilSettled`、`TestPointsAutoDailyClaimOncePerDay`、`TestPointsAutoDailyRetriesAfterFailure`、`TestPointsAutoSkipsDailyWhenDisabled` | `scheduler.pointsAutoAll` / `ensureDailyClaimToday` / `ensureWelcomeGrants`、`panel.claimWelcome`、`panel/app.js` `refreshVisible` |
| 签到 `ineligible` 只能给「注册已过一天且流水从无 `daily_grant`」的号 | 新号当天 bills 里必然一条 `daily_grant` 都没有，先判「从来没有」就会把刚注册几小时的号报成 ineligible（2026-10-29 实测：手机号新号 17:07 注册、17:15 报「历史上从未获得每日积分」）。凭证里通常不带 `register_at`（裸 token / 手机号导入都没有），得用 `upstream.UserCreatedAt` 补一次并落盘；顺序必须是 今天注册→pending 先于 从无→ineligible | `scheduler.registerTime`、`scheduler.CheckinAccount`，测试 `TestCheckinTodayRegisteredIsPending` |
| 上游 `paging.offset` 是死参数 | `offset>0` 恒返回空数组（offset=1/50/100 全 0 条），`page`/`page_size` 被完全忽略 ⇒ `type=all` **永远只有最近 100 条**。重度账号一天几十上百条消费，100 条只覆盖 1~1.5 天 | `client.BillsQuery` 注释；判签到改用 `BillsIncomeQuery` |
| 判签到必须用 `type=income` | 只返回发放行，不受 100 条窗口限制（同一号：income 覆盖 10-26→11-02，all 只覆盖 11-01→11-02）。用 all 判会让「10-29/30/31 连拿三天 300 分」的号被判「历史上从未获得」→ 按无资格跳过、永远不再签（2026-11-02 线上实测 7812474） | `upstream.DailyGrant`、`dailyBatchExpiry`、`earliestBatchExpiry`；测试 `TestDailyGrantUsesIncomeQuery` |
| `POST /login/points/grant` 是纯空操作 | 11 个号 × 5 种身份头（desktop-win/mac/web/app-android/无版本头）全回 `{"granted":false}`，调完 bills 里 `daily_grant` 一条不涨。**它不是发分入口**，别指望「调一下就有分」 | `upstream.CheckinClaim`（只当观测用） |
| 每日 300 上游改为**手动领取**（v1.3.0 / 2026-12-09 起） | `setting_info.daily_point_claim = {enabled,status: claimable|claimed,points:300,business_date_timestamp}`；流程 `POST /api/web/points/v2/daily-claim/prepare`（`{}`）→ `claim_token` → 阿里云验证码 2.0 `captcha_param` → `POST /api/web/points/v2/daily-claim` `{claim_token,captcha_param}` → `{status:"claimed",granted_points:300,expire_at}`。**验证码绕不开**：SceneId `1pkmy0x3` + prefix `hk1r5l`（与短信同场景，region cn）；无痕验证票直接 claim 恒回 `POINTS_DAILY_CLAIM_CAPTCHA_INVALID (1000201)`，被拒后 SDK 弹滑块（`#aliyunCaptcha-sliding-slider` 拖到最右 320px），真浏览器拖过才通过（2026-12-15 实测领到 300，bills 新增 `daily_grant +300` expire 7 天）。`desktop/v1/login/points/grant` 仍恒 `granted:false` | `upstream.DailyClaim*`；调度器 `pointsAutoAll` 每小时用无头浏览器自动代领并重试（每天最多 6 次），`panel.claimWelcome` 入池即尝试一次；`upstream.DailyGrant` 仍只看流水 |
| 每日 300 领取顺序与验证码节流（2026-12-16） | **先铸验证码、再 `prepare` 取 `claim_token`、立刻提交**：`claim_token` 有时效，先 prepare 再排队等浏览器会在排队期间过期（线上实测 `claim_token_invalid`）；`captcha_invalid` 与 `claim_token_invalid` 都换新票重试一次（`upstream.IsRetryableDailyClaimError`）。验证码铸造经 `scheduler.mintCaptchaPaced` 全局单飞 + 最小间隔（`schedule.daily_claim_min_interval`，秒，默认 20，0 回落默认）：同一出口短时间连续铸造会触发阿里云风控（滑块不弹/票据判无效），批量导入/补领不得并发开多个 Chrome。后台单号预算随排队时间放宽，避免把排队超时记成失败次数。测试 `TestDailyClaimMintsBeforePrepareAndRetriesClaimTokenInvalid`、`TestMintCaptchaPacedSerialAndSpaced`、`TestDailyClaimRetryableErrors` |
| 冬季 21 天打卡挑战（`2026-winter`，2026-12-14 起） | 活动 2026-12-14~2027-02-28、报名到 2027-01-11；7 天一周期的打卡日历 `GET https://community.xiaohuanxiong.com/api/web/community/v1/activities/2026-winter/checkin/calendar`（Bearer 用同一把 IAM 票即可，返回 cycles[].days[].status：missed/today/future/checked_auto/checked_makeup，`makeup_limit:2`）。每日任务案例 `GET /api/web/office/v3/activity_cases?activity_code=2026-winter&date=YYYY-MM-DD`（`prompt` 即当天任务；客户端首页「今日打卡·首轮免积分」卡片）。打卡登记走 `POST /api/web/office/v3/activity_cases/local_turns`（开始时）与 `/local_turns/complete`（turn 完成时），body `{activity_code,session_id,turn_id}`，响应 `checkin.status` 为 `pending`/`first_success`（含 `receipt_id/checkin_date`），成功后日历当天变 `checked_auto` 并弹去 `community.xiaohuanxiong.com/2026-winter#lottery` 抽奖。`GET /api/web/points/v1/tasks` 没有每日积分任务（只有 invite + 新人/受邀任务状态）；受邀注册的号在 `invitee_task_states` 里才看得到 `active_7d`/`first_payment` | 客户端 1.3.2 抓包（2026-12-15）；`upstream.WinterCheckin` |
| 每日 +300 的发放时点不固定 | 实测出现 00:00 / 00:21 / 00:55 / 09:25 / 13:30 / 14:36，不是「服务端 00:00 定时任务」（旧注释写错了）。所以只能在事后按 bills 观测，不能定时「触发」 | `scheduler` 包注释 |
| **有没有每日积分由「可信设备绑定」决定** | `user_info.trusted_device.bound`：2026-11-02 实测 11 个号里 9 个 `bound=false`（`reason=session_without_bound_device`）**从来没拿到过一次** `daily_grant`，2 个 `bound=true` 的天天有 300。裸 token / 手机号导入的号都落在 unbound ⇒ 这批号**永远**不会有每日积分，`claim` 再多轮也没用。绑定端点全 404（`auth/v1/device*`、`desktop/v1/device*`、各种 bind/register 路径都试过；该服务对 method 不匹配也回 404 而非 405，所以 DELETE 探测法同样失效）。**device_id 是服务端生成的**：自造 `x-device-id` / `X-Device-Id` / `x-raccoon-device-id` 三种头实测全部被忽略，`device_id` 仍为空。当前可用的路只有「让登录请求走桌面端通道」（见下一行） | `upstream.UserProfile`、`scheduler.profile`、`auth.Data.DeviceBound`；测试 `TestCheckinUnboundDeviceReportsUnbound` |
| 未绑设备不能记「失败」也不能记「上游未开通」 | 报 `unbound` + 面板「未绑设备」标签，批量签到归 **Skipped**（归 Failed 会让面板每天一条红字，把真正的网络/凭证错误淹掉）。文案要说清「去官方客户端登录一次完成绑定」 | `scheduler.CheckinAccount`/`checkinAll`、`panel/app.js`；测试 `TestCheckinUnboundCountedAsSkipped` |
| **补绑设备有独立接口，不必重新登录** | `POST /api/web/auth/v1/devices_current_bind`。2026-11-03 实测：对 7822671 调用后立刻返回 `device_id=dev65f4f7…` + `trusted_device:true`，再查 `user_info` 当场变 `bound=true` / `needs_bind=false` / `reason` 空。**路径靠猜是猜不到的**：真实写法是 `devices_current_bind`（复数+下划线），所有 `device/bind`、`device_bind`、`desktop/v1/device*` 全是 404。来源 = 官方桌面客户端 `app.asar` 里的 `DesktopTrustedDeviceApi.bindCurrentDevice()`（同模块还有 `/devices_current_heartbeat`） | `upstream.BindDevice`（`internal/upstream/device.go`）、面板「补绑设备」；测试 `TestBindDeviceSendsOfficialShape` |
| 绑定请求的固定口径（照抄官方客户端） | body 九个字段：`client_device_id_source=unknown`、`client_device_id`(UUIDv4)、`client_platform=desktop-windows`、`client_version`、`device_name`、`os=windows`、`os_version`、`application=desktop`、`push_permission=unknown`；头必须带 `X-Client-Platform`(无 -x64 后缀) / `X-Client-Device-ID` / `X-Client-Version` / `X-Request-Id` | 同上 |
| `client_device_id` 必须持久化复用 | 它等价于「一台机器」。每次绑都换 UUID = 同一账号不断声明新设备，正是风控最敏感的模式。落盘在 `auth.Data.ClientDeviceID`，重启也要还原（`auth.Merge` 里少还原一处就等于换机器）。用 `crypto/rand` 生成，**不要从 uid 派生**——那等于把「同一批号」写进标识里 | `auth.Data.ClientDeviceID`、`newClientDeviceID`；测试 `TestBindDeviceReusesClientDeviceID` |
| 登录通道与能不能绑设备**无关** | 早先推断「桌面端通道才建设备、IAM 不建」——现在看这个推断不成立：绑定是独立接口，跟走哪条通道没关系。7812474 走 IAM 却 bound=true，正是因为它可能在客户端里绑过。所以面板登录通道默认仍用已验证的 `iam`，绑定交给「补绑设备」按钮 | `panel` 的 `login_via` |
| 设备态查不到 ≠ 无资格 | `user_info` 打不通且无缓存时必须报 `pending`（待定），不能退回 `ineligible`——把网络抖动说成账号无资格是谎报 | `scheduler.profile` 的 `known` 返回值；测试 `TestCheckinDeviceUnknownStaysPending` |
| **出口 IP 是按「账号」被风控的，不是按凭证** | 2026-11-02 ai-prod 一次性跑 11 个号签到后，`/api/web/points/` 整个前缀回 403（空 body + `X-TT-System-Error: 3` + `Proxy-Status`），同 token 在本地/jump 均 200；**连不带 token 的请求也 403** ⇒ 拦截发生在认证之前，与凭证无关。`llm` / `auth` 域同时正常（聊天实测 200） | `upstream.ProxyConfig`、`client.clientFor` |
| 代理必须按账号固定出口 | 供应商按**用户名**做粘性：`socks5h://poolclient-{account}:pass@host:port` 里 `{account}` 换成 uid，同一 uid 恒定同一出口（实测 7772869 → 64.81.112.31，7774611 → 154.40.45.35，重复查不变）。`http.Transport.DialContext` 拿不到请求信息 ⇒ **必须按账号各建一条 transport**，不能共享 | `proxyManager.transportFor`；测试 `TestProxyRoutesByAccount` |
| 代理模板不能直接丢给 `net/url` | `url.Parse` 对 userinfo 里的 `{}` 报 `invalid userinfo`，而模板本身就带 `{account}` ⇒ 必须先把占位符换成纯字母再解析、解析后换回（2026-11-03 实测踩到，现象是「模板无效」但看不出是花括号的问题） | `parseProxyTemplate` |
| 代理连不通**不能**判成 `server` | `server` 会累加 `FailCount`，3 次触发熔断 ⇒ 一次代理抖动就能把好号全打进熔断，等于「链路故障 → 账号全灭」。代理拨号失败包成 `proxyDialError`，判 `ErrGateway`（Minor：换号不罚号） | `proxyDialError`、`client.do`/`ChatStream`；测试 `TestProxyDialFailureIsGatewayNotServer` |
| 代理出口会**临时**建不起来，不要一次取样就下结论 | 2026-11-03 00:33 实测 11 个用户名里只有 2 个能建隧道，其余回 SOCKS5 码 3，当时判定「供应商白名单没开通」——**错了**。00:58 重测，11 个全部拿到各自独立出口（9 个在 38.6.213.x，互不相同），同一用户名两次探测结果恒定（粘性成立）。真正的解释是代理侧**临时容量/并发限制**。判据：当时连 `1.1.1.1` 都不通，恢复后同一用户名一切正常 ⇒ 与用户名、DNS、目标站都无关 | `proxyManager`；下次遇到先等几分钟重测，别急着报「供应商没开通」 |
| 出口 IP 不是「海外就不可用」 | 能通的出口本身就是海外：64.81.112.31（东京）、154.40.45.35（香港）、38.6.213.x（西雅图），打国内站都正常。判断"是不是地理问题"要看**同一用户名对不同目标**的表现，而不是看 IP 归属 | — |
| 代理失败必须回落直连 + 按账号冷却 | 9 个号直连本来 200，被强制走代理后全部失败 = 自己制造的降级。`retryDirect` 当场用共享 client 重发（**必须用 GetBody 重建 body**，否则空 body 会被上游当参数错误）；`proxyFailCooldown=5min` 让后续请求直接走直连，不再撞建连超时，到期自动重试 | `client.retryDirect`、`proxyManager.inFailCooldown`/`usableFor`；测试 `TestProxyDialFailureFallsBackToDirect`、`TestProxyFailCooldownSkipsProxy` |
| 代理作用域默认只覆盖积分域 | 供应商往往只给部分用户名开通（实测 11 个号里只有 2 个能建隧道，其余 SOCKS5 码 3 = network unreachable）。全局启用会让另外 9 个号的**聊天**也断，而聊天直连本来是好的。`scope=points`（默认）只让 `/api/web/points/` 与 `/points/grant` 走代理 | `ProxyConfig.appliesTo`；测试 `TestProxyScopeDefaultsToPoints` |
| 日志要能直接对上「哪个出口出事」 | 启动时逐账号打印 `[proxy] 账号=X 来源=user:***@host:port 出口=IP`；失败时打一行 `[proxy] 账号=… 来源=… 出口=… METHOD /path -> HTTP 403`。密码一律脱敏；出口查不到显示 `?` 而不是编一个地址 | `LogProxyEgress`、`logProxiedFailure`、`ProxyRoute` |
| 请求账本要能对上「入口 → 出口」IP | `reqlog.Event` 记 `client_ip`（入口，受 `logging.request_client_info` 开关控制）与 `egress_ip`（出口：egress local 是账号绑定 IP，代理出口读已测缓存）；选号时写入、换号时覆盖成最后选到的号。**入口 IP 只信可信反代（回环/私网对端）的转发头**：`X-Real-IP` 优先（nginx 用 `$remote_addr` 覆盖写），没有时取 `X-Forwarded-For` 末段（`$proxy_add_x_forwarded_for` 是追加链，客户端自带的第一段可伪造——旧实现取第一段，随手带头就能改日志里的入口 IP）；头值必须是合法 IP，直连对端一律用 `RemoteAddr`。请求路径上只能调 `EgressIPFast`（只读不探测，代理模式下调 `EgressIP` 会同步回显请求拖慢记账）。面板请求记录「IP 出入口」列显示 `入口 → 出口`（未知显示 `?`），搜索按 IP 可命中 | `reqlog.Event`、`server.requestTrace.egressIP`/`egressIPOf`、`server.clientIP`/`trustedProxyIP`、`upstream.EgressIPFast`、`panel/app.js` 的 `ipRouteTag`；测试 `TestRequestLogRecordsIngressAndEgressIP`、`TestEgressIPFastIsReadOnly`、`TestClientIP` |
| 登录类错误以 HTTP 400 + 信封 code 返回 | 不能先看状态码，否则业务码被吞，面板只剩「http 400」看不懂 | `upstream.smsCall` / `smsBusinessError` |
| 上游 `visible:false` | 3 个 `raccoon-*` 全标 false，但可调用（默认模型 `raccoon-8c4485` 就是其中之一）。**不能按它过滤 /v1/models**，否则客户端看不到默认模型 | `server.ExcludeUpstreamHidden`（零值=全列）、`models.include_upstream_hidden` |
| `raccoon-chat-ml-5-5` | 不在目录里，但实测 HTTP 200；默认别名 `gpt-4o`/`claude-*` 指向它。模型页把它列为「目录外」 | `panel.models` 的 `orphans` |
| 前端 `$()` 是 `document.getElementById` | 写裸 id（`$('accBody')`），不带 `#`（与 workbuddy2api 面板同惯例）；`mobile.js` 复用同一全局 `$`。`api('overview')` 自动拼 `/panel/api/` 前缀并统一处理 401 → 密钥门。 | `panel/app.js` |
| 扣费口径 | **每请求最低 2 分**（16 token 也扣 2）；x1 约 **0.5 分/千 token**，按倍率线性缩放。实测 1,982 token(x1)=3 分、1,821 token(x0.2)=2 分 | `panel/app.js` 模型页 `#mdBilling` 计费口径文案；改这个数要同步 README |
| `raccoon-chat-ml-5-5` 计费 | 目录未公布倍率；1,990 token 扣 3 分，与 x1 的 `raccoon-8c4485` 一致 → 按 x1 估 | 模型页「目录外」行文案 |
| 思考吃光额度（不放大、输出输入对上） | 思考 token 算进 `max_tokens`：额度小时上游回 200 + 空正文 + `finish_reason=length` + `usage.completion_tokens=max_tokens`（实测 `max_tokens=1` 回 completion_tokens=1）。网关**原样透传 max_tokens**：不抬 2048、不自动加额到 8192 重试、不伪造 `reasoning_exhausted` 错误帧/错误响应；带 `finish_reason` 的空正文响应是合法响应，必须 200 返回（`Aggregate` 只在无 finish_reason 且无内容时判 `ErrEmptyStream`）。只有上游一帧都不吐且额度 <2048 才回 400 `reasoning_exhausted`，不罚号不换号 | `bodyfix.go`、`upstream/sse.go#Aggregate`/`finishStream`、`handler.go` 的 tinyBudget；测试 `TestReasoningBudgetIsNotInflated`、`TestSmallMaxTokensResponseMatchesRequest`、`TestSmallMaxTokensEmptyStreamNotBlamedOnAccount`、`TestAggregateFinishOnlyResponseIsValid` |
| 模型特性 | `sn-*` 全为思考型（一句「收到」烧 21-224 思考 token，首字 5.6-17.4s）；`raccoon-*` 不思考、16 token 结束、首字 14-27s。首字最快 `sn-glm-5-3` | `livecheck -all-models` |
| `temperature` 只认 1 | `sn-kimi-k3` 带 0.7 直接 HTTP 400 `invalid temperature: only 1 is allowed for this model`（2026-11-02 线上：16 条＝当天 57% 的失败，下游还把 400 当可重试，3 分钟连打 16 次）。温度对思考型模型不生效，出站**一律摘掉**，不做「哪些模型只认 1」的白名单 | `bodyfix.go` 的 `stripTemperature`，测试 `TestStripTemperature` |
| `max_completion_tokens` 也生效 | 2026-12-16 实测上游 chat 接口同时认 `max_tokens` 与 `max_completion_tokens`（等价；两者同给时 mct 优先：`max_tokens=100 & max_completion_tokens=1` → completion_tokens=1、finish=length；`max_tokens=1 & max_completion_tokens=100` → stop/comp=34）。`max_output_tokens` 在 chat 上被忽略（不算）。网关：chat 入口原样透传两字段；`/v1/messages`（标准 max_tokens）与 `/v1/responses`（标准 max_output_tokens）在标准字段缺席/null 时取 `max_completion_tokens` 折成出站 `max_tokens`，标准字段存在时优先 | `messages.go#messagesToChat`、`responses.go#responsesToChat`；测试 `TestMaxCompletionTokensTakesEffectAcrossEntrypoints` |
| `max_tokens` 不合法 | 三种文案都见过（2026-11-02 线上）：`Range of max_tokens should be [1, 131072]`、`max_tokens参数非法：限制数值范围[1,131072]`、`The request parameter max_tokens is invalid or missing`。合法范围内的值原样透传；上游 400 给出 `[lo, hi]` 时按报文收一次、同号重试，**下限只到 lo（通常 1），不抬到 2048**，不放大。区间随模型变（目录 `max_output_tokens=100000` 与校验上限不一致），别硬编码 | `bodyfix.go` 的 `clampMaxTokens`、`handler.go` 的 `clamped`；测试 `TestClampMaxTokens`、`TestChatClampsMaxTokensAndRetries` |
| 强制思考模型拒绝关闭思考（MiniMax 2013） | 2026-12-16 线上 sn-minimax-m4：客户端带 `reasoning_effort: "none"`（或 `thinking.type="disabled"`）被上游 400 `model "MiniMax-M4" requires adaptive thinking; reasoning effort none is not allowed (2013)`；当天 14:58~15:17 单客户端 732 条。MiniMax-M4 强制思考（省略字段 = adaptive / 默认 effort；`reasoning_effort=none` 与 `thinking.type=disabled` 均不合法）。网关在 `kind=client` 拒绝路径按文案修 body：删掉 `reasoning_effort`（值为 none 时）与 `thinking`（type=disabled 时），让上游用默认 adaptive 同号重试；low/max/adaptive/enabled 原样保留（不能误伤 DeepSeek-Flash 等支持关闭思考的模型）。不罚号不消耗换号预算，`changed=false` 收敛 | `bodyfix.go` 的 `fixReasoningParamFromError`、`handler.go`；测试 `TestFixReasoningParamFromError`、`TestChatFixesReasoningEffortNoneAndRetries` |
| 工具调用历史不一致（MiniMax 2013） | 2026-12-16 线上 sn-minimax-m4（Go 客户端）：MiniMax 对工具调用历史做严格一致性校验，实测 6 种 2013 `invalid params` 文案：`tool call id is invalid`（assistant.tool_calls[].id 与对应 tool.tool_call_id 不一致）、`tool call id is empty`（tool 侧缺 id）、`tool result's tool id(X) not found`（assistant 缺 id 或孤立 tool 消息）、`duplicate tool_call id: c1`（同一 assistant 消息里重复）、`tool call result does not follow tool call`（中间夹了别的消息 / 漏结果 / 顺序被拆）、`tool call and result not match`（数量不齐）。id 格式/长度不限（UUID、toolu_、中文、1000 字符都实测能过），只要求成对一致且每个 assistant.tool_calls 后紧跟配齐的 tool 消息。网关在 `kind=client` 拒绝路径按文案规整 body 重试：① 对齐 tool_call_id 到对应调用 id（紧邻 tool 按 id 精确配对优先，剩余数量相等时按顺序配，不等不猜；缺/重 id 沿用同位置 tool 消息 id 或生成 `call_xhx_<n>`）；② 结构对齐——被 user/assistant/system 隔开或落到后面的同 id tool 消息拉回 assistant 正后方、按调用顺序输出，夹层正文保留在后；③ 仍无结果的调用插入 `missingToolResultContent` 占位 tool 消息（明确告知模型结果缺失，不伪造工具输出），多余/孤立 tool 消息丢弃。不罚号不消耗换号预算，`changed=false` 收敛 | `bodyfix.go` 的 `fixToolCallHistory`、`handler.go` 的 bodyFixes 分支；测试 `TestFixToolCallHistory`、`TestChatRepairsToolCallIDsAndRetries`、`TestChatNormalizesToolCallHistoryAndRetries`、`TestChatFillsMissingToolResultAndRetries` |
| 无参工具省略 parameters（MiniMax 2013） | 2026-12-16 线上 sn-minimax-m4（Go 客户端）：OpenAI 契约允许无参工具省略 `parameters`（=空参数表），客户端确实这么发；MiniMax 回 400 `invalid params, function parameters is empty (2013)`（流式下 `parameters:null` 还回更含糊的 `invalid params, 400 (2013)`，`parameters:""` 同报 empty；`parameters:{}` 与完整空 schema 都 200）。网关在 `prepareChatBody` 出站前把 `tools[].function.parameters` 缺省/null/空串补成 `{"type":"object","properties":{}}`（语义等价、已带 schema 含 `{}` 不动），无需上游报错后重试；测试 `TestNormalizeToolParameters`、`TestChatNormalizesMissingToolParameters` | `bodyfix.go` 的 `normalizeToolParameters`、`prepareChatBody` |
| 采样参数只允许固定档位/不支持 | `sn-kimi-k3-1-pro` 实测约束：`top_p` 只允许 0.95，`presence_penalty` / `frequency_penalty` 只允许 0（2026-12-15/16 线上文案：`Parameter 'x'=… is not supported for kimi-k3 model.`、`` `top_p` only 0.95 is allowed ``、`top_p must be 0.95 for …`、`top_p must equal 0.95 for the selected model`、`presence_penalty is fixed to 0 …, got 0.3`、`invalid presence_penalty: only 0 is allowed`、`` `frequency_penalty` only 0 is allowed ``）；2026-12-16 单日 79 条 kimi 400 全砸在这上面。与 temperature 不同，这三个采样参数对普通模型仍生效，不主动摘；只在 `kind=client` 拒绝路径上按文案修 body（不支持→删字段、只允许/必须为 X→改成 X），白名单仅 `top_p`/`presence_penalty`/`frequency_penalty`，已合规/无该字段不重试；Kimi 会连续报多个参数，所以允许多次修正且**不消耗 MaxRotate 换号预算**（`attempt--` + `bodyFixes` 计数，上限 6 防死循环），不罚号 | `bodyfix.go` 的 `fixSamplingParamFromError`、`handler.go` 的 `bodyFixes`；测试 `TestFixSamplingParamFromError`、`TestChatFixesTopPAndRetries`、`TestChatFixesTopPOnlyAllowedAndRetries`、`TestChatFixesSamplingParamsSequentially` |
| 残值积分不锁 12h（`plan_low` + 选号余额过滤） | 2026-12-16 实测：10 个被 `plan_limit` 锁 12h 的号余额还有 15~99 分，直连上游发「只回复两个字：收到」全部 200；失败请求的 prompt 是 20k~388k tokens（预估消耗超余额）。上游额度校验**只看 prompt**（15 分余额 + `max_tokens=100000` 的小 prompt 请求也 200）。改动：① 选号 `pickForRequest` 传 `minCredits`（`requestMinCredits`→`estimateRequestCredits`：x0 非流式不限；x1 约 0.5 分/千 token，最低 2 分，×1.5 余量；token 估算 ASCII/4、非 ASCII 3 字节/3；目录未加载/模型未知按 x1 保守估；**流式另取 `max(预估, streamBalanceFloor=100)`**——实测上游 v2 流式有最低余额门槛：余额 15/88/99 的号发 9 token prompt 连 x0 限免模型都回 1000007，余额 1239 正常；非流式 v1 无此门槛）。已知余额（`Credits>0` 或 `CreditAt!=""`）低于预估的号跳过；**过滤后没有付得起的可用号时产品直接返回 `ErrInsufficientCredits`（对外 429 insufficient_quota），不再退回不限余额去撞上游**——那会把确定付不起的残值号逐个打上游 1000007、逐个冷却，最后请求仍是 429（2026-12-16 15:15~15:24 线上 `attempts=3, rotations=3` 连撞 3 个残值号）；会话粘性 `PickUID(uid, minCredits)` 同样跳过余额不足的绑定号（返回 ErrInsufficientCredits）；生图固定按 20 分过滤。② `pool.applyPenaltyLocked` `plan_limit`：余额 >2 分只做 5 分钟短冷却 `plan_low`（面板标「余额偏低」，不记 `PlanBaseline`）并换号；同时把这次付不起的门槛 `need` 记成 `State.PlanCap = max(need-1, 2)`（持久化）——短冷却到期后若余额刷新仍为同值，需求 >= need 的请求继续跳过它，避免同一个号反复冷却、反复失败；`NoteCredits` 仅在余额相对旧值增长（到账/充值）时清 PlanCap，同值刷新保留；<=2 分或未知才走 12h `plan_limit`（零余额基线兜底记 1，避免刷新到 300 被写死成基线永不解冻）。③ `pool.Restore` 把旧版残值（>2 分）的 12h `plan_limit` 冷却直接释放（部署重启即生效） | `server/credits.go`、`handler.pickForRequest`、`pool.ErrInsufficientCredits`/`affordLocked`/`pickLocked`/`applyPenaltyLocked`/`NoteCredits`、`pool.Restore`、`panel/app.js` 的 `coolKindLabel`；测试 `TestEstimateRequestCredits`、`TestChatRoutesAroundLowCreditAccounts`、`TestStreamingSkipsSubFloorBalanceAccounts`、`TestNoAffordableAccountFailsFastWithoutCoolingOrUpstreamCall`、`TestResidualPlanLimitUsesShortCooldown`、`TestResidualPlanLimitNotRetriedAfterCooldown`、`TestPlanLimitResidualBalanceShortsCooldown`、`TestPlanLimitResidualRecordsPlanCapAndSkipsRepeatedFailure`、`TestPlanCapOnlyBlocksRequestsAtOrAboveFailedNeed`、`TestPickSkipsAccountsWithInsufficientCredits`、`TestRestoreReleasesResidualPlanLimit` |
| 账号失败率口径 | client/none 只记 `last_error`，不进 Total/Fail/FailCount、不参与平均延迟、不降权。否则下游传错参数就把好号喂到 `DegradeThresh`，账号页成功率也失去意义（历史累计的 429/503 仍会留在数字里） | `pool.release`，测试 `TestClientErrorNotCountedAgainstAccount` |
| 生图端点 | `POST {llm}/images/gen`，OpenAI Images 形状；**只有 `prompt` 必填**（空值 400 `RelayImageForm.Prompt required`）；`size`/`quality` 生效；上游只回 `data[0].b64_json`，**无 url** | `upstream.GenerateImage`、`server.imageGenerations` |
| image 字段形态 | 三种都收：单张字符串 / 字符串数组 / `null`（= 无图）；元素可为 data URI 或**裸 base64**（含 URL-safe、缺 padding）。`/v1/images/edits` 收 multipart 与 JSON；multipart 下 `image`/`image[]` 可为**文件**或**base64 文本**（同名重复即数组），`mask` 同理。数组里有非字符串 → 400（不静默丢图） | `extractImageRefs`、`decodeImageRef`、`imageEdits` |
| 生图响应形态 | **默认回 url**（不传 `response_format` / 传 `null`/`None` → `data[0].url`，不附 b64）；`response_format=b64_json` → 只回 b64 且**不落盘**；配置 `images.response_format=both` → 两者都给。落盘失败或无存储 → 回落 b64 + 头 `X-XHX-Image-URL: unavailable`，绝不回 `url:null` | `server.resolveResponseFormat`、`attachImageURLs` |
| 图片落盘与回收 | 内容寻址 `<sha256前16字节>.<ext>`，`GET /v1/images/<name>` 免鉴权、`immutable` 缓存；超过 `images.max_total_mb`（默认 2048，0=不限）按 mtime 删最旧到 90%，**只删 `imageNameOK` 认得的文件**，节流 1 分钟 | `sweepImageDir` |
| 流式终态 | 上游在给 `finish_reason` 之前收流（含只有 `[DONE]`/EOF）**一律按截断**：已发过帧就补一帧 `{"error":…code=stream_interrupted}` + `[DONE]`，没发过帧就回 502；**绝不补 `stop`**（补了客户端会把半截答案写进上下文、半截工具参数拿去执行）。非流式聚合同样判 `finish_reason`，缺失直接 502。流内错误帧只允许四键（`message/type/param/code`），上游原文只进日志 | `sse.go` 的 `final` / `finishStream` / `publicStreamError`；测试 `TestStreamInterruptedWithoutFinish` 等四条 |
| 流内限流识别 | 上游流内错误 `{"code":200103,"message":"limiter_request_error","details":"request exceed max time…"}` 没有 HTTP 状态码，靠 `limiterSignal` 三个固定串认成 `soft_rate`；认不出来会被归成 `none`（不计失败、不冷却，面板全绿但实际在失败） | `client.go#limiterSignal`、`sse.go#classifyErrorText` |
| 生图 `model` 字段 | **完全被忽略**（2026-10-26 实测）：`gpt-image-2`、`gpt-image-2.5`、捏造名全 200，1024x1024 的 `image_tokens` 都是 196；响应体不回 `model`。别指望它切模型，也**别加模型名校验**：按端点路由，空串/别名/对话模型名/随手编的名字都出图（`TestImageEndpointIgnoresModelName`）。`images.model` 配置已删除——上游没有第二个模型可选；老配置里的键由 `deprecatedConfigKeys` 忽略并在保存时抹掉 | `upstream.ImageAliases` 注释、`cmd/server/config.go` |
| 生图 size | **两条约束**：①最长边 ≤ 3840（超了先跑 106s 再 400）；②总像素 ≤ 8,294,400 = 3840×2160（超了**不报错**，静默降级：3840x3840 → 2880x2880）。实测 `1024x1024`→196 tokens、`1536x1024`→158、`1792x1024`→139、`3840x2160`(4K)→371 | `upstream.ClampImageSize` 提前按两条约束等比压，响应头 `X-XHX-Image-Size` |
| 4K + quality | `3840x2160&quality=high` → 13342 image_tokens（默认档 371，36 倍）、136s、1806KB；quality 对耗时几乎无影响 | 同上 |
| 生图默认值 | `size` 省略 → 上游给 **1254x1254**（229 tokens）；`size=auto` → **1024x1024**（196）——两者不一样。`quality` 省略恒为 `low` | `probe_4k.py ""` / `size=auto` |
| 生图并发 | 单账号 **10 上限**（与对话共用配额；⚠️ 2026-11-01 对话侧复测已降到 **5**，生图是否同步收紧未复测，按 5 规划更安全）：4 并发 4/4（167s）、8 并发 8/8（100s）、12 并发 10/12（2 个 429）。429 正文 `code 200103 limiter_request_error`、`retry after:0s`、0.1s 立即返回；**等 1s 重试 12/12 全成功** → `serveImage` 原地等 2s 重试，不换号不罚号 | `imageRateRetryDelay`、`pool.max_in_flight` |
| 生图混跑 | 8 生图 + 4 对话（同账号、对话延后 1s）12 个全过 → 429 看瞬时峰值，不是严格在途计数 | `img_mixed.py` |
| 生图全形态（线上） | 9 形态全过：文生图 1024/别名/`quality=high`/4K/超限压缩、图生图 multipart/mask/JSON 内联/多图。耗时 **49-267s**（267s 是 4096x4096 被压到 2880 后），故 `images.timeout_seconds` 默认提到 **600**。图生图确认真用输入图（蓝圆保留、方块按 prompt 由红改金）。tokens：文生图 220 / 图生图 1232 / 双图 2258 / high 7036 | `deploy/ai-prod`、`image_forms_e2e.py` |
| 生图计费（2026-10-27 受控复测） | 直连上游 66.3s/196 image_tokens、经网关 49.7s/213 tok，两个号余额**与 bill_id 集合均无变化** ⇒ **生图通道本身不扣分**。但**客户端 agent 画图会扣**（`任务消耗 · <会话标题>`，实测 -2/-4/-9）：那是 agent 的 LLM 轮次在花钱，不是生图。查扣费必须按 bill_id 求差集，只看余额会把别的客户端算到自己头上 | `/tmp/billprobe.py`、`/tmp/billdirect.py` |
| 图片模型组 | LiteLLM 侧是 `raccoon-image-gen`，fallback 为 `raccoon-4eb26a`/`raccoon-0c119c`/`raccoon-ecc5fd`；**`model_catalog` 不列图片模型**，所以网关合成 `raccoon-image-gen` 暴露给客户端 | `upstream.ImageModelID`、`/v1/models` |
| 生图别名 | `gpt-image-1/1-mini/2/2.5`、`dall-e-2/3` 默认全接受并出现在 `/v1/models`（`alias_of` 指回合成 id）；只为让硬编码这些名字的客户端能选中，不改实际模型。`images.aliases: []` 关掉（热改） | `upstream.ImageModelIDs`、`livecfg.Snapshot.ImageAliases` |
| **生图模型身份（C2PA 铁证）** | 上游是 **gpt-image-2**，**没有 Seedream、也没有商汤自家 U1 Pro**。19 张产物里 11 张盖章 `Azure OpenAI ImageGen`（Microsoft invismark + Microsoft SCD 证书链），5 张盖 `API` / 版本 `gpt-image-2` / `OpenAI Media Service API` / 签名主体 `OpenAI OpCo, LLC`（SSL.com C2PA ICA + OpenAI TSA 时间戳）。签名证书是厂商私钥，第三方模型伪造不了 | `data/images/*.png` 的 `caBX` 清单 |
| 两条渠道可辨形 | `Azure OpenAI` 恒为 `caBX` + **65536 字节分块 IDAT**；`OpenAI 直连` 恒为 `caBX` + **单 IDAT**（整块 1-2MB）。**无 C2PA 的 3 张全是单 IDAT** ⇒ 同源剥了签名块、图像未转码（JPEG 8x8 网格痕迹 0.93-1.14 ≈ 无），不是第三家模型 | 同上 |
| 生图尺寸是 OpenAI 规格 | `1536x1024`/`1024x1536` 原样返回（158 image_tokens）、`1024x1024` 196、不传 size → **1402x1122**（不再固定 1254x1254，上游自选比例）；`2048x2048` 直接 500。Seedream 的 2K/4K 固定档在这里不存在（4096² 会被压到 2880² 才是 gpt-image 的行为） | 尺寸矩阵实测 2026-10-27 |
| C2PA 取证位置 | C2PA 在 `caBX` 块，**位置在 IDAT 之前**；只扫到 IDAT 就收工会误判成「无元数据」（踩过：把 6 张带签的图判成无签名） | 扫块要走到 `IEND` |
| 生图耗时与容量 | 单张 20-200s；**与对话并发会抢账号容量**（实测生图 + raccoon-8c4485 并发 → 对话 180s 超时） | `images.timeout_seconds`（默认 300）、超时不换号 |
| 客户端生图是「可配置 OpenAI 端点」 | 桌面端内置预设指向 `${origin}/api/web/llm/v2/images/gen`，配置项 `{type:remote, endpoint, apiKey, model, timeout}`；说明**客户端把生图当 OpenAI 兼容接口用** | `build/electron/main/client/settings/builtinServiceSettings.js` |
| **非流式改走上游流式并聚合（`upstream.nonstream_via_stream`，2026-12-16 21:15 需求）** | 背景：`sn-minimax-m4` 非流式长思考输出（completion p50 9.8k、p90 19.9k、max 32.8k；实测 ~74.5 token/s）耗时与字数线性，32k≈430s+，而非流式上游要整段生成完才回响应头 → 超过 `header_timeout_seconds`（180→300s 后仍 504：19:29–21:15 有 100 次 504，占非流式 minimax ~13.8%，均匀分布在 31 个出口 IP）。实现：`upstream.nonstream_via_stream`（模型 id 列表，默认空=关，热改进 `livecfg.Snapshot.NonstreamViaStream`）；handler `chatCompletions` 里 `viaStream = !outboundStream && nonstreamViaStream(model)`，`upstreamStream = outboundStream || viaStream`，`withStreamTrue(body)` 造出站副本置 `stream:true` 发 v2（原 `body` 不动供重试修参），选号/`requestMinCredits`/`ChatStreamMode` 按 `upstreamStream`（v2 流式面：200109 冷却排除、`v2_max_in_flight` 并发槽、流式三级排序）；**v2 token 预算只针对客户端流式（`outboundStream`）**：非流式 `viaStream` 走 `PickUIDV2NoBudget`/`PickWaitV2NoBudget`（`Lease.v2Budget=false`），不判定、不拒绝、不预扣也不回补（`ChargeV2` no-op）——2026-12-16 23:28 线上实测 `sn-minimax-m4` 非流式被 `v2_budget` 429 了 248 条后收紧；task 兜底仍只对客户端流式。注意：名单里的模型非流式改为进入 v2 流式面（200109 冷却/`v2_max_in_flight` 生效、会扣积分），但不占 v2 token 预算；不是名单的模型仍走 v1 普通 JSON 不变 | `livecfg.Snapshot.NonstreamViaStream`、`handler.nonstreamViaStream`/`withStreamTrue`/`chatCompletions`、`cmd/server/config.go`；测试 `TestNonstreamViaStreamAggregatesUpstreamSSE`、`TestNonstreamViaStreamOffByDefault`、`TestApplyHotConfigPushesNonstreamViaStream` |
| 上游并发限制 | v1（非流式）单号在途上限默认 **10**（2026-12-17 用户决定放开：非流式走 /llm/v1、不碰 200109，且大部分流量是 v1；2026-10-26 实测单号 10 并发 10/10 成功、12 起才 429；旧默认 5 来自 2026-11-01 复测 c=6→5/6）。**与 v2 分开计数**：`State.V1InFlight` 对 `MaxInFlight`，`State.V2InFlight` 对 `V2MaxInFlight`，互不占槽。另有第二条闸：累计请求频率打满后**全模型** 429，≥30 分钟才解 | `pool.max_in_flight` 默认 10、`pool.queue_wait` 2s、`Pool.PickWait` |
| 扫码落地页 `/login/mp` 404 | 轮询端点还在（任意 code 回 pending），二维码改由上游生成；当前实现不可用 | 面板有提示；等逆向出新路径再修 |
| `X-RACCOON-Title` | 会写进积分流水 `event_name`（「任务消耗 · <title>」），可用来逐笔对账 | `upstream.ChatStream` |
| 一次 16 token 对话扣 2 分 | 倍率按模型（raccoon x1 / glm-5-3 x0.75 / glm-5-3-flash x0.2） | 面板模型页展示 |
| 限免模型 x0 | `sn-sensenova-6-8-flash` 等实测不扣积分（限免至 10-31） | 模型页标「免费」 |
| **429 不是 IP 维度** | 同一账号从两个出口 IP（`210.121.44.245` / `117.88.13.53`）各发 6 个请求，**全部 200**；51 并发集中打时 429 率反而只有 0.6%（31–38 在途 0.6%、39–46 在途 6.3%）。限流绑**账号**，不绑 IP——别用换代理/换机解决 | 2026-10-30 实测，`/tmp/xhxprobe.py` |
| **429 是秒级恢复的瞬时闸** | 被判「第 7 级退避、冷却 1.1h」的账号**直接打上游仍然 200**。原实现「429 → 账号级指数退避 60s→2h」把一次抖动放大成整池锁死：831 次 429 全是换号重试（attempts≥2），每次罚 2–3 个号，最终 7812 条 503（75%）。现改为**首次 429 原地等 2s 重试、不罚号不换号**，第 2 次才短冷却；基数 15s、封顶 5min | `server/handler.go` 的 `chatRateRetryDelay`、`pool.normalizeConfig`、`TestRotateOn429` / `TestRepeated429CoolsDown` / `TestSoftRateDefaultsAreMinutes` |
| **200109 是账号级风控锁，不是限流** | 2026-12-15 实测：v2 所有模型 HTTP 429 `{"code":200109,"message":"检测到异常调用或非官方客户端访问…"}`，换模型/换出口 IP/官方 1.3.2 客户端同号一样被锁，约 7 小时自动解；重试不会自愈、还可能加重。现单独归 `risk_lock`（`ErrRiskLock`，不再混进 `soft_rate`）：**不原地 2s 重试、不走 task 兜底**，风控冷却 **6h 起指数退避封顶 12h** 并换号（2026-12-16 复盘后从 30m/8h 调高：实测锁期约 7h，30m 基数会在锁期内把号放回 v2 重撞，36 个锁号里 24 个被重撞过、20 个 lvl2 / 4 个 lvl3）。**冷却只暂停流式（v2）选号，非流式（v1）仍可选**：实测 200109 只出现在 v2（2026-12-15/16 两天 487 次全部 `stream=true`，13,653 条非流式 0 命中），同账号非流式照常 200 且不扣分（2026-12-16 用户决定不再整号踢出）；`pool.availableLocked(uid, now, stream)` 分通道，只有非流式也撞过 200109（`State.RiskLockAll`，v1 命中时置位）才整号退出。守住冷却不被非流式流量提前解除：非流式成功只记统计不清冷却/等级（`hardActive`），非流式路径上的 gateway/soft_rate/busy/not_found/plan_limit 等错误不覆盖冷却槽（`applyPenaltyLocked` 的 `keepRisk`），`server` 连续失败仍写 `BreakerUntil` 熔断、`session_dead` 满 3 次仍自动禁用；`RiskLockAll`/`RiskBase` 随冷却过期/Revive/人工启用/Restore 清理；`State.RiskBase`（`risk_base:"6h"`）标出「该风控冷却按 6h 基数写入」，`Restore` 只对无标记且 note 不是 6.0h/12.0h、剩余不超过旧版 8h 封顶的旧基数记录按等级补足（lvl1→6h、lvl≥2→12h），其余一律原样保留——不再靠「剩余 < 3h」猜新旧（那会把 12h 冷却快到期误判成旧尾巴重新补满 12h，线上曾显示「重启时按 12.0h 冷却补足」） | `upstream` 的 `riskLockSignal`/`Classify`/`classifyErrorText`、`pool.availableLocked`/`pool.release`/`pool.applyPenaltyLocked`、`handler.shouldRotate`/`errorResponse`；测试 `TestRiskLockCoolsAccountAndRotatesWithoutInPlaceRetry`、`TestRiskLockSkipsTaskFallbackAndFixedPublicError`、`TestRiskLockLongCooldownAndBackoff`、`TestRiskLockOnlyBlocksStreamPicks`、`TestRiskLockOnNonStreamBlocksAllPicks`、`TestRiskLockedAccountStillServesNonStream`、`TestRiskLockedAccountNonStreamFailureKeepsStreamLock` |
| **200109 复盘（2026-12-16 线上 8098992）**：两个放大器 | ① 并发在途成功会抹掉风控冷却：16:10:38 该号 200109 写 30m 冷却后，16:10:13 就在途的同号请求 16:10:49 成功返回，`ReleaseSuccess` 把 `CooldownUntil`/`RiskLockLevel` 一起清零，30 秒后（16:11:08）锁定号又被选中撞第二次 200109、退避永远回到第 1 级。现 `pool.release(nil)` 只在冷却已过期或非硬冷却时才清惩罚：`risk_lock`/`plan_limit`/`plan_low` 生效期间成功只记统计、保留冷却与 `RiskLockLevel`（`PlanCap` 本来只在余额增加时清）。② 出站身份自报家门：默认 UA 是 `xhx2api/1.0`、`x-client-version` 还是 v1.1.0（官方 1.3.2），对话请求也不带 `X-Client-Device-ID`/`X-Request-Id`。现默认 UA 复刻官方 1.3.2 Electron UA（Windows 段，与 `desktop-windows-x64` 一致、版本号跟随 `x-client-version`）、默认 `DefaultClientVersion=v1.3.2`；`chatStreamAt` 在账号有 `ClientDeviceID` 时带绑定时的同一份 `X-Client-Device-ID`，并每次生成 `X-Request-Id`（官方 1.3.2 请求封装层统一注入）。遗留风险信号（未改）：非流式仍走 `/llm/v1`（官方 1.3.2 app.asar 里 0 处调用 v1 且 v1 不扣分，属于与官方客户端不一致的「异常调用」特征，改回 v2 会开始扣积分） | `pool.release`、`upstream.currentUA`/`DefaultClientVersion`/`chatStreamAt`；测试 `TestConcurrentSuccessDoesNotClearActiveRiskLock`、`TestConcurrentSuccessDoesNotClearActivePlanCooldown`、`TestChatSendsOfficialDesktopIdentity` |
| **v1/v2 在途上限分开计数（2026-12-17 用户要求）** | `pool.v2_max_in_flight`（默认 2）管 v2 面（客户端流式 + `nonstream_via_stream`），`pool.max_in_flight`（默认改为 **10**）管 v1 非流式 + 生图：`State.V1InFlight`（新增，不落盘）与 `State.V2InFlight` 各自计数，`pickLocked`/`pickUID` 只按本通道上限过滤（v2 看 `V2InFlight >= V2MaxInFlight`，v1 看 `V1InFlight >= MaxInFlight`），互不占槽——v1 打满不挡 v2，v2 在途不占 v1 名额。`PickUID`（v1 粘性）也补上 v1 上限检查，满槽返回 `ErrNoCapacity` 交回普通选号（与 `PickUIDV2` 一致，不再绕过上限）。全池某通道槽位满时 `requireUnder`（PickWait/PickWaitV2）返回 `ErrNoCapacity` 等 `queue_wait`，超时软回退多排一个；release 在 early return 前按 `stream=l.v2` 分别递减 V1InFlight/V2InFlight；`Restore` 归零；`Entry` 暴露 `v1_in_flight`/`v2_in_flight`（附在 `in_flight` 总数旁）。`pool.max_in_flight` 默认 10 进 config/example/面板提示/README | `pool.Config.MaxInFlight`/`V2MaxInFlight`、`pool.pickLocked`/`pickUID`/`release`、`State.V1InFlight`/`V2InFlight`；测试 `TestV1InFlightLimitSeparateFromV2`、`TestMaxInFlightConfigDefault`、`TestV2MaxInFlightCapsStreamConcurrency`、`TestV2MaxInFlightDoesNotBlockV1`、`TestV2MaxInFlightConfigDefault` |
| **单账号 v2 token 预算（P0-1，2026-12-16 风控规避）** | 200109 账号级风控锁与单号 v2 吞吐强相关（被锁 4 号 96k~134k token/分钟全在前 4 名；只跑 v1 的 10 个残值号 0 锁定），网关侧按令牌桶给每个号 v2 限速：`pool.v2_tokens_per_min`（默认 40000，`0`=关；热改）、`pool.v2_budget_reject`（默认 false=全池耗尽软回退放行并记 Overdrafts；true=对外 429 `rate_limit_exceeded`「网关流式通道本分钟额度已用尽…」）。只在流式选号 `PickV2/PickWaitV2/PickUIDV2` 过滤预算（`pool/budget.go`，桶不落盘），溢出到有预算的号；**只针对客户端流式**：非流式改走上游流式（`nonstream_via_stream`）走无预算版 `PickUIDV2NoBudget`/`PickWaitV2NoBudget`（仍是 v2 面，但不判定/不拒绝/不扣减，2026-12-16 23:28 线上非流式被 429 后收紧）；v1 非流式与生图走 `Pick/PickWait/PickUID` 不扣。请求发出时按 `len(body)/4` 预扣（`Lease.ChargeV2`，让并发的选号立刻看到），拿到 usage 在 serveStream 里按「实际-估算」回补；上游报错时退还预扣。`ErrV2Budget`→`v2_budget` 分类，固定公开文案；不罚号不冷却。遗留：目前默认预算 40000、默认软回退（不拒绝），所以全池超载时仍可能越过预算——要真正压住需把 `v2_budget_reject` 打开或加号 | `pool/budget.go`、`pool.pickLocked/PickV2/PickWaitV2/PickUIDV2`、`handler.go`（`estimateTokens`/`ChargeV2`/`serveStream`）、`cmd/server/config.go`；测试 `TestV2Budget*`、`TestV2BudgetConfigDefaultsAndZero`、`TestV2BudgetShapesStreamTraffic`、`TestV2BudgetSoftFallbackKeepsServing` |
| **流式（v2）选号三级排序（2026-12-16 用户指定）** | 流式请求选号按字典序最小 `(在途并发, 当天调用次数, 当天 token 总量)`，完全并列才轮转（`pool.pickStreamBalanced`）；非流式 v1 与生图维持原策略不变。当天统计 `State.DailyDate/DailyRequests/DailyTokens`：只在租约真实服务完一次请求时累计（`Lease.NoteUsage(tokens)` 在成功收尾的 `ReleaseSuccess` 之前调用，handler 流式/非流式两处都调；重试循环里「先释放再修参数/换号重试」的 `ReleaseSuccess` 不调 NoteUsage，因此不计入当天）。`DailyDate` 按本地时区 YYYY-MM-DD 惰性归零（选号 `ensureDayLocked` 与 `Restore`）。`Entry` 暴露 `daily_requests`/`daily_tokens` 供面板/接口观测 | `pool.pickStreamBalanced`、`pool.Lease.NoteUsage`、`pool.release`、`pool.state.go`、`handler.go`；测试 `TestStreamPickOrderInflightThenDaily`、`TestStreamPickTiesRoundRobin`、`TestDailyUsageRecordedOnlyOnServedRelease`、`TestDailyCountersResetAcrossDays`、`TestStreamSchedulingBalancesDailyUsage` |
| `image` 的 URL 载体 | 图像协议把 URL / data URI / 裸 base64 都列为合法字符串载体；上游 `/images/edits` 只吃 multipart 字节，所以 URL 只能由网关下载后内联。**不能用「拒收 URL」当防护**——那是把契约砍掉而不是解决问题 | `server/images_fetch.go`、`server.decodeImageData` |
| SSRF 守卫必须是**解析→校验→直连 IP** | 「先 LookupIP 校验、再让 Transport 自己解析」是两次独立 DNS：TTL=0 时第一次答公网、第二次答 127.0.0.1（rebinding）。把解析收进 `DialContext`，实际 connect 的目标才是被校验过的 IP。另：`Transport.Proxy` 必须显式 nil——走代理时拨的是代理地址，目标藏在 CONNECT 里，校验被整体绕过 | `imageRefDialContext`、`newImageRefTransport` |
| 自家图片的 URL 直读盘 | 默认配置下「拿上一张的 url 继续改」是最高频用法，走 HTTP 等于自己请求自己（过 nginx + 鉴权 + 几 MB 往返）。匹配 `public_base`/按请求推导的 base + `/v1/images/<name>` 就直接读盘；前缀命中但文件不在时报「已回收」，不回落网络 | `Handler.localImageRef`、测试 `TestEditsReadsOwnImageURLFromDisk` |
| 输入图要卡**总量**，不只单张 | URL 把成本从「客户端上传多少」变成「服务端拉多少」：16 个链接的请求体 1KB，代价全在网关。16×20MB 会全进内存再拼 multipart，且超过上游/nginx 的 64MiB | `maxImageTotalBytes`（48MiB）、`checkImageBudget` |
| generations **不收** `image` | OpenAI 的 generations 参数表里没有 image；上游 `/images/gen` 收到它会**静默忽略**（image_tokens=0、出无关新图）。网关「有图就偷偷转 edits」是只有自己知道的扩展——客户端以为走标准路径、语义已变。默认 400 指向 edits，老用法用 `images.generations_accepts_image` 恢复 | `Handler.imageGenerations`、`TestGenerationsRejectsImagePointsToEdits` |
| 非流式走 v1、流式留 v2 | 2026-12-15 实测：账号被 200109 锁在 v2 期间，同源 `.../llm/v1/chat/completions` 的**非流式**不受锁影响、不扣积分，OpenAI 形状齐全（tools/usage/reasoning_content 正常）；但 v1 的 SSE 是坏的（200 只回一帧 `invalid upstream stream response`）。故网关按请求体 `stream` 字段选路：非流式把基址 `/v2` 换成 `/v1`，流式仍在 v2。v1 同样受 10 次/秒账号级限流 | `upstream.chatURL`；测试 `TestChatStreamRoutesNonStreamToV1`、`TestChatRoutesNonStreamToV1StreamToV2` |
| 本地多 IP 出口（egress.mode=local） | 对齐 ips-3 的 todayai2api：一个账号固定一个本机公网 IP（`net.Dialer.LocalAddr`），按**最少负载**均匀分配、已有绑定粘性保留，绑定表落盘 `data/egress.json`（重启不变）；`mode=local` 时**优先于 proxy** 且不分 scope（一个请求只能从一个源地址出去）。容器必须 `network_mode: host`，否则绑不上宿主机公网 IP。绑源地址失败复用 `proxyDialError` → gateway + 回落直连（不罚号）。日志前缀 `[egress]`，`ProxyRoute` 打 `来源=local:IP 出口=IP` | `upstream/localEgress`（egress.go）、`Client.SetEgress`/`SyncEgressAccounts`、`pool.SetChangeHook`、`cmd/server/main.go` 的 `egressConfigOf`；测试 `TestLocalEgressAssignsEvenly`、`TestLocalEgressBindsLocalAddr`、`TestLocalEgressDialFailureFallsBackToDirect`、`TestParseConfigEgress` |
| 流式 v2 失败 → task SSE 兜底 | 网页工作台 agent 通道（`POST /api/web/office/v3/agent/sessions` → `/sessions/{sid}/chat`，`stage:"generated"` 是逐字增量）走另一套服务，v2 通道自身瞬时限流/故障时仍可用。网关在流式请求 v2 首字节前失败且属 soft_rate/server/gateway/busy/not_found 时（200109 账号级风控锁归 `risk_lock`，不在此列：那是锁账号不是通道故障，长冷却换号），把 agent SSE 翻成标准 OpenAI chunk 帧继续走 `serveStream`（同账号一次；成功不罚号，避免 v2 的软冷却把紧随其后的非流式 v1 也挡住）。限制：每账号仅 1 个 running task（客户端内排队串行化）；客户端断开上游不会停任务，必须 Close 时显式 `POST .../stop`；按任务时长扣积分、无 usage/思考、固定 agent 模型 | `upstream/task.go`、`handler.go` 的 `streamTaskFallbackEligible`；测试 `TestTaskStreamTranslatesAgentSSE`、`TestTaskStreamCloseStopsUnfinishedSession`、`TestStreamFallsBackToTaskWhenV2Locked` |
| SSE 预读首帧后只能拿 `reader.Buffered()` 的字节，禁止 `io.ReadAll` | `peekFrame` 原来用 `io.ReadAll(reader)` 收尾「剩下的字节」，实际会一路读到上游 EOF：上游是边生成边吐帧的长流，等于等整段生成结束才让 `ChatStream` 返回，流式退化成攒完一次性下发，客户端首字=总耗时（2026-12-15 线上 sn-minimax-m4 流式 26.6s/26.6s，实测 `peekFrame` 首帧后仍阻塞到流结束）。只能重放 bufio 已缓冲的字节（`reader.Buffered()` + `io.ReadFull`），绝不越过 buffer 再读 src | `upstream/wire.go` 的 `peekFrame`；测试 `TestPeekFrameDoesNotWaitForStreamEnd`、`TestGatewayStreamsFirstFrameBeforeUpstreamEnds` |
| 思考档位字段是顶层 `raccoon_thinking_level` | 上游目录 `params.raccoon_thinking` 声明每模型 `supported`/`display_levels`（`level_1`…`level_5`，最高档 label=Max）/`default_level`：`sn-deepseek-v4-1-flash-1214/1017` 默认 `off`、多数默认 `level_1`（minimax-m4 还 `can_disable:false`）。2026-12-15 实测 `raccoon_thinking_level:"level_5"` 给「收到」出 14 个 `reasoning_content` 帧，而 `raccoon_thinking:"level_5"` 无效。2026-12-16 起网关**不再默认注入最高档**（对齐官网调用方式：官网客户端默认不传，由上游按 `default_level` 决定）；客户端显式传的档位原样转发；目录解析字段保留 | `upstream/models.go` 的 `thinkingSpec`；`handler.go#chatCompletions`；测试 `TestParseCatalogThinkingSpec`、`TestGatewayDoesNotInjectThinkingLevel` |

回归测试：`internal/upstream/upstream_test.go` 的 `TestClassify`（含 500+参数错误用例）与
`TestAggregateFinishOnlyResponseIsValid`、`internal/server/bodyfix_test.go` 的
`TestClampMaxTokens`、`internal/server/e2e_test.go` 的 `TestReasoningBudgetIsNotInflated`。

## 内嵌浏览器与手动过安全验证（2026-12-16）

自动无头浏览器过滑块会遇到风控升级（滑块不弹 / 轨迹不被接受 / 上游判 `captcha_invalid`），
这时不能再空转重试，也不能直接判死：在面板里内置一个 CDP 远程浏览器，让用户在实时画面里
亲手拖滑块；「浏览器授权」页也改走同一个内嵌浏览器（可在画面里登录、过滑块，授权回调仍走
原有 `/auth/callback` → `DeviceLogin`）。设计对齐 login-adapter 的远程浏览器：单会话、
10 分钟上限、一次性 ticket、断线 90 秒宽限；客户端到网关是 WebSocket（JPEG 二进制帧 +
JSON 事件/输入命令）。

| 事实 | 结论 | 落点 |
|---|---|---|
| 引擎边界（站点无关） | 起始 URL / 页面脚本 / 完成轮询 / 提交回调都以 `remotebrowser.Options` 传入，引擎不认识站点；发送帧的 `ListenTarget` 回调里**绝不能**调 `chromedp.Run`（会死锁），帧只存最新一张、screencast ack 只入队由驱动循环发 | `internal/remotebrowser/{manager,driver,ws}.go` |
| chromedp 第一次 `Run` 不能带可取消 ctx | 第一次 `chromedp.Run(tabCtx)` 把浏览器/target 的事件循环绑在 ctx 上；若第一次就用 `context.WithTimeout` 子 ctx 导航，超时 cancel 会把 target 停掉（实测现象：`注入页面脚本失败: context canceled`）。必须先无动作 `chromedp.Run(tabCtx)` 初始化，再对导航用子 ctx 限时 | `remotebrowser/driver.go#serve` |
| 人工滑块 harness | 复用每日领取同一套阿里云验证码 2.0 场景：真实站点页注入 `#capbtn`/`#cap` + SDK + `initAliyunCaptcha`，首次 `captchaVerifyCallback` 固定返回 false 逼出滑块；就绪后用**真实 CDP 鼠标事件**点 `#capbtn`（JS `.click()` 不是可信手势）；用户拖过后的第二次回调把 `captchaVerifyParam` 写进 `window.__param`，PollScript 只回传 `{done,error,data:{param}}`，票据不进日志 | `internal/captcha/harness.go`；实测 `TestCaptchaHarnessLive`（`XHX_CAPTCHA_LIVE=1`，4.8s 弹出 `#aliyunCaptcha-sliding-slider`） |
| 会话纪律与安全 | 全局单会话（`Manager.active`）；`Key` 标示同一目标（`daily_claim:<uid>` / `url:<url>`），同 Key 活跃会话可 `Reattach` 重新签票（面板刷新后接回），不同 Key 返回 `ErrSessionBusy`；同一会话只允许一个 WS 连接；ticket 60 秒一次性；WS 路由用 ticket 鉴权（不套 api_key 中间件）；`browser/start` 的 `url` 只允许上游站点 host（`allowedBrowserURL`，不把它变成任意 URL 代理） | `Manager`、`panel.browserStart`；测试 `TestTicketOneTimeAndExpiry`、`TestReattachOnlySameKey`、`TestAttachSingleConnectionAndClosed`、`TestWSHandlerProtocol`、`TestBrowserAllowedURLOnlyUpstreamOrigin` |
| 每日 300 手动闭环 | `tryDailyClaim` 在验证码铸造失败（`manualCaptchaError`，排除找不到 Chrome 的配置错误）或提交命中 `captcha_invalid` 时把结果标 `manual`：`noteManualClaim(uid, reason)` 记进 `manualNeed`（按当天有效，`ManualClaimPending()` → `overview.scheduler.manual_claim`），`CheckinOutcome.Status = "manual"`；批量任务里 `manual` 仍计入 `Failed` 并单独计 `JobResult.Manual`。面板点「过验证 / 手动过验证」→ `POST /panel/api/browser/start {kind:"daily_claim",uid}` → `scheduler.BeginManualClaim` 租约；OnDone 回传 param 调 `scheduler.ManualDailyClaim`（prepare → submit；`captcha_invalid`/`claim_token_invalid` 返回 retry=true 让驱动重载页面再拖一次）；成功写 `MarkCheckedIn`、`dailyProgress done`、清 `manualNeed`、`pool.NoteCheckedIn`、刷新余额。也接受手动打开但今日已领 / 未开启时直接 409 不开浏览器 | `scheduler/manual.go`、`scheduler.go`、`panel/browser.go`；测试 `TestCheckinManualWhenCaptchaMintFails`、`TestCheckinManualWhenCaptchaRejected`、`TestManualDailyClaimSuccess`、`TestManualDailyClaimRetriesOnCaptchaInvalid`、`TestBrowserStartDailyClaimAlreadyClaimed` |
| 验证码浏览器闸门（防并发/排队，手动优先） | `BeginManualClaim(ctx, uid)` 占 `beginClaim(uid)` + `mintSlot` + `manualBusy`（CAS，已有手动会话回 `ErrManualSessionBusy`）。**手动优先于自动**：线上 2026-12-16 22:41 实测部署后 `pointsAutoAll` 启动即跑，自动铸造在「节流等待 + 最多 3 轮重试」里长期占着闸门，用户点「过验证」直接撞「验证码浏览器正忙」→ 现在 `BeginManualClaim` 置 `manualBusy` 后调 `cancelAutoMint()`（`Scheduler.mintCancel` = 当前自动铸造的 cancel，覆盖节流等待与 `mintCaptchaParam` 整个周期），再每 50ms 轮询等 `mintSlot` 释放（面板传 25s ctx；前端 `browser/start` timeoutMs 45000），超时回滚 `manualBusy`/单号锁。`mintCaptchaPaced` 拿闸门改为 50ms 轮询：排队前/拿到后都复查 `manualBusy`，被抢占返回 `errManualCaptchaBusy`（`tryDailyClaim` 转 `pending` 不记失败、`pointsAutoAll` 只记明细）；`ManualClaimLease.Release` 幂等，先清 `manualBusy` 再还闸门（避免刚唤醒的自动铸造复议误判），并把 `lastMint` 设为当前时间。面板切账号点另一个号「过验证」会先 `remote.Stop` 上一个 `daily_claim` 会话（单会话引擎） | `scheduler.go#mintCaptchaPaced/cancelAutoMint`、`scheduler/manual.go`、`panel/browser.go`；测试 `TestManualClaimBlocksAutoMintAndSingleSession`、`TestManualClaimPreemptsAutoMint`、`TestManualClaimPreemptsPacingWait`、`TestManualClaimWaiterBeatsQueuedAuto`、`TestManualClaimWaitTimesOutCleanly` |
| 面板/前端协议 | `POST /panel/api/browser/start`（`{kind,uid?,url?,title?}` → `session_id/ticket/ws/meta/expires_in`）、`GET /panel/api/browser/ws?ticket=`、`POST /panel/api/browser/stop`；WS 服务端发 `state/live|closed|error`、`notice`、`result` + 二进制 JPEG，客户端发 `mouse/wheel/text/key/reload/back/stop` 命令；前端弹层 `#browserVeil`（`#browserCanvas` 1280×800，坐标按 `meta` 等比映射，pointer 事件+拖拽 `buttons=1`、滚轮、键盘/粘贴/中文 `compositionend`、rAF 合帧）；结果成功自动关闭并刷新 overview/points | `panel.go` 路由、`browser.go`、`index.html`、`app.js` 的 `openBrowser/closeBrowser/openManualClaim/bindBrowserInput` |
| nginx 必须放行 WS | `deploy/{ai-prod,ips-3}/nginx/xhx2api-proxy.inc` 加 `proxy_set_header Upgrade $http_upgrade; proxy_set_header Connection $http_connection;`（不用 `$connection_upgrade`：依赖 http 块 map，宝塔主配置未必有会让 `nginx -t` 失败）；CSP 的 `connect-src 'self'` 已覆盖同源 ws/wss（实测无头 Chrome 连接成功，无需额外放行域） | 两个 proxy.inc；实测见下 |
| 面板验证 | `node --check internal/panel/app.js` + 真实无头 Chrome：暗/亮两套 `--surface` 非空、`.box` 背景非透明（暗 `rgb(20,23,31)` / 亮 `rgb(255,255,255)`），六页切换，`openBrowser(url=上游工作台)` 就绪后 canvas 收到非黑帧、WS 可发输入、关闭后无控制台异常 | `go test ./internal/remotebrowser -run 'TestRemoteBrowserLive|TestCaptchaHarnessLive' -v`（`XHX_REMOTE_LIVE=1`/`XHX_CAPTCHA_LIVE=1`） |

## 滑块自动优先：人类轨迹 + 自动授权（2026-12-16）

「优先用脚本过，过不了再走人工」：所有阿里云滑块（每日 300、浏览器授权页）先自动用
人类化轨迹过，失败才转内嵌浏览器手动完成。轨迹与授权链路吸收自 `xhx_login.mjs`
（2026-12-16 用户在真实账号上验证通过的脚本），不再保留旧的 30 步等距轨迹。

| 事实 | 结论 | 落点 |
|---|---|---|
| 人类轨迹（唯一一份） | 入场两段随机偏移（停 60-140ms / 40-120ms）→ 按下停 40-100ms → 时间驱动拖动（总时长随机 700-1100ms，`easeInOutCubic` 缓入缓出，y 轴 `sin(3πp)` 抖动 0.6-1.8px，p>0.55 中途微停顿 35-75ms，p>0.96 处 50% 概率 -0.5~-1.5px 末段微修正，步间隔 floor(7-14)ms、坐标 1 位小数）→ 停 30-90ms 抬起。点密度约 60-120 个 mousemove（旧版每步 2 点共 ~65 点，但旧版是固定节奏）；太稀会被判 `captcha_invalid`（2026-12-15 实测） | `internal/captcha/slider.go`（`HumanDragSteps` 纯函数可单测 + `DragHuman`）；单测 `TestHumanDragSteps` 守点密度/起终点/y 抖动/easeIn/中途停顿/总时长 |
| 滑块定位与距离口径 | 手柄 `#aliyunCaptcha-sliding-slider || .aliyunCaptcha-sliding-slider`；轨道按 `text-box → body → wrapper`（id/class 都认）；距离 = 轨道右缘 − 手柄右缘（脚本口径），找不到轨道回退 320px；没有可见滑块返回 ok=false（无痕通过/无需验证） | `captcha.FindSlider`、`captcha.SliderGeom{SX,SY,Dist}`、`captcha.AutoPassSlider` |
| 每日 300 多轮重试（优先脚本） | `Mint` 一轮失败（等滑块 15s 超时 / 拖后 8s 无第二次回调 / 票据非法）后**重新 Navigate 整页**再来，默认 3 轮（`Options.MaxTries`，`DefaultMintTries=3`，`mintRetrySettle=700ms`）；不能在同一页面重拖：`initJS` 故意让第一次 `captchaVerifyCallback` 返回 false 逼出滑块，原地重试若 SDK 再走无痕验证会把第二次回调误当通过票据。全部失败后返回「（已尝试 N 次）」错误 → 调度器转 `manual`（已有链路）→ 内嵌浏览器人工。真实站点 `TestMintLive` 实测新轨迹 1 轮通过、3.7s、票据 2486 字节（>1500 阈值） | `captcha/aliyun.go#Mint/mintOnce`；`XHX_CAPTCHA_LIVE=1 go test ./internal/captcha -run TestMintLive -v` |
| 自动授权（authorize 自动优先） | `internal/authbrowser.Run(ctx, Options{AuthorizeURL, Token, Origin, MaxTries=4, Timeout=120s})`：`chromedp` 无头 Chrome（先无动作 `chromedp.Run(tabCtx)` 初始化，避免首 Run 绑可取消 ctx 的坑）→ `network.SetCookie("xhx_token", token).WithURL(origin+"/").WithSecure(https).WithSameSite(Lax)` → 打开 DeviceLogin 的 `/code/authorize?...state&redirect` → 等 `button` 文案含「确认授权」且 enabled（页面含「请先登录」/「登录并继续」直接报需要登录，不傻等）→ JS `btn.click()`（首次 3s 无「正在授权」/滑块/回调再点一次）→ 每 200ms 看 `captcha.FindSlider`，有则 `captcha.DragHuman` 并等 4s 回调，最多 4 次 → `ListenTarget` 收 `network.EventRequestWillBeSent` / `page.EventFrameRequestedNavigation` + 兜底轮询 `chromedp.Location` 用 `upstream.ParseCallbackCode` 抓 code/state。错误文案只带阶段与页面文案，不含 token/code | `internal/authbrowser/authbrowser.go`；真实账号实测（`XHX_AUTH_LIVE_UID`）5.4s 拿 code、state 匹配、滑块 dist=320 一次通过；本地 mock 页真 Chrome 测试 `TestAutoAuthorizeLocalPage`（验 cookie/按钮/滑块/回调）与 `TestAutoAuthorizeNeedLogin`（CI 上默认跳过：GitHub runner Chrome 冷启动常超 chromedp 20s ws 超时，`XHX_BROWSER_TESTS=1` 强制跑） |
| 面板自动授权接口与人工回退 | `POST /panel/api/login/device/auto` body `{phone, password, nation_code?, uid?}`（uid 可省略手机号密码，取账号池已存 `phone/password/nation`）：`autoAuthorizeLogin`（`up.LoginWithPassword`）→ `StartDevice` 拿同一个 DeviceLogin 会话的 `id/authURL` → `autoAuthorizeRun`。**成功**：`logins.ExchangeCode(code)` 换桌面端票（带 refresh_token）→ 补 `phone/nation/password/password_set_at` → `admitQuiet` 入池 → `logins.drop(id)`，返回 `{ok:true, uid, nickname, has_refresh, expires_at}`。**失败（滑块过不了/需登录/换票失败）**：HTTP **200** 返回 `{ok:false, manual:true, id, url, error}`，保留会话，前端用同一 url 开内嵌浏览器 + `pollDevice(id)` 人工授权入池（原有 `/auth/callback` 回跳 + 换票链路）；`Panel.autoAuthBusy` 保证同一时刻只跑一个自动授权（并发 409）。密码登录失败按 `passwordStatus` 返回 4xx/5xx（不转人工，人工可点「内嵌浏览器打开」自己登录） | `internal/panel/auto_authorize.go`、`panel.go` 路由、`loginManager.drop`；测试 `TestLoginDeviceAutoValidation`/`...FallsBackToManual`/`...Success`/`...ByUIDUsesSavedPassword` |
| 前端「浏览器授权」tab | 新增手机号+密码表单与「自动授权（优先过滑块）」按钮（`#btn-auto-auth`，`#auto-auth-phone/#auto-auth-password/#auto-auth-status`，`timeoutMs=200000`）：成功 toast + 刷新 overview；`manual:true` 时自动 `openBrowser({kind:'url', url:r.url})` 并启动 `pollDevice`；保留「内嵌浏览器打开 / 新窗口打开 / 复制授权链接」手动路径。`openAdd/closeAdd` 清理自动授权密码输入（密码只活在当次提交） | `internal/panel/index.html`、`app.js` |

### 内嵌浏览器视口对齐与手动验证反馈（2026-12-16 线上修复）

线上实测 8248636（RaccoonElizabeth）点「过验证」拖了没反应，根因不是用户操作：

- **视口/坐标错位（核心 bug）**：无头 Chrome 的真实 `innerHeight` 比 `WindowSize` 声明值小一截（容器 Chromium：`--window-size=1280,800` → viewport `1280×661`；1280×900 → 761）。旧版 Session meta 恒报 `1280×800` 且 screencast 的帧是真实视口尺寸 → 前端把 1280×661 的帧拉伸画到 1280×800 的 canvas，再把鼠标按 800 反算 y 发给 CDP：滑块手柄（y≈315）会被偏到 y+66px，落到 40px 手柄之外；点击会落在遮罩层把弹窗关掉，`__done` 永远 false → 「操作过了没反应」。复现证据：按映射坐标拖 → `done:false, calls:1`；按真实坐标拖 → `done:true, calls:2, paramLen:2162`。
  修：`driver.serve` 启动与导航后读 `window.innerWidth/innerHeight` 写入 `Session.meta`（`metaValue()` 下发到 state 事件与 `SessionInfo.Meta`），StartScreencast 去掉 `MaxWidth/MaxHeight` 保持原始帧像素；`app.js` 的 `browserSyncCanvasSize()` 在每次 state 事件按 meta 同步 `canvas.width/height`，`browserPoint` 按同一 meta 反算。live 测试断言 meta == `window.innerWidth/innerHeight` == JPEG 帧像素尺寸且 Height < DefaultHeight。
- **手动验证状态反馈**：`HarnessPollScript` 返回 `notice`（等待组件响应 / 滑块已弹出：请按住最右侧滑块手柄拖到轨道最右边 / 验证未完成请点「弹出验证码」或「刷新页面」），driver 仅在 notice 变化时推 `notice` 事件；`OnDone` 调用前推「验证通过，正在提交领取…」。弹层 footer 新增 `#btnBrowserTrigger`「弹出验证码」（仅 daily_claim 显示），发 `{"t":"click"}` 命令由 driver 用真实鼠标事件点 `opt.ClickSelector`，滑块关了/没弹可一键重新弹出。`browser-tip` 文案写明状态栏各阶段含义。
- **防无痕票据误判**：harness 的 `captchaVerifyCallback` 只有 `window.__sliderSeen`（120ms 轮询见过可见滑块）之后才接受；首次及重复点击触发按钮（click 监听重置 `__sliderSeen`）的无痕回调一律 `captchaResult:false` 继续逼滑块（此前重复点按钮会被 `__calls===1` 逻辑误当通过，提交上游判 `captcha_invalid` 又重载页面）。
- **Mint 自动侧同款修复**：`initJS` 后 `waitFor window.__inst === true`（8s）再点 `#capbtn`（`initAliyunCaptcha` 异步建实例/绑按钮监听，旧版固定 sleep 600ms 在慢环境可能点早 → 滑块不弹，线上 5 个号 3 轮都「未弹出滑块」的疑因之一）；点击 3 秒仍无滑块且没回调时再点一次；回调改 `__sliderSeen` 判定（同 harness）。`TestMintLive` 新轨迹 1 轮通过 3.9s / 2574 字节。

## 数据与隐私

- `auths/`、`data/`、`config.json` 永不入库（`.gitignore` + `.dockerignore`）；
- 请求归档不含正文；
- 日志里不打印 token（用 `auth.MaskToken`）。
