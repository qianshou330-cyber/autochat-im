# AutoChat (`autochat-im`) 项目工程记忆 · 唯一事实来源

> **最后更新**：2026-12-26  
> **当前最新正式版**：`v2.2.5`（commit `2a60e18`，tag `v2.2.5`，GitHub Actions Run `#51960572407`；紧接 `v2.2.4` commit `45ac4b9`）  
> **仓库属性**：`PUBLIC`（用于 Windows / Linux 客户端免 Token 在线自动更新，**严格零敏感信息、零凭据、零私有业务数据**）  
> **私有运维记忆位置**：`qianshou330-cyber/autochat-ops-private`（`PRIVATE`，仅存放非明文密码的云端拓扑、共存服务保护约定与线上知识库盘点）

---

## 一、项目概览与技术栈

- **软件名称**：算力IM 自动登录发言助手（`AutoChat.exe` / `autochat-linux-amd64`），作者：`新一`
- **目标站点**：`https://web.wlxlts0.com/home`（基于 Vue / Vuex 的 Tio-IM 网页客户端；旧域名 `web.jasyqm.com` 已返回 CloudFront 502，`v2.2.3+` 启动与同步时自动透明迁移）
- **技术栈**：Go 1.25 + `chromedp`（无头/可见双轨 Chromium 自动化）+ 单文件内嵌前端 `ui/index.html`（`go:embed`，离线 `Nunito Variable` 字体，零 Node/Python 运行时依赖）
- **交付形态**：
  - Windows 64 位单文件桌面版 `AutoChat.exe`（`-ldflags "-s -w -H windowsgui -X main.AppVersion=X.Y.Z"`）
  - Linux 64 位 24×7 云端托管版 `autochat-linux-amd64`（`--server --data-dir <DIR> --listen 0.0.0.0:18080` + `AUTOCHAT_AUTH_PASS`）
  - 自动更新清单 `latest.json`（含双平台下载地址与 SHA-256，由 `.github/workflows/` 在推送 `v*` tag 时自动构建发布）
- **最新 `v2.2.5` 官方产物校验**：
  - Windows `AutoChat.exe` SHA-256：`8fba69a7da94be4a741103f3c0f5cc99971c1745cb1e4795cd5067c0ae07896f`
  - Linux `autochat-linux-amd64` SHA-256：`1c3bed096e30b6d8a69d6fac6293fea6049f8ae48d6002c3b20a4a45817b3dd9`

---

## 二、代码模块地图

