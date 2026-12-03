# AutoChat (`autochat-im`) 项目工程记忆 · 唯一事实来源

> **最后更新**：2026-12-03  
> **当前最新正式版**：`v1.9.1`（commit `23dc3a7`，tag `v1.9.1`，GitHub Actions Run `#47102462520`）  
> **仓库属性**：`PUBLIC`（用于 Windows / Linux 客户端免 Token 在线自动更新，**严格零敏感信息、零凭据、零私有业务数据**）  
> **私有运维记忆位置**：`qianshou330-cyber/autochat-ops-private`（`PRIVATE`，仅存放非明文密码的云端拓扑、共存服务保护约定与线上知识库盘点）

---

## 一、项目概览与技术栈

- **软件名称**：算力IM 自动登录发言助手（`AutoChat.exe` / `autochat-linux-amd64`），作者：`新一`
- **目标站点**：`https://web.jasyqm.com/home`（基于 Vue / Vuex 的 Tio-IM 网页客户端）
- **技术栈**：Go 1.25 + `chromedp`（无头/可见双轨 Chromium 自动化）+ 单文件内嵌前端 `ui/index.html`（`go:embed`，离线 `Nunito Variable` 字体，零 Node/Python 运行时依赖）
- **交付形态**：
  - Windows 64 位单文件桌面版 `AutoChat.exe`（`-ldflags "-s -w -H windowsgui -X main.AppVersion=X.Y.Z"`）
  - Linux 64 位 24×7 云端托管版 `autochat-linux-amd64`（`--server --data-dir <DIR> --listen 0.0.0.0:18080` + `AUTOCHAT_AUTH_PASS`）
  - 自动更新清单 `latest.json`（含双平台下载地址与 SHA-256，由 `.github/workflows/` 在推送 `v*` tag 时自动构建发布）
- **最新 `v1.9.1` 官方产物校验**：
  - Windows `AutoChat.exe` SHA-256：`16409566f0e7ebbd052e247178b4a759ea5903e1bd4f5b8fe350c3ba22495df4`
  - Linux `autochat-linux-amd64` SHA-256：`67a227b6cdecce87fbfd53f5eed3649c59bcb8b5879e2ecdf5d9e260570d6625`

---

## 二、代码模块地图

