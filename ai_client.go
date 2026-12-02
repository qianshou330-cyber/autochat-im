package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// AIProviderPreset describes one built-in LLM provider template shown in the UI dropdown.
type AIProviderPreset struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Tag      string `json:"tag"`      // e.g. "免费额度", "国内免费", "主力付费"
	Proto    string `json:"proto"`    // "gemini" or "openai"
	BaseURL  string `json:"base_url"`
	Model    string `json:"model"`
	Hint     string `json:"hint"`
}

// AIProviderPresets lists free-tier providers first, followed by mainstream paid / relay models.
func AIProviderPresets() []AIProviderPreset {
	return []AIProviderPreset{
		{
			ID:      "gemini_free",
			Label:   "Google Gemini（免费额度 · 推荐主力）",
			Tag:     "免费优先",
			Proto:   "gemini",
			BaseURL: "https://generativelanguage.googleapis.com",
			Model:   "gemini-flash-lite-latest",
			Hint:    "100万上下文轻松吃下完整 V3 档案，海外云服务器直连极速，自动防 503/404 级联切换",
		},
		{
			ID:      "zhipu_free",
			Label:   "智谱 GLM-4-Flash（国内官方免费）",
			Tag:     "国内免费",
			Proto:   "openai",
			BaseURL: "https://open.bigmodel.cn/api/paas/v4",
			Model:   "glm-4-flash",
			Hint:    "国内直连免翻墙、128K 上下文，非常适合作为国内电脑或备用免费通道",
		},
		{
			ID:      "siliconflow_free",
			Label:   "硅基流动 SiliconFlow（免费开源模型）",
			Tag:     "国内免费",
			Proto:   "openai",
			BaseURL: "https://api.siliconflow.cn/v1",
			Model:   "Qwen/Qwen2.5-7B-Instruct",
			Hint:    "国内直连，支持免费开源 Qwen / GLM 系列模型",
		},
		{
			ID:      "groq_free",
			Label:   "Groq Cloud（免费极速额度）",
			Tag:     "免费额度",
			Proto:   "openai",
			BaseURL: "https://api.groq.com/openai/v1",
			Model:   "llama-3.3-70b-versatile",
			Hint:    "海外服务器毫秒级响应，适合作为免费备用通道",
		},
		{
			ID:      "openrouter_free",
			Label:   "OpenRouter（:free 免费模型池）",
			Tag:     "免费额度",
			Proto:   "openai",
			BaseURL: "https://openrouter.ai/api/v1",
			Model:   "deepseek/deepseek-chat:free",
			Hint:    "聚合多款 :free 免费模型，海外直连稳定",
		},
		{
			ID:      "deepseek",
			Label:   "DeepSeek 官方（高性价比主力）",
			Tag:     "中文极佳",
			Proto:   "openai",
			BaseURL: "https://api.deepseek.com/v1",
			Model:   "deepseek-chat",
			Hint:    "国内直连，中文口语与高情商对话理解力出色",
		},
		{
			ID:      "qwen",
			Label:   "阿里云通义千问 DashScope",
			Tag:     "国内直连",
			Proto:   "openai",
			BaseURL: "https://dashscope.aliyuncs.com/compatible-mode/v1",
			Model:   "qwen-plus",
			Hint:    "阿里云官方 OpenAI 兼容接口，国内稳定高速",
		},
		{
			ID:      "doubao",
			Label:   "火山引擎豆包 Ark",
			Tag:     "国内直连",
			Proto:   "openai",
			BaseURL: "https://ark.cn-beijing.volces.com/api/v3",
			Model:   "doubao-1-5-pro-32k-250115",
			Hint:    "模型栏填写火山引擎推理接入点 ID（ep-...）或模型名",
		},
		{
			ID:      "custom_openai",
			Label:   "自定义 OpenAI 兼容中转站",
			Tag:     "自定义",
			Proto:   "openai",
			BaseURL: "https://api.openai.com/v1",
			Model:   "gpt-4o-mini",
			Hint:    "支持任意第三方中转站，填 Base URL（含 /v1）、模型名和 Key",
		},
	}
}

// LLMChannelConfig defines one provider channel (Primary or Fallback).
type LLMChannelConfig struct {
	Name        string
	Proto       string // "gemini" or "openai"
	BaseURL     string
	Model       string
	APIKey      string
	Temperature float64
}

// ChatMessageContext represents one recent message scraped from Tio-IM.
type ChatMessageContext struct {
	Mid         string `json:"mid"`
	Role        string `json:"role"`         // "customer", "self", "system"
	Sender      string `json:"sender"`
	ContentType int    `json:"content_type"` // 1=text, 4=voice, 5=video, 6=image, 8=mixed, 9=file, 12=redpacket
	Text        string `json:"text"`
	Time        string `json:"time"`
}

// AIReplyRequest carries all context needed to draft a contextual customer reply.
type AIReplyRequest struct {
	ContactName    string
	MatchedKeyword string
	Messages       []ChatMessageContext
	ContactNotes   []ContactNoteEntry
	MemoryArchive  string
	ExtraPrompt    string
	RegenerateHint string
	SplitSegments  bool
}

// AIReplyResult holds the parsed AI reply segments and diagnostic metadata.
type AIReplyResult struct {
	ShouldReply     bool     `json:"should_reply"`
	NeedsHuman      bool     `json:"needs_human,omitempty"`
	MatchedProfile  string   `json:"matched_profile"`
	MatchedSections []string `json:"matched_sections,omitempty"`
	IntentSummary   string   `json:"intent_summary"`
	Segments        []string `json:"segments"`
	Reason          string   `json:"reason"`
	UsedChannel     string   `json:"used_channel"` // "primary" or "fallback"
	UsedModel       string   `json:"used_model"`
	LatencyMs       int64    `json:"latency_ms"`
	FallbackNote    string   `json:"fallback_note,omitempty"`
	GuardRewritten  bool     `json:"guard_rewritten,omitempty"`
	ParseError      bool     `json:"parse_error,omitempty"`
}

type llmHTTPError struct {
	StatusCode int
	Body       string
	Model      string
}

func (e *llmHTTPError) Error() string {
	return fmt.Sprintf("模型 %s 返回 HTTP %d: %s", e.Model, e.StatusCode, truncateRunes(e.Body, 220))
}

func (e *llmHTTPError) isCascadeable() bool {
	return e.StatusCode == 404 || e.StatusCode == 429 || e.StatusCode == 500 || e.StatusCode == 502 || e.StatusCode == 503 || e.StatusCode == 504
}