| 文件 | 核心职责 |
| :--- | :--- |
| `main.go` | HTTP API、SSE 广播（含 `ai_vault` / `ai_playbook`）、静态内嵌 UI、`--server` / `--version` 入口、**桌面启动 3s 优先从服务器拉取最新知识**（`SyncAutoPullOnStart`）+ 5s 桌面安全红点自启监控（仅非 `--server` 且 `draft` 零自发模式）、`/api/ai/*`（含 **`POST /api/ai/knowledge/sync`**、**`GET /api/ai/knowledge/master-doc`**、静默学习启停、7 天补学、私有仓库测试/同步/三阶试搜、云端免密中转、话术概率库管理与 `POST /api/ai/playbook/cleanup` 一键清洗、提案一键同意/回滚/瘦身、全量合并 `.md` 导出）、`/api/sync/*` |
| `config.go` | `Config` 结构体（含默认 `AIReplyMode: "draft"`、`AIReplyAutoStartMonitor: true`、`SyncAutoPullOnStart: true`、`AIReplySilentFullHistory: true`、`AIReplySilentMaxPages: 20`、`AIReplySilentMaxMessages: 400`、**`AIReplySilentAllowMutedGroupUnread: false`（默认私聊/普通群/免打扰群全严格零红点）**、**`AIReplySilentHotCooldownSec: 90`（热聊冷静期）**、`AIReplyLearnAutoPublish: true`、`AIReplyLearnAutoSyncQAs: true`、`AIReplyLearnIntervalMin: 15`、主力 `gemini-3-flash-preview`、静默学习私聊/群聊、私有仓库与毕业概率门槛、`QuickQAItem`、`DailyBriefingItem`、防抖 `2~60s`、拟人缓冲 `0~60s`）、`DefaultConfig()`、`Normalize()`、私有 `0600` 持久化 |
| `vault_github.go` | 纯 Go 私有知识与聊天仓库核心：离线优先镜像 `data/vault_cache/`、上传前强制 `VerifyPrivateRepo`（校验 `private === true`）、`AppendRawChatTranscript` 按 `<!-- mid:xxx -->` 去重（存放 `raw_chats/{private,groups}/YYYY-MM/*.md`）、HTTP `409/422` 冲突自动无损合并重试、`StartAutoUploader`（含启动 6s 自动补传积压记录 + 12s 防抖上传）、`SearchRawChatQA`（`< 2ms`） |
| `vault_relay.go` | **免填 GitHub 口令双通道「服务器优先拉取→优先备份」同步引擎（`v2.0.1` / `v2.2.0`）**：`ResolveTransportMode`（`git_ssh` → `github_pat` → `cloud_relay` → `local_only`）；`syncAllViaCloudRelay` 严格执行 **先 `relay-pull` 拉取服务器全部私聊/群聊/`scenes.json`/无损合并 `learned_memory.md` 与分类 `knowledge/*` 文档 → 再 `relay-push` 备份本机增量至服务器**；云端单库免密 SSH Deploy Key（`data/.vault_ssh_key`，`0600`、永不导出）+ `VerifyNotPublicRepoAnonymous` 匿名非公开库硬校验 + `github.com:22`→`ssh.github.com:443` 自动回退 + `gitMu` 串行无损合并推送；`isValidVaultRelPath` 白名单覆盖 `raw_chats/{private,groups}/YYYY-MM/*.md`、`playbook_bank/scenes.json` 与全部分类 `knowledge/*`（含 `knowledge_qa.md`、`scene_playbooks.md`、`briefings/*.md`、`ALL_KNOWLEDGE_DOC.md`） |
| `playbook_bandit.go` | 关键词场景与经验概率话术库（`playbook_bank/scenes.json`）：中英 2-gram + 同义词 `MatchScene`、30 分钟防错配时间窗 + 15 分钟同方分窗 `ExtractHumanQATurns`、5 层通用话术净化守卫 + 90+ 业务语义锚点门禁、观察/点选双计数彻底分离（`ObservedCount` 仅排序永不毕业 vs `PickCount` 仅人工点发计毕业）、`RecordCuratedObservedExample`、`PurgeNoisyScenes()` + `purged_at` 清洗纪元 + `deleted_scene_ids` 墓碑 + 启动自动一次性升级净化、7 项门禁 `EvaluateGraduationAndSample` |
| `memory_store.go` | 记忆档案读写、Google Docs `export?format=md` 同步、切块隔离 v3（`SplitMemoryArchiveChunks`）、智能聚焦去噪装配（`BuildFocusedMemoryPromptDetailed`）、提案隐形锚点写入/1 秒无痕回滚、`MergeLearnedMemoryMarkdown` 双向无损合并、`MergeQuickQAs` / `MergeDailyBriefings` 去重合并、**`BuildMasterKnowledgeDoc`** 全量分类知识与话术总文档生成、`.bak` 备份保存与全量合并 `.md` 导出 |
| `ai_client.go` | Gemini + OpenAI 兼容多通道调用（3 档免费 Gemini 预设 + Gemini 3+/4 思考模型 `thinkingLevel: LOW`/`4096` tokens/`thought` 过滤 + 同 Key 高智商级联 + 跨通道容灾 + 视觉自动升档）、严格有据文档审题、5 大类结构化全量提炼 `GenerateLearningDigestV2`（单样本 `3,600` 字 / 总预算 `18,000` 字 + 本地红线哨兵同审 `Markdown`/`KnowledgeQAs`/`PlaybookExamples`）、`CompactLearnedMemoryWithAI` 记忆瘦身、六合一确定性质检哨兵与 5 层防 JSON/`thought` 泄露防火墙 |
| `autoreply.go` | 独立 AI 红点监听引擎 + 独立静默扫描学习模式（`StartSilentLearning` + `sendSegmentsToChatLocked` 代码级物理禁发锁）+ **`v2.2.2`「7 重零红点物理护盾」**（`scanChatListFromBrowser` 全量 Vuex `notreadcount`/`readflag`/`atreadflag` + DOM 可见红点双检、`openChatByIDInBrowserWithGuard` 单帧同步 0ms 原子防点击锁 + `ExpectedLastMid` 防抢跑 + `RequireExactID` 禁同名回退，全覆盖静默学习/7 天补学/左屏人工捕获/主动回访；默认私聊+普通群+免打扰群全严格零红点；90s 热聊冷静期 + 客户刚发 5m 避让 + 翻页中途 `newest_mid` 看门狗 + 单会话结束即刻退窗 + 批次间红点抢占让路）+ 突破 20 条上限 `loadFullChatHistoryInBrowser` 智能向上翻页深抓引擎 + 默认 `draft` 零自发多选项点发闭环 + 纯 Go GIF 3 格分镜识图 |
| `followup.go` | AI 主动回访静默客户引擎（静默满 3 天 + 单客 5 天冷却 + 连追 2 次自动停追、手动批量/定时全自动双模式、红点绝对抢占优先 + 开窗前 `ForbidUnread` 原子护盾） |
| `learning.go` | 人工改稿/点选/手写/左屏直发/完整历史私聊与群聊分段样本捕获与结构化 5 大类进化提炼、**`AIReplyLearnAutoPublish=true` 时 0 硬红线冲突全自动发布入库（有冲突自动拦停标红待人工核对，且所有自动发布项保留锚点支持一键回滚）**、自动去重合并净化 Q&A（上限 50）与群讲话进 `config.json`、自动注入纯净话术选项库（`ObservedCount=1, PickCount=0`）、生成全套分类仓库文档与 `knowledge/ALL_KNOWLEDGE_DOC.md`、优先通过 `SyncKnowledgeServerFirst` 备份服务器并触发 SSH 镜像与 Google Docs 回写、每 15 分钟或满 3 段样本（满 5 分钟）智能调度 |
| `sync.go` | 全量 `.zip` 导出导入（自动脱敏剥离 API Key、客服密码与 `AIReplyVaultToken`，严禁打包 `.vault_ssh_key`）、桌面 ↔ 云端增量双向同步（无损合并 `learned_memory.md`）、**`SyncKnowledgeServerFirst`**（`POST /api/ai/knowledge/sync` 服务器优先拉取+优先备份，严禁覆盖本机浏览器路径/断点/客服账号密码）与 `MergeHardRedlinesText` |
| `server_auth.go` | 云端模式公网门禁登录页、7 天 `HttpOnly` Cookie 鉴权、防爆破限流与同步 Token（`X-AutoChat-Token`）校验 |
| `bot.go` | 批量账号切号发言引擎、群号自动查找/加群、充值金额三档随机、断点续跑、每 15 号无感重启 Chrome 防卡死、单号 3 分钟硬超时自愈 |
| `browser.go` / `envcheck.go` / `viewport.go` | 双轨浏览器探测与启动、便携版 Chrome 国内镜像自动下载、左屏实时可视化推流、空闲降频节能与 `IsUserRecentlyActive` 人工操作让路检测 |
| `avatars.go` / `nicks.go` / `dining.go` | 本地头像库、双昵称库（300 零重复）与聚餐图无水印采集/一键发群 |
| `updater.go` | GitHub Releases `latest.json` 检查、每 20 分钟后台巡检、SHA-256 校验与原子替换自重启 |
| `ui/index.html` | 单文件「清透点阵白」Mindmap 6 导轨工作台（`v2.2.2` 静默锁死横幅 `#aiSilentLockBanner` 与状态栏实时展示 `🛡️ 已拦截跳过红点/热聊 N 次`、热聊冷静期秒数与默认关闭的免打扰群红点高级开关；`v2.2.1` 大屏醒目「人工话术建议选发台」`#aiReplySpotlightModal` 支持贴右宽屏无遮挡直点左屏 / 居中超大屏双视图一键切换、全页签置顶提醒横幅 `#aiPendingAlertBar` 与顶栏脉冲按钮 `#btnHeaderPendingReplies`、防 flex-shrink 挤压扩容侧栏队列） |
| `*_test.go` | 全量单元测试与竞态测试，核心 AI 回归位于 `autoreply_test.go`（截至 `TestV222SilentLearnZeroRedDotPhysicalShield`） |

