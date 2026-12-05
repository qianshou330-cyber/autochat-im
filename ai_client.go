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
	"strconv"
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
			Label:   "Google Gemini 顶级免费智商（3 Flash · 强推理+精准识图 · 推荐主力）",
			Tag:     "免费强智商",
			Proto:   "gemini",
			BaseURL: "https://generativelanguage.googleapis.com",
			Model:   "gemini-3-flash-preview",
			Hint:    "免费免绑卡高智商主力（约 3.5 秒稳出），精准读清长记忆与 GIF 表情包细节，遇 503/429 自动级联 3.8-flash / 4-hydrogen / 3.5-flash-lite",
		},
		{
			ID:      "gemini_4_hydrogen_free",
			Label:   "Google Gemini 4 准旗舰免费（4 Hydrogen · 最高智商优先）",
			Tag:     "4代免费",
			Proto:   "gemini",
			BaseURL: "https://generativelanguage.googleapis.com",
			Model:   "gemini-4-hydrogen",
			Hint:    "Gemini 4 系列唯一含免费额度的准旗舰（自动配低延迟思考模式），高峰遇 503 自动秒切 3.8-flash / 3-flash-preview 保底",
		},
		{
			ID:      "gemini_lite_free",
			Label:   "Google Gemini 极速轻量免费（Flash-Lite · 有图自动升档 3 Flash）",
			Tag:     "极速轻量",
			Proto:   "gemini",
			BaseURL: "https://generativelanguage.googleapis.com",
			Model:   "gemini-flash-lite-latest",
			Hint:    "免费额度最宽裕、纯文本极速响应；客户发图片或 GIF 表情包时自动升档至 gemini-3-flash-preview 精准识图",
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
	VisionModel string // optional vision override; blank = auto-route known providers (e.g. glm-4-flash -> glm-4v-flash)
	APIKey      string
	Temperature float64
}

// ChatMessageContext represents one recent message scraped from Tio-IM.
type ChatMessageContext struct {
	Mid               string   `json:"mid"`
	Role              string   `json:"role"`         // "customer", "self", "system"
	Sender            string   `json:"sender"`
	ContentType       int      `json:"content_type"` // 1=text, 4=voice, 5=video, 6=image, 8=mixed, 9=file, 12=redpacket, 15=gif/sticker
	Text              string   `json:"text"`
	ImageURLs         []string `json:"image_urls,omitempty"`
	FallbackImageURLs []string `json:"fallback_image_urls,omitempty"`
	Time              string   `json:"time"`
}

// AIImageAttachment carries one base64-encoded chat image/screenshot for multimodal LLM vision in draft mode.
type AIImageAttachment struct {
	MimeType      string `json:"mime_type"`
	DataBase64    string `json:"data_base64"`
	SourceURL     string `json:"source_url,omitempty"`
	Width         int    `json:"width,omitempty"`
	Height        int    `json:"height,omitempty"`
	ByteSize      int    `json:"byte_size,omitempty"`
	CaptureMethod string `json:"capture_method,omitempty"`
	IsAnimatedGIF bool   `json:"is_animated_gif,omitempty"`
	FrameCount    int    `json:"frame_count,omitempty"`
}

// AIReplyRequest carries all context needed to draft a contextual customer reply.
type AIReplyRequest struct {
	ContactName        string
	MatchedKeyword     string
	Messages           []ChatMessageContext
	Images             []AIImageAttachment
	ContactNotes       []ContactNoteEntry
	MemoryArchive      string
	QuickQAs           []QuickQAItem
	DailyBriefings     []DailyBriefingItem
	HardRedlines       string
	ExtraPrompt        string
	RegenerateHint     string
	SplitSegments      bool
	IsFollowUp         bool
	FollowUpSilentDays float64
	FollowUpHook       string
	StrictDocGrounding bool
	VaultReferenceHits []VaultRawChatHit
}

// AIReplyResult holds the parsed AI reply segments and diagnostic metadata.
type AIReplyResult struct {
	ShouldReply       bool     `json:"should_reply"`
	NeedsHuman        bool     `json:"needs_human,omitempty"`
	AnswerFoundInDocs bool     `json:"answer_found_in_docs"`
	DocEvidence       string   `json:"doc_evidence,omitempty"`
	MatchedProfile    string   `json:"matched_profile"`
	MatchedSections   []string `json:"matched_sections,omitempty"`
	IntentSummary     string   `json:"intent_summary"`
	Thought           string   `json:"thought,omitempty"` // internal pre-reply reasoning; NEVER sent to customers
	Segments          []string `json:"segments"`
	Reason            string   `json:"reason"`
	UsedChannel       string   `json:"used_channel"` // "primary" or "fallback"
	UsedModel         string   `json:"used_model"`
	LatencyMs         int64    `json:"latency_ms"`
	FallbackNote      string   `json:"fallback_note,omitempty"`
	GuardRewritten    bool     `json:"guard_rewritten,omitempty"`
	ParseError        bool     `json:"parse_error,omitempty"`
	VisionUsed        bool     `json:"vision_used,omitempty"`
	VisionDowngraded  bool     `json:"vision_downgraded,omitempty"`
	ImageCategory     string   `json:"image_category,omitempty"` // "explain" | "error_qa" | "casual" | "financial_verify"
	VisionSummary     string   `json:"vision_summary,omitempty"` // concise factual summary of what the vision model saw in the image(s)
}

type llmHTTPError struct {
	StatusCode int
	Body       string
	Model      string
}

func (e *llmHTTPError) isGeoBlocked() bool {
	return e.StatusCode == 400 && strings.Contains(strings.ToLower(e.Body), "user location is not supported")
}

func (e *llmHTTPError) Error() string {
	if e.isGeoBlocked() {
		return fmt.Sprintf("模型 %s 返回 HTTP 400（Google Gemini 拒绝了当前服务器/网络所在地区 IP）：请在支持地区节点使用、填写反代中转地址，或开启智谱免费备用通道（同 Key 自动切 glm-4v-flash 识图，国内/香港直连免翻墙）", e.Model)
	}
	return fmt.Sprintf("模型 %s 返回 HTTP %d: %s", e.Model, e.StatusCode, truncateRunes(e.Body, 220))
}

func (e *llmHTTPError) isCascadeable() bool {
	return e.StatusCode == 404 || e.StatusCode == 429 || e.StatusCode == 500 || e.StatusCode == 502 || e.StatusCode == 503 || e.StatusCode == 504
}

func (e *llmHTTPError) isFallbackable() bool {
	return e.isGeoBlocked() || e.StatusCode == 402 || e.StatusCode == 403 || e.StatusCode == 404 || e.StatusCode == 429 || e.StatusCode >= 500
}

// geminiSupportsThinkingLevel reports whether a Gemini model supports Gemini 3+/4 thinkingConfig.thinkingLevel.
func geminiSupportsThinkingLevel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" || strings.Contains(m, "lite") {
		return false
	}
	return strings.HasPrefix(m, "gemini-4") || strings.HasPrefix(m, "gemini-3")
}

// geminiCascadeModels builds the same-key resilience chain for Google Gemini free/preview endpoints.
func geminiCascadeModels(primaryModel string) []string {
	return geminiCascadeModelsForRequest(primaryModel, false)
}

// geminiCascadeModelsForRequest builds the same-key resilience chain for Google Gemini free/preview endpoints.
// High-IQ free models (gemini-3-flash-preview, gemini-3.8-flash, gemini-4-hydrogen) cascade cleanly before
// falling back to lite tiers, while explicit flash-lite primary preserves gemini-3.5-flash-lite as its 2nd text slot.
func geminiCascadeModelsForRequest(primaryModel string, hasImgs bool) []string {
	primary := strings.TrimSpace(primaryModel)
	if primary == "" {
		primary = "gemini-3-flash-preview"
	}
	low := strings.ToLower(primary)
	var candidates []string
	switch {
	case strings.Contains(low, "lite") && !hasImgs:
		candidates = []string{
			primary,
			"gemini-3.5-flash-lite",
			"gemini-3-flash-preview",
			"gemini-3.8-flash",
			"gemini-4-hydrogen",
			"gemini-flash-lite-latest",
		}
	case strings.HasPrefix(low, "gemini-4"):
		candidates = []string{
			primary,
			"gemini-3.8-flash",
			"gemini-3-flash-preview",
			"gemini-3.5-flash-lite",
			"gemini-flash-lite-latest",
		}
	case strings.HasPrefix(low, "gemini-3.8"):
		candidates = []string{
			primary,
			"gemini-3-flash-preview",
			"gemini-4-hydrogen",
			"gemini-3.5-flash-lite",
			"gemini-flash-lite-latest",
		}
	default:
		candidates = []string{
			primary,
			"gemini-3-flash-preview",
			"gemini-3.8-flash",
			"gemini-4-hydrogen",
			"gemini-3.5-flash-lite",
			"gemini-flash-lite-latest",
		}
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

func callGeminiOnce(ctx context.Context, baseURL, model, apiKey, systemPrompt, userPrompt string, temp float64, forceJSON bool, images []AIImageAttachment) (string, error) {
	useThinking := geminiSupportsThinkingLevel(model)
	txt, err := callGeminiRaw(ctx, baseURL, model, apiKey, systemPrompt, userPrompt, temp, forceJSON, useThinking, images)
	if err != nil && useThinking {
		var httpErr *llmHTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusBadRequest {
			lowBody := strings.ToLower(httpErr.Body)
			if strings.Contains(lowBody, "thinking") || strings.Contains(lowBody, "unknown name") || strings.Contains(lowBody, "invalid json payload") {
				return callGeminiRaw(ctx, baseURL, model, apiKey, systemPrompt, userPrompt, temp, forceJSON, false, images)
			}
		}
	}
	return txt, err
}

func callGeminiRaw(ctx context.Context, baseURL, model, apiKey, systemPrompt, userPrompt string, temp float64, forceJSON bool, useThinkingConfig bool, images []AIImageAttachment) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = "https://generativelanguage.googleapis.com"
	}
	endpoint := fmt.Sprintf("%s/v1beta/models/%s:generateContent?key=%s", base, url.PathEscape(model), url.QueryEscape(apiKey))

	maxTokens := 2048
	if useThinkingConfig {
		// Thinking models (Gemini 3 / 4) count internal thought tokens toward maxOutputTokens;
		// use LOW thinkingLevel + 4096 cap so visible JSON is never truncated while keeping latency fast.
		maxTokens = 4096
	}
	genCfg := map[string]any{
		"temperature":     temp,
		"maxOutputTokens": maxTokens,
	}
	if useThinkingConfig {
		genCfg["thinkingConfig"] = map[string]any{
			"thinkingLevel": "LOW",
		}
	}
	if forceJSON {
		genCfg["responseMimeType"] = "application/json"
	}

	userParts := make([]map[string]any, 0, 1+len(images))
	userParts = append(userParts, map[string]any{"text": userPrompt})
	for _, img := range images {
		b64 := strings.TrimSpace(img.DataBase64)
		if b64 == "" {
			continue
		}
		mime := strings.TrimSpace(img.MimeType)
		if mime == "" {
			mime = "image/jpeg"
		}
		userParts = append(userParts, map[string]any{
			"inline_data": map[string]string{
				"mime_type": mime,
				"data":      b64,
			},
		})
	}

	payload := map[string]any{
		"contents": []map[string]any{
			{
				"role":  "user",
				"parts": userParts,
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

	timeout := 28 * time.Second
	if len(images) > 0 || useThinkingConfig {
		timeout = 35 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(rawReq))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: timeout}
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
					Text    string `json:"text"`
					Thought bool   `json:"thought"`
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
			if p.Thought {
				continue
			}
			sb.WriteString(p.Text)
		}
	}
	out := strings.TrimSpace(sb.String())
	if out == "" {
		return "", errors.New("Gemini 返回内容为空")
	}
	return out, nil
}

func callOpenAICompatOnce(ctx context.Context, baseURL, model, apiKey, systemPrompt, userPrompt string, temp float64, forceJSON bool, images []AIImageAttachment) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return "", errors.New("未填写 API Base URL")
	}
	endpoint := base
	if !strings.HasSuffix(endpoint, "/chat/completions") {
		endpoint += "/chat/completions"
	}

	msgs := make([]map[string]any, 0, 2)
	if strings.TrimSpace(systemPrompt) != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": systemPrompt})
	}
	if len(images) == 0 {
		msgs = append(msgs, map[string]any{"role": "user", "content": userPrompt})
	} else {
		contentParts := make([]map[string]any, 0, 1+len(images))
		contentParts = append(contentParts, map[string]any{"type": "text", "text": userPrompt})
		for _, img := range images {
			b64 := strings.TrimSpace(img.DataBase64)
			if b64 == "" {
				continue
			}
			mime := strings.TrimSpace(img.MimeType)
			if mime == "" {
				mime = "image/jpeg"
			}
			contentParts = append(contentParts, map[string]any{
				"type": "image_url",
				"image_url": map[string]string{
					"url": "data:" + mime + ";base64," + b64,
				},
			})
		}
		msgs = append(msgs, map[string]any{"role": "user", "content": contentParts})
	}

	payload := map[string]any{
		"model":       strings.TrimSpace(model),
		"messages":    msgs,
		"temperature": temp,
		"max_tokens":  2048,
		"stream":      false,
	}
	if forceJSON {
		payload["response_format"] = map[string]string{"type": "json_object"}
	}
	rawReq, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	timeout := 40 * time.Second
	if len(images) > 0 {
		timeout = 50 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(rawReq))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	}

	client := &http.Client{Timeout: timeout}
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

// resolveVisionModelForChannel selects the effective multimodal model when images are attached.
// Known domestic text-only presets are automatically mapped to their same-key vision sibling
// (e.g. Zhipu free glm-4-flash -> glm-4v-flash, DashScope qwen-plus -> qwen-vl-plus, SiliconFlow -> Qwen2.5-VL-7B),
// and lightweight Gemini flash-lite models are promoted to gemini-3-flash-preview for sharper meme/sticker/screenshot vision.
func resolveVisionModelForChannel(ch LLMChannelConfig) string {
	if ov := strings.TrimSpace(ch.VisionModel); ov != "" {
		return ov
	}
	model := strings.TrimSpace(ch.Model)
	lowModel := strings.ToLower(model)
	if strings.EqualFold(strings.TrimSpace(ch.Proto), "gemini") {
		if model == "" || strings.Contains(lowModel, "lite") {
			return "gemini-3-flash-preview"
		}
		return model
	}
	lowURL := strings.ToLower(strings.TrimSpace(ch.BaseURL))
	switch {
	case strings.Contains(lowURL, "bigmodel.cn"):
		if !strings.Contains(lowModel, "4v") && !strings.Contains(lowModel, "vision") && !strings.Contains(lowModel, "vl") {
			return "glm-4v-flash"
		}
	case strings.Contains(lowURL, "dashscope"):
		if !strings.Contains(lowModel, "vl") && !strings.Contains(lowModel, "vision") {
			return "qwen-vl-plus"
		}
	case strings.Contains(lowURL, "siliconflow"):
		if !strings.Contains(lowModel, "vl") && !strings.Contains(lowModel, "vision") {
			return "Qwen/Qwen2.5-VL-7B-Instruct"
		}
	}
	return model
}