func (e *llmHTTPError) isFallbackable() bool {
	return e.StatusCode == 402 || e.StatusCode == 403 || e.StatusCode == 404 || e.StatusCode == 429 || e.StatusCode >= 500
}

// geminiCascadeModels builds the same-key resilience chain for Google Gemini free/preview endpoints.
func geminiCascadeModels(primaryModel string) []string {
	primary := strings.TrimSpace(primaryModel)
	if primary == "" {
		primary = "gemini-flash-lite-latest"
	}
	candidates := []string{
		primary,
		"gemini-flash-lite-latest",
		"gemini-3.5-flash-lite",
		"gemini-3.5-flash",
	}
	seen := make(map[string]struct{}, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, m := range candidates {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		if _, ok := seen[m]; ok {
			continue
		}
		seen[m] = struct{}{}
		out = append(out, m)
	}
	return out
}

func callGeminiOnce(ctx context.Context, baseURL, model, apiKey, systemPrompt, userPrompt string, temp float64, forceJSON bool) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = "https://generativelanguage.googleapis.com"
	}
	endpoint := fmt.Sprintf("%s/v1beta/models/%s:generateContent?key=%s", base, url.PathEscape(model), url.QueryEscape(apiKey))

	genCfg := map[string]any{
		"temperature":     temp,
		"maxOutputTokens": 1536,
	}
	if forceJSON {
		genCfg["responseMimeType"] = "application/json"
	}

	payload := map[string]any{
		"contents": []map[string]any{
			{
				"role":  "user",
				"parts": []map[string]string{{"text": userPrompt}},
			},
		},
		"generationConfig": genCfg,
	}
	if strings.TrimSpace(systemPrompt) != "" {
		payload["system_instruction"] = map[string]any{
			"parts": []map[string]string{{"text": systemPrompt}},
		}
	}

	rawReq, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	reqCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(rawReq))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 35 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("Gemini 请求异常 (%s): %w", model, err)
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &llmHTTPError{StatusCode: resp.StatusCode, Body: string(bodyBytes), Model: model}
	}

	var parsed struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(bodyBytes, &parsed); err != nil {
		return "", fmt.Errorf("解析 Gemini 响应失败: %w", err)
	}
	var sb strings.Builder
	if len(parsed.Candidates) > 0 {
		for _, p := range parsed.Candidates[0].Content.Parts {
			sb.WriteString(p.Text)
		}
	}
	out := strings.TrimSpace(sb.String())
	if out == "" {
		return "", errors.New("Gemini 返回内容为空")
	}
	return out, nil
}

func callOpenAICompatOnce(ctx context.Context, baseURL, model, apiKey, systemPrompt, userPrompt string, temp float64) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return "", errors.New("未填写 API Base URL")
	}
	endpoint := base
	if !strings.HasSuffix(endpoint, "/chat/completions") {
		endpoint += "/chat/completions"
	}

	msgs := make([]map[string]string, 0, 2)
	if strings.TrimSpace(systemPrompt) != "" {
		msgs = append(msgs, map[string]string{"role": "system", "content": systemPrompt})
	}
	msgs = append(msgs, map[string]string{"role": "user", "content": userPrompt})

	payload := map[string]any{
		"model":       strings.TrimSpace(model),
		"messages":    msgs,
		"temperature": temp,
		"max_tokens":  1536,
		"stream":      false,
	}
	rawReq, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	reqCtx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(rawReq))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	}

	client := &http.Client{Timeout: 40 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("接口请求异常 (%s): %w", model, err)
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &llmHTTPError{StatusCode: resp.StatusCode, Body: string(bodyBytes), Model: model}
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(bodyBytes, &parsed); err != nil {
		return "", fmt.Errorf("解析模型响应失败: %w", err)
	}
	if len(parsed.Choices) == 0 || strings.TrimSpace(parsed.Choices[0].Message.Content) == "" {
		return "", errors.New("模型返回内容为空")
	}
	return strings.TrimSpace(parsed.Choices[0].Message.Content), nil
}

func invokeLLMChannel(ctx context.Context, ch LLMChannelConfig, systemPrompt, userPrompt string, forceJSON bool) (string, string, error) {
	if strings.TrimSpace(ch.APIKey) == "" {
		return "", ch.Model, errors.New("尚未填写 API Key")
	}
	temp := ch.Temperature
	if temp < 0 || temp > 1.5 {
		temp = 0.55
	}
	if strings.EqualFold(strings.TrimSpace(ch.Proto), "gemini") {
		models := geminiCascadeModels(ch.Model)
		var lastErr error
		for i, m := range models {
			txt, err := callGeminiOnce(ctx, ch.BaseURL, m, ch.APIKey, systemPrompt, userPrompt, temp, forceJSON)
			if err == nil {
				return txt, m, nil
			}
			// Graceful downgrade if an older Gemini proxy/model rejects responseMimeType with HTTP 400
			var httpErr *llmHTTPError
			if forceJSON && errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusBadRequest {
				lowBody := strings.ToLower(httpErr.Body)
				if strings.Contains(lowBody, "responsemimetype") || strings.Contains(lowBody, "response_mime_type") || strings.Contains(lowBody, "json mode") {
					if txt2, err2 := callGeminiOnce(ctx, ch.BaseURL, m, ch.APIKey, systemPrompt, userPrompt, temp, false); err2 == nil {
						return txt2, m, nil
					}
				}
			}
			lastErr = err
			if errors.As(err, &httpErr) && !httpErr.isCascadeable() {
				// 400/401 invalid key etc. — no point cascading to another Gemini model with same key
				return "", m, err
			}
			if i+1 < len(models) && ctx.Err() == nil {
				continue
			}
		}
		return "", ch.Model, lastErr
	}
	txt, err := callOpenAICompatOnce(ctx, ch.BaseURL, ch.Model, ch.APIKey, systemPrompt, userPrompt, temp)
	return txt, ch.Model, err
}

// TestLLMChannel verifies one configured provider channel with a tiny ping prompt.
func TestLLMChannel(ctx context.Context, ch LLMChannelConfig) (usedModel string, reply string, latencyMs int64, err error) {
	t0 := time.Now()
	txt, model, err := invokeLLMChannel(ctx, ch, "你是一个连通性测试助手。", "请只回复两个字：正常", false)
	return model, truncateRunes(txt, 60), time.Since(t0).Milliseconds(), err
}