---

## 三、不可违背的 10 条核心工程铁律

1. **双轨浏览器分离（防白屏 & 隐藏测试横幅）**：
   - 后台无头自动化优先使用内置便携版 Chrome；桌面可见主控窗口优先系统 Chrome / Edge，并带 `--no-proxy-server` 本机直连；不可回退该策略。
2. **切块隔离 v3 + 单客身份隔离（含学习增量零串台）**：
   - `mdBoldBulletRe` 允许 `2~180` 字粗体标题；
   - 单客子字段、11 位手机号、建联叙事块以及 `memory_learned.md` 中 `客户进展`/`单客进展`/`客户档案` 章节下的全部条目一律优先归为 `kind="profile"`（**必须先于 `kind="learned"` 判定，且用 `sectionPath+title` 即 `head` 匹配**）；
   - `BuildFocusedMemoryPromptDetailed` 只要检测到 `profileCount >= 1` 或 `logCount >= 1`，即使小档案也不得走原文直出快路径，确保新用户首条单客进展也 100% 零串台；
   - 大群演讲修辞（`style_group`）在 1 对 1 聚焦记忆与检索中强制排除；`extractContactNameKeys` 必须剥离推荐人尾缀与共享地区/团队前缀。
3. **精炼聚焦装配 + Top-8 精准检索**：
   - `systemPrompt` 背景记忆由 `BuildEffectiveMemoryPrompt(..., 10000)` 聚焦精炼（优先保留当前客户 `profile` > `自我进化优化准则` > `quick_qa` > `learned` > `briefing` 总览 > `rule` > `general` > `playbook`）；
   - `userPrompt` 通过 `RetrieveRelevantMemoryChunks(..., 8)`（预算 `4,200` 字）精确注入最高权原条，顶部常驻近 5 场每日讲话精炼摘要 + 今日真实日期（`【今日真实日期】：YYYY-MM-DD` 前缀不可破坏）。
4. **JSON 首位内部审题链 `thought` + 5 层防泄露防火墙**：
   - 常规模型 `2048` tokens，Gemini 3+/4 思考模型自动升为 `4096` + `thinkingLevel: "LOW"`（跳过 `p.Thought == true` 片段）；
   - `looksLikeRawAIProtocolOrJSON` 与 `validateOutboundChatSegments` 必须拦截任何 `"thought"`、`内部审题`、孤立括号行、任意 `"key":` 键值对行或原始 JSON，全自动、概率毕业自发与手动确认发信前全把关。
5. **六合一确定性质检哨兵（`< 0.1ms`）**：
   - `detectPolicyContradiction` 全部规则由运行期 `HardRedlines` / `ExtraPrompt` / `MemoryArchive` / `QuickQAs` / `DailyBriefings` **动态激活**（源码零硬编码私名），同步复检已毕业话术与学习提案红线冲突。
6. **慢思精读真人节奏**：
   - `openChatByIDInBrowser` 打开会话后执行消息列表稳定度检测（2×`450ms` 上限 `3.2s`）；防抖 `2~60s`（默认 `10s`）；拟人思考缓冲 `0~60s`（默认 `4~9s`，仅用于自动发信前且扣除模型耗时，草稿模式 `0` 延迟）。