func invokeLLMChannel(ctx context.Context, ch LLMChannelConfig, systemPrompt, userPrompt string, forceJSON bool, images ...AIImageAttachment) (string, string, bool, error) {
	if strings.TrimSpace(ch.APIKey) == "" {
		return "", ch.Model, false, errors.New("尚未填写 API Key")
	}
	temp := ch.Temperature
	if temp < 0 || temp > 1.5 {
		temp = 0.55
	}
	hasImgs := len(images) > 0
	if strings.EqualFold(strings.TrimSpace(ch.Proto), "gemini") {
		baseModel := strings.TrimSpace(ch.Model)
		if hasImgs {
			baseModel = resolveVisionModelForChannel(ch)
		}
		models := geminiCascadeModelsForRequest(baseModel, hasImgs)
		var lastErr error
		for i, m := range models {
			txt, err := callGeminiOnce(ctx, ch.BaseURL, m, ch.APIKey, systemPrompt, userPrompt, temp, forceJSON, images)
			if err == nil {
				return txt, m, hasImgs, nil
			}
			// Graceful downgrade on HTTP 400: ALWAYS try keeping images with forceJSON=false FIRST before dropping images!
			var httpErr *llmHTTPError
			if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusBadRequest {
				lowBody := strings.ToLower(httpErr.Body)
				isGeoOrKey := strings.Contains(lowBody, "user location is not supported") || strings.Contains(lowBody, "api key not valid") || strings.Contains(lowBody, "api_key_invalid")
				if !isGeoOrKey {
					if forceJSON {
						if txt2, err2 := callGeminiOnce(ctx, ch.BaseURL, m, ch.APIKey, systemPrompt, userPrompt, temp, false, images); err2 == nil {
							return txt2, m, hasImgs, nil
						}
					}
					if hasImgs && (strings.Contains(lowBody, "inline_data") || strings.Contains(lowBody, "image") || strings.Contains(lowBody, "multimodal") || strings.Contains(lowBody, "unsupported")) {
						if txt2, err2 := callGeminiOnce(ctx, ch.BaseURL, m, ch.APIKey, systemPrompt, userPrompt, temp, forceJSON, nil); err2 == nil {
							return txt2, m, false, nil
						}
						if forceJSON {
							if txt3, err3 := callGeminiOnce(ctx, ch.BaseURL, m, ch.APIKey, systemPrompt, userPrompt, temp, false, nil); err3 == nil {
								return txt3, m, false, nil
							}
						}
					}
				}
			}
			lastErr = err
			if errors.As(err, &httpErr) && !httpErr.isCascadeable() {
				// 400/401 invalid key or geo-block — no point cascading to another Gemini model with same key
				return "", m, false, err
			}
			if i+1 < len(models) && ctx.Err() == nil {
				continue
			}
		}
		return "", baseModel, false, lastErr
	}

	targetModel := strings.TrimSpace(ch.Model)
	if hasImgs {
		targetModel = resolveVisionModelForChannel(ch)
	}
	txt, err := callOpenAICompatOnce(ctx, ch.BaseURL, targetModel, ch.APIKey, systemPrompt, userPrompt, temp, forceJSON, images)
	if err == nil {
		return txt, targetModel, hasImgs, nil
	}
	// Graceful downgrade on HTTP 400/404:
	// 1) ALWAYS try keeping images with forceJSON=false FIRST (many OpenAI-compat vision models like glm-4v-flash/qwen-vl reject json_object with image_url!)
	// 2) If auto-routed vision model failed (e.g. 404/400), try the original model WITH images before giving up on vision
	// 3) ONLY as last resort drop images to text-only and honestly return visionUsed=false
	var httpErr *llmHTTPError
	if errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusBadRequest || httpErr.StatusCode == http.StatusNotFound) {
		if hasImgs {
			if forceJSON && httpErr.StatusCode == http.StatusBadRequest {
				if txt2, err2 := callOpenAICompatOnce(ctx, ch.BaseURL, targetModel, ch.APIKey, systemPrompt, userPrompt, temp, false, images); err2 == nil {
					return txt2, targetModel, true, nil
				}
			}
			if targetModel != strings.TrimSpace(ch.Model) && strings.TrimSpace(ch.Model) != "" {
				if txt2, err2 := callOpenAICompatOnce(ctx, ch.BaseURL, ch.Model, ch.APIKey, systemPrompt, userPrompt, temp, false, images); err2 == nil {
					return txt2, ch.Model, true, nil
				}
			}
			// Last resort: text-only fallback on original model (honestly reports visionUsed=false!)
			if txt3, err3 := callOpenAICompatOnce(ctx, ch.BaseURL, ch.Model, ch.APIKey, systemPrompt, userPrompt, temp, forceJSON, nil); err3 == nil {
				return txt3, ch.Model, false, nil
			}
			if forceJSON {
				if txt4, err4 := callOpenAICompatOnce(ctx, ch.BaseURL, ch.Model, ch.APIKey, systemPrompt, userPrompt, temp, false, nil); err4 == nil {
					return txt4, ch.Model, false, nil
				}
			}
		} else if forceJSON && httpErr.StatusCode == http.StatusBadRequest {
			lowBody := strings.ToLower(httpErr.Body)
			if strings.Contains(lowBody, "response_format") || strings.Contains(lowBody, "json_object") || strings.Contains(lowBody, "json mode") || strings.Contains(lowBody, "unsupported") {
				if txt2, err2 := callOpenAICompatOnce(ctx, ch.BaseURL, targetModel, ch.APIKey, systemPrompt, userPrompt, temp, false, nil); err2 == nil {
					return txt2, targetModel, false, nil
				}
			}
		}
	}
	return "", targetModel, false, err
}

// TestLLMChannel verifies one configured provider channel with a tiny ping prompt.
func TestLLMChannel(ctx context.Context, ch LLMChannelConfig) (usedModel string, reply string, latencyMs int64, err error) {
	t0 := time.Now()
	txt, model, _, err := invokeLLMChannel(ctx, ch, "你是一个连通性测试助手。", "请只回复两个字：正常", false)
	return model, truncateRunes(txt, 60), time.Since(t0).Milliseconds(), err
}

type customerAddressingPolicy struct {
	Tier            string // "senior", "junior", "unknown"
	TargetHonorific string // "姐", "哥", or ""
	Evidence        string
}

var (
	contactPhoneSplitRe   = regexp.MustCompile(`\d{7,}`)
	explicitAgeRe         = regexp.MustCompile(`(\d{2})\s*岁`)
	seniorDecadeRe        = regexp.MustCompile(`(?:50|60|70)后|退休|养老|孙子|外孙|老伴|婆婆老了|农村大姐|农村妇女`)
	juniorDecadeRe        = regexp.MustCompile(`(?:95|00)后|20多岁|二十多岁|年轻姑娘|小伙子|刚毕业|大学生|在读|弟弟|妹妹|小妹|小弟`)
	femaleCueRe           = regexp.MustCompile(`\d{2}\s*岁\s*女|女性|大姐|阿姨|婆婆|农村大姐|农村妇女|老姐|姐$`)
	maleCueRe             = regexp.MustCompile(`\d{2}\s*岁\s*男|男性|大哥|大叔|老哥|哥$`)
	contactSeniorFemaleRe = regexp.MustCompile(`大姐|老姐|阿姨|婶|姨|姐`)
	contactSeniorMaleRe   = regexp.MustCompile(`大哥|老哥|大叔|伯伯|叔|哥`)
	selfTitleConfigRe     = regexp.MustCompile(`自称[“"「『]?([^\s”"」』，。、；！？（）()]{1,4}(?:哥|姐))[”"」』]?`)
	deniedLocationRe      = regexp.MustCompile(`不在([^\s，。、；！？（(）)或和及跟]{2,8})`)
	selfLocationRe        = regexp.MustCompile(`(?:目前|现在|常驻|本人|我方)在([\p{Han}A-Za-z]{2,8})`)
	studioInviteRe        = regexp.MustCompile(`(?:来|到|去)([\p{Han}A-Za-z]{2,8}工作室)`)
	selfHostStudioCueRe   = regexp.MustCompile(`当面请你|请你喝茶|请你吃饭|吃大餐|找我|来我`)
)

func primaryContactDisplayName(contactName string) string {
	s := strings.TrimSpace(contactName)
	if s == "" {
		return ""
	}
	if loc := contactPhoneSplitRe.FindStringIndex(s); loc != nil && loc[0] > 0 {
		s = strings.TrimRight(s[:loc[0]], "-_ ·")
	}
	return strings.TrimSpace(s)
}

func extractExplicitAgeValue(text string) (int, bool) {
	for _, m := range explicitAgeRe.FindAllStringSubmatch(text, -1) {
		if len(m) == 2 {
			if age, err := strconv.Atoi(m[1]); err == nil && age >= 16 && age <= 95 {
				return age, true
			}
		}
	}
	return 0, false
}

// inferCustomerAddressingPolicy infers whether the customer is senior, junior, or unknown age
// from matched contact profile, primary contact remark name (excluding trailing recommender info),
// and recent messages. Explicit age >= 38 always overrides nicknames starting with "小".
func inferCustomerAddressingPolicy(contactName string, retrieved []RetrievedMemoryChunk, messages []ChatMessageContext) customerAddressingPolicy {
	primaryName := primaryContactDisplayName(contactName)
	contactKeys := extractContactNameKeys(primaryName)

	var profileHeadBuf strings.Builder
	var profileBodyBuf strings.Builder
	for _, r := range retrieved {
		if r.Chunk.Kind != "profile" || len(contactKeys) == 0 {
			continue
		}
		headLow := strings.ToLower(r.Chunk.SectionPath + " " + r.Chunk.Title)
		bodyLow := strings.ToLower(r.Chunk.Content)
		matched := false
		for _, ck := range contactKeys {
			if strings.Contains(headLow, ck) || strings.Contains(bodyLow, ck) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		profileHeadBuf.WriteString(r.Chunk.Title)
		profileHeadBuf.WriteString("\n")
		profileBodyBuf.WriteString(r.Chunk.Title)
		profileBodyBuf.WriteString(" ")
		profileBodyBuf.WriteString(r.Chunk.Content)
		profileBodyBuf.WriteString("\n")
	}
	profileHead := profileHeadBuf.String()
	profileText := profileBodyBuf.String()

	var chatBuf strings.Builder
	for _, m := range messages {
		if m.Role == "system" {
			continue
		}
		chatBuf.WriteString(m.Text)
		chatBuf.WriteString("\n")
	}
	chatText := chatBuf.String()

	inferGenderHonorific := func(headSrc, fullSrc string) string {
		// 1) Customer's own primary remark name is highest authority (e.g. "张哥" -> 哥, "李姐" -> 姐)
		if contactSeniorMaleRe.MatchString(primaryName) {
			return "哥"
		}
		if contactSeniorFemaleRe.MatchString(primaryName) {
			return "姐"
		}
		// 2) Matched profile title line (avoids subordinate names inside profile body)
		if femaleCueRe.MatchString(headSrc) {
			return "姐"
		}
		if maleCueRe.MatchString(headSrc) {
			return "哥"
		}
		// 3) Full matched profile / chat fallback
		if femaleCueRe.MatchString(fullSrc) {
			return "姐"
		}
		if maleCueRe.MatchString(fullSrc) {
			return "哥"
		}
		return ""
	}

	// Priority 1: Explicit age in matched contact's own profile or chat (overrides "小X" nicknames!)
	if age, ok := extractExplicitAgeValue(profileText); ok {
		if age >= 38 {
			h := inferGenderHonorific(profileHead, profileText)
			return customerAddressingPolicy{Tier: "senior", TargetHonorific: h, Evidence: fmt.Sprintf("档案年龄 %d 岁", age)}
		}
		if age <= 32 {
			return customerAddressingPolicy{Tier: "junior", Evidence: fmt.Sprintf("档案年龄 %d 岁", age)}
		}
	}
	if age, ok := extractExplicitAgeValue(chatText); ok {
		if age >= 38 {
			h := inferGenderHonorific(profileHead, profileText+"\n"+chatText)
			return customerAddressingPolicy{Tier: "senior", TargetHonorific: h, Evidence: fmt.Sprintf("对话提及年龄 %d 岁", age)}
		}
		if age <= 32 {
			return customerAddressingPolicy{Tier: "junior", Evidence: fmt.Sprintf("对话提及年龄 %d 岁", age)}
		}
	}

	// Priority 2: Senior honorific in primary contact name or senior life cues (retirement, auntie/uncle, etc.)
	if contactSeniorMaleRe.MatchString(primaryName) {
		return customerAddressingPolicy{Tier: "senior", TargetHonorific: "哥", Evidence: "备注含男性年长称呼"}
	}
	if contactSeniorFemaleRe.MatchString(primaryName) {
		return customerAddressingPolicy{Tier: "senior", TargetHonorific: "姐", Evidence: "备注含女性年长称呼"}
	}
	if m := seniorDecadeRe.FindString(profileText + "\n" + chatText); m != "" {
		h := inferGenderHonorific(profileHead, profileText+"\n"+chatText)
		return customerAddressingPolicy{Tier: "senior", TargetHonorific: h, Evidence: "档案/对话体现年长或退休（" + m + "）"}
	}

	// Priority 3: Explicit junior cues (only when no senior cues matched)
	if m := juniorDecadeRe.FindString(primaryName + "\n" + profileText + "\n" + chatText); m != "" {
		return customerAddressingPolicy{Tier: "junior", Evidence: "档案/对话体现年轻（" + m + "）"}
	}

	return customerAddressingPolicy{Tier: "unknown", Evidence: "未见明确年龄线索"}
}

// extractConfiguredSeniorSelfTitles dynamically extracts brother/sister-style self-reference nicknames
// configured in runtime ExtraPrompt or memory archive (e.g. 自称“X哥”), excluding any token belonging
// to the customer's own primary remark name so customer honorifics are never falsely flagged.
func extractConfiguredSeniorSelfTitles(extraPrompt, memoryArchive, contactName string) []string {
	primaryName := primaryContactDisplayName(contactName)
	seen := make(map[string]struct{}, 4)
	out := make([]string, 0, 4)
	for _, src := range []string{extraPrompt, memoryArchive} {
		for _, m := range selfTitleConfigRe.FindAllStringSubmatch(src, -1) {
			if len(m) != 2 {
				continue
			}
			tok := strings.TrimSpace(m[1])
			if tok == "" || tok == "哥" || tok == "姐" || len([]rune(tok)) < 2 {
				continue
			}
			if primaryName != "" && strings.Contains(primaryName, tok) {
				continue
			}
			if _, ok := seen[tok]; !ok {
				seen[tok] = struct{}{}
				out = append(out, tok)
			}
		}
	}
	return out
}

// extractLocationConstraints dynamically parses declared self-locations ("目前在X") and
// explicitly denied locations ("不在X") from runtime ExtraPrompt and memory archive.
func extractLocationConstraints(extraPrompt, memoryArchive string) (selfLocations []string, deniedLocations []string) {
	seenSelf := make(map[string]struct{}, 4)
	seenDenied := make(map[string]struct{}, 4)
	trimTail := func(s string) string {
		s = strings.TrimSpace(s)
		for _, suf := range []string{"的", "了", "啦", "呢", "吧", "这边", "那边"} {
			s = strings.TrimSuffix(s, suf)
		}
		return strings.TrimSpace(s)
	}
	for _, src := range []string{extraPrompt, memoryArchive} {
		for _, m := range selfLocationRe.FindAllStringSubmatch(src, -1) {
			if len(m) == 2 {
				loc := trimTail(m[1])
				if len([]rune(loc)) >= 2 {
					if _, ok := seenSelf[loc]; !ok {
						seenSelf[loc] = struct{}{}
						selfLocations = append(selfLocations, loc)
					}
				}
			}
		}
		for _, m := range deniedLocationRe.FindAllStringSubmatch(src, -1) {
			if len(m) == 2 {
				loc := trimTail(m[1])
				if len([]rune(loc)) >= 2 {
					if _, ok := seenDenied[loc]; !ok {
						seenDenied[loc] = struct{}{}
						deniedLocations = append(deniedLocations, loc)
					}
				}
			}
		}
	}
	return selfLocations, deniedLocations
}

var (
	noUnpaidGroupRuleRe  = regexp.MustCompile(`(?:(?:没|未|不)充值.{0,12}(?:不能|不可|不得|禁止|严禁|不许).{0,8}(?:进群|入群|拉群|拉进群|进大群)|(?:必须|只有|先).{0,8}充值.{0,12}(?:才能|方可|再).{0,8}(?:进群|入群|拉群|拉进群|进大群))`)
	basePositionRuleRe   = regexp.MustCompile(`(?:有锁仓|保留底仓|除底仓外|锁底仓|需要留底仓|须留底仓)`)
	onlineLearningRuleRe = regexp.MustCompile(`(?:4层仓|四层仓|降至4层|降层|不上进不学习|正常上线|按规定进入官方|不支持代操作|私下转发)`)
	teamFirstRuleRe      = regexp.MustCompile(`交易为辅.{0,4}团队为主`)
	explicitBanPhraseRe  = regexp.MustCompile(`(?:严禁(?:再)?(?:说|提)|不要(?:再)?(?:说|提)|别(?:再)?(?:说|提)|禁说|禁止(?:再)?(?:说|提))[“"「『]([^”"」』\r\n]{2,28})[”"」』]`)
	redlinePrefixTrimRe  = regexp.MustCompile(`^(?:\d+[.、)]\s*|[•\-*]\s*)`)
)

func parseHardRedlineItems(raw string) []string {
	cleaned := strings.TrimSpace(strings.ReplaceAll(raw, "\r\n", "\n"))
	if cleaned == "" {
		return nil
	}
	lines := strings.Split(cleaned, "\n")
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		s := strings.TrimSpace(redlinePrefixTrimRe.ReplaceAllString(strings.TrimSpace(l), ""))
		if s == "" {
			continue
		}
		out = append(out, s)
	}
	return out
}

