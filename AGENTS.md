# AGENTS.md — AutoChat (`qianshou330-cyber/autochat-im`) 智能体交接守则

本仓库为 **公开仓库（PUBLIC）**，托管「算力IM 自动登录发言助手（AutoChat）」的 Go 源码、内嵌前端及双平台自动更新 Release。任何接手本仓库的 AI 智能体必须严格遵守以下守则：

## 1. 任务开始前 & 上下文压缩后（必做）
1. 先同步并**完整阅读**根目录 [`MEMORY.md`](./MEMORY.md)：
   ```bash
   git pull --ff-only
   ```
2. 若本次任务涉及云端 24×7 部署、红线/Q&A/讲话运维或服务器状态核验，同步读取私有运维仓库 `qianshou330-cyber/autochat-ops-private` 中的 `OPS_MEMORY.md`（若当前项目未挂载该私库则跳过，涉及连接服务器时向用户确认凭据，绝不猜测或硬编码）。

## 2. 最高优先级安全与隐私铁律
- **公开仓库零敏感信息**：严禁向本仓库源码、测试、提交记录、Release 说明、`README.md` 或 `MEMORY.md` 写入任何：
  - 服务器 IP、SSH/控制台密码、大模型 API Key、客服账号密码；
  - 真实客户/团队成员姓名、手机号、微信备注、品牌/项目私名、个人所在地、Google Docs 真实文档 ID；
  - 真实私聊截图或私有业务红线/话术原文（测试必须使用 100% 脱敏的虚构通用语料）。
- **切勿改动同机共存服务**：云端运维时只允许操作 `autochat.service`，严禁停止、重启或 reload 同机其他中继服务或 Nginx；覆盖 Linux 二进制或配置后必须恢复正确的文件属主与 `0600` 权限。

## 3. 代码修改与交付验证门禁
每次改动提交推送前必须全部通过：
1. 若修改了 `ui/index.html`，用 `node --check` 校验内嵌 `<script>` 语法；
2. 双平台静态检查 + 全量竞态测试：
   ```bash
   go vet ./... && GOOS=windows GOARCH=amd64 go vet ./... && go test -race -count=1 ./...
   ```
3. 对源码与编译出的 Windows 二进制运行隐私零泄露扫描；
4. 新发版（打 `vX.Y.Z` tag）后等待 GitHub Actions 完成，核对官方 `latest.json` 中的 Windows/Linux `sha256`；
5. **写回记忆**：凡产生新架构决策、重要踩坑或新版本发布，立即更新本仓库 `MEMORY.md`（及 `README.md` 版本说明）并 `commit + push`；涉及云端状态变更同步更新私有库 `OPS_MEMORY.md`。