func buildReplyPrompts(req AIReplyRequest) (string, string) {
	sysPrompt, userPrompt, _, _ := buildReplyPromptsDetailed(req)
	return sysPrompt, userPrompt
}

func buildReplyPromptsWithRetrieval(req AIReplyRequest) (string, string, []string) {
	sysPrompt, userPrompt, matchedLabels, _ := buildReplyPromptsDetailed(req)
	return sysPrompt, userPrompt, matchedLabels
}

func buildReplyPromptsDetailed(req AIReplyRequest) (string, string, []string, []RetrievedMemoryChunk) {
	retrieved := RetrieveRelevantMemoryChunks(req.MemoryArchive, req.ContactName, req.Messages, 6)
	matchedLabels := RetrievedChunkLabels(retrieved)
	primaryQ, carriedFromEarlier := ExtractPrimaryCustomerQuestion(req.Messages)

	var sys strings.Builder
	sys.WriteString("你现在必须严格遵守下方【前置记忆与话术标准档案】以及对话中【🎯 本次对话精准命中的档案情景原条】中的角色设定、实战方法、事实规则、客户档案与沟通风格，代表我方回复 1 对 1 私聊客户。\n\n")
	if mem := BuildEffectiveMemoryPrompt(req.MemoryArchive, req.ContactName, 48000); mem != "" {
		sys.WriteString("========== 【前置记忆与话术标准档案】 ==========\n")
		sys.WriteString(mem)
		sys.WriteString("\n========== 【档案结束】 ==========\n\n")
	} else {
		sys.WriteString("（当前尚未载入专属记忆档案，请以自然接地气、温和有共情力的中文日常口语回复。）\n\n")
	}
	if strings.TrimSpace(req.ExtraPrompt) != "" {
		sys.WriteString("【基础日常语气与称呼参考（注意：仅用于称呼和日常闲聊风格；当客户问具体方法/规则并命中档案情景时，若此处存在“每句 8~30 字”或“只带一句”等旧版简短限制，必须以下方「干货落地直出铁律」为最高优先级！）】\n")
		sys.WriteString(strings.TrimSpace(req.ExtraPrompt))
		sys.WriteString("\n\n")
	}
	sys.WriteString("【1 对 1 私聊口吻、干货落地直出与反画饼铁律（最高优先级 · 高于上方附加指令的字数限制）】\n")
	sys.WriteString("1. 干货保真 + 当场展开实操细节（严禁只报名词空壳，数字时间点零误差）：只要【🎯 本次对话精准命中的档案情景原条】或【前置记忆档案】里写明了具体做法、实操动作、关键时间点、报销/奖励数字、异议反驳或生动比喻，当客户问到对应情景时【必须当场把具体怎么做、时间点和费用/保障细节直接展开讲透】！原条里出现的具体时间点、金额档位、比例和天数必须 100% 原样精准保留，严禁四舍五入、顺口改错或瞎编！严禁只丢出几个概念名词（例如只说“把张开嘴迈开腿发圈的实招教你”却不解释怎么请客报销、怎么跑市场报销、每天哪几个时间点发新删旧）！仅去掉“各位伙伴晚上好、今天开会讲三点”这类大群主持腔，自然转成 1 对 1 接地气私聊口吻。\n")
	sys.WriteString("2. 严禁任何形式的推迟与画饼拖延：只要档案或命中原条里已经写明了具体方法、规则、时间点或话术，必须当下立刻用大白话直接讲给对方听！严禁回复任何把干货推到以后的话术（包括但不限于“回头再发你”“晚点整理给你”“等明天精神了再教你”“等你养好身子骨再教你”“改天细聊”“后面一步步教你”“慢慢跟你讲”）！\n")
	sys.WriteString("3. 干净利落的大白话，拒绝油腻戏精腔：极其接地气、温和踏实、共情力强，用熟人直爽聊天的大白话；严禁出现“看到你笑眯眯的”“先把身子骨养好”“保准你上手顺溜”等悬浮戏精或老气套话，也不说官方客服套话。\n")
	sys.WriteString("4. 标点与表情：基本纯文字大白话，偶尔顺着语气用逗号或空格断句，极少用表情（情绪特别暖时最多偶尔 1 个 😊 或 👍，不要每句都发表情）。\n")
	sys.WriteString("5. 共情与干货分寸（绝不长篇大论）：客户只是聊日常、分享生活或倾诉辛苦时，保持 1~2 句简短温暖纯共情（约 20~60 字），绝不硬拐业务；当客户问到具体做法、发展/拓展市场、规则、报销、收益或质疑且命中了档案情景原条时，干货完整度高于短句偏好，先一句简短肯定想法，紧接着把命中原条里的核心实操动作、关键时间点和报销/保障要点一次讲透（总计约 80~180 字），绝不长篇大论也不藏着掖着。\n")
	if req.SplitSegments {
		sys.WriteString("6. 按真人私聊打字习惯分气泡发送：纯日常闲聊拆 1~2 条短气泡（每条 10~35 字）；命中具体方法/规则情景时，自然拆成 2~3 条短气泡连发（每条约 25~75 字，禁止“1. 2. 3.”公文编号或大段落），第 1 条肯定想法并直接讲清前 1~2 个核心动作与费用支持，第 2~3 条把具体时间点、实操技巧和当下就能开始的一小步讲明白，放入 segments 数组。\n")
	} else {
		sys.WriteString("6. 合并为 1 条接地气大白话回复放入 segments 数组（仅 1 个元素）；命中具体方法/规则时直接把核心实操动作、费用支持与关键时间点一次讲透，不画大饼。\n")
	}
	sys.WriteString("【反面画饼 vs 满分落地示范（仅供领会表达结构，具体方法/数字/时间点必须严格以本次命中原条为准）】\n")
	sys.WriteString("- ❌ 错误（拖延画饼+只报名词空壳+油腻腔）：“看到你笑眯眯的，今天先把身子骨养好，等明天精神了，我直接把拓展和发圈的实招教你，保准你上手顺溜。”\n")
	sys.WriteString("- ✅ 满分（不拖延、直给具体动作+费用报销+固定时段+轻松落地一步）：[\"有这个想法挺好，其实起步做市场没那么复杂，第一步就是约身边信得过的朋友吃饭喝茶聊聊，按规矩提前报备聚餐费都能报销；想跑周边市场开车去，路费也能按标准报销。\",\"平时线上就坚持每天固定四个黄金时段滚动发圈，发新删旧保持朋友圈干净真实，分享时先展示自己的真实成果，朋友看得见自然愿意了解。\",\"你这几天先想想身边哪几个朋友平时聊得来，想约哪位提前跟我说，我帮着一起聊就行。\"]\n")
	sys.WriteString("7. 未知与核查类事项【严禁盲回】：如果客户询问具体的个人账目/提现到账查询、申请加仓/特批/报销审批，或问到档案里根本没写过的细节，严禁编造或客套敷衍，必须输出 should_reply=false、needs_human=true 且 segments 为空数组 []，并在 reason 写明需人工核实的事项。\n")
	sys.WriteString("8. 严禁出现“作为AI”“根据档案”“以下是回复建议”等机器人腔或括号舞台说明。\n")
	sys.WriteString("9. 必须严格输出一个合法 JSON 对象（不要加多余解释），字段格式如下：\n")
	sys.WriteString(`{"should_reply":true,"needs_human":false,"matched_profile":"命中的档案对象名或未匹配","intent_summary":"一句话概括客户意图","segments":["第一条接地气短气泡（直给核心动作与费用支持）","第二条直给具体时间点与实操细节"],"reason":"简短说明依据（写明引用了哪一条命中情景的哪些具体实操点）"}`)

	var usr strings.Builder
	usr.WriteString(fmt.Sprintf("【客户完整备注名】：%s\n", strings.TrimSpace(req.ContactName)))
	if strings.TrimSpace(req.MatchedKeyword) != "" {
		usr.WriteString(fmt.Sprintf("【命中监控关键词】：%s\n", strings.TrimSpace(req.MatchedKeyword)))
	}
	if primaryQ != "" {
		if carriedFromEarlier {
			usr.WriteString(fmt.Sprintf("【⚠️ 客户当前核心待答主问（最新一条仅为表情/短附和，切勿只围着表情寒暄或推到明天，请直接围绕此主问用命中原条给出具体实操答案）】：%s\n", primaryQ))
		} else if len(retrieved) > 0 {
			usr.WriteString(fmt.Sprintf("【客户当前核心待答主问】：%s\n", primaryQ))
		}
	}
	if len(req.ContactNotes) > 0 {
		usr.WriteString("\n【本机沉淀的该客户近期交互备忘】：\n")
		for _, n := range req.ContactNotes {
			usr.WriteString(fmt.Sprintf("- [%s] 客户曾说「%s」｜意图：%s｜我方曾回：%s\n", n.Time, n.CustomerMsg, n.IntentSummary, n.ReplySummary))
		}
	}
	if formatted := FormatRetrievedMemorySection(retrieved); formatted != "" {
		usr.WriteString("\n========== 🎯 【本次对话精准命中的档案情景原条（最高优先级 · 必须当场把具体做法/时间点/数字讲透）】 ==========\n")
		usr.WriteString(formatted)
		usr.WriteString("\n========== 【精准命中原条结束（必须直接展开原条中的具体动作、时间点与费用/保障规则，转成 2~3 条接地气私聊短气泡直给，严禁只报名词或说“等明天/回头教你”）】 ==========\n")
	}
	usr.WriteString("\n【近期私聊记录（按时间从旧到新）】：\n")
	if len(req.Messages) == 0 {
		usr.WriteString("（暂无历史文本记录）\n")
	} else {
		for _, m := range req.Messages {
			who := "客户"
			if m.Role == "self" {
				who = "我方"
			} else if m.Role == "system" {
				who = "系统"
			}
			ts := strings.TrimSpace(m.Time)
			if ts != "" {
				usr.WriteString(fmt.Sprintf("[%s] %s: %s\n", ts, who, m.Text))
			} else {
				usr.WriteString(fmt.Sprintf("%s: %s\n", who, m.Text))
			}
		}
	}
	if strings.TrimSpace(req.RegenerateHint) != "" {
		usr.WriteString("\n【人工微调重写要求】：" + strings.TrimSpace(req.RegenerateHint) + "\n")
	}
	usr.WriteString("\n请结合【🎯 本次对话精准命中的档案情景原条】、完整档案和上述最新上下文，当场给出落地干货，输出严格 JSON 格式的结果。")
	return sys.String(), usr.String(), matchedLabels, retrieved
}