| 文件 | 核心职责 |
| :--- | :--- |
| `main.go` | HTTP API、SSE 广播、静态内嵌 UI、`--server` / `--version` 入口、`/api/ai/*`（含支持 `.gif` 的 `/api/ai/vision/test`）、`/api/sync/*` |
| `config.go` | `Config` 结构体（含默认主力 `gemini-3-flash-preview`、`QuickQAItem`、`DailyBriefingItem`、防抖 `2~60s`、拟人缓冲 `0~60s`）、`DefaultConfig()`、`Normalize()`、私有 `0600` 持久化 |
| `memory_store.go` | 记忆档案读写、Google Docs `export?format=md` 同步、**切块隔离 v3**（`SplitMemoryArchiveChunks`）、**智能聚焦去噪装配**（`BuildFocusedMemoryPromptDetailed`）、**单客身份键隔离**（`extractContactNameKeys`）、中文日期/相对日换算与混合检索（`RetrieveRelevantMemoryChunks`）、快捷 Q&A 与每日讲话 Markdown 渲染 |
| `ai_client.go` | Gemini + OpenAI 兼容多通道调用（3 档免费 Gemini 预设：`gemini_free`/`gemini_4_hydrogen_free`/`gemini_lite_free` + Gemini 3+/4 思考模型 `thinkingLevel: LOW`/`4096` tokens/`thought` 过滤 + 同 Key 高智商级联 + 跨通道容灾 + 视觉模型自动升档路由）、精炼微信真人 Prompt 与 GIF 3 格分镜提示词、JSON 首位 `thought` 内部审题链、**六合一确定性质检哨兵**（含视觉防装傻 `visionBluffRe`）、**5 层防 JSON/`thought` 泄露防火墙**、学习提炼与讲话解析 |
| `autoreply.go` | 独立 AI 红点监听引擎、指定客服号自动登录与 24×7 掉线重登、全量 `ws.chatList` 穿透扫描、打开会话**消息列表稳定度检测**（2×`450ms` 上限 `3.2s`）、**纯 Go 多帧 GIF 白底 3 格分镜合成器**（`decodeGIFToVisionJPEG`）、多模态 4 图抓取（`res_server` / `ws.imgList` / `ct=15` 不误杀 + `coverurl` 回退 + GIF 魔数校验 + CDP 截元素兜底）、**多轮视觉追问带图回溯**（`extractRecentVisualFollowUp`）、`shouldBlockDowngradedVisionReply` 零盲猜守卫、私人/线下边界 0-token 守卫、全自动**拟人阅读打字缓冲**、独立后台每 10 分钟记忆保鲜协程 `StartMemorySyncDaemon` |
| `followup.go` | AI 主动回访静默客户引擎（静默满 3 天 + 单客 5 天冷却 + 连追 2 次自动停追、手动批量/定时全自动双模式、红点绝对抢占优先） |
| `learning.go` | 人工改稿/手写/左屏直发样本捕获与每小时学习提案提炼、人工审核入库与双向远端回写 |
| `sync.go` | 全量 `.zip` 导出导入（自动脱敏剥离 API Key/密码）与桌面 ↔ 云端增量双向同步（`PullDataFromRemoteServer` 同步拉取 `config.json` + 头像/聚餐图 + `/api/ai/memory` 主档案） |
| `server_auth.go` | 云端模式公网门禁登录页、7 天 `HttpOnly` Cookie 鉴权、防爆破限流与同步 Token 校验 |
| `bot.go` | 批量账号切号发言引擎、群号自动查找/加群、充值金额三档随机、断点续跑、每 15 号无感重启 Chrome 防卡死、单号 3 分钟硬超时自愈 |
| `browser.go` / `envcheck.go` / `viewport.go` | 双轨浏览器探测与启动、便携版 Chrome 国内镜像自动下载、左屏实时可视化推流与空闲降频节能 |
| `avatars.go` / `nicks.go` / `dining.go` | 本地头像库、双昵称库（300 零重复）与聚餐图无水印采集/一键发群 |
| `updater.go` | GitHub Releases `latest.json` 检查、每 20 分钟后台巡检、SHA-256 校验与原子替换自重启 |
| `ui/index.html` | 单文件「清透点阵白」Mindmap 6 导轨工作台（话术/账号/头像/聚餐/AI客服/日志设置） |
| `*_test.go` | 全量单元测试与竞态测试，核心 AI 回归位于 `autoreply_test.go`（截至 `TestV191GeminiTopFreeModelsAndGIFMultiFrameVision`） |

---

## 三、不可违背的 8 条核心工程铁律

1. **双轨浏览器分离（防白屏 & 隐藏测试横幅）**：
   - 后台无头自动化优先使用内置便携版 Chrome；桌面可见主控窗口优先系统 Chrome / Edge，并带 `--no-proxy-server` 本机直连；不可回退该策略。
2. **切块隔离 v3 + 单客身份隔离（防串台元凶）**：
   - `mdBoldBulletRe` 允许 `2~180` 字粗体标题（覆盖长客户档案头）；
   - 单客子字段（`背景与进展`、`应对要点`、`画像与历史节点` 等）、11 位手机号与建联叙事块一律强制 `kind="profile"`；
   - 大群演讲修辞（`核心人设与节奏特征`、`语言风格与修辞公式`、`修辞公式`）独立标为 `kind="style_group"`，在 1 对 1 聚焦记忆与检索中强制排除；
   - `extractContactNameKeys` 必须剥离推荐人尾缀（首个 7+ 位手机号之后）、短数字序号与共享地区/团队前缀（如 `VIP`、`XX区`、`XX组`），杜绝同前缀客户互相串档或读错年龄；
   - 2 格缩进的全局新规/讲话条目必须能跳出 `inProfileLeaf` 独立成块，不得被吞进客户 `profile`。