7. **Gemini 顶级免费高智商级联 + GIF 动图 3 格分镜全链路识图**：
   - 默认免费主力 `gemini-3-flash-preview`（级联 `3-flash-preview → 3.8-flash → 4-hydrogen → 3.5-flash-lite → flash-lite-latest`）；单轮连抓 4 图；纯 Go `decodeGIFToVisionJPEG` 白底 3 格分镜 JPEG 合成（严禁直发 `image/gif`）；`ct=15` 不误杀 + `coverurl` 回退 + `GIF8` 魔数校验；多轮视觉追问回溯带图 + 防装傻/降级守卫。
8. **桌面与云端完整双向同步 + Token/私钥零泄露**：
   - `PushDataToRemoteServer` 与 `PullDataFromRemoteServer` 同步覆盖配置、头像/聚餐图、`/api/ai/memory` 主档案、`/api/ai/memory/learned` 进化记忆与 `/api/ai/playbook/scenes/sync` 概率话术库；
   - `ExportSyncZip` 必须彻底剥离 `AIReplyPrimaryKey`、`AIReplyFallbackKey`、`AIReplyPassword`、`SyncToken` 与 **`AIReplyVaultToken`**，且绝不打包 `data/.vault_ssh_key` 私钥文件；导入时保留目标机已有 Token。
9. **静默扫描学习物理禁发锁 + 免口令云端中转与私有库硬校验（`v2.0.0` / `v2.0.1`）**：
   - `StartSilentLearning` 开启后，代码级双保险锁死：`runScanCycle` 仅运行静默学习通道绝不碰未读红点私聊，且 `sendSegmentsToChatLocked` 入口硬拦截一切发信请求；左屏 20s 内有人工操作自动让路；
   - 桌面端连接云端后默认走 `cloud_relay` 免填 GitHub Token，启动 6s 自动通过 `manifest` 哈希比对全量补传积压私聊/群聊（含 `raw_chats/{private,groups}/YYYY-MM/*.md`）；云端 `git_ssh` 与直连 `github_pat` 推送前均必须通过非公开库硬校验（`VerifyNotPublicRepoAnonymous` / `VerifyPrivateRepo`），任何公开库一律硬拒传；同 `mid` 去重 + 冲突无损合并重试。
10. **默认零自发人工选发学习 + 严格三阶瀑布流 + 毕业句唯一概率自发（`v2.0.0` / `v2.1.0` / `v2.1.1`）**：
    - 默认 **`AIReplyMode = "draft"`（① 人工选发学习 · 0 擅自回复）** + `AIReplyAutoStartMonitor = true`（仅桌面端已配关键词且处于安全 `draft` 模式时启动 5s 自动拉起红点监控，`--server` 云端永不自启避免顶号）；所有命中均出多选项卡片（`👤 人工原声` / `📚 文档有据` / `✨ AI 参考`，支持单条 `🚫 屏蔽`），由人工点 1 下「⚡ 选这条并发送」自动分段发出并学习；
    - **静默采集 5 层净化与双计数分离**：`ExtractHumanQATurns` 强制 15 分钟同方分窗与 30 分钟最大问答间隔（杜绝跨天错配）；5 层净化拦截系统通知/媒体占位/手机号/验证码/带特定姓氏称呼/寒暄碎片 + 90+ 业务语义锚点门禁；静默采集只增 `ObservedCount`（仅用于选项排序，**永远不替人工毕业**），唯有人工在审核卡片点发/微调才增 `PickCount`（`Source` 自动由 `silent_human` 升为人工来源）计入 `>= 5` 毕业门槛；
    - 手动切至 `graduated_auto` 时遵循严格三阶瀑布流：第 1 阶仅当场景满 5 次人工点选毕业 + 匹配度 `>= 0.72` + 单句经人工选过 `>= 1` 次且占比 `>= 5%` + 通过实时红线/高敏词/媒体/边界/防火墙复检才按经验概率自发；第 2 阶文档有据命中只出参考选项绝不自发；第 3 阶无答案留空标黄转人工。

---

## 四、历史踩坑与避坑档案（请勿重蹈覆辙）

1. **`mdBoldBulletRe` 字符上限过短导致陌生人档案变话术**：原 `{2,48}` 漏匹配长客户标题，现放宽至 `{2,180}` 并强制将子字段与手机号叙事锁为 `profile`。
2. **多段式备注共享前缀引发串档**：由 `extractContactNameKeys` 剥离推荐人尾缀与共享前缀严格隔离。
3. **单客学习进展串台双坑（`v2.0.0` 已根治）**：
   - `classifyMemoryChunkKind` 仅查 `titleLow` 会漏掉 `### 客户进展更新` 下如 `- **甲进展**` 的条目；必须用 `head`（`sectionPath + title`）先于 `learned` 归类为 `profile`；
   - `BuildFocusedMemoryPromptDetailed` 原先在 `len(chunks) < 3 || profileCount < 2` 时走原文直出快路径，导致仅有 1 个客户学习进展的小档案串台给其他客户；现已收紧为仅 `profileCount == 0 && logCount == 0` 才直出。
4. **`raw_chats/` 按月子目录（`YYYY-MM`）浅扫描漏文件坑（`v2.0.1` 单测拦截并根治）**：
   - `AppendRawChatTranscript` 落盘路径为 `raw_chats/{private,groups}/YYYY-MM/<file>.md`（3 个斜杠）；清单扫描 `BuildLocalVaultManifest` 与远端合并 `syncAllViaGitSSH` 必须使用 `filepath.WalkDir` 递归遍历，且 `isValidVaultRelPath` 严格限定第 3 级子目录仅允许合法 `YYYY-MM` 格式并拒绝所有隐藏点目录与任意深层子目录。