var (
	stallingDeferRe   = regexp.MustCompile(`(?:回头|改天|明天|后天|晚点|过两天|过几天|有空|等有空|精神了|养好|休息好|歇好了|好点了|方便了|后面|待会|稍后|下回|之后|一步步).{0,18}(?:发你|给你|教你|细说|细聊|再聊|再讲|讲给你|整理|展开|实招|方法|干货|表格)`)
	stallingReverseRe = regexp.MustCompile(`(?:方法|实招|干货|技巧|步骤|细节|表格).{0,12}(?:回头|改天|明天|晚点|过两天|有空|精神了|休息好|后面|待会|稍后).{0,8}(?:发|给|教|讲|聊)`)
	concreteDetailRe  = regexp.MustCompile(`(?:\d{1,2}[:：]\d{2}|\d{1,2}点(?:\d{1,2}|半)|\d+\s*[%％元块天倍人单万]|报销|路费|餐补|团建|聚餐|吃饭|开车|发新删旧|时间点|时段|提前报备|包赔|随时退|到账|复利|手续费|实盘|三方|旁听|案例|执照)`)
)

// detectStallingOrHollowReply runs a sub-millisecond deterministic quality check after the
// LLM's first reply. When a high-signal playbook/rule archive chunk matched, it catches
// disguised time-deferral ("等明天精神了再教你") and hollow heading-only teasers so GenerateAIReply
// can trigger one silent corrective rewrite.
func detectStallingOrHollowReply(res AIReplyResult, retrieved []RetrievedMemoryChunk, messages []ChatMessageContext) (string, bool) {
	if !res.ShouldReply || res.NeedsHuman || len(res.Segments) == 0 {
		return "", false
	}
	var topActionable *RetrievedMemoryChunk
	for i := range retrieved {
		k := retrieved[i].Chunk.Kind
		if (k == "playbook" || k == "rule" || k == "learned") && retrieved[i].Score >= 15.0 {
			topActionable = &retrieved[i]
			break
		}
	}
	if topActionable == nil {
		return "", false
	}

	joined := strings.TrimSpace(strings.Join(res.Segments, " "))
	if joined == "" {
		return "", false
	}

	// Guard A: Any disguised time-deferral stalling ("等明天精神了把实招教你" / "回头我把方法发你")
	if stallingDeferRe.MatchString(joined) || stallingReverseRe.MatchString(joined) {
		return "回复包含推迟/画饼拖延话术（如明天/回头再教），未当场把档案里的具体方法讲出来", true
	}

	// Guard B: Hollow teaser (top matched archive chunk has concrete details/numbers/times/reimbursement,
	// yet the generated reply is very short or omits all concrete actionable details)
	chunkHasConcrete := concreteDetailRe.MatchString(topActionable.Chunk.Content)
	if chunkHasConcrete {
		replyConcreteHits := len(concreteDetailRe.FindAllString(joined, -1))
		totalRunes := len([]rune(joined))
		if replyConcreteHits == 0 && totalRunes < 95 {
			return fmt.Sprintf("精准命中了《%s》但回复仅 %d 字且未展开原条里的具体动作/时间点/费用或保障细节", topActionable.Chunk.Title, totalRunes), true
		}
	}

	return "", false
}