3. **精炼聚焦装配 + Top-8 精准检索**：
   - `systemPrompt` 背景记忆由 `BuildEffectiveMemoryPrompt(..., 10000)` 聚焦精炼（优先保留当前客户 `profile` > `quick_qa` > `learned` > `briefing` 总览 > `rule` > `general` > `playbook`，将重复的原子讲话子卡与原话节录降权给按需检索）；
   - `userPrompt` 通过 `RetrieveRelevantMemoryChunks(..., 8)`（预算 `4,200` 字）精确注入最高权原条（`briefing 1.70×` > `quick_qa 1.65×` > `learned 1.45×` > `playbook 1.35×` > `rule 1.25×`），顶部常驻近 5 场每日讲话精炼摘要 + 今日真实日期（`【今日真实日期】：YYYY-MM-DD` 前缀不可破坏）。
4. **JSON 首位内部审题链 `thought` + 5 层防泄露防火墙**：
   - 常规模型 `maxOutputTokens` / `max_tokens` 为 `2048`，Gemini 3+/4 思考模型自动升为 `4096` + `thinkingLevel: "LOW"`（且在解码时跳过 `p.Thought == true` 片段）；JSON 首位要求输出 `"thought"` 内部审题字段；
   - `looksLikeRawAIProtocolOrJSON` 与 `validateOutboundChatSegments` 必须拦截任何 `"thought"`、`内部审题`、孤立括号行、任意 `"key":` 键值对行或原始 JSON，全自动与手动确认发信前双把关，100% 永不发给客户。
5. **六合一确定性质检哨兵（`< 0.1ms`）**：
   - `detectPolicyContradiction` 全部规则均由运行期 `HardRedlines` / `ExtraPrompt` / `MemoryArchive` / `QuickQAs` / `DailyBriefings` **动态激活**（源码零硬编码私名）：
     - Check A：未充值禁进群；
     - Check B：底仓锁仓禁否认；
     - Check C：自定义 `严禁说“XXX”` 动态禁词；
     - Check D：上线学习、官方群自主确认、不支持代操作/私下转发、长期不学习降层至 4 层仓（正则严禁跨逗号或 `但` 误伤合法句）；
     - Check E：核心理念「交易为辅、团队为主」顺序防说反；
   - 配合 `detectAIToneOrBloatWithOptions`（拦截 AI 官腔/客服腔/翻译腔/尬演词/视觉装傻敷衍 `visionBluffRe`/感叹号过多/简单问句啰嗦）、`detectStallingOrHollowReply`（反画饼拖延）、`detectImproperSelfTitle`（年长/年龄未明只自称「我」）、`detectHallucinatedStudioOrLocation`（跨客户工作室/地点隔离）。
6. **慢思精读真人节奏**：
   - `openChatByIDInBrowser` 打开会话后执行消息列表稳定度检测（连续 2 次 `450ms` 校验条数与末条 `mid` 不变，上限 `3.2s`）；
   - `AIReplyDebounceSec` 范围 `2~60s`（默认 `10s`）；
   - `AIReplyThinkDelayMin` / `AIReplyThinkDelayMax` 范围 `0~60s`（默认 `4~9s`，反转自动互换，显式 `0~0` 保留关闭），仅用于全自动发信前且自动扣除 LLM `LatencyMs`，草稿模式 `0` 延迟。