5. **话术库一键清洗后被双向并集合并回流复活坑（`v2.1.1` 线上实测发现并根治）**：
   - `syncAllViaGitSSH` / `MergeFromRemoteJSON` 原先对 `playbook_bank/scenes.json` 做无条件并集合并，导致一端清理脏场景或删除场景后，10 秒后的双向同步会把 GitHub 远端或未升级桌面端的旧脏场景与旧 `silent_human` 假毕业计数重新复活；
   - 现为 `PlaybookBank` 引入 `purged_at` 清洗纪元与 `deleted_scene_ids` 墓碑：`mergePlaybookBanks` 强制忽略已删墓碑、对所有 `silent_human` 旧计数自动迁移至 `ObservedCount` 并剥离脏选项，且在 `sidePurgedAt < out.PurgedAt` 时绝不复活旧端未清洗的无人工点选场景；`recordOptionPickLocked` 在人工点选观察句时自动将其 `Source` 升级为人工来源防被误洗；旧版升级首次启动时自动保存 `.bak.pre_v211` 备份并执行一次性自净化。
6. **Check D 正则误伤合法句**：使用 `[^，。！？；\n但]{0,16}` 避免误伤合法过渡句。
7. **`inferBriefingPointTopicLabel` 关键词优先级**：明确主题锚点置顶。
8. **`TestV158` 提示词日期前缀断言**：`userPrompt` 必须保留精确 `【今日真实日期】：` 前缀。
9. **Tio-IM 图片 / GIF 抓取与 `GIF8` 魔数坑**：Tier 1 必须校验 `GIF8` 魔数并拒收 `text/html`，防止 200 HTML 错页阻断 `coverurl` 回退。
10. **Gemini 3+/4 思考模型参数坑**：设 `thinkingLevel: "LOW"` + `4096` + 跳过 `p.Thought == true` 片段 + HTTP 400 自动剥离重试。
11. **Linux 云端权限坑**：root 替换 `/opt/autochat/autochat` 或修改配置/密钥后务必 `chown autochat:autochat` + `chmod 600 config.json .vault_ssh_key`。
12. **Google Drive CLI 导出子命令**：使用 `gdrive readonly export <ID> <OUT> --format md`。
13. **侧栏 `.card-grow` 在多折叠节点共存时的 `flex-shrink` 挤压坑（`v2.2.1` 实机截图发现并根治）**：`.card-grow` 设 `flex: 1; min-height: 230px` 时，若上方 `#node-ai-ctrl` 展开，纵向滚动容器内的 `#node-ai-queue` 会被压缩至 `230px`（内层列表仅剩 ~140px）；必须为 `#node-ai-queue:not(.collapsed)` 显式设置 `flex: 0 0 auto; min-height: 460px;` 与 `#aiDraftList { min-height: 380px; max-height: 66vh; }`，并用无头 Chrome 断言实测渲染高度 `>= 360px`（实测 `594px`）。
14. **静默学习 TOCTOU 竞态、免打扰群小红点放行与 `readflag`/`DOM` 红点漏防坑（`v2.2.2` 彻底根治）**：旧版静默学习在开头扫一次列表后循环深抓 3~20 个会话（单会话翻页耗时 `10~25s`），点击前未复检导致刚来红点的后续客户被误点清零，且免打扰群小红点（`msgfreeflag=1`）、7 天补学群聊未读、`readflag=2` 标为未读、`atreadflag=2` `@我`、DOM 肉眼红点与同名模糊回退均存在漏点；现通过 `openChatByIDInBrowserWithGuard` 单帧同步 0ms 原子护盾（`ForbidUnread`/`RequireExactID`/`ExpectedLastMid`）+ 默认私聊/普通群/免打扰群全严格零红点 + `90s` 热聊冷静期 + 翻页 `newest_mid` 看门狗 + 单会话即刻退窗彻底根治。

---

## 五、标准构建、测试与发版 SOP

```bash
# 1. 前端内嵌 JS 语法校验
python3 -c 'import re,subprocess,tempfile; s=re.findall(r"<script[^>]*>(.*?)</script>",open("ui/index.html",encoding="utf-8").read(),re.S); f=tempfile.NamedTemporaryFile("w",suffix=".js",delete=False); f.write("\n".join(s)); f.close(); subprocess.run(["node","--check",f.name],check=True); print("UI_JS_OK")'

# 2. 双平台静态检查 + 全量竞态测试
go vet ./... && GOOS=windows GOARCH=amd64 go vet ./... && go test -race -count=1 -timeout 300s ./...

# 3. 本地 Windows 64 位编译示例
GOOS=windows GOARCH=amd64 go build -ldflags "-s -w -H windowsgui -X main.AppVersion=X.Y.Z" -o /tmp/AutoChat.exe .

# 4. 发版流程（推送 vX.Y.Z tag 自动触发 GitHub Actions 双平台构建与 Release）
git tag -a vX.Y.Z -m "AutoChat vX.Y.Z: ..."
git push origin main vX.Y.Z
gh run list --repo qianshou330-cyber/autochat-im --limit 5
gh run watch <RUN_ID> --repo qianshou330-cyber/autochat-im --exit-status
curl -fsSL https://github.com/qianshou330-cyber/autochat-im/releases/download/vX.Y.Z/latest.json
```