var (
	jsonFenceRe         = regexp.MustCompile("(?s)```(?:json)?\\s*(\\{.*?\\})\\s*```")
	jsonTrailingJunkRe  = regexp.MustCompile(`"\s*[^",}\]\s][^",}\]]{0,24}\s*\}$`)
	jsonTrailingCommaRe = regexp.MustCompile(`,\s*([}\]])`)
	shouldReplyFieldRe  = regexp.MustCompile(`"should_reply"\s*:\s*(true|false)`)
	needsHumanFieldRe   = regexp.MustCompile(`"needs_human"\s*:\s*(true|false)`)
	matchedProfFieldRe  = regexp.MustCompile(`"matched_profile"\s*:\s*"([^"\\]{0,120})"`)
	intentSummFieldRe   = regexp.MustCompile(`"intent_summary"\s*:\s*"([^"\\]{0,200})"`)
	jsonKeyValLeakRe    = regexp.MustCompile(`"[a-z_]{3,24}"\s*:\s*(?:true|false|\[|"|\d)`)
)

// looksLikeRawAIProtocolOrJSON detects raw AI JSON objects, internal schema keys,
// markdown JSON fences, or AI self-exposure phrases so they can NEVER be sent to a customer.
func looksLikeRawAIProtocolOrJSON(text string) bool {
	s := strings.TrimSpace(text)
	if s == "" {
		return false
	}
	low := strings.ToLower(s)
	// 1) Internal AI JSON schema field names
	for _, marker := range []string{
		`"should_reply"`, `"needs_human"`, `"matched_profile"`, `"intent_summary"`,
		`"segments"`, `"reason":`, `"reason" :`,
		"should_reply", "needs_human", "matched_profile", "intent_summary",
		"```json",
		"作为ai", "作为一个ai", "作为人工智能", "根据记忆档案", "以下是回复建议",
		"精准命中的档案情景原条", "自动质检拦截", "【前置记忆",
	} {
		if strings.Contains(low, marker) {
			return true
		}
	}
	// 2) Any raw JSON object wrapper containing key:value pairs
	if (strings.HasPrefix(s, "{") || strings.HasPrefix(s, "```")) && jsonKeyValLeakRe.MatchString(low) {
		return true
	}
	return false
}

// validateOutboundChatSegments is the final zero-trust firewall executed immediately before
// typing into Tio-IM (protecting BOTH full-auto sends and manual draft confirm-sends).
func validateOutboundChatSegments(segments []string) error {
	if len(segments) == 0 {
		return errors.New("回复内容为空")
	}
	for i, seg := range segments {
		if looksLikeRawAIProtocolOrJSON(seg) {
			return fmt.Errorf("第 %d 条待发内容疑似原始 JSON 或内部 AI 协议字段，安全防火墙已强制拦截阻断发送", i+1)
		}
	}
	return nil
}

// escapeRawNewlinesInJSONStrings fixes literal unescaped CR/LF inside quoted JSON strings.
func escapeRawNewlinesInJSONStrings(s string) string {
	var sb strings.Builder
	sb.Grow(len(s) + 16)
	inStr := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			sb.WriteByte(c)
			escaped = false
			continue
		}
		if c == '\\' && inStr {
			sb.WriteByte(c)
			escaped = true
			continue
		}
		if c == '"' {
			inStr = !inStr
			sb.WriteByte(c)
			continue
		}
		if inStr && c == '\n' {
			sb.WriteString(`\n`)
			continue
		}
		if inStr && c == '\r' {
			continue
		}
		sb.WriteByte(c)
	}
	return sb.String()
}

// repairJSONText safely repairs common lightweight-LLM JSON syntax glitches such as
// stray trailing tokens before "}" (e.g. `"-1}` -> `"}`), trailing commas, and unescaped newlines.
func repairJSONText(s string) string {
	out := strings.TrimSpace(s)
	out = escapeRawNewlinesInJSONStrings(out)
	out = jsonTrailingJunkRe.ReplaceAllString(out, `"}`)
	out = jsonTrailingCommaRe.ReplaceAllString(out, `$1`)
	return strings.TrimSpace(out)
}

// extractBalancedJSONArray locates `"<key>" : [ ... ]` inside a possibly truncated or corrupted
// JSON blob using a quote- and escape-aware bracket scanner.
func extractBalancedJSONArray(raw, key string) (string, bool) {
	needle := `"` + key + `"`
	idx := strings.Index(raw, needle)
	if idx < 0 {
		return "", false
	}
	i := idx + len(needle)
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\r' || raw[i] == '\n') {
		i++
	}
	if i >= len(raw) || raw[i] != ':' {
		return "", false
	}
	i++
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\r' || raw[i] == '\n') {
		i++
	}
	if i >= len(raw) || raw[i] != '[' {
		return "", false
	}
	start := i
	depth := 0
	inStr := false
	escaped := false
	for ; i < len(raw); i++ {
		c := raw[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && inStr {
			escaped = true
			continue
		}
		if c == '"' {
			inStr = !inStr
			continue
		}
		if inStr {
			continue
		}
		if c == '[' {
			depth++
		} else if c == ']' {
			depth--
			if depth == 0 {
				return raw[start : i+1], true
			}
		}
	}
	return "", false
}

type aiReplyJSONDTO struct {
	ShouldReply    *bool    `json:"should_reply"`
	NeedsHuman     *bool    `json:"needs_human"`
	MatchedProfile string   `json:"matched_profile"`
	IntentSummary  string   `json:"intent_summary"`
	Segments       []string `json:"segments"`
	Reply          string   `json:"reply"`
	Reason         string   `json:"reason"`
}