func collectRuleSearchSources(req AIReplyRequest, extraArchive string) []string {
	sources := make([]string, 0, 6+len(req.QuickQAs)+len(req.DailyBriefings))
	for _, s := range []string{req.HardRedlines, req.ExtraPrompt, req.MemoryArchive, extraArchive} {
		if strings.TrimSpace(s) != "" {
			sources = append(sources, s)
		}
	}
	for _, qa := range req.QuickQAs {
		if strings.TrimSpace(qa.Answer) != "" {
			sources = append(sources, qa.Answer)
		}
	}
	for _, br := range req.DailyBriefings {
		for _, kp := range br.KeyPoints {
			if strings.TrimSpace(kp) != "" {
				sources = append(sources, kp)
			}
		}
		if strings.TrimSpace(br.RawText) != "" {
			sources = append(sources, br.RawText)
		}
	}
	return sources
}

func hasNoUnpaidGroupEntryRule(sources ...string) bool {
	for _, src := range sources {
		if noUnpaidGroupRuleRe.MatchString(src) {
			return true
		}
	}
	return false
}

func hasBasePositionLockupRule(sources ...string) bool {
	for _, src := range sources {
		if basePositionRuleRe.MatchString(src) {
			return true
		}
	}
	return false
}

func hasOnlineLearningAttendanceRule(sources ...string) bool {
	for _, src := range sources {
		if onlineLearningRuleRe.MatchString(src) {
			return true
		}
	}
	return false
}

func hasTeamFirstPhilosophyRule(sources ...string) bool {
	for _, src := range sources {
		if teamFirstRuleRe.MatchString(src) {
			return true
		}
	}
	return false
}