7. **Gemini 顶级免费高智商级联 + GIF 动图 3 格分镜全链路识图**：
   - 默认免费主力为 `gemini-3-flash-preview`（级联顺序：`gemini-3-flash-preview` → `gemini-3.8-flash` → `gemini-4-hydrogen` → `gemini-3.5-flash-lite` → `gemini-flash-lite-latest`；显式选 `gemini-flash-lite-latest` 时纯文本保留 `gemini-3.5-flash-lite` 第 2 位，带图且 `VisionModel` 留空时自动升档 `gemini-3-flash-preview`）；
   - 单轮支持连抓 **4 张**图片/GIF（`captureChatImagesWithFallbacks` 上限 `4`）；所有 GIF 一律经纯 Go `decodeGIFToVisionJPEG` 按 `DisposalMethod` 铺 `#FFFFFF` 白底合成并转 `image/jpeg`（多帧动图输出 `15%/50%/85%` 3 格横向分镜），**严禁把 `image/gif` 直发 API**；
   - Tio-IM `ct=15` 标 `[GIF表情包]`，显式媒体不再过滤 `/emoji/`、`/bq/`、`/face/`、`/emotion/` 且放宽尺寸至 `28px`（CDP `24px`），保留 `coverurl` 备用回退，Tier 1 必须校验 `GIF8` 魔数并拒绝 HTML 错误页；
   - 第 2 轮视觉追问自动由 `extractRecentVisualFollowUp` 回溯近 6 条带图；4 分类 `explain`/`error_qa`/`casual` 自动直答、`financial_verify` 硬标黄转人工；`shouldBlockDowngradedVisionReply` 在识图降级时坚决拦截纯图/GIF/视觉追问盲猜；
   - Gemini 地区受限（HTTP 400 `User location is not supported`）属于 `isFallbackable()` 自动切备用通道，国内智谱/通义/硅基自动同 Key 路由视觉模型。
8. **桌面与云端完整同步**：
   - `PullDataFromRemoteServer` 必须同时拉取 `/api/sync/manifest`（配置 + 头像/聚餐图）和 `/api/ai/memory`（完整 `memory_archive.md`），并在同步成功后广播 `ai_memory_update` SSE 事件。

---

## 四、历史踩坑与避坑档案（请勿重蹈覆辙）

1. **`mdBoldBulletRe` 字符上限过短导致陌生人档案变话术**：原 `{2,48}` 漏匹配 89~139 字的新客户标题，导致子字段 `背景与进展` 落入话术章节并获得 `1.35×` 加权。现已放宽至 `{2,180}` 并强制将子字段与手机号叙事锁为 `profile`。
2. **多段式备注共享前缀引发串档**：如 `区组-01-甲-138...-推荐人-139...` 若将 `区组` 或 `推荐人` 当作客户身份键，会导致同组/同推荐人客户互相串档甚至读错年龄。现由 `extractContactNameKeys` 严格隔离。
3. **Check D 正则误伤合法句**：若 `不会.{0,16}降层` 允许跨逗号和 `但`，会把合法句「不会开除，但长期不学习会降层到4层仓」误判违规。现改为 `[^，。！？；\n但]{0,16}`。
4. **`inferBriefingPointTopicLabel` 关键词优先级**：宽泛词「限制/自由」曾抢在「资金盘」前命中「传销」，已将明确主题锚点（`资金盘`、`传销`、`手续费`、`红线`）置顶。
5. **`TestV158` 提示词日期前缀断言**：`userPrompt` 必须保留精确的 `【今日真实日期】：` 前缀，相对日期提示写在后面的括号里。
6. **Tio-IM 图片 / GIF 抓取与 `GIF8` 魔数坑**：图片域名在 `tiocomconfig.res_server`（优先 `sessionStorage`、兜底 `localStorage`），`ct=15` 为自定义 GIF 表情包；切勿仅凭 `.gif` 后缀判定 GIF，否则主 URL 返 200 HTML 错页会被当成 GIF 阻断 `coverurl` 回退——Tier 1 必须校验 `GIF8` 魔数并拒收 `text/html`。
7. **Gemini 3+/4 思考模型参数坑**：`gemini-4-hydrogen` 拒收 `thinkingLevel: "MINIMAL"`（HTTP 400），且不设 `thinkingLevel: "LOW"` 与 `4096` tokens 会因内部思考耗尽配额返空；必须设 `thinkingLevel: "LOW"` + `4096` + 过滤 `p.Thought == true` 片段 + 单次超时控制在 `28s/35s` 以便快速级联。
8. **Linux 云端权限坑**：root 替换 `/opt/autochat/autochat` 或修改 `config.json` 后，若忘记 `chown autochat:autochat`，以非 root 运行的 `autochat.service` 会无权写配置/热更新。
9. **Google Drive CLI 导出子命令**：导出 Google Doc 为 Markdown 应使用 `gdrive readonly export <ID> <OUT> --format md`（非旧版直接 `gdrive export`）。