func finalizeAIReplyFromDTO(dto aiReplyJSONDTO, splitSegments bool) AIReplyResult {
	res := AIReplyResult{
		ShouldReply:    true,
		NeedsHuman:     dto.NeedsHuman != nil && *dto.NeedsHuman,
		MatchedProfile: strings.TrimSpace(dto.MatchedProfile),
		IntentSummary:  strings.TrimSpace(dto.IntentSummary),
		Reason:         strings.TrimSpace(dto.Reason),
	}
	if dto.ShouldReply != nil {
		res.ShouldReply = *dto.ShouldReply
	}
	if res.NeedsHuman || !res.ShouldReply {
		res.ShouldReply = false
		res.NeedsHuman = true
		res.Segments = []string{}
		return res
	}
	segs := dto.Segments
	if len(segs) == 0 && strings.TrimSpace(dto.Reply) != "" {
		segs = strings.Split(strings.TrimSpace(dto.Reply), "\n")
	}
	res.Segments = cleanReplySegments(segs, splitSegments)
	if len(res.Segments) == 0 {
		res.ShouldReply = false
		res.NeedsHuman = true
		return res
	}
	if err := validateOutboundChatSegments(res.Segments); err != nil {
		return AIReplyResult{
			ShouldReply: false,
			NeedsHuman:  true,
			ParseError:  true,
			Segments:    []string{},
			Reason:      err.Error(),
		}
	}
	return res
}

func rescueAIReplyFromBrokenJSON(s string, splitSegments bool) (AIReplyResult, bool) {
	var dto aiReplyJSONDTO
	hasMeta := false
	if m := shouldReplyFieldRe.FindStringSubmatch(s); len(m) == 2 {
		v := m[1] == "true"
		dto.ShouldReply = &v
		hasMeta = true
	}
	if m := needsHumanFieldRe.FindStringSubmatch(s); len(m) == 2 {
		v := m[1] == "true"
		dto.NeedsHuman = &v
		hasMeta = true
	}
	if m := matchedProfFieldRe.FindStringSubmatch(s); len(m) == 2 {
		dto.MatchedProfile = m[1]
	}
	if m := intentSummFieldRe.FindStringSubmatch(s); len(m) == 2 {
		dto.IntentSummary = m[1]
	}

	if arrRaw, ok := extractBalancedJSONArray(s, "segments"); ok {
		var segs []string
		if json.Unmarshal([]byte(arrRaw), &segs) != nil {
			_ = json.Unmarshal([]byte(repairJSONText(arrRaw)), &segs)
		}
		if len(segs) > 0 {
			dto.Segments = segs
			dto.Reason = "已从轻度损坏 JSON 中精准抢救出完整回复气泡"
			res := finalizeAIReplyFromDTO(dto, splitSegments)
			if !res.ParseError {
				return res, true
			}
		}
	}

	// If the model explicitly flagged needs_human=true or should_reply=false even in broken JSON, honor zero-reply safely.
	if hasMeta && ((dto.NeedsHuman != nil && *dto.NeedsHuman) || (dto.ShouldReply != nil && !*dto.ShouldReply)) {
		dto.Reason = "模型标记需人工核实（已安全留空不盲回）"
		return finalizeAIReplyFromDTO(dto, splitSegments), true
	}
	return AIReplyResult{}, false
}

// ParseAIReplyOutput extracts the structured JSON reply with resilient broken-JSON repair &
// segments rescue, and strictly blocks raw JSON/internal protocol leakage from ever falling back to plain text.
func ParseAIReplyOutput(raw string, splitSegments bool) AIReplyResult {
	s := strings.TrimSpace(raw)
	jsonText := s
	if m := jsonFenceRe.FindStringSubmatch(s); len(m) == 2 {
		jsonText = strings.TrimSpace(m[1])
	} else if start := strings.Index(s, "{"); start >= 0 {
		if end := strings.LastIndex(s, "}"); end > start {
			jsonText = strings.TrimSpace(s[start : end+1])
		} else {
			jsonText = strings.TrimSpace(s[start:])
		}
	}

	// Attempt 1: strict JSON unmarshal
	var dto aiReplyJSONDTO
	if err := json.Unmarshal([]byte(jsonText), &dto); err == nil && (len(dto.Segments) > 0 || strings.TrimSpace(dto.Reply) != "" || dto.ShouldReply != nil || dto.NeedsHuman != nil) {
		return finalizeAIReplyFromDTO(dto, splitSegments)
	}

	// Attempt 2: repaired JSON unmarshal (fixes stray "-1}", trailing commas, raw newlines)
	repaired := repairJSONText(jsonText)
	if repaired != jsonText {
		var dto2 aiReplyJSONDTO
		if err := json.Unmarshal([]byte(repaired), &dto2); err == nil && (len(dto2.Segments) > 0 || strings.TrimSpace(dto2.Reply) != "" || dto2.ShouldReply != nil || dto2.NeedsHuman != nil) {
			return finalizeAIReplyFromDTO(dto2, splitSegments)
		}
	}

	// Attempt 3: balanced "segments":[...] array rescue when e.g. "reason" was truncated or corrupted
	if rescued, ok := rescueAIReplyFromBrokenJSON(s, splitSegments); ok {
		return rescued
	}

	// Layer 3 Firewall: NEVER treat a broken JSON / internal protocol blob as plain chat text!
	if looksLikeRawAIProtocolOrJSON(s) || looksLikeRawAIProtocolOrJSON(jsonText) {
		return AIReplyResult{
			ShouldReply: false,
			NeedsHuman:  true,
			ParseError:  true,
			Segments:    []string{},
			Reason:      "模型返回了损坏的 JSON/内部协议报文，已强制拦截防泄露",
		}
	}

	// Plain-text fallback ONLY for genuinely clean non-JSON responses
	cleaned := strings.ReplaceAll(s, "```json", "")
	cleaned = strings.ReplaceAll(cleaned, "```", "")
	lines := strings.Split(cleaned, "\n")
	segs := cleanReplySegments(lines, splitSegments)
	if len(segs) > 0 && validateOutboundChatSegments(segs) != nil {
		return AIReplyResult{
			ShouldReply: false,
			NeedsHuman:  true,
			ParseError:  true,
			Segments:    []string{},
			Reason:      "模型纯文本输出命中内部协议拦截规则，已强制阻断",
		}
	}
	return AIReplyResult{
		ShouldReply:    len(segs) > 0,
		NeedsHuman:     len(segs) == 0,
		MatchedProfile: "常规跟进",
		IntentSummary:  "已结合记忆档案生成回复",
		Segments:       segs,
		Reason:         "模型以纯文本返回，已自动规整为分段短句",
	}
}