---

## 六、版本演进日志与当前待办

- `v2.2.5`（2026-12-26，`2a60e18`）：三档联动新增「人民币③（随机候选池）」与同行行尾空值精准填充——为 `AmountTier` 新增 `RMB3` 字段（支持逗号/空格/斜杠分隔多候选值随机均匀采样，默认 `20000→700,1400,2100,2800,3500`、`16000→500,1000,1500,2000,2500`、`12000→200,400,600,800,1000`）；新增 `ParseTierValuePool` / `PickTierValueWithRand` / `ResolveAmountTier`（每条逻辑消息与 `SplitByLine` 拆行仅采样一次保证一致性）及 `isEligibleAmountMatch`（严格支持同行数字或行尾空值「人民币：」就地填入，绝不跨换行写到下一行自定义文案前，同行非数字文案、非货币计数如 `5次` 与第 4 行起人民币永远原样保留）；`LoadConfig` 新增 `backfillLegacyTierRMB3` 兼容老版 `config.json` 自动回填三档随机池（同时尊重 `v2.2.5+` 显式清空保存的 `""`）；前端 `ui/index.html` 升级紧凑档位卡片展示全宽可编辑 `人民币③` 随机池；新增 `TestV225AmountTierRMB3RandomPoolAndBlankSlot`。
- `v2.2.4`（2026-12-26，`45ac4b9`）：三档随机金额精准防误改修复——根治旧正则 `\s*` 跨换行吞并空值行 + `(\d[\d,\.]*)?` 匹配空字符串 + 第 3 行起无上限导致在自定义文案（如空值「人民币：」下一行文案或同行自定义说明）前擅自补充数字的问题：`rechargeAmountRe`/`rmbAmountRe` 改为同行水平空白 `[ \t]*` + 强制至少 1 位数字 `(\d[\d,\.]*)`；新增 `isValidAmountSuffix` 边界校验拦截非货币计数单位（如 `5次`/`6天`/`50%`）；`ApplyAmountTierWithOffsets` 与 `bot.go` 同步严格限定仅替换第 1 处「充值金额：数字」与前 2 处「人民币：数字」（第 3 行起永远原样保留，且 `RMB2` 留空时不回退拷贝 `RMB1`）；同步修复 `ui/index.html` 中 `applyAmountTiers` 不再把手动清空的档位行复活为默认值；补齐 `TestV224AmountTierProtectsCustomCopyAndBlankRMB` 8 场景回归测试。
- `v2.2.3`（2026-12-26，`feca60a`）：目标网址切换与旧域名透明自动迁移——旧站 `web.jasyqm.com` 返回 CloudFront 502 后，将默认目标登录网址统一升级为 **`https://web.wlxlts0.com/home`**（定义 `DefaultTargetURL` / `DefaultTargetOrigin` 常量）；在 `Config.Normalize()` 中新增 `isLegacyDeadTargetURL` 自动迁移逻辑，任何老版 `config.json` 或双向同步数据若仍包含失效旧域 `web.jasyqm.com` 自动透明切换为 `https://web.wlxlts0.com/home`（同时 100% 保留用户未来自定义的任意新域名）；同步更新多模态抓图兜底 `Referer`/`Origin`（`autoreply.go`）、前端地址栏与输入框默认值（`ui/index.html`）及单元测试 `TestV223TargetURLDefaultAndLegacyMigration`。
- `v2.2.2`（2026-12-05，`7deaf1c`）：静默学习「7 重零红点物理护盾」——排查全部 6 处开窗路径彻底根治静默学习误点/吞红点漏洞：升级 `scanChatListFromBrowser` 联检全部 Vuex 未读字段（`notreadcount`/`unreadCount`/`notReadCount`/`notread`/`readflag=2`/`atreadflag=2`）与可见 DOM 红点角标；新增单帧同步 0ms 原子防点击锁 `openChatByIDInBrowserWithGuard`（`ForbidUnread` + `RequireExactID` 禁同名回退 + `ExpectedLastMid` 防新消息抢跑），统一覆盖静默学习、7 天补学、左屏人工捕获与主动回访；新增 `AIReplySilentAllowMutedGroupUnread`（**默认 `false`**：私聊/普通群/免打扰群全严格零红点，`@我` 群永远禁点）与 `AIReplySilentHotCooldownSec`（**默认 `90` 秒**热聊冷静期 + 客户刚发 5m 避让 + 当前打开窗跳过）；`loadFullChatHistoryInBrowser` 新增 `newest_mid` 翻页看门狗遇新消息立刻停翻退窗；每读完 1 个会话即刻退回空闲页 + 混合模式批次间新红点优先让路；前端 `#aiSilentLockBanner` 与状态栏实时展示 `🛡️ 已拦截跳过红点/热聊 N 次` 并清晰日志区分 `🔴 [红点监听读稿]` 与 `📚 [静默学习]`；新增实机无头 Chrome 7 场景红点攻防测试 `TestV222SilentLearnZeroRedDotPhysicalShield`。
- `v2.2.1`（2026-12-05，`545fc16`）：大屏醒目「人工话术建议选发台」UI/UX 全面升级——新增全页签置顶高对比度玫瑰红→暖橙提醒横幅 `#aiPendingAlertBar` 与顶栏脉冲按钮 `#btnHeaderPendingReplies`（任何页签绝不漏看）；新增大屏浮窗 `#aiReplySpotlightModal` 支持双形态一键切换并持久化偏好：**默认「◨ 贴右宽屏大窗」（`840px` 宽、背景 `pointer-events: none` 透明无遮挡，左侧 42% 实时 IM 画面清晰可见且直接可点可滚）**与 **「⛶ 居中超大屏」（`1160px` 左右分栏：待选客户队列 + 巨幅候选话术卡）**；新客户待选话术到达自动弹出并播放柔和 Web Audio 双音提示（界面一键开关、绝不打断正在编辑的客户、发完顺滑切下一位、清空自动收起）；客户原话 `15.5px` 暖色大卡、候选话术 `15px` 分段气泡可视化预览、`38px` 翡翠绿高对比主按钮「⚡ 选这条并发送」、`112px` 大号微调框（与侧栏共享 `aiDraftEditBuffers` 实时双向同步，支持 `Alt+1~4`/`Ctrl+Enter`/`Esc` 并严守 `e.isComposing || e.keyCode === 229` 中文输入法防误发）；同步根治右侧侧栏 `#node-ai-queue` 被 `flex-shrink` 挤压的隐患（实测 `594px` 大视野 + 工具栏与卡片 `🔍 大窗选发` 入口）；经真实无头 Chrome（`1440×900`）全链路交互与视觉截图验收零报错。
- `v2.2.0`（2026-12-05，`0679007`）：突破 20 条全量历史深抓 + 0 红线冲突全自动分类提炼入库 + 「优先从服务器拉取 · 优先备份到服务器」双向架构——新增 `loadFullChatHistoryInBrowser` 智能向上翻页引擎（默认 20 页 / 400 条、最高 1,000 条，`DeepBackfilled` 水位线首次全量回溯、后续增量遇旧水位线 0 翻页秒停，用户触屏 20s 即让路）；完整新增对话按 45 条 / 3,200 字有序分段送 `GenerateLearningDigestV2`（单样本 3,600 字 / 总预算 18,000 字，本地红线哨兵同审 `Markdown`、`KnowledgeQAs`、`PlaybookExamples`）；默认开启 `AIReplyLearnAutoPublish=true` + `AIReplyLearnAutoSyncQAs=true` + 15 分钟/满 3 段智能调度：0 红线冲突自动发布并写入分类仓库文档（`knowledge_qa.md`、`scene_playbooks.md`、`briefings/*.md`、`customer_profiles/*.md` 与汇总总文档 **`knowledge/ALL_KNOWLEDGE_DOC.md`**）、去重合并 `QuickQAs`（上限 50）与 `DailyBriefings`、注入纯净话术选项库（`ObservedCount=1, PickCount=0`，严守 `draft` 零擅自回复铁律），有冲突自动拦停待核对且自动发布项均支持 1 秒一键撤销回滚；新增 **`POST /api/ai/knowledge/sync`**、**`GET /api/ai/knowledge/master-doc`**、`SyncKnowledgeServerFirst`、`MergeLearnedMemoryMarkdown` 与桌面启动 3s 自动优先从服务器拉取最新知识（绝不覆盖本机路径/断点/账号密码）；反转 `syncAllViaCloudRelay` 为 **先 `relay-pull` 拉全量私聊/群聊/话术/分类文档 → 再 `relay-push` 备份增量到服务器**；新增实机无头 Chrome 65 条分页 E2E 回归测试 `TestV220FullHistoryAutoLearnAndServerFirstSync`。
- `v2.1.1`（2026-12-05，`5705be5`）：话术库清洗纪元与防回流加固——为 `PlaybookBank` 新增 `purged_at` 清洗纪元与 `deleted_scene_ids` 墓碑，`mergePlaybookBanks` 在多端/云端/GitHub 双向合并时自动将旧版 `silent_human` `PickCount` 迁入 `ObservedCount`、剔除脏选项并严禁旧端复活已清理脏场景；旧版升级首次启动自动保存 `.bak.pre_v211` 并一次性净化历史脏库；补齐 `TestV210` 防回流/墓碑/启动自净化回归测试。
- `v2.1.0`（2026-12-05，`6ed3356`）：自动采集学习深度净化 + 默认「① 人工选发学习(默认)」零自发模式——默认 `AIReplyMode = "draft"`（0 擅自回复）与桌面安全自动监控红点开关 `AIReplyAutoStartMonitor = true`（仅桌面端且处于 `draft` 模式生效，云端永不自启防顶号）；`ExtractHumanQATurns` 增加 15 分钟同方分窗与 30 分钟跨日/长间隔断链防错配；5 层通用话术净化守卫（拦系统通知/纯媒体占位/手机号/验证码/特定客户姓氏称呼/寒暄碎片）+ 90+ 语义领域锚点门禁；`ObservedCount` 与 `PickCount` 双计数彻底分离（静默采集绝不替人工毕业）；`LearningService.ApproveProposal` 自动把审批通过的 `PlaybookExamples` 注入候选选项库；新增 `POST /api/ai/playbook/cleanup` 与 UI「🧹 净化脏话术库」按钮、多选项卡片显示静默观察次数与单条「🚫 屏蔽」按钮；新增 `TestV210CleanSilentLearnAndDefaultOptionClickMode`。
- `v2.0.2`（2026-12-04，`20fe0b7`）：私有知识仓库面板内嵌「☁️ 首次绑定你的云服务器」快捷绑定卡片（`#aiVaultQuickCloudBox` + `connectCloudAndSyncVaultNow()`，仅未连云端桌面端显示，填一次地址与密码点 1 下即完成保存+校验+全量补传并自动收起变翡翠绿横幅）；新增 `VaultService.NotifyTransportChanged()` 并补齐 `/api/sync/remote-push`、`/api/sync/remote-pull` 与 `/api/config`（含 `SyncToken` 变更）自动重置补传门禁、唤醒后台补传及广播 `ai_vault` 状态，`/api/ai/vault/test` 支持直传 `sync_server_url`/`sync_token`；新增回归 `TestV202RemoteSyncTriggersVaultBackfillAndBroadcast`。
- `v2.0.1`（2026-12-03，`92f0cc1`）：免填复杂 GitHub 口令全自动上传架构（`vault_relay.go`）——桌面端复用现有云端连接走 `cloud_relay`（零 GitHub Token / 零仓库名输入），新增 `/api/ai/vault/{manifest,relay-push,relay-pull}` 端点与启动 6s 自动哈希比对补传全部离线积压私聊/群聊（支持 `YYYY-MM` 子目录与换机拉回）；云端支持单库免密 SSH Deploy Key（`git_ssh`，`data/.vault_ssh_key` 永不进导出包，推送前匿名 API 硬校验绝非公开库、`22→443` 回退与并发冲突无损合并）；前端折叠高级直连 GitHub 表单，展示翡翠绿免口令全自动状态横幅与一键跳转云端连接按钮。
- `v2.0.0`（2026-12-03，`aa26994`）：独立「📚 启动静默学习(绝对禁发)」按钮与代码级物理禁发锁（0 擅自回复、不碰未读红点、扫描已读私聊与免打扰/已读群 + 近 7 天补学）；私有 GitHub 知识与全量聊天仓库引擎（`vault_github.go`，硬校验 `private: true`、默认全自动按 `mid` 去重上传、HTTP `409` 无损合并重试、离线镜像、导出剥离 Token）；关键词场景与经验概率话术库（`playbook_bandit.go`）+ 默认 `graduated_auto` 严格三阶瀑布流；AI 自我进化 5 板块提炼 + 单客学习进展绝对零串台修复 + 红线冲突预警/批量同意跳过 + 一键回滚 + 记忆瘦身预览(`.bak`) + 四轨同步与云端双向同步。
- `v1.9.1`（2026-12-03，`23dc3a7`）：默认免费主力升级至 `gemini-3-flash-preview` + 3 档免费 Gemini 预设 + Gemini 3+/4 思考模型适配与高智商抗 503/429 级联；纯 Go 多帧 GIF 白底 3 格分镜合成器（`decodeGIFToVisionJPEG`）；Tio-IM `ct=15` 防误杀 + `coverurl` 回退 + `GIF8` 魔数校验；多轮视觉追问自动回溯带图 + 视觉防装傻/降级守卫。
- `v1.9.0`（2026-12-03，`2f8cb7f`）：切块隔离 v3 + 同前缀单客身份隔离 + `10,000` 字聚焦去噪 + Top-8 / `4,200` 字检索 + JSON 首位 `thought` 内部审题链 + 慢思精读稳定度检测 + 防抖 `10s` + 全自动拟人缓冲 `4~9s` + Check D/E 红线哨兵 + 桌面一键拉取主档案。
- `v1.8.0`（2026-12-03，`ba4dc75`）：每日讲话永久记忆库 + 中文日期/相对时间检索 + Google Docs `export?format=md` 后台每 10 分钟保鲜。
- `v1.7.0`（2026-12-03，`60c48c9`）：全自动多模态自动识图与大白话内容解释（4 分类、单轮 4 图、Gemini 地区受限容灾切换）。
- `v1.6.0`（2026-12-02，`37a494f`）：AI 主动回访静默客户引擎（静默雷达 + 三重防骚扰台账 + 手动/定时双模式）。
- `v1.5.7 ~ v1.5.10`（2026-12-02）：极简真人三档字数、私人/线下边界守卫、年龄辈分称呼、跨客户隔离、独立硬红线与快捷 Q&A、5 层防 JSON 防火墙、Tio-IM 高清抓图与视觉路由。
- `v1.0.0 ~ v1.5.6`（2026-11-29 ~ 2026-12-02）：双轨 Chrome 零白屏、Mindmap 6 导轨 UI、千号断点续跑防卡死、头像/昵称/聚餐发图、云端 24×7 模式与双向增量同步、AI 红点监听与每小时人工回复学习进化。

### 当前待办
- [ ] （推荐）Windows 桌面端下载升级或点击「检查更新」升至 **`v2.2.5`**（内置新网址 `https://web.wlxlts0.com/home` 自动切换、人民币③随机候选池自动分配与自定义文案严格防误改）。
- [ ] （可选）在后续版本考虑升级旧版 `POST /api/sync/remote-push` 对 `QuickQAs` / `HardRedlines` / `DailyBriefings` 也强制走无损合并（避免旧桌面端手动点「推送配置」覆写云端更新的 Q&A）。
- [ ] （可选）在 Google Docs 主文档中部署内置的 24 行 Apps Script 并将地址填入云端配置，即可让全自动提炼成果零人工干预直写回 Google 文档。