---

## 五、标准构建、测试与发版 SOP

```bash
# 1. 前端内嵌 JS 语法校验
python3 -c 'import re,subprocess,tempfile; s=re.findall(r"<script[^>]*>(.*?)</script>",open("ui/index.html",encoding="utf-8").read(),re.S); f=tempfile.NamedTemporaryFile("w",suffix=".js",delete=False); f.write("\n".join(s)); f.close(); subprocess.run(["node","--check",f.name],check=True); print("UI_JS_OK")'

# 2. 双平台静态检查 + 全量竞态测试
go vet ./... && GOOS=windows GOARCH=amd64 go vet ./... && go test -race -count=1 ./...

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

- `v1.9.1`（2026-12-03，`23dc3a7`）：默认免费主力升级至 `gemini-3-flash-preview` + 3 档免费 Gemini 预设（`3 Flash`/`4 Hydrogen`/`Flash-Lite 有图升档`）+ Gemini 3+/4 思考模型适配（`thinkingLevel: LOW` / `4096` / `thought` 过滤）与高智商抗 503/429 级联；纯 Go 多帧 GIF 白底 3 格分镜合成器（`decodeGIFToVisionJPEG`，永不直发 `image/gif`）；Tio-IM `ct=15` 防误杀 + `coverurl` 回退 + `GIF8` 魔数校验；多轮视觉追问自动回溯带图（`extractRecentVisualFollowUp`）+ 视觉防装傻哨兵与加强版 `VisionDowngraded` 守卫。
- `v1.9.0`（2026-12-03，`2f8cb7f`）：切块隔离 v3 + 同前缀单客身份隔离 + `10,000` 字聚焦去噪 + Top-8 / `4,200` 字检索 + JSON 首位 `thought` 内部审题链 + `2048` tokens + 微信真人直聊 Prompt 与去 AI 味黑名单 + Check D/E 红线哨兵 + 稳抓 20 条稳定度检测 + 防抖 `2~60s`(默认 `10s`) + 全自动拟人缓冲 `4~9s` + 桌面一键拉取 `/api/ai/memory` 主档案。
- `v1.8.0`（2026-12-03，`ba4dc75`）：每日讲话永久记忆库（双层高权检索 + Prompt 顶部常驻）、中文日期/相对时间检索、结构化去噪装配、Google Docs `export?format=md` 后台每 10 分钟保鲜。
- `v1.7.0`（2026-12-03，`60c48c9`）：全自动多模态自动识图与大白话内容解释（4 分类、单轮 4 图、Gemini 地区受限容灾切换）。
- `v1.6.0`（2026-12-02，`37a494f`）：AI 主动回访静默客户引擎（静默雷达 + 三重防骚扰台账 + 手动/定时双模式）。
- `v1.5.7 ~ v1.5.10`（2026-12-02）：极简真人三档字数、私人/线下边界守卫、年龄辈分称呼、跨客户隔离、独立硬红线与快捷 Q&A、5 层防 JSON 防火墙、Tio-IM 高清抓图与视觉路由。
- `v1.0.0 ~ v1.5.6`（2026-11-29 ~ 2026-12-02）：双轨 Chrome 零白屏、Mindmap 6 导轨 UI、千号断点续跑防卡死、头像/昵称/聚餐发图、云端 24×7 模式与双向增量同步、AI 红点监听与每小时人工回复学习进化。

### 当前待办
- [ ] 待用户在 Windows 桌面端点击「检查更新」升级至 `v1.9.1` 并执行「从云端拉取」后，实测真实私聊 GIF 表情包与 `gemini-3-flash-preview` 智商表现；若需云端本机也能直接调用 AI 识图，可选择在云端开启智谱免费备用通道（同 Key 自动切 `glm-4v-flash`）或配置反代中转地址。
- [ ] （可选）在后续版本考虑在草稿审核卡片中增加可折叠的 `🧠 AI 内部审题（thought）` 透视徽章（仅管理员可见，绝不发给客户）。