func cleanReplySegments(lines []string, splitSegments bool) []string {
	out := make([]string, 0, 3)
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		// Strip leading bullet markers like "1. " or "- "
		l = strings.TrimLeft(l, "•-* ")
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		out = append(out, l)
		if len(out) >= 3 {
			break
		}
	}
	if !splitSegments && len(out) > 1 {
		return []string{strings.Join(out, "\n")}
	}
	return out
}

// GenerateAIReply runs Primary channel (with Gemini same-key cascade) and automatically fails over
// to Fallback channel on 429/402/5xx/timeout errors.
func GenerateAIReply(ctx context.Context, cfg Config, req AIReplyRequest) (AIReplyResult, error) {
	primary := LLMChannelConfig{
		Name:        "primary",
		Proto:       cfg.AIReplyPrimaryProto,
		BaseURL:     cfg.AIReplyPrimaryURL,
		Model:       cfg.AIReplyPrimaryModel,
		APIKey:      cfg.AIReplyPrimaryKey,
		Temperature: cfg.AIReplyTemperature,
	}
	fallback := LLMChannelConfig{
		Name:        "fallback",
		Proto:       cfg.AIReplyFallbackProto,
		BaseURL:     cfg.AIReplyFallbackURL,
		Model:       cfg.AIReplyFallbackModel,
		APIKey:      cfg.AIReplyFallbackKey,
		Temperature: cfg.AIReplyTemperature,
	}

	sysPrompt, userPrompt, matchedSections, retrieved := buildReplyPromptsDetailed(req)

	invokeAndGuard := func(ch LLMChannelConfig, channelName string) (AIReplyResult, error) {
		t0 := time.Now()
		raw, usedModel, err := invokeLLMChannel(ctx, ch, sysPrompt, userPrompt, true)
		if err != nil {
			return AIReplyResult{}, err
		}
		res := ParseAIReplyOutput(raw, req.SplitSegments)

		// Layer 4: If JSON was unrecoverably corrupted (ParseError), retry once with strict JSON reminder.
		if res.ParseError && ctx.Err() == nil {
			retryJSONPrompt := userPrompt + "\n\n【🚨 格式修复重试】上一次输出因为 JSON 语法损坏或包含多余字符被系统安全拦截。请严格只输出一个合法 JSON 对象（不要加 markdown 代码块，不要在字符串引号外或结尾加任何多余数字/符号），确保 segments 里全是干净的自然中文私聊短句！"
			if rawRetry, modelRetry, errRetry := invokeLLMChannel(ctx, ch, sysPrompt, retryJSONPrompt, true); errRetry == nil {
				res = ParseAIReplyOutput(rawRetry, req.SplitSegments)
				if modelRetry != "" {
					usedModel = modelRetry
				}
			}
		}
		if res.ParseError {
			return AIReplyResult{}, errors.New("AI 返回了损坏的 JSON 报文，安全防火墙已强制拦截（未向客户发送任何原始报文）")
		}

		if issue, needRewrite := detectStallingOrHollowReply(res, retrieved, req.Messages); needRewrite && ctx.Err() == nil {
			rewritePrompt := userPrompt + fmt.Sprintf(
				"\n\n【🚨 自动质检拦截 · 请立即纠偏重写（最高优先级）】\n"+
					"你刚才生成的草稿是：%s\n"+
					"被拦截原因：%s\n"+
					"请立即按以下 3 条硬标准重写：\n"+
					"1. 彻底删除任何“等明天/回头/改天/休息好了再教你/发你”等推迟话术，也不要围着表情或“笑眯眯/身子骨/上手顺溜”凑字数；\n"+
					"2. 必须当场把上方【🎯 本次对话精准命中的档案情景原条】里的具体实操动作、费用/报销规则、具体时间点或核心论据用大白话直接讲透；\n"+
					"3. 输出 2~3 条接地气自然短气泡（总计 90~180 字，每条 25~75 字，无公文编号），严格返回合法 JSON 对象！",
				strings.Join(res.Segments, " / "),
				issue,
			)
			if raw2, model2, err2 := invokeLLMChannel(ctx, ch, sysPrompt, rewritePrompt, true); err2 == nil {
				res2 := ParseAIReplyOutput(raw2, req.SplitSegments)
				if !res2.ParseError && res2.ShouldReply && !res2.NeedsHuman && len(res2.Segments) > 0 {
					res = res2
					res.GuardRewritten = true
					if model2 != "" {
						usedModel = model2
					}
				}
			}
		}

		// Final output sanity check before returning segments to autoreply queue
		if res.ShouldReply && len(res.Segments) > 0 {
			if verr := validateOutboundChatSegments(res.Segments); verr != nil {
				return AIReplyResult{}, verr
			}
		}

		res.MatchedSections = matchedSections
		res.UsedChannel = channelName
		res.UsedModel = usedModel
		res.LatencyMs = time.Since(t0).Milliseconds()
		return res, nil
	}

	res, err := invokeAndGuard(primary, "primary")
	if err == nil {
		return res, nil
	}

	primaryErr := err
	canFallback := cfg.AIReplyFallbackEnabled && strings.TrimSpace(fallback.APIKey) != ""
	var httpErr *llmHTTPError
	if errors.As(primaryErr, &httpErr) && !httpErr.isFallbackable() {
		// Even on 401/400 on primary, fallback still uses a different key/provider, so allow failover!
		canFallback = canFallback && true
	}
	if !canFallback {
		return AIReplyResult{}, fmt.Errorf("主模型通道调用失败: %w", primaryErr)
	}

	resFB, fbErr := invokeAndGuard(fallback, "fallback")
	if fbErr != nil {
		return AIReplyResult{}, fmt.Errorf("主通道失败(%v)，备用通道也失败(%v)", primaryErr, fbErr)
	}
	resFB.FallbackNote = fmt.Sprintf("主通道异常已自动切换至备用模型 %s", resFB.UsedModel)
	return resFB, nil
}

// LearningDigestResult holds the structured Markdown addendum distilled from human replies.
type LearningDigestResult struct {
	Heading     string `json:"heading"`
	Summary     string `json:"summary"`
	Markdown    string `json:"markdown"`
	UsedChannel string `json:"used_channel"`
	UsedModel   string `json:"used_model"`
	LatencyMs   int64  `json:"latency_ms"`
}