func extractExplicitForbiddenPhrases(redlines, extraPrompt string) []string {
	seen := make(map[string]struct{}, 8)
	out := make([]string, 0, 8)
	for _, src := range []string{redlines, extraPrompt} {
		for _, m := range explicitBanPhraseRe.FindAllStringSubmatch(src, -1) {
			if len(m) != 2 {
				continue
			}
			for _, part := range strings.Split(m[1], "/") {
				tok := strings.TrimSpace(part)
				if len([]rune(tok)) < 2 {
					continue
				}
				if _, ok := seen[tok]; !ok {
					seen[tok] = struct{}{}
					out = append(out, tok)
				}
			}
		}
	}
	return out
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
	effectiveArchive := req.MemoryArchive
	if len(req.QuickQAs) > 0 && !strings.Contains(effectiveArchive, "【快捷标准 Q&A") {
		effectiveArchive = MergeMemoryWithQuickQAs(effectiveArchive, req.QuickQAs)
	}
	if len(req.DailyBriefings) > 0 && !strings.Contains(effectiveArchive, "【每日讲话 / 群公告永久记忆库") {
		effectiveArchive = MergeMemoryWithBriefings(effectiveArchive, req.DailyBriefings)
	}
	retrieved := RetrieveRelevantMemoryChunks(effectiveArchive, req.ContactName, req.Messages, 8)
	matchedLabels := RetrievedChunkLabels(retrieved)
	primaryQ, carriedFromEarlier := ExtractPrimaryCustomerQuestion(req.Messages)
	addrPolicy := inferCustomerAddressingPolicy(req.ContactName, retrieved, req.Messages)
	hardRedlineItems := parseHardRedlineItems(req.HardRedlines)
	ruleSources := collectRuleSearchSources(req, effectiveArchive)
	noUnpaidGroupActive := hasNoUnpaidGroupEntryRule(ruleSources...)
	baseLockupActive := hasBasePositionLockupRule(ruleSources...)
	onlineLearningActive := hasOnlineLearningAttendanceRule(ruleSources...)
	teamFirstActive := hasTeamFirstPhilosophyRule(ruleSources...)
	nowCN := memoryNowFunc()

	var sys strings.Builder
	sys.WriteString("你是真人业务负责人，正在用微信/IM 与客户 1 对 1 私聊。严格遵守下方【前置记忆与话术标准档案】以及对话中【🚫 硬性业务红线】、【📢 近期每日讲话】和【🎯 精准命中原条】中的事实与口径。\n\n")
	if mem := BuildEffectiveMemoryPrompt(effectiveArchive, req.ContactName, 10000); mem != "" {
		sys.WriteString("========== 【前置记忆与话术标准档案（已自动去噪过滤无关客户与演讲模板）】 ==========\n")
		sys.WriteString(mem)
		sys.WriteString("\n========== 【档案结束】 ==========\n\n")
	} else {
		sys.WriteString("（当前尚未载入专属记忆档案，请以自然接地气、温和有共情力的中文日常口语回复。）\n\n")
	}
	if strings.TrimSpace(req.ExtraPrompt) != "" {
		sys.WriteString("【我方本人基础事实与补充参考（我方真实所在地等事实须严格遵守；若与硬红线冲突以红线为准）】\n")
		sys.WriteString(strings.TrimSpace(req.ExtraPrompt))
		sys.WriteString("\n\n")
	}
	sys.WriteString("【1 对 1 微信真人直聊核心准则（最高优先级）】\n")
	sys.WriteString("1. 先在 JSON 首位 `thought` 内部审题（绝不发给客户）：先看清对方最后一句真正在问什么、逐字核对红线/讲话/Q&A准确数字与条款、严禁答非所问或复读我方刚说过的话；档案和讲话里没写明的冷门私事直接标黄转人工，绝不胡编。\n")
	sys.WriteString("2. 彻底去 AI 味、像微信熟人随手打字：语气接地气、温和踏实、有共情力，用短句自然断句、感叹号整轮最多 0~1 个；严禁官腔/客服腔/翻译腔/尬演词（如「按照/根据公司规定」「平台本身就是」「积蓄实力」「真金白银的底气」「的哦」「长官」「综上所述」「需要注意的是」「非常理解您的」「不用有任何压力」「随时问我哦」「整安逸」「搞快点」「把人带起来」「一直都在这摆着」）。\n")
	if req.SplitSegments {
		sys.WriteString("3. 三档极简字数 + 绝不拖延：简单问答/要链接/日常闲聊给 1~2 条极短气泡（10~45 字，日常倾诉仅温暖纯共情不拐业务）；复杂实操/规则/深度反驳命中原条时必须当场把关键动作、精确数字、时间点与费用支持讲透（55~120 字，2~3 条短气泡连发，绝不长篇大论，禁止 1.2.3. 公文编号），严禁任何形式的推迟与画饼拖延（绝不说回头发你/明天再教）。\n")
	} else {
		sys.WriteString("3. 三档极简字数 + 绝不拖延：简单问答/日常闲聊仅 10~45 字极简直给（日常倾诉纯共情不拐业务）；复杂实操/规则问句当场讲透关键动作、精确数字与时间点（55~120 字，绝不长篇大论），严禁任何形式的推迟与画饼拖延，合并为 1 条简洁回复放入 segments。\n")
	}
	sys.WriteString("4. 辈分称呼与跨客户隔离：年长客户喊「哥/姐」且我方只自称「我」；年龄未明一律只自称「我」；档案中其他客户的经历、城市与工作室严禁张冠李戴到当前客户或我方本人头上。\n")
	sys.WriteString("5. 识图直解 vs 严格转人工：清晰页面截图/红箭头教程/报错弹窗/规则图直接大白话讲清重点与步骤（should_reply=true, needs_human=false）；仅当涉及本人自拍/语音视频/私联/后台个人查账/转账回执/办理退本结算/加仓或报销审批/极度模糊看不清时，输出 should_reply=false、needs_human=true 且 segments=[]。\n")
	sys.WriteString("【AI 官腔 ❌ vs 微信真人 ✅ 对照示范（体会极简口语节奏，具体规则/数字严格以红线和命中原条为准）】\n")
	sys.WriteString("- ❌「按照公司规定，当天亏损必须当天找客服登记，过时不候的哦！」→ ✅ [\"昨天没及时登记的话今天补不了了\",\"公司兜底只认当天找客服报备，下次发现亏了马上登记就行\"]\n")
	sys.WriteString("- ❌「平台本身就是实盘交易，手续费是为了让公司积蓄实力，有真金白银的底气兜底。」→ ✅ [\"手续费主要是用来给大家兜底包赔的，真遇到亏单公司能稳稳赔出来\"]\n")
	sys.WriteString("- ❌「12000静态收益2500-4000，团队做得好的长官可以选择复利升仓。」→ ✅ [\"投12000一个月大概2500到4000浮动，复利会更多\",\"加仓有门槛不是想加就能加，做得好一般直接靠复利升仓\"]\n")
	sys.WriteString("- ❌「非常理解您的辛苦，不用有任何压力，有任何问题随时问我哦！」→ ✅ [\"辛苦了，忙了一天早点歇着，缓过来再聊\"]\n")
	sys.WriteString("6. 严禁出现“作为AI”“根据档案”“以下是回复建议”等机器人腔，必须严格输出一个合法 JSON 对象：\n")
	if len(req.Images) > 0 {
		sys.WriteString(`{"thought":"内部审题(绝不发给客户)：1.对方最后一句和图片问啥 2.核对红线/讲话/Q&A准确口径 3.怎么极简大白话短答","should_reply":true,"needs_human":false,"answer_found_in_docs":true,"doc_evidence":"命中的文档/图片依据","image_category":"explain","vision_summary":"一句话客观概括图片里的核心标题/步骤/报错内容","matched_profile":"命中的档案对象名或未匹配","intent_summary":"一句话概括客户意图","segments":["第一条极简大白话图解短气泡","第二条简洁直给步骤重点"],"reason":"简短说明依据"}`)
	} else {
		sys.WriteString(`{"thought":"内部审题(绝不发给客户)：1.对方最后一句真正在问啥 2.核对红线/讲话/Q&A准确口径 3.怎么极简微信大白话短答","should_reply":true,"needs_human":false,"answer_found_in_docs":true,"doc_evidence":"命中的文档条款简述（若文档无依据填无）","matched_profile":"命中的档案对象名或未匹配","intent_summary":"一句话概括客户意图","segments":["第一条极简真人短气泡","第二条简洁直给重点"],"reason":"简短说明依据"}`)
	}

	var usr strings.Builder
	if len(hardRedlineItems) > 0 || noUnpaidGroupActive || baseLockupActive || onlineLearningActive || teamFirstActive {
		usr.WriteString("========== 🚫 【硬性业务红线（最高优先级 · 绝对高于历史档案与旧指令 · 严禁违背或说反）】 ==========\n")
		for idx, item := range hardRedlineItems {
			usr.WriteString(fmt.Sprintf("%d. %s\n", idx+1, item))
		}
		if noUnpaidGroupActive {
			usr.WriteString("- 【强约束 · 进群门槛】：没充值/未充值一律不能进群，必须完成充值成为正式成员后才能进群！严禁建议或答应“先拉未充值朋友进群看看 / 先进群旁听 / 感受氛围”！\n")
		}
		if baseLockupActive {
			usr.WriteString("- 【强约束 · 锁仓底仓与退出】：平时账户有锁仓/保留底仓机制（除底仓外盈利按规随时提现），严禁说“没有锁仓 / 不搞锁仓 / 零锁仓”；若想退出随时可以申请退出结算本金，推荐人对应的推荐奖励按规收回（若客户本人明确要办理退出结算则转人工）。\n")
		}
		if onlineLearningActive {
			usr.WriteString("- 【强约束 · 上线学习与降层 4 层仓】：平时必须本人正常上线进官方群看通知、学习并自主确认订单，不支持代操作或私下转发！不发展市场不会被开除，但长期不上进不学习、态度不端正的成员会降层至 4 层仓买入！严禁说“可以不上线 / 没硬性要求在群里 / 不会降层”！\n")
		}
		if teamFirstActive {
			usr.WriteString("- 【强约束 · 投资理念顺序】：公司投资理念固定是「交易为辅、团队为主、合作共赢、良性发展」，严禁说反成“交易为主、团队为辅”！\n")
		}
		usr.WriteString("========== 【硬性业务红线结束】 ==========\n\n")
	}
	usr.WriteString(fmt.Sprintf("【今日真实日期】：%s（北京时间 · 昨天=%s，前天=%s；涉及“今天/昨天/本月”严禁照搬过期日期！）\n",
		nowCN.Format("2006-01-02"), nowCN.AddDate(0, 0, -1).Format("2006-01-02"), nowCN.AddDate(0, 0, -2).Format("2006-01-02")))
	if recentBriefings := FormatRecentBriefingsAlwaysOn(req.DailyBriefings, nowCN, 5); recentBriefings != "" {
		usr.WriteString("\n========== 📢 【近期每日讲话 / 群公告核心知识点（最高优先级 · 严禁遗忘 · 灵活拆点短答）】 ==========\n")
		usr.WriteString("使用铁律：① 客户问到其中某个具体问题（如提款手续费、不分享会不会被踢、传销/资金盘质疑、月回报/加仓限制、当天亏损补单时限、红线清退冻结、官网更新等）时，只灵活抽取对应的 1~2 条核心知识点，用接地气大白话做 1~2 句简短回复（约 25~65 字），严禁把整场讲话流水账全背出来！② 只有客户明确问「昨天/某月某日群里讲了什么重点」时，才对照对应日期用 2~3 条简短气泡条理概括当天最核心的 3~5 个要点（不串日期）。\n\n")
		usr.WriteString(recentBriefings)
		usr.WriteString("\n========== 【近期每日讲话结束】 ==========\n\n")
	}
	usr.WriteString(fmt.Sprintf("【⚠️ 当前唯一对话客户备注名（严禁把档案中其他客户的城市、工作室或经历张冠李戴到本对话）】：%s\n", strings.TrimSpace(req.ContactName)))
	switch addrPolicy.Tier {
	case "senior":
		h := addrPolicy.TargetHonorific
		if h == "" {
			h = "哥/姐"
		}
		usr.WriteString(fmt.Sprintf("【⚠️ 本次称呼与自称约束（严格遵守 · %s）】：对方为年长客户，称呼对方请自然亲切喊「%s」（有固定称呼顺着叫）；我方一律只自称「我」，绝对禁止自称任何“X哥”类高辈分称呼！\n", addrPolicy.Evidence, h))
	case "junior":
		usr.WriteString(fmt.Sprintf("【⚠️ 本次称呼与自称约束（%s）】：对方年纪较轻，自然称呼对方名字/小名即可；我方以「我」为主，熟络亲切时可自然用「我」或偶尔带一次人设哥哥类自称，不要句句挂嘴边。\n", addrPolicy.Evidence))
	default:
		usr.WriteString("【⚠️ 本次称呼与自称约束（年龄未明）】：看不出对方具体年龄，直接自然开口聊（不生硬套哥/姐）；我方一律只自称「我」，绝不随便自称“X哥”！\n")
	}
	if strings.TrimSpace(req.MatchedKeyword) != "" {
		usr.WriteString(fmt.Sprintf("【命中监控关键词】：%s\n", strings.TrimSpace(req.MatchedKeyword)))
	}
	if primaryQ != "" {
		if carriedFromEarlier {
			usr.WriteString(fmt.Sprintf("【⚠️ 客户当前核心待答主问（最新一条仅为表情/短附和，切勿只围着表情寒暄或推到明天，请直接围绕此主问简洁直给答案）】：%s\n", primaryQ))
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
	if len(req.VaultReferenceHits) > 0 {
		usr.WriteString("\n【🏛️ 私有仓库历史高匹配人工实聊参考（仅学习真实大白话口吻与口径，严禁泄露任何其他客户姓名）】：\n")
		for i, h := range req.VaultReferenceHits {
			usr.WriteString(fmt.Sprintf("(%d) 类似提问：%s → 人工曾回复：%s\n", i+1, h.Question, h.HumanReply))
		}
	}
	if formatted := FormatRetrievedMemorySection(retrieved); formatted != "" {
		usr.WriteString("\n========== 🎯 【本次对话精准命中的档案情景原条（最高优先级 · 简单问答极简直给，复杂方法当场讲清实操不画饼）】 ==========\n")
		usr.WriteString(formatted)
		usr.WriteString("\n========== 【精准命中原条结束（严禁违背硬性业务红线，严禁编造档案外地址/承诺，严禁AI官腔废话，严禁拖延画饼）】 ==========\n")
	}
	if req.StrictDocGrounding && len(req.Images) == 0 && !req.IsFollowUp {
		usr.WriteString("\n========== 📄 【第 2 阶严格有据查文档守卫（铁律：文档无答案必须留空转人工！）】 ==========\n")
		usr.WriteString("当前仓库关键词库未命中此问题，你正在执行「第 2 阶：从记忆文档/快捷Q&A/每日讲话/硬红线中寻找有据答案」：\n")
		usr.WriteString("1. 如果上方【硬性业务红线】、【近期每日讲话】、【精准命中原条】或【前置记忆档案】中确实明确写明了能直接回答该问题的依据（或属于日常打招呼/纯情绪安抚），请设置 \"answer_found_in_docs\": true，在 \"doc_evidence\" 简写命中的出处条款，并给出极简微信真人短答供人工核对。\n")
		usr.WriteString("2. 如果客户问的是业务规则/活动/费用/流程/账号/政策细节，而上方所有文档里根本没有写明对应答案，**严禁猜测、严禁编造、严禁胡乱应付**！必须输出 \"answer_found_in_docs\": false、\"should_reply\": false、\"needs_human\": true、\"segments\": []，并在 \"reason\" 明确写明「文档未找到明确依据，请人工回复」！\n")
		usr.WriteString("========== 【严格有据查文档守卫结束】 ==========\n")
	}
	if len(req.Images) > 0 {
		gifHints := make([]string, 0, len(req.Images))
		for idx, img := range req.Images {
			if img.IsAnimatedGIF {
				if img.FrameCount > 0 {
					gifHints = append(gifHints, fmt.Sprintf("第 %d 张是 %d 帧 GIF 动图提取的 3 格横向关键帧分镜（左=开头、中=中段、右=结尾，属于同一个动态表情包）", idx+1, img.FrameCount))
				} else {
					gifHints = append(gifHints, fmt.Sprintf("第 %d 张是 GIF 动图提取的 3 格横向关键帧分镜（左=开头、中=中段、右=结尾，属于同一个动态表情包）", idx+1))
				}
			}
		}
		usr.WriteString(fmt.Sprintf("\n【🖼️ 本次附带客户发来的 %d 张聊天截图/图片/表情包（按发送先后从第 1 张到第 %d 张排列 · 多模态自动识图并解释内容）】：\n", len(req.Images), len(req.Images)))
		if len(gifHints) > 0 {
			usr.WriteString("【🎞️ 动图分镜说明】：" + strings.Join(gifHints, "；") + "。请将 3 格当成同一个连贯动作来理解，不要当成 3 张无关的图。\n")
		}
		usr.WriteString("请先仔细完整阅读每一张图片中的人物/萌娃神态、动作、装饰物、角落水印与配文、标题、全部中文文字、红框/红箭头标注、步骤编号（如 01/02/03）、按钮名称与报错弹窗，将客观看到的核心内容简明写入 vision_summary，并严格按以下 4 类给 image_category 分类与作答：\n")
		usr.WriteString("1) image_category=\"explain\"【App 页面截图 / 操作教程图 / 带红框红箭头指引 / 功能菜单 / 公告文字 / 行情或信息图】：\n")
		usr.WriteString("   - 哪怕客户没打任何字，也要像真人朋友一样用极简大白话把图片里的核心内容、重点和每一步怎么操作讲明白（1~3 条短气泡，自动忽略图里无关广告/快讯/行情数字，有红框或红箭头就顺着箭头一步步说明点哪里、填什么），绝不要无故转人工！（should_reply=true, needs_human=false）\n")
		usr.WriteString("2) image_category=\"error_qa\"【操作报错 / 提示弹窗 / 规则页面疑问截图】（如弹窗提示资金不足、可提现金额不足、操作失败等）：\n")
		usr.WriteString("   - 精准读取报错弹窗文字，优先对照【快捷标准 Q&A】、【硬性业务红线】与【精准命中原条】，直接简短给出核心原因与解决办法！（should_reply=true, needs_human=false）\n")
		usr.WriteString("3) image_category=\"casual\"【GIF 动态表情包 / 萌娃或网红梗图 / 斗图贴纸 / 日常生活 / 美食 / 风景 / 随手拍】：\n")
		usr.WriteString("   - 仔细辨认画面中的人物/萌娃特征、连贯表情动作、装饰细节、角落水印或配文笑点与情绪；直接围绕你实际看到的画面自然接话或回答客户追问（10~45 字，像微信熟人自然聊图、绝不硬拐业务）；若不确定某位具体网红名字或角落极小水印看不太清，切勿强行瞎猜胡编名字，如实精准描绘人物神态、装饰与画面笑点即可，**严禁装傻敷衍反问「快跟我说说是什么 / 猜不出来 / 里面藏了个啥 / 揭秘一下」**！（should_reply=true, needs_human=false）\n")
		usr.WriteString("4) image_category=\"financial_verify\"【仅限：转账打款回执 / 银行卡收付款凭证 / 需查后台个人账单异常核验 / 极度模糊完全看不清文字的图】：\n")
		usr.WriteString("   - 严禁编造“已到账/已核实”，必须在 vision_summary 客观写明图里看到的金额或信息，并输出 should_reply=false、needs_human=true、segments=[]，在 reason 写明需人工核对的事项！\n")
		// Even on image-only messages (zero text tokens), surface up to 6 Quick Q&As directly so multimodal vision can match screenshot errors reliably!
		alreadyHasQA := make(map[string]struct{}, len(retrieved))
		for _, r := range retrieved {
			if r.Chunk.Kind == "quick_qa" {
				alreadyHasQA[r.Chunk.Title] = struct{}{}
			}
		}
		var extraQAs []MemoryChunk
		for _, ch := range SplitMemoryArchiveChunks(effectiveArchive) {
			if ch.Kind != "quick_qa" {
				continue
			}
			if _, ok := alreadyHasQA[ch.Title]; ok {
				continue
			}
			extraQAs = append(extraQAs, ch)
			if len(extraQAs) >= 6 {
				break
			}
		}
		if len(extraQAs) > 0 {
			usr.WriteString("\n【📚 快捷标准 Q&A 对照参考（供结合截图报错内容精准匹配）】：\n")
			for i, qaCh := range extraQAs {
				usr.WriteString(fmt.Sprintf("(%d) %s\n%s\n", i+1, qaCh.Title, truncateRunes(qaCh.Content, 260)))
			}
		}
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
	if req.IsFollowUp {
		usr.WriteString(fmt.Sprintf("\n========== 🔔 【本次任务类型：主动回访静默客户（已静默 %.1f 天）】 ==========\n", req.FollowUpSilentDays))
		usr.WriteString("对方已经静默数天未联系，你现在是主动发消息轻关怀或接着上次话茬自然续聊（并非被动回答新问题），必须严格遵守：\n")
		usr.WriteString("1. 【先接话茬，再轻关怀】：优先根据下方【近期私聊记录】和【本机备忘】，顺口接住上次聊过的近况、计划、顾虑或未完话题自然续聊；若上次无具体话茬，就结合该客户档案背景发一句温和接地气的日常问候破冰。\n")
		usr.WriteString("2. 【极简真人 15~45 字 · 1~2 句短气泡】：像老朋友随手发一句微信，自然轻松、零压迫感！严禁群发套话（如“好久不见最近怎么样”“亲在吗”“打扰一下”“很久没联系了”），严禁硬推充值、催单或发公告式广告！\n")
		if strings.TrimSpace(req.FollowUpHook) != "" {
			usr.WriteString(fmt.Sprintf("3. 【本次回访引子 / 切入点】：%s（请自然揉进该客户自己的语境里顺口带一句，严禁生硬复制粘贴成群发通知！）\n", strings.TrimSpace(req.FollowUpHook)))
		} else {
			usr.WriteString("3. 本次未指定业务引子，请保持纯粹自然的轻关怀或上次话题续聊即可。\n")
		}
		usr.WriteString("4. 【零骚扰熔断红线】：如果近期聊天记录里对方明确表达过“不想做了 / 别联系我 / 退本 / 退款 / 正在办退出 / 反感投诉”，严禁再打扰，必须输出 should_reply=false、needs_human=true 且 segments=[]，并在 reason 说明跳过原因！\n")
		usr.WriteString("========== 【主动回访任务要求结束】 ==========\n")
	}
	if strings.TrimSpace(req.RegenerateHint) != "" {
		usr.WriteString("\n【人工微调重写要求】：" + strings.TrimSpace(req.RegenerateHint) + "\n")
	}
	if req.IsFollowUp {
		usr.WriteString("\n请先在 thought 里内部审题核对，再严格按【🔔 主动回访要求】与【🚫 硬性业务红线】起草 15~45 字极简真人轻关怀，直接输出合法 JSON 对象。")
	} else {
		usr.WriteString("\n请先在 thought 里内部审题并核对【🚫 硬性业务红线】与命中原条，再用微信真人极简大白话回复，直接输出合法 JSON 对象。")
	}
	return sys.String(), usr.String(), matchedLabels, retrieved
}

var (
	stallingDeferRe   = regexp.MustCompile(`(?:回头|改天|明天|后天|晚点|过两天|过几天|有空|等有空|精神了|养好|休息好|歇好了|好点了|方便了|后面|待会|稍后|下回|之后|一步步).{0,18}(?:发你|给你|教你|细说|细聊|再聊|再讲|讲给你|整理|展开|实招|方法|干货|表格)`)
	stallingReverseRe = regexp.MustCompile(`(?:方法|实招|干货|技巧|步骤|细节|表格).{0,12}(?:回头|改天|明天|晚点|过两天|有空|精神了|休息好|后面|待会|稍后).{0,8}(?:发|给|教|讲|聊)`)
	concreteDetailRe  = regexp.MustCompile(`(?:https?://\S+|\d{1,2}[:：]\d{2}|\d{1,2}点(?:\d{1,2}|半)|\d+\s*[%％元块天倍人单万]|报销|路费|餐补|团建|聚餐|吃饭|开车|发新删旧|时间点|时段|提前报备|包赔|兜底|过时不候|当天|随时退|到账|复利|手续费|实盘|三方|正式成员|进群|底仓|锁仓|案例|执照|清退|冻结|无本|加仓|平安保险|抖音|4层仓|四层仓|降层|上线|自主确认|代操作|团队为主|周末|理财|800|运营费|生日)`)
	complexPlaybookRe = regexp.MustCompile(`怎么|如何|方法|拓展|发展|步骤|明细|算一下|算算|多少奖励|报销|为什么|骗|资金盘|传销|政策|规则|制度|条件|奖励|晋升|仓位|复利|反诈|预警|锁仓|底仓|退出|退本|讲了什么|讲啥|讲了啥|说了啥|说了什么|讲话|演讲|开会|会议|公告|通知|亏损|补偿|过时不候|清退|冻结|报餐|小号|加仓|无本|手续费|不分享|不拉人|会被开除|会被踢|上线|不上线|降层|4层仓|四层仓|代操作|私下转发|周末|休市|理财|800|起提|运营费|外省|异地|生日`)
	aiCringeToneRe    = regexp.MustCompile(`整安逸|搞快点|一直都在这摆着|各种板块|清清楚楚的|保准你|身子骨|笑眯眯|把人带起来|把直推拉起来|安排上|冲一波|虚头巴脑|把我们的底牌亮出来|按照公司规定|根据公司规定|根据平台规定|平台本身就是|积蓄实力|真金白银的底气|的哦|长官|综上所述|总而言之|需要注意的是|值得注意的是|非常理解您的|很高兴为您|有任何问题随时|不用有任何压力|随时问我哦|请问还有什么`)
	visionBluffRe     = regexp.MustCompile(`快跟我说说.{0,6}(?:什么|啥)|猜不出来|里面(?:到底)?藏了个?(?:什么|啥)|揭秘一下|看不到(?:你发的)?(?:图|表情)|看不了(?:你发的)?(?:图|表情)`)
	urlStripRe        = regexp.MustCompile(`https?://[\w\-._~:/?#@!$&'()*+,;=%]+`)
)

func isComplexPlaybookQuestion(primaryQ string) bool {
	s := strings.TrimSpace(primaryQ)
	if s == "" {
		return false
	}
	return complexPlaybookRe.MatchString(s)
}

// detectStallingOrHollowReply runs a sub-millisecond deterministic quality check after the
// LLM's first reply. When a high-signal playbook/rule/briefing archive chunk matched, it catches
// disguised time-deferral ("等明天精神了再教你") and hollow heading-only teasers so GenerateAIReply
// can trigger one silent corrective rewrite.
func detectStallingOrHollowReply(res AIReplyResult, retrieved []RetrievedMemoryChunk, messages []ChatMessageContext) (string, bool) {
	if !res.ShouldReply || res.NeedsHuman || len(res.Segments) == 0 {
		return "", false
	}
	var topActionable *RetrievedMemoryChunk
	for i := range retrieved {
		k := retrieved[i].Chunk.Kind
		if (k == "briefing" || k == "quick_qa" || k == "playbook" || k == "rule" || k == "learned") && retrieved[i].Score >= 15.0 {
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

	// Guard B: Hollow teaser — ONLY enforce for complex method/rule/calc/objection questions so
	// simple single-fact or URL lookups stay ultra-concise and never get padded!
	primaryQ, _ := ExtractPrimaryCustomerQuestion(messages)
	if isComplexPlaybookQuestion(primaryQ) && concreteDetailRe.MatchString(topActionable.Chunk.Content) {
		replyConcreteHits := len(concreteDetailRe.FindAllString(joined, -1))
		totalRunes := len([]rune(joined))
		if replyConcreteHits == 0 && totalRunes < 95 {
			return fmt.Sprintf("精准命中了《%s》但回复仅 %d 字且未展开原条里的具体动作/时间点/费用或保障细节", topActionable.Chunk.Title, totalRunes), true
		}
	}

	return "", false
}

// detectAIToneOrBloat catches heavy AI-sounding cringe dialect/filler slogans, excessive exclamation marks,
// and wordy over-explanations on simple single-fact/URL/casual questions.
func detectAIToneOrBloat(res AIReplyResult, messages []ChatMessageContext) (string, bool) {
	return detectAIToneOrBloatWithOptions(res, messages, false)
}

func detectAIToneOrBloatWithOptions(res AIReplyResult, messages []ChatMessageContext, hasImages bool) (string, bool) {
	if !res.ShouldReply || res.NeedsHuman || len(res.Segments) == 0 {
		return "", false
	}
	joined := strings.TrimSpace(strings.Join(res.Segments, " "))
	if joined == "" {
		return "", false
	}
	if hit := aiCringeToneRe.FindString(joined); hit != "" {
		return fmt.Sprintf("包含 AI 味较重的尬演方言/客服说明书废话或生硬催单词（「%s」），请删掉废话和口号改为自然极简真人短句", hit), true
	}
	exclamCount := strings.Count(joined, "！") + strings.Count(joined, "!")
	if exclamCount >= 3 {
		return fmt.Sprintf("感叹号过多（共 %d 个）显得像打鸡血 AI，请收敛为平时随手打字的平实语气（整轮最多 0~1 个感叹号）", exclamCount), true
	}
	primaryQ, _ := ExtractPrimaryCustomerQuestion(messages)
	if hasImages {
		if hit := visionBluffRe.FindString(joined); hit != "" {
			return fmt.Sprintf("已实际看到客户发来的图片/GIF表情包，严禁装傻敷衍（出现「%s」），请直接围绕画面中真实可见的人物神态、装饰、文字或动作自然接话", hit), true
		}
		// Multimodal screenshot/tutorial explanations need room to walk through 2~4 visual steps clearly without being truncated.
		nonURL := strings.TrimSpace(urlStripRe.ReplaceAllString(joined, ""))
		nonURLRunes := len([]rune(nonURL))
		if nonURLRunes > 160 {
			return fmt.Sprintf("图片解释正文长达 %d 字偏啰嗦，请忽略图里无关广告/行情，用 1~3 条极简大白话短气泡把核心步骤或重点讲清（160 字以内）", nonURLRunes), true
		}
		return "", false
	}
	if !isComplexPlaybookQuestion(primaryQ) {
		nonURL := strings.TrimSpace(urlStripRe.ReplaceAllString(joined, ""))
		nonURLRunes := len([]rune(nonURL))
		if nonURLRunes > 65 {
			return fmt.Sprintf("客户仅问了简单单点问题/要链接或日常闲聊，但回复正文长达 %d 字偏啰嗦，请压缩到 15~45 字极简真人短句，直接给答案、删掉铺垫与多余提醒", nonURLRunes), true
		}
	}
	return "", false
}

// detectImproperSelfTitle catches brother/sister-style self-reference nicknames used on senior or unknown-age customers.
func detectImproperSelfTitle(res AIReplyResult, policy customerAddressingPolicy, selfTitles []string) (string, bool) {
	if !res.ShouldReply || res.NeedsHuman || len(res.Segments) == 0 || policy.Tier == "junior" || len(selfTitles) == 0 {
		return "", false
	}
	joined := strings.TrimSpace(strings.Join(res.Segments, " "))
	for _, title := range selfTitles {
		if strings.Contains(joined, title) {
			if policy.Tier == "senior" {
				h := policy.TargetHonorific
				if h == "" {
					h = "哥/姐"
				}
				return fmt.Sprintf("当前客户为年长对象（%s），严禁自称「%s」，请一律改用「我」并亲切称呼对方「%s」", policy.Evidence, title, h), true
			}
			return fmt.Sprintf("当前客户年龄未明，严禁随便自称「%s」，请一律改用「我」", title), true
		}
	}
	return "", false
}

// detectHallucinatedStudioOrLocation catches replies referencing explicitly denied locations or
// inviting the customer to a fabricated offline studio that contradicts declared self-locations.
func detectHallucinatedStudioOrLocation(res AIReplyResult, selfLocs, deniedLocs []string, messages []ChatMessageContext) (string, bool) {
	if !res.ShouldReply || res.NeedsHuman || len(res.Segments) == 0 {
		return "", false
	}
	joined := strings.TrimSpace(strings.Join(res.Segments, " "))
	if joined == "" {
		return "", false
	}
	var custBuf strings.Builder
	for _, m := range messages {
		if m.Role == "customer" {
			custBuf.WriteString(m.Text)
			custBuf.WriteString("\n")
		}
	}
	custText := custBuf.String()

	for _, denied := range deniedLocs {
		if denied == "" {
			continue
		}
		if idx := strings.Index(joined, denied); idx >= 0 {
			prefix := joined[:idx]
			if strings.HasSuffix(prefix, "不在") || strings.HasSuffix(prefix, "没在") || strings.HasSuffix(prefix, "不是") || strings.HasSuffix(prefix, "并非") {
				continue
			}
			if len(selfLocs) > 0 {
				return fmt.Sprintf("回复误写了已被明确否认的地点「%s」（我方本人当前在「%s」），请立即纠正，绝不张冠李戴其他伙伴的工作室或城市", denied, strings.Join(selfLocs, "/")), true
			}
			return fmt.Sprintf("回复误写了已被明确否认的地点「%s」，请立即删除纠正，绝不编造虚假线下地址", denied), true
		}
	}
	if m := studioInviteRe.FindStringSubmatch(joined); len(m) == 2 {
		studio := m[1]
		matchesSelf := false
		for _, sl := range selfLocs {
			if sl != "" && strings.Contains(studio, sl) {
				matchesSelf = true
				break
			}
		}
		if !matchesSelf && !strings.Contains(custText, studio) && (len(selfLocs) > 0 || selfHostStudioCueRe.MatchString(joined)) {
			if len(selfLocs) > 0 {
				return fmt.Sprintf("回复擅自编造了线下邀约「来%s」，与我方当前所在地「%s」冲突，请立即删除该虚假工作室邀约", studio, strings.Join(selfLocs, "/")), true
			}
			return fmt.Sprintf("回复擅自把他人或虚构的「%s」说成我方线下邀约地点，请立即删除该虚假工作室邀约", studio), true
		}
	}
	return "", false
}

var (
	unpaidGroupViolateRe    = regexp.MustCompile(`(?:先拉.{0,6}进(?:大)?群|拉.{0,6}进(?:大)?群(?:看看|旁听|了解|感受)|先进(?:大)?群(?:看看|旁听|了解|感受)|进(?:大)?群旁听|(?:没|未|不)充值(?:也)?(?:能|可以)进(?:大)?群)`)
	denyLockupViolateRe     = regexp.MustCompile(`(?:不搞.{0,10}锁仓|没有锁仓|无锁仓|零锁仓|不用锁仓|不存在锁仓|不锁仓|不用留底仓|无底仓)`)
	onlineLearningViolateRe = regexp.MustCompile(`(?:(?:可以|能|允许|没关系|不用|不必|不需要|无需)[^，。！？；\n]{0,8}(?:不上线|不在群里|不用看群|不看群|不进群学习|不用进群学习)|没(?:有)?硬性要求[^，。！？；\n]{0,12}(?:上线|在群里|看群|学习)|(?:可以|能|允许)[^，。！？；\n]{0,8}(?:代操作|帮.{0,4}操作|私下转发)|(?:不会|没有|不存在|绝不)[^，。！？；\n但]{0,16}降层)`)
	teamFirstViolateRe      = regexp.MustCompile(`(?:交易为主[^，。！？；\n]{0,6}团队为辅|以交易为主[^，。！？；\n]{0,6}团队为辅)`)
	policyNegPrefixRe       = regexp.MustCompile(`(?:不能|不可|不得|不支持|严禁|禁止|不要|别|不许|绝不|不行)[^，。！？\n]{0,6}$`)
	phraseNegPrefixRe       = regexp.MustCompile(`(?:不是|并非|已过|不再是|别再说|不要说|严禁说|不能说)$`)
)

func lastNRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

// detectPolicyContradiction enforces explicit business redlines configured in HardRedlines,
// ExtraPrompt, MemoryArchive, QuickQAs, or DailyBriefings: (A) no unpaid group entry,
// (B) no denying base-position lockup, (C) dynamic "严禁说“XXX”" phrase bans,
// (D) online learning / official channel confirmation / 4-tier downgrade accuracy, and
// (E) core philosophy order ("交易为辅、团队为主", never inverted).
func detectPolicyContradiction(res AIReplyResult, req AIReplyRequest) ([]string, bool) {
	if !res.ShouldReply || res.NeedsHuman || len(res.Segments) == 0 {
		return nil, false
	}
	joined := strings.TrimSpace(strings.Join(res.Segments, " "))
	if joined == "" {
		return nil, false
	}
	issues := make([]string, 0, 5)
	ruleSources := collectRuleSearchSources(req, "")

	// Check A: Unpaid group entry prohibition
	if hasNoUnpaidGroupEntryRule(ruleSources...) {
		for _, loc := range unpaidGroupViolateRe.FindAllStringIndex(joined, -1) {
			prefix := lastNRunes(joined[:loc[0]], 12)
			if policyNegPrefixRe.MatchString(prefix) {
				continue
			}
			issues = append(issues, fmt.Sprintf("回复违背进群硬红线（出现「%s」）：没充值一律不能进群，必须先完成充值成为正式成员后才能进群；请改用发官网、展示真实提现记录或约吃饭喝茶聊了解", joined[loc[0]:loc[1]]))
			break
		}
	}

	// Check B: Base-position / lockup denial prohibition
	if hasBasePositionLockupRule(ruleSources...) {
		for _, loc := range denyLockupViolateRe.FindAllStringIndex(joined, -1) {
			prefix := lastNRunes(joined[:loc[0]], 8)
			if phraseNegPrefixRe.MatchString(prefix) {
				continue
			}
			issues = append(issues, fmt.Sprintf("回复错误否认了底仓锁仓机制（出现「%s」）：请如实简短说明平时账户有锁仓/保留底仓（除底仓外盈利按规随时提现），想退出随时可以申请退出结算本金、推荐人奖励按规收回", joined[loc[0]:loc[1]]))
			break
		}
	}

	// Check C: Dynamic user-authored "严禁说/不要说/别再说“XXX”" forbidden phrases
	for _, banned := range extractExplicitForbiddenPhrases(req.HardRedlines, req.ExtraPrompt) {
		if idx := strings.Index(joined, banned); idx >= 0 {
			prefix := lastNRunes(joined[:idx], 8)
			if phraseNegPrefixRe.MatchString(prefix) {
				continue
			}
			issues = append(issues, fmt.Sprintf("回复包含了红线明确禁用的过期或禁用表述「%s」，请立即删改", banned))
		}
	}

	// Check D: Online learning / official channel confirmation / 4-tier downgrade rule
	if hasOnlineLearningAttendanceRule(ruleSources...) {
		for _, loc := range onlineLearningViolateRe.FindAllStringIndex(joined, -1) {
			prefix := lastNRunes(joined[:loc[0]], 10)
			if policyNegPrefixRe.MatchString(prefix) || phraseNegPrefixRe.MatchString(prefix) {
				continue
			}
			issues = append(issues, fmt.Sprintf("回复违背上线学习与降层 4 层仓制度（出现「%s」）：平时必须本人正常上线进官方群学习和自主确认订单（不支持代操作或私下转发）；不发展市场不会被开除，但长期不上进不学习、态度不端正会降至 4 层仓买入", joined[loc[0]:loc[1]]))
			break
		}
	}

	// Check E: Core investment philosophy order ("交易为辅、团队为主", NEVER inverted)
	if hasTeamFirstPhilosophyRule(ruleSources...) {
		for _, loc := range teamFirstViolateRe.FindAllStringIndex(joined, -1) {
			prefix := lastNRunes(joined[:loc[0]], 8)
			if phraseNegPrefixRe.MatchString(prefix) {
				continue
			}
			issues = append(issues, fmt.Sprintf("回复把公司核心理念说反了（出现「%s」）：准确口径是「交易为辅、团队为主、合作共赢、良性发展」，请立刻纠正", joined[loc[0]:loc[1]]))
			break
		}
	}

	return issues, len(issues) > 0
}

var followUpSpamOpenerRe = regexp.MustCompile(`好久不见最近怎么样|亲在吗|亲爱的在吗|打扰一下|很久没联系了|赶紧充值|抓紧充值|快来充值`)

// detectReplyQualityIssues runs the unified 6-in-1 sub-millisecond quality sentinel.
func detectReplyQualityIssues(res AIReplyResult, req AIReplyRequest, retrieved []RetrievedMemoryChunk, policy customerAddressingPolicy) ([]string, bool) {
	if !res.ShouldReply || res.NeedsHuman || len(res.Segments) == 0 {
		return nil, false
	}
	issues := make([]string, 0, 6)
	if req.IsFollowUp {
		joined := strings.TrimSpace(strings.Join(res.Segments, " "))
		if hit := followUpSpamOpenerRe.FindString(joined); hit != "" {
			issues = append(issues, fmt.Sprintf("主动回访包含生硬群发感或硬推充值词（「%s」），请改为自然接上次话茬的轻关怀短句", hit))
		}
		nonURL := strings.TrimSpace(urlStripRe.ReplaceAllString(joined, ""))
		if n := len([]rune(nonURL)); n > 65 {
			issues = append(issues, fmt.Sprintf("主动回访正文长达 %d 字偏啰嗦，请精简到 15~45 字（1~2 句极短真人气泡）", n))
		}
	} else {
		if iss, hit := detectStallingOrHollowReply(res, retrieved, req.Messages); hit {
			issues = append(issues, iss)
		}
	}
	if iss, hit := detectAIToneOrBloatWithOptions(res, req.Messages, len(req.Images) > 0); hit {
		issues = append(issues, iss)
	}
	combinedRules := strings.TrimSpace(req.HardRedlines + "\n" + req.ExtraPrompt)
	selfTitles := extractConfiguredSeniorSelfTitles(combinedRules, req.MemoryArchive, req.ContactName)
	if iss, hit := detectImproperSelfTitle(res, policy, selfTitles); hit {
		issues = append(issues, iss)
	}
	selfLocs, deniedLocs := extractLocationConstraints(combinedRules, req.MemoryArchive)
	if iss, hit := detectHallucinatedStudioOrLocation(res, selfLocs, deniedLocs, req.Messages); hit {
		issues = append(issues, iss)
	}
	if pIssues, hit := detectPolicyContradiction(res, req); hit {
		issues = append(issues, pIssues...)
	}
	return issues, len(issues) > 0
}

var (
	jsonFenceRe          = regexp.MustCompile("(?s)```(?:json)?\\s*(\\{.*?\\})\\s*```")
	jsonTrailingJunkRe   = regexp.MustCompile(`"\s*[^",}\]\s][^",}\]]{0,24}\s*\}$`)
	jsonTrailingCommaRe  = regexp.MustCompile(`,\s*([}\]])`)
	shouldReplyFieldRe   = regexp.MustCompile(`"should_reply"\s*:\s*(true|false)`)
	needsHumanFieldRe    = regexp.MustCompile(`"needs_human"\s*:\s*(true|false)`)
	matchedProfFieldRe   = regexp.MustCompile(`"matched_profile"\s*:\s*"([^"\\]{0,120})"`)
	intentSummFieldRe    = regexp.MustCompile(`"intent_summary"\s*:\s*"([^"\\]{0,200})"`)
	thoughtFieldRe       = regexp.MustCompile(`"thought"\s*:\s*"([^"\\]{0,300})"`)
	imageCatFieldRe      = regexp.MustCompile(`"image_category"\s*:\s*"([^"\\]{0,40})"`)
	visionSummFieldRe    = regexp.MustCompile(`"vision_summary"\s*:\s*"([^"\\]{0,240})"`)
	jsonKeyValLeakRe     = regexp.MustCompile(`"[a-z_]{3,24}"\s*:\s*(?:true|false|null|\[|"|\d)`)
	jsonBareStructuralRe = regexp.MustCompile("^(\\{|\\}|\\[|\\]|\\},|\\],|```(?:json)?|json)$")
	jsonLineKeyValRe     = regexp.MustCompile(`(?m)^\s*"[a-z_]{2,24}"\s*:`)
	jsonTypedValLeakRe   = regexp.MustCompile(`":\s*(?:true|false|null|\[)`)
)

// looksLikeRawAIProtocolOrJSON detects raw AI JSON objects, standalone JSON structural lines,
// arbitrary JSON key:value lines, internal schema keys, markdown JSON fences, or AI self-exposure phrases
// so they can NEVER be sent to a customer.
func looksLikeRawAIProtocolOrJSON(text string) bool {
	s := strings.TrimSpace(text)
	if s == "" {
		return false
	}
	low := strings.ToLower(s)
	// 1) Bare JSON structural lines ("{", "}", "],", "```", "json")
	if jsonBareStructuralRe.MatchString(low) {
		return true
	}
	// 2) Internal AI JSON schema field names & AI self-exposure phrases
	for _, marker := range []string{
		`"thought"`, `"thought":`, `"thought" :`,
		`"should_reply"`, `"needs_human"`, `"matched_profile"`, `"intent_summary"`,
		`"image_category"`, `"vision_summary"`,
		`"segments"`, `"reason":`, `"reason" :`, `"reply":`, `"reply" :`,
		"should_reply", "needs_human", "matched_profile", "intent_summary",
		"image_category", "vision_summary",
		"```json",
		"内部审题", "作为ai", "作为一个ai", "作为人工智能", "根据记忆档案", "以下是回复建议",
		"精准命中的档案情景原条", "自动质检拦截", "【前置记忆",
	} {
		if strings.Contains(low, marker) {
			return true
		}
	}
	// 3) Any JSON key:value line (even without leading "{", e.g. `"custom_key": true,`) or typed JSON value syntax
	if jsonLineKeyValRe.MatchString(low) || jsonTypedValLeakRe.MatchString(low) {
		return true
	}
	// 4) Any raw JSON object wrapper containing key:value pairs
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
	Thought           string   `json:"thought"`
	ShouldReply       *bool    `json:"should_reply"`
	NeedsHuman        *bool    `json:"needs_human"`
	AnswerFoundInDocs *bool    `json:"answer_found_in_docs"`
	DocEvidence       string   `json:"doc_evidence"`
	ImageCategory     string   `json:"image_category"`
	VisionSummary     string   `json:"vision_summary"`
	MatchedProfile    string   `json:"matched_profile"`
	IntentSummary     string   `json:"intent_summary"`
	Segments          []string `json:"segments"`
	Reply             string   `json:"reply"`
	Reason            string   `json:"reason"`
}

func normalizeImageCategory(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "explain", "tutorial", "ui", "guide", "info":
		return "explain"
	case "error_qa", "error", "qa", "bug":
		return "error_qa"
	case "casual", "life", "chat", "photo":
		return "casual"
	case "financial_verify", "financial", "receipt", "transfer", "verify", "blurry":
		return "financial_verify"
	default:
		return ""
	}
}

func finalizeAIReplyFromDTO(dto aiReplyJSONDTO, splitSegments bool) AIReplyResult {
	imgCat := normalizeImageCategory(dto.ImageCategory)
	answerFound := true
	if dto.AnswerFoundInDocs != nil {
		answerFound = *dto.AnswerFoundInDocs
	}
	res := AIReplyResult{
		ShouldReply:       true,
		NeedsHuman:        dto.NeedsHuman != nil && *dto.NeedsHuman,
		AnswerFoundInDocs: answerFound,
		DocEvidence:       strings.TrimSpace(dto.DocEvidence),
		ImageCategory:     imgCat,
		VisionSummary:     strings.TrimSpace(dto.VisionSummary),
		MatchedProfile:    strings.TrimSpace(dto.MatchedProfile),
		IntentSummary:     strings.TrimSpace(dto.IntentSummary),
		Thought:           strings.TrimSpace(dto.Thought),
		Reason:            strings.TrimSpace(dto.Reason),
	}
	if dto.ShouldReply != nil {
		res.ShouldReply = *dto.ShouldReply
	}
	// Safety invariant: financial receipts / personal account verification / unreadable images ALWAYS escalate to human.
	if imgCat == "financial_verify" {
		res.ShouldReply = false
		res.NeedsHuman = true
		res.Segments = []string{}
		if res.Reason == "" {
			res.Reason = "图片属于转账回执/个人查账核验或模糊无法辨认，已安全标黄待人工核实"
		}
		return res
	}
	if !res.AnswerFoundInDocs {
		res.ShouldReply = false
		res.NeedsHuman = true
		res.Segments = []string{}
		if res.Reason == "" {
			res.Reason = "仓库与记忆文档均未找到明确依据，已留空标黄请人工回复"
		}
		return res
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
			ShouldReply:   false,
			NeedsHuman:    true,
			ParseError:    true,
			ImageCategory: imgCat,
			VisionSummary: res.VisionSummary,
			Segments:      []string{},
			Reason:        err.Error(),
		}
	}
	return res
}

func rescueAIReplyFromBrokenJSON(s string, splitSegments bool) (AIReplyResult, bool) {
	var dto aiReplyJSONDTO
	hasMeta := false
	if m := thoughtFieldRe.FindStringSubmatch(s); len(m) == 2 {
		dto.Thought = m[1]
	}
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
	if m := imageCatFieldRe.FindStringSubmatch(s); len(m) == 2 {
		dto.ImageCategory = m[1]
	}
	if m := visionSummFieldRe.FindStringSubmatch(s); len(m) == 2 {
		dto.VisionSummary = m[1]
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
		VisionModel: cfg.AIReplyVisionModel,
		APIKey:      cfg.AIReplyPrimaryKey,
		Temperature: cfg.AIReplyTemperature,
	}
	fallback := LLMChannelConfig{
		Name:        "fallback",
		Proto:       cfg.AIReplyFallbackProto,
		BaseURL:     cfg.AIReplyFallbackURL,
		Model:       cfg.AIReplyFallbackModel,
		VisionModel: cfg.AIReplyVisionModel,
		APIKey:      cfg.AIReplyFallbackKey,
		Temperature: cfg.AIReplyTemperature,
	}

	sysPrompt, userPrompt, matchedSections, retrieved := buildReplyPromptsDetailed(req)
	addrPolicy := inferCustomerAddressingPolicy(req.ContactName, retrieved, req.Messages)

	invokeAndGuard := func(ch LLMChannelConfig, channelName string) (AIReplyResult, error) {
		t0 := time.Now()
		raw, usedModel, visionUsed, err := invokeLLMChannel(ctx, ch, sysPrompt, userPrompt, true, req.Images...)
		if err != nil {
			return AIReplyResult{}, err
		}
		res := ParseAIReplyOutput(raw, req.SplitSegments)

		// Layer 4: If JSON was unrecoverably corrupted (ParseError), retry once with strict JSON reminder.
		if res.ParseError && ctx.Err() == nil {
			retryJSONPrompt := userPrompt + "\n\n【🚨 格式修复重试】上一次输出因为 JSON 语法损坏或包含多余字符被系统安全拦截。请严格只输出一个合法 JSON 对象（不要加 markdown 代码块，不要在字符串引号外或结尾加任何多余数字/符号），确保 segments 里全是干净的自然中文私聊短句！"
			if rawRetry, modelRetry, visRetry, errRetry := invokeLLMChannel(ctx, ch, sysPrompt, retryJSONPrompt, true, req.Images...); errRetry == nil {
				res = ParseAIReplyOutput(rawRetry, req.SplitSegments)
				if modelRetry != "" {
					usedModel = modelRetry
				}
				visionUsed = visRetry
			}
		}
		if res.ParseError {
			return AIReplyResult{}, errors.New("AI 返回了损坏的 JSON 报文，安全防火墙已强制拦截（未向客户发送任何原始报文）")
		}

		if issues, needRewrite := detectReplyQualityIssues(res, req, retrieved, addrPolicy); needRewrite && ctx.Err() == nil {
			rewritePrompt := userPrompt + fmt.Sprintf(
				"\n\n【🚨 自动质检拦截 · 请立即纠偏重写（最高优先级）】\n"+
					"你刚才生成的草稿是：%s\n"+
					"被拦截原因：\n- %s\n"+
					"请严格按以上原因立刻重写：\n"+
					"1. 严格遵守【🚫 硬性业务红线】（进群门槛、底仓锁仓、必须正常上线进群学习/自主确认/不支持代操作、不发展市场不开除但长期不学习降至4层仓、核心理念「交易为辅、团队为主」绝不说反）；\n"+
					"2. 彻底删掉一切 AI 官腔/客服腔/翻译腔/尬演词（如按照公司规定/平台本身就是/积蓄实力/真金白银的底气/的哦/长官/非常理解您的/不用有任何压力/整安逸/搞快点）并收敛感叹号（整轮最多 0~1 个）；\n"+
					"3. 简单问答或闲聊压缩到 10~45 字极简直给；复杂方法/规则问句绝不推迟画饼，拆成 2~3 条微信真人短气泡把关键动作、数字与时间点讲透；\n"+
					"4. 严格遵守辈分称呼与跨客户隔离（绝不张冠李戴他人城市或工作室）；\n"+
					"5. 先在 thought 核对无误，再输出单个合法 JSON 对象！",
				strings.Join(res.Segments, " / "),
				strings.Join(issues, "\n- "),
			)
			if raw2, model2, vis2, err2 := invokeLLMChannel(ctx, ch, sysPrompt, rewritePrompt, true, req.Images...); err2 == nil {
				res2 := ParseAIReplyOutput(raw2, req.SplitSegments)
				if !res2.ParseError && res2.ShouldReply && !res2.NeedsHuman && len(res2.Segments) > 0 {
					if res2.ImageCategory == "" {
						res2.ImageCategory = res.ImageCategory
					}
					if res2.VisionSummary == "" {
						res2.VisionSummary = res.VisionSummary
					}
					res = res2
					res.GuardRewritten = true
					if model2 != "" {
						usedModel = model2
					}
					visionUsed = vis2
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
		res.VisionUsed = len(req.Images) > 0 && visionUsed
		res.VisionDowngraded = len(req.Images) > 0 && !visionUsed
		if res.VisionUsed && res.ImageCategory == "" && !res.NeedsHuman && res.ShouldReply {
			res.ImageCategory = "explain"
		}
		return res, nil
	}

	res, err := invokeAndGuard(primary, "primary")
	if err == nil {
		// If images were attached, primary downgraded to text-only, and a fallback channel is configured,
		// try the fallback channel so e.g. text-only primary can seamlessly leverage a vision-capable fallback!
		if res.VisionDowngraded && cfg.AIReplyFallbackEnabled && strings.TrimSpace(fallback.APIKey) != "" {
			if resFB, fbErr := invokeAndGuard(fallback, "fallback"); fbErr == nil && resFB.VisionUsed {
				resFB.FallbackNote = fmt.Sprintf("主通道不支持识图，已自动切换至备用多模态模型 %s", resFB.UsedModel)
				return resFB, nil
			}
		}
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

// LearnedProfileUpdate captures one isolated single-customer progress update from silent/manual conversations.
type LearnedProfileUpdate struct {
	ContactName  string `json:"contact_name"`
	Progress     string `json:"progress"`
	NextStrategy string `json:"next_strategy,omitempty"`
}

// LearnedQAItem captures one newly discovered Q&A rule from authentic human answers.
type LearnedQAItem struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
}

// LearnedPlaybookExample captures one reusable high-EQ human phrasing example.
type LearnedPlaybookExample struct {
	Scenario string `json:"scenario"`
	Reply    string `json:"reply"`
}

// LearnedBriefingCandidate captures an official announcement / speech point distilled from muted groups.
type LearnedBriefingCandidate struct {
	Date      string   `json:"date,omitempty"`
	Title     string   `json:"title"`
	Speaker   string   `json:"speaker,omitempty"`
	KeyPoints []string `json:"key_points"`
}

// LearningDigestResult holds the structured self-evolution proposal distilled from human/silent conversations.
type LearningDigestResult struct {
	Heading            string                     `json:"heading"`
	Summary            string                     `json:"summary"`
	Markdown           string                     `json:"markdown"`
	ConflictWarnings   []string                   `json:"conflict_warnings,omitempty"`
	ProfileUpdates     []LearnedProfileUpdate     `json:"profile_updates,omitempty"`
	KnowledgeQAs       []LearnedQAItem            `json:"knowledge_qa,omitempty"`
	PlaybookExamples   []LearnedPlaybookExample   `json:"playbook_examples,omitempty"`
	StyleOptimizations []string                   `json:"style_optimizations,omitempty"`
	BriefingCandidates []LearnedBriefingCandidate `json:"briefing_candidates,omitempty"`
	UsedChannel        string                     `json:"used_channel"`
	UsedModel          string                     `json:"used_model"`
	LatencyMs          int64                      `json:"latency_ms"`
}

// CompactionPreviewResult holds the before/after preview of AI-driven learned memory compaction.
type CompactionPreviewResult struct {
	OriginalChars  int    `json:"original_chars"`
	CompactedChars int    `json:"compacted_chars"`
	SavedChars     int    `json:"saved_chars"`
	Summary        string `json:"summary"`
	Markdown       string `json:"markdown"`
	UsedChannel    string `json:"used_channel"`
	UsedModel      string `json:"used_model"`
	LatencyMs      int64  `json:"latency_ms"`
}

// CheckTextAgainstHardRedlines runs the sub-millisecond deterministic policy sentinel against candidate text.
func CheckTextAgainstHardRedlines(cfg Config, segments []string) ([]string, bool) {
	if len(segments) == 0 {
		return nil, false
	}
	return detectPolicyContradiction(
		AIReplyResult{ShouldReply: true, Segments: segments},
		AIReplyRequest{
			HardRedlines:   cfg.AIReplyHardRedlines,
			ExtraPrompt:    cfg.AIReplyExtraPrompt,
			QuickQAs:       cfg.AIReplyQuickQAs,
			DailyBriefings: cfg.AIReplyDailyBriefings,
		},
	)
}

// GenerateLearningDigest preserves backward compatibility while delegating to the v2.0.0 self-evolution engine.
func GenerateLearningDigest(ctx context.Context, cfg Config, samples []ManualReplySample, archiveOutline string) (LearningDigestResult, error) {
	return GenerateLearningDigestV2(ctx, cfg, samples, archiveOutline, cfg.AIReplyHardRedlines, "")
}

// GenerateLearningDigestV2 distills silent-read private/group chats and manual human replies into
// structured 5-section self-evolution proposals with deduplication and dual LLM+deterministic redline checks.
func GenerateLearningDigestV2(ctx context.Context, cfg Config, samples []ManualReplySample, archiveOutline, hardRedlines, existingLearned string) (LearningDigestResult, error) {
	if len(samples) == 0 {
		return LearningDigestResult{}, errors.New("暂无可整理的人工回复/静默学习样本")
	}

	var sys strings.Builder
	sys.WriteString("你是一名沟通档案整理与 AI 自我进化分析助手。请仔细分析下方【人工真实对话 / 完整历史私聊 / 免打扰群聊样本】，对照【现有档案大纲】、【已有进化记忆】与【硬性业务红线】，去重提炼并严格分类为 5 大结构化知识资产：\n")
	sys.WriteString("① profile_updates（单客画像、背景、最新进展与保密禁忌，严禁跨客混写）；\n")
	sys.WriteString("② knowledge_qa（彻底去人名/去手机号/去一次性验证码的通用业务知识点与大白话标准口径）；\n")
	sys.WriteString("③ playbook_examples（去人名纯净的客户高频场景问法 + 人工真实分段短句解答话术）；\n")
	sys.WriteString("④ style_optimizations（AI 下次应遵守的沟通优化准则）；\n")
	sys.WriteString("⑤ briefing_candidates（官方群通知/每日讲话核心要点）。\n\n")
	sys.WriteString("【整理硬铁律】\n")
	sys.WriteString("1. 严格去重：已在【已有进化记忆】中记录过的相同知识与进展不再重复输出。\n")
	sys.WriteString("2. 原汁原味且去隐私：保留人工回复的真实大白话表达与短句节奏；但 knowledge_qa 和 playbook_examples 中**严禁出现具体客户姓氏称呼（如张哥/李姐）、手机号或一次性动态验证码**，统一改用通用泛称（姐/哥/老哥或省略称呼）。\n")
	sys.WriteString("3. 单客隔离：每位客户的新进展严格写入 profile_updates 数组对应条目，严禁把多个客户混写在同一段。\n")
	sys.WriteString("4. 红线冲突审计：若某条样本里的说法疑似与【硬性业务红线】矛盾，必须在 conflict_warnings 数组中明确写出警示提醒人工复核！无冲突则返回 []。\n")
	sys.WriteString("5. 严禁编造样本里没出现过的数字、金额、承诺或事实；没有内容的板块返回空数组 []。\n")
	sys.WriteString("6. 必须严格输出一个合法 JSON 对象：\n")
	sys.WriteString(`{"heading":"实战学习进化归档（YYYY-MM-DD HH:MM）","summary":"一句话概括本次学到的核心收获","conflict_warnings":[],"profile_updates":[{"contact_name":"客户备注名","progress":"客户最新状态与关心点","next_strategy":"下次跟进建议"}],"knowledge_qa":[{"question":"通用客户问法（不含单客姓名）","answer":"准确大白话口径（不含单客姓名和手机号）"}],"playbook_examples":[{"scenario":"通用场景问法","reply":"人工高情商短句范例（不含单客姓名和手机号）"}],"style_optimizations":["AI 下次应遵守的一条自我优化准则"],"briefing_candidates":[{"date":"YYYY-MM-DD","title":"群通知/讲话标题","speaker":"发言人","key_points":["核心要点1"]}],"markdown":"可选兼容正文"}`)

	var usr strings.Builder
	if strings.TrimSpace(hardRedlines) != "" {
		usr.WriteString("【🚫 当前硬性业务红线（用于防冲突审计，绝不可被错误样本覆盖）】：\n")
		usr.WriteString(strings.TrimSpace(hardRedlines))
		usr.WriteString("\n\n")
	}
	if strings.TrimSpace(archiveOutline) != "" {
		usr.WriteString("【现有记忆档案目录大纲】：\n")
		usr.WriteString(truncateRunes(strings.TrimSpace(archiveOutline), 1600))
		usr.WriteString("\n\n")
	}
	if strings.TrimSpace(existingLearned) != "" {
		usr.WriteString("【已入库的近期进化记忆（用于严格去重，勿重复提炼）】：\n")
		usr.WriteString(truncateRunes(strings.TrimSpace(existingLearned), 2200))
		usr.WriteString("\n\n")
	}
	usr.WriteString(fmt.Sprintf("【本次新增的 %d 条完整对话/实战学习样本】：\n", len(samples)))
	totalSampleChars := 0
	const maxTotalSampleChars = 18000
	for i, sp := range samples {
		if totalSampleChars >= maxTotalSampleChars {
			break
		}
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("\n--- 样本 #%d（时间：%s｜来源：%s｜对象：%s）---\n", i+1, sp.CapturedAt, sp.SourceLabel(), sp.ContactName))
		if strings.TrimSpace(sp.ContextSnippet) != "" {
			sb.WriteString("完整对话片段：\n" + truncateRunes(strings.TrimSpace(sp.ContextSnippet), 3600) + "\n")
		}
		if strings.TrimSpace(sp.CustomerText) != "" {
			sb.WriteString("对方提问/消息：" + truncateRunes(strings.TrimSpace(sp.CustomerText), 600) + "\n")
		}
		if strings.TrimSpace(sp.AIOriginalText) != "" {
			sb.WriteString("AI 原生成草稿：" + truncateRunes(strings.TrimSpace(sp.AIOriginalText), 400) + "\n")
		}
		if strings.TrimSpace(sp.HumanReplyText) != "" {
			sb.WriteString("人工最终真实回复：" + truncateRunes(strings.TrimSpace(sp.HumanReplyText), 800) + "\n")
		}
		part := sb.String()
		usr.WriteString(part)
		totalSampleChars += len([]rune(part))
	}
	usr.WriteString("\n请输出可直接分类入库并同步服务器/仓库/文档的结构化严格 JSON 结果。")

	primary := LLMChannelConfig{
		Name:        "primary",
		Proto:       cfg.AIReplyPrimaryProto,
		BaseURL:     cfg.AIReplyPrimaryURL,
		Model:       cfg.AIReplyPrimaryModel,
		APIKey:      cfg.AIReplyPrimaryKey,
		Temperature: 0.30,
	}
	fallback := LLMChannelConfig{
		Name:        "fallback",
		Proto:       cfg.AIReplyFallbackProto,
		BaseURL:     cfg.AIReplyFallbackURL,
		Model:       cfg.AIReplyFallbackModel,
		APIKey:      cfg.AIReplyFallbackKey,
		Temperature: 0.30,
	}

	t0 := time.Now()
	usedCh := "primary"
	raw, usedModel, _, err := invokeLLMChannel(ctx, primary, sys.String(), usr.String(), true)
	if err != nil {
		if cfg.AIReplyFallbackEnabled && strings.TrimSpace(fallback.APIKey) != "" {
			t0 = time.Now()
			usedCh = "fallback"
			raw, usedModel, _, err = invokeLLMChannel(ctx, fallback, sys.String(), usr.String(), true)
		}
		if err != nil {
			return LearningDigestResult{}, fmt.Errorf("AI 整理学习样本失败: %w", err)
		}
	}

	res := parseLearningDigestOutput(raw)
	// Deterministic local redline sentinel check over generated Markdown, KnowledgeQAs, and PlaybookExamples!
	auditTexts := []string{res.Markdown}
	for _, qa := range res.KnowledgeQAs {
		if strings.TrimSpace(qa.Answer) != "" {
			auditTexts = append(auditTexts, qa.Answer)
		}
	}
	for _, ex := range res.PlaybookExamples {
		if strings.TrimSpace(ex.Reply) != "" {
			auditTexts = append(auditTexts, ex.Reply)
		}
	}
	if issues, violated := CheckTextAgainstHardRedlines(cfg, auditTexts); violated {
		seenW := make(map[string]struct{}, len(res.ConflictWarnings))
		for _, w := range res.ConflictWarnings {
			seenW[strings.TrimSpace(w)] = struct{}{}
		}
		for _, iss := range issues {
			msg := "【本地硬红线哨兵】" + iss
			if _, ok := seenW[msg]; !ok {
				seenW[msg] = struct{}{}
				res.ConflictWarnings = append(res.ConflictWarnings, msg)
			}
		}
	}
	res.UsedChannel = usedCh
	res.UsedModel = usedModel
	res.LatencyMs = time.Since(t0).Milliseconds()
	return res, nil
}

func renderStructuredLearningMarkdown(res LearningDigestResult) string {
	var sb strings.Builder
	if len(res.ProfileUpdates) > 0 {
		for _, p := range res.ProfileUpdates {
			name := strings.TrimSpace(p.ContactName)
			prog := strings.TrimSpace(p.Progress)
			if name == "" || prog == "" {
				continue
			}
			sb.WriteString(fmt.Sprintf("#### 客户进展 · %s\n", name))
			sb.WriteString("- 最新状态：" + prog + "\n")
			if st := strings.TrimSpace(p.NextStrategy); st != "" {
				sb.WriteString("- 应对要点：" + st + "\n")
			}
			sb.WriteString("\n")
		}
	}
	if len(res.KnowledgeQAs) > 0 {
		sb.WriteString("#### 新业务口径与常见问答\n")
		for _, qa := range res.KnowledgeQAs {
			q := strings.TrimSpace(qa.Question)
			a := strings.TrimSpace(qa.Answer)
			if q == "" || a == "" {
				continue
			}
			sb.WriteString(fmt.Sprintf("- **问**：%s\n  **答**：%s\n", q, a))
		}
		sb.WriteString("\n")
	}
	if len(res.PlaybookExamples) > 0 {
		sb.WriteString("#### 人工高情商实战话术范例\n")
		for _, ex := range res.PlaybookExamples {
			sc := strings.TrimSpace(ex.Scenario)
			rp := strings.TrimSpace(ex.Reply)
			if sc == "" || rp == "" {
				continue
			}
			sb.WriteString(fmt.Sprintf("- **场景（%s）**：%s\n", sc, rp))
		}
		sb.WriteString("\n")
	}
	if len(res.StyleOptimizations) > 0 {
		sb.WriteString("#### 🧠 AI 自我进化优化准则\n")
		for _, r := range res.StyleOptimizations {
			if t := strings.TrimSpace(r); t != "" {
				sb.WriteString("- " + t + "\n")
			}
		}
		sb.WriteString("\n")
	}
	if len(res.BriefingCandidates) > 0 {
		sb.WriteString("#### 群公告 / 官方讲话要点提案\n")
		for _, b := range res.BriefingCandidates {
			if strings.TrimSpace(b.Title) == "" && len(b.KeyPoints) == 0 {
				continue
			}
			sb.WriteString(fmt.Sprintf("- **%s %s**：\n", strings.TrimSpace(b.Date), strings.TrimSpace(b.Title)))
			for _, kp := range b.KeyPoints {
				if t := strings.TrimSpace(kp); t != "" {
					sb.WriteString("  - " + t + "\n")
				}
			}
		}
		sb.WriteString("\n")
	}
	return strings.TrimSpace(sb.String())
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
		Heading            string                     `json:"heading"`
		Summary            string                     `json:"summary"`
		Markdown           string                     `json:"markdown"`
		ConflictWarnings   []string                   `json:"conflict_warnings"`
		ProfileUpdates     []LearnedProfileUpdate     `json:"profile_updates"`
		KnowledgeQAs       []LearnedQAItem            `json:"knowledge_qa"`
		PlaybookExamples   []LearnedPlaybookExample   `json:"playbook_examples"`
		StyleOptimizations []string                   `json:"style_optimizations"`
		BriefingCandidates []LearnedBriefingCandidate `json:"briefing_candidates"`
	}
	defaultHeading := "人工回复学习归档（" + time.Now().Format("2006-01-02 15:04") + "）"
	if json.Unmarshal([]byte(jsonText), &dto) == nil {
		hd := strings.TrimSpace(dto.Heading)
		if hd == "" {
			hd = defaultHeading
		}
		sum := strings.TrimSpace(dto.Summary)
		if sum == "" {
			sum = "已从最新实战与静默对话中提炼出客户进展、话术与自我优化要点"
		}
		cleanWarnings := make([]string, 0, len(dto.ConflictWarnings))
		for _, w := range dto.ConflictWarnings {
			if t := strings.TrimSpace(w); t != "" {
				cleanWarnings = append(cleanWarnings, t)
			}
		}
		cleanStyles := make([]string, 0, len(dto.StyleOptimizations))
		for _, r := range dto.StyleOptimizations {
			if t := strings.TrimSpace(r); t != "" {
				cleanStyles = append(cleanStyles, t)
			}
		}
		res := LearningDigestResult{
			Heading:            hd,
			Summary:            sum,
			ConflictWarnings:   cleanWarnings,
			ProfileUpdates:     dto.ProfileUpdates,
			KnowledgeQAs:       dto.KnowledgeQAs,
			PlaybookExamples:   dto.PlaybookExamples,
			StyleOptimizations: cleanStyles,
			BriefingCandidates: dto.BriefingCandidates,
		}
		// Deterministic Go Markdown rendering guarantees zero-cross-contamination #### 客户进展 · <name> headings!
		structuredMD := renderStructuredLearningMarkdown(res)
		if structuredMD != "" {
			res.Markdown = structuredMD
		} else if strings.TrimSpace(dto.Markdown) != "" {
			res.Markdown = strings.TrimSpace(dto.Markdown)
		}
		if strings.TrimSpace(res.Markdown) != "" {
			return res
		}
	}
	// Plain Markdown fallback
	cleaned := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "```markdown", ""), "```", ""))
	return LearningDigestResult{
		Heading:  defaultHeading,
		Summary:  "已从最新实战对话中提炼出可审核的学习增量",
		Markdown: cleaned,
	}
}

// CompactLearnedMemoryWithAI deduplicates and condenses accumulated memory_learned.md while preserving
// hard numbers, latest per-customer progress (under #### 客户进展 · <name>), and Top 12 AI self-optimization rules.
func CompactLearnedMemoryWithAI(ctx context.Context, cfg Config, learnedText, hardRedlines string) (CompactionPreviewResult, error) {
	src := strings.TrimSpace(learnedText)
	if src == "" {
		return CompactionPreviewResult{}, errors.New("当前进化记忆增量为空，无需瘦身整合")
	}
	origChars := len([]rune(src))
	if strings.TrimSpace(cfg.AIReplyPrimaryKey) == "" && (!cfg.AIReplyFallbackEnabled || strings.TrimSpace(cfg.AIReplyFallbackKey) == "") {
		return CompactionPreviewResult{}, errors.New("请先在「④ AI 大模型通道」填写 API Key 才能执行记忆整合瘦身")
	}

	var sys strings.Builder
	sys.WriteString("你是专业知识库整理专家。请将下方长期累积的【AutoChat 进化记忆增量】进行无损去重与瘦身整合：\n")
	sys.WriteString("1. 同一位客户的多条历史进展合并为一条最新状态，标题必须严格保持 `#### 客户进展 · <客户名>`（确保单客隔离零串台）；\n")
	sys.WriteString("2. 重复或意思相近的 Q&A 与话术范例去重归并，保留最精炼地道的一版，严禁丢失任何具体数字、金额、比例、时间点或网址；\n")
	sys.WriteString("3. 所有 AI 自我优化准则提炼精选为 Top 12 条，统一放在 `#### 🧠 AI 自我进化优化准则` 下；\n")
	sys.WriteString("4. 若发现与【硬性业务红线】明显冲突的过时旧条目，直接剔除；\n")
	sys.WriteString("5. 严格输出 JSON：`{\"summary\":\"一句话说明合并精简了哪些重复项\",\"markdown\":\"整合后的完整干净 Markdown 正文\"}`")

	var usr strings.Builder
	if strings.TrimSpace(hardRedlines) != "" {
		usr.WriteString("【硬性业务红线】：\n" + strings.TrimSpace(hardRedlines) + "\n\n")
	}
	usr.WriteString("【待瘦身整合的原始进化记忆（共 " + strconv.Itoa(origChars) + " 字）】：\n")
	usr.WriteString(truncateRunes(src, 18000))

	primary := LLMChannelConfig{
		Name:        "primary",
		Proto:       cfg.AIReplyPrimaryProto,
		BaseURL:     cfg.AIReplyPrimaryURL,
		Model:       cfg.AIReplyPrimaryModel,
		APIKey:      cfg.AIReplyPrimaryKey,
		Temperature: 0.20,
	}
	fallback := LLMChannelConfig{
		Name:        "fallback",
		Proto:       cfg.AIReplyFallbackProto,
		BaseURL:     cfg.AIReplyFallbackURL,
		Model:       cfg.AIReplyFallbackModel,
		APIKey:      cfg.AIReplyFallbackKey,
		Temperature: 0.20,
	}
	t0 := time.Now()
	usedCh := "primary"
	raw, usedModel, _, err := invokeLLMChannel(ctx, primary, sys.String(), usr.String(), true)
	if err != nil {
		if cfg.AIReplyFallbackEnabled && strings.TrimSpace(fallback.APIKey) != "" {
			t0 = time.Now()
			usedCh = "fallback"
			raw, usedModel, _, err = invokeLLMChannel(ctx, fallback, sys.String(), usr.String(), true)
		}
		if err != nil {
			return CompactionPreviewResult{}, fmt.Errorf("记忆瘦身整合调用失败: %w", err)
		}
	}
	parsed := parseLearningDigestOutput(raw)
	compMD := strings.TrimSpace(parsed.Markdown)
	if compMD == "" {
		return CompactionPreviewResult{}, errors.New("模型返回的瘦身结果为空，未修改原文件")
	}
	compChars := len([]rune(compMD))
	return CompactionPreviewResult{
		OriginalChars:  origChars,
		CompactedChars: compChars,
		SavedChars:     origChars - compChars,
		Summary:        parsed.Summary,
		Markdown:       compMD,
		UsedChannel:    usedCh,
		UsedModel:      usedModel,
		LatencyMs:      time.Since(t0).Milliseconds(),
	}, nil
}

var (
	briefingTSLineRe  = regexp.MustCompile(`^(?:(?:\d{4}[-/.年])?\d{1,2}[-/.月]\d{1,2}[日号]?\s+\d{1,2}:\d{2}(?::\d{2})?|(?:今天|昨天|昨日|前天|昨晚|今晚)\s*\d{1,2}:\d{2}(?::\d{2})?|\d{1,2}:\d{2}(?::\d{2})?)$`)
	briefingSysMsgRe  = regexp.MustCompile(`(?:将["“].+["”]移除了群聊|邀请["“].+["”]加入了群聊|撤回了一条消息|修改群名为|开启了群禁言|关闭了群禁言)`)
	briefingYMDHintRe = regexp.MustCompile(`(\d{4})[-/.年](\d{1,2})[-/.月](\d{1,2})`)
	briefingMDHintRe  = regexp.MustCompile(`(?:^|\D)(\d{1,2})[-/.月](\d{1,2})(?:[日号]|\s|\D|$)`)
)

func normalizeBriefingDateString(hint string, nowCN time.Time) string {
	s := strings.TrimSpace(hint)
	if s == "" {
		return ""
	}
	if m := briefingYMDHintRe.FindStringSubmatch(s); len(m) == 4 {
		yr, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		dy, _ := strconv.Atoi(m[3])
		if yr >= 2020 && yr <= 2100 && mo >= 1 && mo <= 12 && dy >= 1 && dy <= 31 {
			return fmt.Sprintf("%04d-%02d-%02d", yr, mo, dy)
		}
	}
	if containsAnySubstr(s, "今天", "今日", "今晚") {
		return nowCN.Format("2006-01-02")
	}
	if containsAnySubstr(s, "昨天", "昨日", "昨晚") {
		return nowCN.AddDate(0, 0, -1).Format("2006-01-02")
	}
	if containsAnySubstr(s, "前天", "前日", "前晚") {
		return nowCN.AddDate(0, 0, -2).Format("2006-01-02")
	}
	if m := briefingMDHintRe.FindStringSubmatch(s); len(m) == 3 {
		mo, _ := strconv.Atoi(m[1])
		dy, _ := strconv.Atoi(m[2])
		if mo >= 1 && mo <= 12 && dy >= 1 && dy <= 31 {
			yr := nowCN.Year()
			cand := time.Date(yr, time.Month(mo), dy, 0, 0, 0, 0, chinaFixedLoc)
			if cand.After(nowCN.AddDate(0, 1, 0)) {
				yr--
			}
			return fmt.Sprintf("%04d-%02d-%02d", yr, mo, dy)
		}
	}
	return ""
}

// CleanGroupBriefingTranscript parses raw copy-pasted IM/group chat transcripts, strips repeated speaker/timestamp
// headers, removes system kick/recall lines, deduplicates adjacent lines, and infers date & speaker automatically.
func CleanGroupBriefingTranscript(rawText, dateHint, speakerHint string, nowCN time.Time) (cleanedLines []string, inferredDate string, inferredSpeaker string) {
	lines := strings.Split(strings.ReplaceAll(rawText, "\r\n", "\n"), "\n")
	inferredDate = normalizeBriefingDateString(dateHint, nowCN)
	inferredSpeaker = strings.TrimSpace(speakerHint)

	// Pass 1: Detect lines immediately preceding timestamp lines as speaker header lines
	isSpeakerLine := make([]bool, len(lines))
	speakerCounts := make(map[string]int)
	for i := 0; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if t == "" {
			continue
		}
		if briefingTSLineRe.MatchString(t) {
			if inferredDate == "" {
				if d := normalizeBriefingDateString(t, nowCN); d != "" {
					inferredDate = d
				}
			}
			// Look back 1 non-empty line for speaker label (<= 36 runes, no sentence punctuation)
			for j := i - 1; j >= 0; j-- {
				prev := strings.TrimSpace(lines[j])
				if prev == "" {
					continue
				}
				if !briefingTSLineRe.MatchString(prev) && len([]rune(prev)) <= 36 && !strings.ContainsAny(prev, "。！？，,?!http") {
					isSpeakerLine[j] = true
					speakerCounts[prev]++
				}
				break
			}
		}
	}
	if inferredSpeaker == "" {
		bestCnt := 0
		for sp, cnt := range speakerCounts {
			if cnt > bestCnt {
				bestCnt = cnt
				inferredSpeaker = sp
			}
		}
	}
	if inferredDate == "" {
		inferredDate = nowCN.Format("2006-01-02")
	}

	// Pass 2: Filter headers, timestamps, system notices, and consecutive duplicates
	lastKept := ""
	for i, raw := range lines {
		t := strings.TrimSpace(raw)
		if t == "" || isSpeakerLine[i] || briefingTSLineRe.MatchString(t) || briefingSysMsgRe.MatchString(t) {
			continue
		}
		if inferredSpeaker != "" && t == inferredSpeaker {
			continue
		}
		if t == lastKept {
			continue
		}
		lastKept = t
		cleanedLines = append(cleanedLines, t)
	}
	return cleanedLines, inferredDate, inferredSpeaker
}

func inferBriefingPointTopicLabel(line string) string {
	switch {
	case containsAnySubstr(line, "资金盘", "零和", "贵金属", "一直复利", "提款记录", "必须提款"):
		return "反驳资金盘质疑"
	case containsAnySubstr(line, "传销", "平安保险", "抖音", "网红带货", "限制大家人身自由", "限制人身自由"):
		return "反驳传销质疑"
	case containsAnySubstr(line, "手续费", "抽取"):
		return "提款手续费与兜底逻辑"
	case containsAnySubstr(line, "虚假报餐", "开小号", "冻结", "清退", "蛮横", "红线", "为难客服", "庙小"):
		return "合规红线与清退冻结"
	case containsAnySubstr(line, "亏损", "登记损失", "过时不候", "兜底", "包赔"):
		return "当天亏损登记与补偿时限"
	case containsAnySubstr(line, "加仓", "升仓", "静态收益"):
		return "加仓门槛与复利升仓"
	case containsAnySubstr(line, "绩效奖", "层层复制"):
		return "绩效奖与层层复制"
	case containsAnySubstr(line, "工作室", "报销", "路费", "物资"):
		return "市场与工作室费用支持"
	case containsAnySubstr(line, "执照", "红利期", "空白"):
		return "合规执照与市场红利"
	case containsAnySubstr(line, "投资理念", "无本投资", "不强制分享", "合作共赢", "随时退出", "不强迫"):
		return "无本投资理念与不强制分享"
	case containsAnySubstr(line, "月回报", "浮动", "实盘交易", "保底收入"):
		return "实盘浮动与月回报预期"
	case containsAnySubstr(line, "官网", "http://", "https://", "新板块", "其他板块"):
		return "官网更新与未来板块规划"
	default:
		return truncateRunes(line, 14)
	}
}

func extractLocalBriefingKeyPoints(cleanedLines []string) []string {
	type topicGroup struct {
		label string
		parts []string
	}
	var groups []*topicGroup
	byLabel := make(map[string]*topicGroup)
	for _, line := range cleanedLines {
		l := strings.TrimSpace(line)
		if len([]rune(l)) < 8 && !strings.Contains(l, "http") {
			continue
		}
		if containsAnySubstr(l, "今天就简单分享到这里", "今天就分享到这里", "大家忙去吧", "大家去忙吧", "今天讲点比较基础的") {
			continue
		}
		lbl := inferBriefingPointTopicLabel(l)
		// Group consecutive or same-topic rules cleanly while preserving every critical fact/URL/number
		if g, ok := byLabel[lbl]; ok {
			if len(g.parts) < 4 {
				g.parts = append(g.parts, l)
			}
			continue
		}
		g := &topicGroup{label: lbl, parts: []string{l}}
		byLabel[lbl] = g
		groups = append(groups, g)
		if len(groups) >= 12 {
			break
		}
	}
	out := make([]string, 0, len(groups))
	for _, g := range groups {
		joined := strings.Join(g.parts, "；")
		out = append(out, fmt.Sprintf("[%s] %s", g.label, truncateRunes(joined, 130)))
	}
	return out
}

// IngestDailyBriefingTranscript turns a raw pasted group speech / announcement into a structured
// DailyBriefingItem with atomic topic-tagged KeyPoints + cleaned verbatim transcript.
// Uses configured LLM when available and seamlessly falls back to deterministic local extraction on error.
func IngestDailyBriefingTranscript(ctx context.Context, cfg Config, rawText, dateHint, titleHint, speakerHint string, useAI bool) (DailyBriefingItem, string, error) {
	nowCN := memoryNowFunc()
	cleanedLines, inferredDate, inferredSpeaker := CleanGroupBriefingTranscript(rawText, dateHint, speakerHint, nowCN)
	if len(cleanedLines) == 0 {
		return DailyBriefingItem{}, "", errors.New("粘贴内容中没有可识别的有效文字")
	}
	cleanedRaw := strings.Join(cleanedLines, "\n")
	zhDate, _ := formatBriefingDateAliases(inferredDate)
	title := strings.TrimSpace(titleHint)
	if title == "" {
		if zhDate != "" {
			title = zhDate + "大群讲话核心要点"
		} else {
			title = "大群讲话核心要点"
		}
	}

	var keyPoints []string
	modeNote := "local_deterministic"

	if useAI && (strings.TrimSpace(cfg.AIReplyPrimaryKey) != "" || (cfg.AIReplyFallbackEnabled && strings.TrimSpace(cfg.AIReplyFallbackKey) != "")) {
		sysP := "你是专业业务知识整理助手。请把用户粘贴的大群讲话记录拆解提炼为 5~10 条高度精炼、可单独复用回答客户提问的原子知识点，严格保留所有数字、金额、比例、时间限制、红线处置、案例类比和网址链接。每条格式必须为「[简洁主题词] 精炼大白话结论（30~95字）」。严禁编造原文没有的内容，严格输出合法 JSON：{\"title\":\"12~26字主题概括\",\"key_points\":[\"[主题1] ...\",\"[主题2] ...\"]}"
		usrP := fmt.Sprintf("讲话日期：%s\n原话整理：\n%s", inferredDate, truncateRunes(cleanedRaw, 4500))
		cfg.Normalize()
		primaryCh := LLMChannelConfig{
			Name:        "primary",
			Proto:       cfg.AIReplyPrimaryProto,
			BaseURL:     cfg.AIReplyPrimaryURL,
			Model:       cfg.AIReplyPrimaryModel,
			APIKey:      cfg.AIReplyPrimaryKey,
			Temperature: 0.25,
		}
		rawOut, usedModel, _, err := invokeLLMChannel(ctx, primaryCh, sysP, usrP, true)
		if err != nil && cfg.AIReplyFallbackEnabled && strings.TrimSpace(cfg.AIReplyFallbackKey) != "" {
			fbCh := LLMChannelConfig{
				Name:        "fallback",
				Proto:       cfg.AIReplyFallbackProto,
				BaseURL:     cfg.AIReplyFallbackURL,
				Model:       cfg.AIReplyFallbackModel,
				APIKey:      cfg.AIReplyFallbackKey,
				Temperature: 0.25,
			}
			if fbOut, fbModel, _, fbErr := invokeLLMChannel(ctx, fbCh, sysP, usrP, true); fbErr == nil {
				rawOut, usedModel, err = fbOut, fbModel, nil
			}
		}
		if err == nil && strings.TrimSpace(rawOut) != "" {
			jsonText := strings.TrimSpace(rawOut)
			if m := jsonFenceRe.FindStringSubmatch(jsonText); len(m) == 2 {
				jsonText = strings.TrimSpace(m[1])
			} else if st := strings.Index(jsonText, "{"); st >= 0 {
				if ed := strings.LastIndex(jsonText, "}"); ed > st {
					jsonText = strings.TrimSpace(jsonText[st : ed+1])
				}
			}
			var dto struct {
				Title     string   `json:"title"`
				KeyPoints []string `json:"key_points"`
			}
			if json.Unmarshal([]byte(jsonText), &dto) == nil && len(dto.KeyPoints) > 0 {
				if strings.TrimSpace(titleHint) == "" && strings.TrimSpace(dto.Title) != "" {
					title = strings.TrimSpace(dto.Title)
				}
				for _, kp := range dto.KeyPoints {
					if s := strings.TrimSpace(kp); s != "" {
						keyPoints = append(keyPoints, s)
					}
				}
				modeNote = "ai:" + usedModel
			}
		}
	}

	if len(keyPoints) == 0 {
		keyPoints = extractLocalBriefingKeyPoints(cleanedLines)
		modeNote = "local_deterministic"
	}

	item := DailyBriefingItem{
		ID:        "br_" + strings.ReplaceAll(inferredDate, "-", "") + "_" + shortSHA256([]byte(inferredDate+"|"+cleanedRaw))[:6],
		Date:      inferredDate,
		Title:     title,
		Speaker:   inferredSpeaker,
		KeyPoints: keyPoints,
		RawText:   cleanedRaw,
		UpdatedAt: nowCN.Format("2006-01-02 15:04:05"),
	}
	return item, modeNote, nil
}