// GenerateLearningDigest distills recent manual human replies into a clean Markdown update proposal
// ready for human review before committing to the memory archive.
func GenerateLearningDigest(ctx context.Context, cfg Config, samples []ManualReplySample, archiveOutline string) (LearningDigestResult, error) {
	if len(samples) == 0 {
		return LearningDigestResult{}, errors.New("暂无可整理的人工回复样本")
	}

	var sys strings.Builder
	sys.WriteString("你是一名沟通档案整理助手。请仔细学习下方【人工亲手回复客户的真实样本】，对照【现有档案结构】，提炼出结构清晰、精炼实用的 Markdown 增量更新内容，供人工审核后追加到沟通记忆档案中。\n\n")
	sys.WriteString("【整理硬要求】\n")
	sys.WriteString("1. 原汁原味保留人工回复的真实大白话表达、共情切入点与简洁节奏，绝不要把人工简短自然的话扩写成官话套话。\n")
	sys.WriteString("2. 按以下 3 个清晰小节整理（没有内容的某小节可省略，不要凑字数）：\n")
	sys.WriteString("   - **一、客户跟进进展更新**：记录对应客户的最新状态、关心点与后续应对要点。\n")
	sys.WriteString("   - **二、人工实战话术范例沉淀**：提炼「遇到什么场景/问题 → 人工真实怎么说（保留原句范例）」便于后续复用。\n")
	sys.WriteString("   - **三、AI 语气与策略修正要点**：如果样本包含「AI 原草稿 vs 人工修改后」对比，总结 AI 下次应避免什么、改成什么语气。\n")
	sys.WriteString("3. 严禁编造样本里没出现的数字、承诺或事实。\n")
	sys.WriteString("4. 必须严格输出一个合法 JSON 对象：\n")
	sys.WriteString(`{"heading":"人工回复学习归档（YYYY-MM-DD HH:MM）","summary":"一句话概括本次学到的核心收获","markdown":"整理好的完整 Markdown 正文（不含最外层大标题）"}`)

	var usr strings.Builder
	if strings.TrimSpace(archiveOutline) != "" {
		usr.WriteString("【现有记忆档案目录大纲】：\n")
		usr.WriteString(strings.TrimSpace(archiveOutline))
		usr.WriteString("\n\n")
	}
	usr.WriteString(fmt.Sprintf("【本次新增的 %d 条人工真实回复样本】：\n", len(samples)))
	for i, sp := range samples {
		usr.WriteString(fmt.Sprintf("\n--- 样本 #%d（时间：%s｜来源：%s｜客户：%s）---\n", i+1, sp.CapturedAt, sp.SourceLabel(), sp.ContactName))
		if strings.TrimSpace(sp.ContextSnippet) != "" {
			usr.WriteString("近期上下文：\n" + strings.TrimSpace(sp.ContextSnippet) + "\n")
		}
		if strings.TrimSpace(sp.CustomerText) != "" {
			usr.WriteString("客户提问/消息：" + strings.TrimSpace(sp.CustomerText) + "\n")
		}
		if strings.TrimSpace(sp.AIOriginalText) != "" {
			usr.WriteString("AI 原生成草稿：" + strings.TrimSpace(sp.AIOriginalText) + "\n")
		}
		usr.WriteString("人工最终真实回复：" + strings.TrimSpace(sp.HumanReplyText) + "\n")
	}
	usr.WriteString("\n请提炼出可直接审阅并追加进记忆档案的严格 JSON 结果。")

	primary := LLMChannelConfig{
		Name:        "primary",
		Proto:       cfg.AIReplyPrimaryProto,
		BaseURL:     cfg.AIReplyPrimaryURL,
		Model:       cfg.AIReplyPrimaryModel,
		APIKey:      cfg.AIReplyPrimaryKey,
		Temperature: 0.35,
	}
	fallback := LLMChannelConfig{
		Name:        "fallback",
		Proto:       cfg.AIReplyFallbackProto,
		BaseURL:     cfg.AIReplyFallbackURL,
		Model:       cfg.AIReplyFallbackModel,
		APIKey:      cfg.AIReplyFallbackKey,
		Temperature: 0.35,
	}

	t0 := time.Now()
	usedCh := "primary"
	raw, usedModel, err := invokeLLMChannel(ctx, primary, sys.String(), usr.String(), true)
	if err != nil {
		if cfg.AIReplyFallbackEnabled && strings.TrimSpace(fallback.APIKey) != "" {
			t0 = time.Now()
			usedCh = "fallback"
			raw, usedModel, err = invokeLLMChannel(ctx, fallback, sys.String(), usr.String(), true)
		}
		if err != nil {
			return LearningDigestResult{}, fmt.Errorf("AI 整理人工学习样本失败: %w", err)
		}
	}

	res := parseLearningDigestOutput(raw)
	res.UsedChannel = usedCh
	res.UsedModel = usedModel
	res.LatencyMs = time.Since(t0).Milliseconds()
	return res, nil
}

func parseLearningDigestOutput(raw string) LearningDigestResult {
	s := strings.TrimSpace(raw)
	jsonText := s
	if m := jsonFenceRe.FindStringSubmatch(s); len(m) == 2 {
		jsonText = strings.TrimSpace(m[1])
	} else if start := strings.Index(s, "{"); start >= 0 {
		if end := strings.LastIndex(s, "}"); end > start {
			jsonText = strings.TrimSpace(s[start : end+1])
		}
	}

	var dto struct {
		Heading  string `json:"heading"`
		Summary  string `json:"summary"`
		Markdown string `json:"markdown"`
	}
	defaultHeading := "人工回复学习归档（" + time.Now().Format("2006-01-02 15:04") + "）"
	if json.Unmarshal([]byte(jsonText), &dto) == nil && strings.TrimSpace(dto.Markdown) != "" {
		hd := strings.TrimSpace(dto.Heading)
		if hd == "" {
			hd = defaultHeading
		}
		sum := strings.TrimSpace(dto.Summary)
		if sum == "" {
			sum = "已从最新人工回复中提炼出客户进展与实战话术范例"
		}
		return LearningDigestResult{
			Heading:  hd,
			Summary:  sum,
			Markdown: strings.TrimSpace(dto.Markdown),
		}
	}
	// Plain Markdown fallback
	cleaned := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "```markdown", ""), "```", ""))
	return LearningDigestResult{
		Heading:  defaultHeading,
		Summary:  "已从最新人工回复中提炼出可审核的学习增量",
		Markdown: cleaned,
	}
}
