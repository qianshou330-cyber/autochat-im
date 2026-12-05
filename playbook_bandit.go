package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	playbookScenesRelPath = "playbook_bank/scenes.json"
	maxPlaybookScenes     = 300
	maxOptionsPerScene    = 12
	maxSampleQuestions    = 12
)

// PlaybookOption is one concrete reply phrasing within a keyword scene, tracked with real human pick statistics.
type PlaybookOption struct {
	ID            string   `json:"id"`
	Segments      []string `json:"segments"`
	Source        string   `json:"source"` // "silent_human" | "card_picked" | "card_edited" | "doc_promoted" | "manual_new" | "proposal_promoted"
	PickCount     int      `json:"pick_count"`               // ONLY explicit human click/edit/send confirmations on review cards (counts toward graduation!)
	ObservedCount int      `json:"observed_count,omitempty"` // silent-scan & AI-proposal observations (ranks options for human review, NEVER auto-graduates!)
	Probability   float64  `json:"probability"`
	Disabled      bool     `json:"disabled,omitempty"`
	CreatedAt     string   `json:"created_at,omitempty"`
	LastPickedAt  string   `json:"last_picked_at,omitempty"`
}

// PlaybookScene groups one customer question intent indexed by keywords, tracking human option frequencies & graduation.
type PlaybookScene struct {
	ID                 string           `json:"id"`
	Title              string           `json:"title"`
	Keywords           []string         `json:"keywords"`
	SampleQuestions    []string         `json:"sample_questions,omitempty"`
	TotalSelections    int              `json:"total_selections"`         // sum of explicit human PickCounts
	ObservedTotal      int              `json:"observed_total,omitempty"` // sum of silent/proposal ObservedCounts
	AutoEnabled        bool             `json:"auto_enabled"`
	MinSamplesOverride int              `json:"min_samples_override,omitempty"`
	Options            []PlaybookOption `json:"options"`
	UpdatedAt          string           `json:"updated_at,omitempty"`
}

// PlaybookCleanupResult reports statistics from one-click noisy scene/option purification.
type PlaybookCleanupResult struct {
	RemovedScenes       int `json:"removed_scenes"`
	RemovedOptions      int `json:"removed_options"`
	MigratedSilentPicks int `json:"migrated_silent_picks"`
	KeptScenes          int `json:"kept_scenes"`
	RemainingScenes     int `json:"remaining_scenes"`
}

// PlaybookBank is the root JSON persisted at data/vault_cache/playbook_bank/scenes.json and synced to the private GitHub vault.
type PlaybookBank struct {
	Version          int              `json:"version"`
	UpdatedAt        string           `json:"updated_at"`
	PurgedAt         int64            `json:"purged_at,omitempty"`         // unix ts of latest cleanup epoch (prevents un-purged copies from resurrecting noisy scenes!)
	DeletedSceneIDs  map[string]int64 `json:"deleted_scene_ids,omitempty"` // tombstones so deleted scenes are not resurrected during bidirectional sync
	ObservedTurnKeys map[string]int64 `json:"observed_turn_keys,omitempty"` // chatID:mid -> unix ts (prevents double counting)
	Scenes           []PlaybookScene  `json:"scenes"`
}

// ReplyCandidateOption represents one clickable reply option surfaced on a Draft Review Card.
type ReplyCandidateOption struct {
	OptionID      string   `json:"option_id"`
	SceneID       string   `json:"scene_id,omitempty"`
	Source        string   `json:"source"` // "vault_scene" | "vault_raw_chat" | "doc_grounded" | "ai_contextual"
	Label         string   `json:"label"`
	Segments      []string `json:"segments"`
	PickCount     int      `json:"pick_count"`
	ObservedCount int      `json:"observed_count,omitempty"`
	TotalPicks    int      `json:"total_picks"`
	Probability   float64  `json:"probability"`
	MatchScore    float64  `json:"match_score,omitempty"`
	Graduated     bool     `json:"graduated,omitempty"`
}

// PlaybookSceneView enriches PlaybookScene with computed graduation status for UI rendering.
type PlaybookSceneView struct {
	PlaybookScene
	EffectiveMinSamples int  `json:"effective_min_samples"`
	Graduated           bool `json:"graduated"`
	RemainingToGraduate int  `json:"remaining_to_graduate"`
}

// PlaybookBankSnapshot is exposed in /api/ai/state and /api/ai/playbook/scenes.
type PlaybookBankSnapshot struct {
	TotalScenes      int                 `json:"total_scenes"`
	GraduatedScenes  int                 `json:"graduated_scenes"`
	TotalHumanPicks  int                 `json:"total_human_picks"`
	MinSamplesGlobal int                 `json:"min_samples_global"`
	UpdatedAt        string              `json:"updated_at,omitempty"`
	Scenes           []PlaybookSceneView `json:"scenes"`
}

// PlaybookBanditStore manages keyword-first scene lookup, human selection frequency tracking,
// and strict graduation-only weighted probability auto-sending.
type PlaybookBanditStore struct {
	appDir string
	vault  *VaultService
	bot    *Bot

	mu   sync.Mutex
	bank PlaybookBank
}

func NewPlaybookBanditStore(bot *Bot, appDir string, vault *VaultService) *PlaybookBanditStore {
	st := &PlaybookBanditStore{
		appDir: appDir,
		vault:  vault,
		bot:    bot,
		bank: PlaybookBank{
			Version:          1,
			DeletedSceneIDs:  make(map[string]int64),
			ObservedTurnKeys: make(map[string]int64),
			Scenes:           []PlaybookScene{},
		},
	}
	st.loadPersisted()
	return st
}

func (p *PlaybookBanditStore) filePath() string {
	if p.vault != nil {
		return p.vault.LocalPath(playbookScenesRelPath)
	}
	return filepath.Join(p.appDir, vaultCacheDirName, filepath.FromSlash(playbookScenesRelPath))
}

func (p *PlaybookBanditStore) loadPersisted() {
	raw, err := os.ReadFile(p.filePath())
	if err != nil {
		return
	}
	var loaded PlaybookBank
	if json.Unmarshal(raw, &loaded) != nil {
		return
	}
	if loaded.Version <= 0 {
		loaded.Version = 1
	}
	if loaded.DeletedSceneIDs == nil {
		loaded.DeletedSceneIDs = make(map[string]int64)
	}
	if loaded.ObservedTurnKeys == nil {
		loaded.ObservedTurnKeys = make(map[string]int64)
	}
	if loaded.Scenes == nil {
		loaded.Scenes = []PlaybookScene{}
	}
	hasLegacySilentPicks := false
	for i := range loaded.Scenes {
		recomputeSceneProbabilities(&loaded.Scenes[i])
		if loaded.PurgedAt == 0 && !strings.HasPrefix(loaded.Scenes[i].ID, "curated_") {
			for _, o := range loaded.Scenes[i].Options {
				if o.Source == "silent_human" && o.PickCount > 0 {
					hasLegacySilentPicks = true
					break
				}
			}
		}
	}
	p.mu.Lock()
	p.bank = loaded
	p.mu.Unlock()

	// Automatic one-time migration when upgrading from v2.0.x legacy silent_human banks (PurgedAt == 0):
	// saves a backup copy and purifies noisy legacy scenes + fake graduations immediately!
	if loaded.PurgedAt == 0 && hasLegacySilentPicks {
		bakPath := p.filePath() + ".bak.pre_v211"
		if _, statErr := os.Stat(bakPath); os.IsNotExist(statErr) {
			_ = atomicWritePrivateFile(bakPath, raw)
		}
		res := p.PurgeNoisyScenes()
		if p.bot != nil {
			p.bot.Log("ok", "🧹 启动自动升级净化旧版话术库：清理 %d 个脏场景、%d 条脏选项，迁移 %d 次旧静默计数，保留 %d 个高质场景（原备份已保存）",
				res.RemovedScenes, res.RemovedOptions, res.MigratedSilentPicks, res.RemainingScenes)
		}
	}
}

func (p *PlaybookBanditStore) persistLocked(queueUpload bool, commitMsg string) {
	p.bank.Version = 1
	p.bank.UpdatedAt = time.Now().Format("2006-01-02 15:04:05")
	if len(p.bank.ObservedTurnKeys) > 3000 {
		// Prune oldest half to bound file size
		type kv struct {
			k string
			v int64
		}
		all := make([]kv, 0, len(p.bank.ObservedTurnKeys))
		for k, v := range p.bank.ObservedTurnKeys {
			all = append(all, kv{k, v})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].v > all[j].v })
		pruned := make(map[string]int64, 1500)
		for i := 0; i < len(all) && i < 1500; i++ {
			pruned[all[i].k] = all[i].v
		}
		p.bank.ObservedTurnKeys = pruned
	}
	if len(p.bank.Scenes) > maxPlaybookScenes {
		sort.SliceStable(p.bank.Scenes, func(i, j int) bool {
			if p.bank.Scenes[i].TotalSelections != p.bank.Scenes[j].TotalSelections {
				return p.bank.Scenes[i].TotalSelections > p.bank.Scenes[j].TotalSelections
			}
			if p.bank.Scenes[i].ObservedTotal != p.bank.Scenes[j].ObservedTotal {
				return p.bank.Scenes[i].ObservedTotal > p.bank.Scenes[j].ObservedTotal
			}
			return p.bank.Scenes[i].UpdatedAt > p.bank.Scenes[j].UpdatedAt
		})
		p.bank.Scenes = p.bank.Scenes[:maxPlaybookScenes]
	}
	raw, err := json.MarshalIndent(p.bank, "", "  ")
	if err != nil {
		return
	}
	if p.vault != nil && queueUpload {
		if strings.TrimSpace(commitMsg) == "" {
			commitMsg = "playbook: update human choice frequencies & probabilities"
		}
		_ = p.vault.WriteLocalAndQueue(playbookScenesRelPath, raw, commitMsg)
		return
	}
	full := p.filePath()
	_ = os.MkdirAll(filepath.Dir(full), 0700)
	_ = atomicWritePrivateFile(full, raw)
}

func (p *PlaybookBanditStore) MarshalJSON() ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return json.MarshalIndent(p.bank, "", "  ")
}

func (p *PlaybookBanditStore) Snapshot(cfg Config) PlaybookBankSnapshot {
	cfg.Normalize()
	p.mu.Lock()
	defer p.mu.Unlock()

	views := make([]PlaybookSceneView, 0, len(p.bank.Scenes))
	gradCnt := 0
	totalPicks := 0
	for _, sc := range p.bank.Scenes {
		scCopy := clonePlaybookScene(sc)
		recomputeSceneProbabilities(&scCopy)
		minS := effectiveSceneMinSamples(scCopy, cfg)
		grad := scCopy.TotalSelections >= minS && hasEligibleGraduatedOption(scCopy, cfg)
		if grad {
			gradCnt++
		}
		totalPicks += scCopy.TotalSelections
		rem := minS - scCopy.TotalSelections
		if rem < 0 {
			rem = 0
		}
		views = append(views, PlaybookSceneView{
			PlaybookScene:       scCopy,
			EffectiveMinSamples: minS,
			Graduated:           grad,
			RemainingToGraduate: rem,
		})
	}
	sort.SliceStable(views, func(i, j int) bool {
		if views[i].TotalSelections != views[j].TotalSelections {
			return views[i].TotalSelections > views[j].TotalSelections
		}
		if views[i].ObservedTotal != views[j].ObservedTotal {
			return views[i].ObservedTotal > views[j].ObservedTotal
		}
		return views[i].UpdatedAt > views[j].UpdatedAt
	})
	return PlaybookBankSnapshot{
		TotalScenes:      len(views),
		GraduatedScenes:  gradCnt,
		TotalHumanPicks:  totalPicks,
		MinSamplesGlobal: cfg.AIReplyProbAutoMinSamples,
		UpdatedAt:        p.bank.UpdatedAt,
		Scenes:           views,
	}
}

func clonePlaybookScene(sc PlaybookScene) PlaybookScene {
	out := sc
	out.Keywords = append([]string(nil), sc.Keywords...)
	out.SampleQuestions = append([]string(nil), sc.SampleQuestions...)
	out.Options = make([]PlaybookOption, len(sc.Options))
	for i, o := range sc.Options {
		o.Segments = append([]string(nil), o.Segments...)
		out.Options[i] = o
	}
	return out
}

func effectiveSceneMinSamples(sc PlaybookScene, cfg Config) int {
	if sc.MinSamplesOverride >= 3 && sc.MinSamplesOverride <= 20 {
		return sc.MinSamplesOverride
	}
	if cfg.AIReplyProbAutoMinSamples >= 3 {
		return cfg.AIReplyProbAutoMinSamples
	}
	return 5
}

func recomputeSceneProbabilities(sc *PlaybookScene) {
	total := 0
	activeTotal := 0
	obsTotal := 0
	for i := range sc.Options {
		if sc.Options[i].PickCount < 0 {
			sc.Options[i].PickCount = 0
		}
		if sc.Options[i].ObservedCount < 0 {
			sc.Options[i].ObservedCount = 0
		}
		total += sc.Options[i].PickCount
		obsTotal += sc.Options[i].ObservedCount
		if !sc.Options[i].Disabled && sc.Options[i].PickCount > 0 {
			activeTotal += sc.Options[i].PickCount
		}
	}
	sc.TotalSelections = total
	sc.ObservedTotal = obsTotal
	for i := range sc.Options {
		if sc.Options[i].Disabled || activeTotal == 0 || sc.Options[i].PickCount <= 0 {
			sc.Options[i].Probability = 0
		} else {
			sc.Options[i].Probability = math.Round(float64(sc.Options[i].PickCount)/float64(activeTotal)*10000) / 10000
		}
	}
	sort.SliceStable(sc.Options, func(i, j int) bool {
		if sc.Options[i].Disabled != sc.Options[j].Disabled {
			return !sc.Options[i].Disabled
		}
		if sc.Options[i].PickCount != sc.Options[j].PickCount {
			return sc.Options[i].PickCount > sc.Options[j].PickCount
		}
		if sc.Options[i].ObservedCount != sc.Options[j].ObservedCount {
			return sc.Options[i].ObservedCount > sc.Options[j].ObservedCount
		}
		return sc.Options[i].LastPickedAt > sc.Options[j].LastPickedAt
	})
}

func hasEligibleGraduatedOption(sc PlaybookScene, cfg Config) bool {
	minPicks := cfg.AIReplyProbOptionMinPicks
	if minPicks < 1 {
		minPicks = 1
	}
	for _, o := range sc.Options {
		if !o.Disabled && o.PickCount >= minPicks && len(o.Segments) > 0 {
			return true
		}
	}
	return false
}

// --- Chinese-friendly Normalization, Keyword Extraction & Hybrid Similarity Scoring ---

var (
	pbStopWords = map[string]struct{}{
		"请问": {}, "你好": {}, "您好": {}, "一下": {}, "一下子": {}, "这个": {}, "那个": {},
		"怎么": {}, "怎样": {}, "什么": {}, "啥意思": {}, "为啥": {}, "为什么": {}, "能不能": {},
		"可以": {}, "是不是": {}, "有没有": {}, "我想": {}, "我要": {}, "帮我": {}, "看看": {},
		"就是": {}, "然后": {}, "所以": {}, "但是": {}, "因为": {}, "现在": {}, "今天": {},
		"大家": {}, "我们": {}, "你们": {}, "他们": {}, "这里": {}, "那里": {}, "有点": {},
		"啊": {}, "呢": {}, "吧": {}, "嘛": {}, "呀": {}, "哈": {}, "哈哈": {}, "嗯": {}, "哦": {},
	}
	pbSynonymReplacer = strings.NewReplacer(
		"提不出来", "提现不足",
		"取不出来", "提现不足",
		"提不了现", "提现不足",
		"提不了", "提现不足",
		"余额不够", "余额不足",
		"资金不足", "余额不足",
		"钱提不出", "提现不足",
		"改密码", "修改密码",
		"换密码", "修改密码",
		"忘记密码", "修改密码",
		"进不了群", "进群",
		"拉我进群", "进群",
		"不开除", "开除",
		"被踢", "开除",
		"扣多少", "手续费",
		"扣费", "手续费",
		"几天到账", "提现到账",
		"多久到账", "提现到账",
		"礼拜六", "周末",
		"礼拜天", "周末",
		"星期六", "周末",
		"星期天", "周末",
		"周六日", "周末",
		"双休", "周末",
	)
	pbTrivialAckRe = regexp.MustCompile(`^(?:好|好的|好哒|好嘞|行|行吧|嗯|嗯嗯|哦|哦哦|收到|明白|知道了|懂了|谢了|谢谢|感谢|多谢|辛苦了|哈哈+|呵呵+|ok|OK|1|666|\[GIF表情包\]|\[图片\]|\[表情\])[\s!！。,.，~～]*$`)
	// 5-Layer Reusable QA Purifier patterns (v2.1.0, 100% generic — zero private names/phones)
	pbSystemNoticeRe     = regexp.MustCompile(`通过你的邀请码|成功注册|现在可以开始聊天了|你已添加了|撤回了一条消息|邀请.+加入了群聊|已被移出群聊|发来一个红包|语音通话已`)
	pbMediaPlaceholderRe = regexp.MustCompile(`\[(?:图片消息|图片|语音消息|语音|图文消息|视频消息|视频|表情|GIF表情包|文件|红包|名片|剪刀手|握手|抱拳|微笑|快乐|笑哭|赞|玫瑰|咖啡|爱心|太阳|囧|偷笑|鼓掌|OK|ok)[^\]]*\]`)
	pbMobilePhoneRe      = regexp.MustCompile(`(?:^|[^0-9])1[3-9]\d{9}(?:[^0-9]|$)`)
	pbAccountPasteRe      = regexp.MustCompile(`(?:平台账号|登录账号|会员账号|账号[:：]\s*\d{6,}|密码[:：]\s*\S{4,}|姓名[:：]\s*\p{Han}{2,4}|年龄[:：]\s*\d{2})`)
	pbDynamicCodeRe       = regexp.MustCompile(`验证码\s*[:：]?\s*\d{4,6}`)
	// Customer-specific surname/name salutation inside reply (allows generic 哥/姐/老哥/大哥/大姐/妹妹/兄弟/老板)
	pbNamedCustomerAddrRe = regexp.MustCompile(`[赵钱孙李周吴郑王冯陈褚卫蒋沈韩杨朱秦尤许何吕施张孔曹严华金魏陶姜戚谢邹喻柏水窦章云苏潘葛奚范彭郎鲁韦昌马苗凤花方俞任袁柳史唐费廉岑薛雷贺倪汤滕殷罗毕郝安常乐傅皮齐康伍余元顾孟平黄穆萧尹姚邵汪祁毛禹米贝明戴谈宋茅庞熊纪舒屈项祝董梁杜阮蓝席季强贾路娄江童颜郭梅盛林钟徐丘骆高夏蔡田胡凌霍万卢莫房裘丁宣邓郁杭洪左石崔龚敏燕萍芳霞红玲丽莉娜秀珍玉荣伟军勇刚辉波涛超兵诚建发美英琴兰忠焰](?:哥|姐|大姐|大哥|阿姨|叔叔)`)
	pbChitChatOnlyRe      = regexp.MustCompile(`^(?:(?:你好|您好|早上好|早安|中午好|下午好|晚上好|晚安|老板好|老大好|经理好|领导好|老师好|总好|[\p{Han}]总好|在吗|在忙吗|在忙没有|在不在|吃过饭了吗|吃饭了吗|跟上了|已跟上|跟单了|已跟单|正在入金|还没入吗|现在在入|入单了|不是不是|好的谢谢|知道了|明白谢谢|谢谢[\p{Han}]{0,3}|感谢[\p{Han}]{0,4}|加油|没问题|理解理解|收到谢谢)[\s，,。!！?？~～]*){1,3}$`)
	pbDomainAnchors       = []string{
		"提现", "余额不足", "提现不足", "提现到账", "提现地址", "绑定地址", "地址",
		"增值单", "增值订单", "跟单", "一天四单", "结算", "锁仓", "底仓",
		"推荐奖励", "直推", "成团", "合伙人", "代理", "晋升", "支持金", "迈步奖", "迈步奖励",
		"共创", "共创奖励", "挑战", "车子", "房子", "汇率", "充u", "买u", "卖币",
		"体验金", "配资", "垫资", "开小号", "一拖五",
		"修改密码", "登录密码", "支付密码", "进群", "充值", "入金", "入单", "退本", "退款", "退出",
		"手续费", "运营费", "提款补贴", "补贴", "周末", "休市", "理财",
		"报销", "聚餐", "报餐", "团建", "接待费", "小票", "付款截图", "水印相机",
		"路费", "油费", "过路费", "高速费", "差旅", "外地", "工作室", "办公室", "扶持", "外省",
		"生日", "福利", "降层", "4层仓", "四层仓", "开除", "上线", "学习", "代操作", "私下转发",
		"投资理念", "团队为主", "交易为辅", "亏损", "包赔", "兜底", "登记", "冻结", "清退",
		"复利", "加仓", "升仓", "绩效", "绩效奖", "官网", "下载", "安装", "苹果", "安卓",
		"反诈", "加速器", "香港卡", "备用机", "执照", "传销", "资金盘", "静态", "动态", "团队框架",
	}
)

func stripMediaPlaceholders(s string) string {
	return strings.TrimSpace(pbMediaPlaceholderRe.ReplaceAllString(s, " "))
}

func countMeaningfulRunes(s string) int {
	n := 0
	for _, r := range s {
		if unicode.Is(unicode.Han, r) || unicode.IsLetter(r) || unicode.IsDigit(r) {
			n++
		}
	}
	return n
}

func isTrivialChatText(s string) bool {
	t := strings.TrimSpace(s)
	if t == "" {
		return true
	}
	if pbTrivialAckRe.MatchString(t) {
		return true
	}
	stripped := stripMediaPlaceholders(t)
	return countMeaningfulRunes(stripped) < 3
}

// isNoisyQuestionText checks whether a customer message is unsuitable as a reusable PlaybookScene trigger
// (system notice, media-only, PII/phone/account paste, or pure chit-chat greeting).
func isNoisyQuestionText(raw string) bool {
	t := strings.TrimSpace(raw)
	if t == "" || isTrivialChatText(t) {
		return true
	}
	if pbSystemNoticeRe.MatchString(t) {
		return true
	}
	if pbMobilePhoneRe.MatchString(t) || pbAccountPasteRe.MatchString(t) {
		return true
	}
	stripped := stripMediaPlaceholders(t)
	if countMeaningfulRunes(stripped) < 4 {
		return true
	}
	if pbChitChatOnlyRe.MatchString(stripped) {
		return true
	}
	return false
}

// isNoisyOptionText checks whether a human reply contains customer-specific PII, one-time codes,
// named customer salutations, or empty media placeholders that must NEVER leak into reusable options.
func isNoisyOptionText(raw string) bool {
	t := strings.TrimSpace(raw)
	if t == "" || isTrivialChatText(t) {
		return true
	}
	if pbSystemNoticeRe.MatchString(t) {
		return true
	}
	if pbMobilePhoneRe.MatchString(t) || pbAccountPasteRe.MatchString(t) || pbDynamicCodeRe.MatchString(t) {
		return true
	}
	if pbNamedCustomerAddrRe.MatchString(t) {
		return true
	}
	stripped := stripMediaPlaceholders(t)
	if countMeaningfulRunes(stripped) < 4 {
		return true
	}
	return false
}

// isCleanReusableQATurn runs the 5-layer reusable QA purification guard for silent-scan collection.
func isCleanReusableQATurn(customerQuery string, humanSegments []string) bool {
	if isNoisyQuestionText(customerQuery) {
		return false
	}
	joined := strings.TrimSpace(strings.Join(humanSegments, "\n"))
	if isNoisyOptionText(joined) {
		return false
	}
	return true
}

func extractDomainAnchors(text string) []string {
	norm := normalizeForSearch(text)
	if norm == "" {
		return nil
	}
	seen := make(map[string]struct{})
	out := make([]string, 0, 8)
	for _, a := range pbDomainAnchors {
		if strings.Contains(norm, a) {
			if _, dup := seen[a]; !dup {
				seen[a] = struct{}{}
				out = append(out, a)
				if len(out) >= 6 {
					break
				}
			}
		}
	}
	return out
}

func normalizeForSearch(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = pbSynonymReplacer.Replace(s)
	var sb strings.Builder
	for _, r := range s {
		if unicode.Is(unicode.Han, r) || unicode.IsLetter(r) || unicode.IsDigit(r) {
			sb.WriteRune(r)
		} else {
			sb.WriteRune(' ')
		}
	}
	return strings.Join(strings.Fields(sb.String()), " ")
}

func normalizeReplyFingerprint(raw string) string {
	var sb strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if unicode.Is(unicode.Han, r) || unicode.IsLetter(r) || unicode.IsDigit(r) {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

func extractSearchTokens(raw string) []string {
	norm := normalizeForSearch(raw)
	if norm == "" {
		return nil
	}
	seen := make(map[string]struct{})
	out := make([]string, 0, 16)
	add := func(tok string) {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			return
		}
		if _, stop := pbStopWords[tok]; stop {
			return
		}
		if _, dup := seen[tok]; dup {
			return
		}
		seen[tok] = struct{}{}
		out = append(out, tok)
	}
	for _, part := range strings.Fields(norm) {
		runes := []rune(part)
		isASCII := true
		for _, r := range runes {
			if r > 127 {
				isASCII = false
				break
			}
		}
		if isASCII {
			if len(runes) >= 2 {
				add(part)
			}
			continue
		}
		if len(runes) <= 4 {
			add(part)
		}
		// Add CJK bigrams and trigrams for robust Chinese partial matching
		for i := 0; i+2 <= len(runes); i++ {
			add(string(runes[i : i+2]))
		}
		for i := 0; i+3 <= len(runes); i++ {
			add(string(runes[i : i+3]))
		}
	}
	return out
}

func extractSceneKeywords(query string) []string {
	norm := normalizeForSearch(query)
	if norm == "" {
		return nil
	}
	seen := make(map[string]struct{})
	out := make([]string, 0, 8)
	add := func(k string) {
		if k == "" {
			return
		}
		if _, ok := seen[k]; ok {
			return
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	for _, a := range extractDomainAnchors(norm) {
		add(a)
		if len(out) >= 6 {
			return out
		}
	}
	for _, tok := range extractSearchTokens(norm) {
		if len([]rune(tok)) >= 2 {
			add(tok)
			if len(out) >= 6 {
				break
			}
		}
	}
	return out
}

func diceBigramSimilarity(a, b string) float64 {
	fa := normalizeReplyFingerprint(a)
	fb := normalizeReplyFingerprint(b)
	if fa == "" || fb == "" {
		return 0
	}
	if fa == fb {
		return 1.0
	}
	ra, rb := []rune(fa), []rune(fb)
	if len(ra) < 2 || len(rb) < 2 {
		if strings.Contains(fa, fb) || strings.Contains(fb, fa) {
			return 0.8
		}
		return 0
	}
	gramsA := make(map[string]int, len(ra)-1)
	for i := 0; i+2 <= len(ra); i++ {
		gramsA[string(ra[i:i+2])]++
	}
	inter := 0
	gramsBCount := len(rb) - 1
	for i := 0; i+2 <= len(rb); i++ {
		g := string(rb[i : i+2])
		if gramsA[g] > 0 {
			gramsA[g]--
			inter++
		}
	}
	return (2.0 * float64(inter)) / float64((len(ra)-1)+gramsBCount)
}

func scoreTokenOverlap(rawQuery string, qTokens []string, candidateText string) (float64, []string) {
	candNorm := normalizeForSearch(candidateText)
	if candNorm == "" || len(qTokens) == 0 {
		return 0, nil
	}
	hits := 0
	matched := make([]string, 0, 6)
	for _, tok := range qTokens {
		if strings.Contains(candNorm, tok) {
			hits++
			if len(matched) < 6 {
				matched = append(matched, tok)
			}
		}
	}
	tokRatio := float64(hits) / float64(len(qTokens))
	dice := diceBigramSimilarity(rawQuery, candidateText)
	score := math.Max(dice, 0.55*tokRatio+0.45*dice)
	if score > 1.0 {
		score = 1.0
	}
	return math.Round(score*1000) / 1000, matched
}

// MatchScene performs sub-millisecond keyword + synonym + SampleQuestions retrieval against playbook_bank/scenes.json.
func (p *PlaybookBanditStore) MatchScene(query string) (*PlaybookScene, float64, []string) {
	qNorm := normalizeForSearch(query)
	if qNorm == "" {
		return nil, 0, nil
	}
	qTokens := extractSearchTokens(qNorm)
	if len(qTokens) == 0 {
		return nil, 0, nil
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	var bestIdx = -1
	bestScore := 0.0
	var bestMatched []string

	for i := range p.bank.Scenes {
		sc := &p.bank.Scenes[i]
		kwHits := 0
		matched := make([]string, 0, 6)
		for _, kw := range sc.Keywords {
			kNorm := normalizeForSearch(kw)
			if kNorm == "" {
				continue
			}
			if strings.Contains(qNorm, kNorm) {
				kwHits++
				matched = append(matched, kw)
			}
		}
		kwScore := 0.0
		if len(sc.Keywords) > 0 && kwHits > 0 {
			// High precision boost when >=2 distinct scene keywords hit simultaneously
			cov := float64(kwHits) / float64(len(sc.Keywords))
			if kwHits >= 2 {
				kwScore = math.Min(1.0, 0.72+0.28*cov)
			} else if len([]rune(matched[0])) >= 4 {
				kwScore = math.Min(0.90, 0.74+0.16*cov)
			} else {
				kwScore = math.Min(0.70, 0.45+0.25*cov)
			}
		}

		// Best similarity against recorded real sample questions in this scene
		bestSampleSim := 0.0
		for _, sq := range sc.SampleQuestions {
			sim, mTerms := scoreTokenOverlap(qNorm, qTokens, sq)
			if sim > bestSampleSim {
				bestSampleSim = sim
				if len(matched) == 0 {
					matched = mTerms
				}
			}
		}
		titleSim, _ := scoreTokenOverlap(qNorm, qTokens, sc.Title)
		if titleSim > bestSampleSim {
			bestSampleSim = titleSim
		}

		score := math.Max(kwScore, bestSampleSim)
		if kwScore >= 0.45 && bestSampleSim >= 0.40 {
			score = math.Min(1.0, math.Max(score, 0.55*kwScore+0.45*bestSampleSim+0.12))
		}
		if score > bestScore {
			bestScore = score
			bestIdx = i
			bestMatched = matched
		}
	}

	if bestIdx < 0 || bestScore < 0.42 {
		return nil, bestScore, nil
	}
	scCopy := clonePlaybookScene(p.bank.Scenes[bestIdx])
	recomputeSceneProbabilities(&scCopy)
	return &scCopy, math.Round(bestScore*1000) / 1000, bestMatched
}

func (p *PlaybookBanditStore) findOrCreateSceneLocked(sceneID, customerQuery, intentTitle string) *PlaybookScene {
	if strings.TrimSpace(sceneID) != "" {
		for i := range p.bank.Scenes {
			if p.bank.Scenes[i].ID == sceneID {
				return &p.bank.Scenes[i]
			}
		}
	}
	// Match existing scene by customerQuery
	qNorm := normalizeForSearch(customerQuery)
	qTokens := extractSearchTokens(qNorm)
	bestIdx := -1
	bestScore := 0.0
	for i := range p.bank.Scenes {
		sc := &p.bank.Scenes[i]
		kwHits := 0
		for _, kw := range sc.Keywords {
			if kNorm := normalizeForSearch(kw); kNorm != "" && strings.Contains(qNorm, kNorm) {
				kwHits++
			}
		}
		scScore := 0.0
		if len(sc.Keywords) > 0 && kwHits >= 2 {
			scScore = 0.74 + 0.26*(float64(kwHits)/float64(len(sc.Keywords)))
		}
		for _, sq := range sc.SampleQuestions {
			sim, _ := scoreTokenOverlap(qNorm, qTokens, sq)
			if sim > scScore {
				scScore = sim
			}
		}
		if scScore > bestScore {
			bestScore = scScore
			bestIdx = i
		}
	}
	if bestIdx >= 0 && bestScore >= 0.56 {
		return &p.bank.Scenes[bestIdx]
	}

	kws := extractSceneKeywords(customerQuery)
	if len(kws) == 0 {
		kws = extractSceneKeywords(intentTitle)
	}
	title := strings.TrimSpace(intentTitle)
	if title == "" {
		if len(kws) >= 2 {
			title = strings.Join(kws[:2], " / ")
		} else {
			title = truncateRunes(strings.TrimSpace(customerQuery), 22)
		}
	}
	if title == "" {
		title = "常见客户问答"
	}
	newScene := PlaybookScene{
		ID:              fmt.Sprintf("sc_%s", shortSHA256([]byte(strings.Join(kws, "|")+"|"+title))[:10]),
		Title:           truncateRunes(title, 36),
		Keywords:        kws,
		SampleQuestions: []string{},
		AutoEnabled:     true,
		Options:         []PlaybookOption{},
		UpdatedAt:       time.Now().Format("2006-01-02 15:04:05"),
	}
	// Avoid rare hash collision
	for _, ex := range p.bank.Scenes {
		if ex.ID == newScene.ID {
			newScene.ID = fmt.Sprintf("sc_%d_%s", time.Now().UnixMilli()%100000, newScene.ID[3:9])
			break
		}
	}
	p.bank.Scenes = append(p.bank.Scenes, newScene)
	return &p.bank.Scenes[len(p.bank.Scenes)-1]
}

func appendUniqueSampleQuestion(sc *PlaybookScene, q string) {
	q = strings.TrimSpace(truncateRunes(strings.ReplaceAll(q, "\n", " "), 100))
	if len([]rune(q)) < 3 {
		return
	}
	fp := normalizeReplyFingerprint(q)
	for _, ex := range sc.SampleQuestions {
		if normalizeReplyFingerprint(ex) == fp {
			return
		}
	}
	sc.SampleQuestions = append(sc.SampleQuestions, q)
	if len(sc.SampleQuestions) > maxSampleQuestions {
		sc.SampleQuestions = sc.SampleQuestions[len(sc.SampleQuestions)-maxSampleQuestions:]
	}
}

func recordOptionPickLocked(sc *PlaybookScene, optionID string, finalSegments []string, source string) PlaybookOption {
	nowStr := time.Now().Format("2006-01-02 15:04:05")
	cleanSegs := make([]string, 0, len(finalSegments))
	for _, s := range finalSegments {
		if t := strings.TrimSpace(s); t != "" {
			cleanSegs = append(cleanSegs, t)
		}
	}
	joined := strings.Join(cleanSegs, "\n")
	fp := normalizeReplyFingerprint(joined)

	// 1. Exact optionID hit (if text wasn't substantially altered)
	if strings.TrimSpace(optionID) != "" {
		for i := range sc.Options {
			if sc.Options[i].ID == optionID {
				existingJoined := strings.Join(sc.Options[i].Segments, "\n")
				if diceBigramSimilarity(existingJoined, joined) >= 0.85 {
					sc.Options[i].PickCount++
					if sc.Options[i].Source == "" || sc.Options[i].Source == "silent_human" || sc.Options[i].Source == "proposal_promoted" || sc.Options[i].Source == "ai_contextual" {
						sc.Options[i].Source = source
					}
					sc.Options[i].Disabled = false
					sc.Options[i].LastPickedAt = nowStr
					sc.UpdatedAt = nowStr
					recomputeSceneProbabilities(sc)
					return sc.Options[i]
				}
			}
		}
	}

	// 2. High-similarity merge with any existing option (prevents near-duplicate phrasing fragmentation)
	bestIdx := -1
	bestSim := 0.0
	for i := range sc.Options {
		existingJoined := strings.Join(sc.Options[i].Segments, "\n")
		if normalizeReplyFingerprint(existingJoined) == fp {
			bestIdx = i
			bestSim = 1.0
			break
		}
		if sim := diceBigramSimilarity(existingJoined, joined); sim >= 0.85 && sim > bestSim {
			bestSim = sim
			bestIdx = i
		}
	}
	if bestIdx >= 0 {
		sc.Options[bestIdx].PickCount++
		if sc.Options[bestIdx].Source == "" || sc.Options[bestIdx].Source == "silent_human" || sc.Options[bestIdx].Source == "proposal_promoted" || sc.Options[bestIdx].Source == "ai_contextual" {
			sc.Options[bestIdx].Source = source
		}
		sc.Options[bestIdx].Disabled = false
		sc.Options[bestIdx].LastPickedAt = nowStr
		sc.UpdatedAt = nowStr
		recomputeSceneProbabilities(sc)
		return sc.Options[bestIdx]
	}

	// 3. Register brand-new human-validated reply phrasing as a new option!
	newOpt := PlaybookOption{
		ID:           fmt.Sprintf("opt_%s", shortSHA256([]byte(sc.ID+"|"+fp))[:8]),
		Segments:     cleanSegs,
		Source:       source,
		PickCount:    1,
		CreatedAt:    nowStr,
		LastPickedAt: nowStr,
	}
	sc.Options = append(sc.Options, newOpt)
	if len(sc.Options) > maxOptionsPerScene {
		recomputeSceneProbabilities(sc)
		sc.Options = sc.Options[:maxOptionsPerScene]
	}
	sc.UpdatedAt = nowStr
	recomputeSceneProbabilities(sc)
	for _, o := range sc.Options {
		if o.ID == newOpt.ID {
			return o
		}
	}
	return newOpt
}

func recordObservedOptionLocked(sc *PlaybookScene, finalSegments []string, source string) PlaybookOption {
	nowStr := time.Now().Format("2006-01-02 15:04:05")
	cleanSegs := make([]string, 0, len(finalSegments))
	for _, s := range finalSegments {
		if t := strings.TrimSpace(s); t != "" {
			cleanSegs = append(cleanSegs, t)
		}
	}
	joined := strings.Join(cleanSegs, "\n")
	fp := normalizeReplyFingerprint(joined)

	bestIdx := -1
	bestSim := 0.0
	for i := range sc.Options {
		existingJoined := strings.Join(sc.Options[i].Segments, "\n")
		if normalizeReplyFingerprint(existingJoined) == fp {
			bestIdx = i
			bestSim = 1.0
			break
		}
		if sim := diceBigramSimilarity(existingJoined, joined); sim >= 0.85 && sim > bestSim {
			bestSim = sim
			bestIdx = i
		}
	}
	if bestIdx >= 0 {
		sc.Options[bestIdx].ObservedCount++
		sc.UpdatedAt = nowStr
		recomputeSceneProbabilities(sc)
		return sc.Options[bestIdx]
	}

	newOpt := PlaybookOption{
		ID:            fmt.Sprintf("opt_%s", shortSHA256([]byte(sc.ID+"|"+fp))[:8]),
		Segments:      cleanSegs,
		Source:        source,
		PickCount:     0, // NEVER counts toward graduation until explicit human click!
		ObservedCount: 1,
		CreatedAt:     nowStr,
		LastPickedAt:  nowStr,
	}
	sc.Options = append(sc.Options, newOpt)
	if len(sc.Options) > maxOptionsPerScene {
		recomputeSceneProbabilities(sc)
		sc.Options = sc.Options[:maxOptionsPerScene]
	}
	sc.UpdatedAt = nowStr
	recomputeSceneProbabilities(sc)
	for _, o := range sc.Options {
		if o.ID == newOpt.ID {
			return o
		}
	}
	return newOpt
}

// RecordObservedHumanTurn records a clean, reusable (Customer Question -> Human Reply) turn observed during
// zero-red-dot silent scanning. Applies the 5-layer purifier + semantic domain-anchor gate, increments ONLY
// ObservedCount (never auto-graduating without explicit human card clicks!), and queues private vault upload.
func (p *PlaybookBanditStore) RecordObservedHumanTurn(customerQuery string, humanSegments []string, turnKey string) (PlaybookScene, bool) {
	q := strings.TrimSpace(customerQuery)
	if !isCleanReusableQATurn(q, humanSegments) {
		return PlaybookScene{}, false
	}
	joined := strings.TrimSpace(strings.Join(humanSegments, "\n"))
	key := strings.TrimSpace(turnKey)
	if key == "" {
		key = "fp:" + shortSHA256([]byte(normalizeReplyFingerprint(q)+"|"+normalizeReplyFingerprint(joined)))[:16]
	}

	p.mu.Lock()
	if _, seen := p.bank.ObservedTurnKeys[key]; seen {
		p.mu.Unlock()
		return PlaybookScene{}, false
	}
	p.bank.ObservedTurnKeys[key] = time.Now().Unix()

	// Semantic anchor gate: only match an existing high-similarity scene (>=0.62) OR require >=1 domain anchor
	anchors := extractDomainAnchors(q)
	qNorm := normalizeForSearch(q)
	qTokens := extractSearchTokens(qNorm)
	existingIdx := -1
	bestSim := 0.0
	for i := range p.bank.Scenes {
		sc := &p.bank.Scenes[i]
		kwHits := 0
		for _, kw := range sc.Keywords {
			if kNorm := normalizeForSearch(kw); kNorm != "" && strings.Contains(qNorm, kNorm) {
				kwHits++
			}
		}
		scScore := 0.0
		if len(sc.Keywords) > 0 && kwHits >= 2 {
			scScore = 0.74 + 0.26*(float64(kwHits)/float64(len(sc.Keywords)))
		}
		for _, sq := range sc.SampleQuestions {
			sim, _ := scoreTokenOverlap(qNorm, qTokens, sq)
			if sim > scScore {
				scScore = sim
			}
		}
		if scScore > bestSim {
			bestSim = scScore
			existingIdx = i
		}
	}

	var sc *PlaybookScene
	if existingIdx >= 0 && bestSim >= 0.62 {
		sc = &p.bank.Scenes[existingIdx]
	} else if len(anchors) > 0 {
		sc = p.findOrCreateSceneLocked("", q, "")
	} else {
		// Reject creating meaningless 2-gram fragment scenes; full chat is still archived in raw_chats/ & hourly AI evolution!
		p.mu.Unlock()
		return PlaybookScene{}, false
	}

	appendUniqueSampleQuestion(sc, q)
	for _, k := range anchors {
		has := false
		for _, ex := range sc.Keywords {
			if ex == k {
				has = true
				break
			}
		}
		if !has && len(sc.Keywords) < 10 {
			sc.Keywords = append(sc.Keywords, k)
		}
	}
	recordObservedOptionLocked(sc, humanSegments, "silent_human")
	scCopy := clonePlaybookScene(*sc)
	p.persistLocked(true, fmt.Sprintf("playbook(silent): observed clean human reply in scene %s (obs=%d, picks=%d)", scCopy.ID, scCopy.ObservedTotal, scCopy.TotalSelections))
	p.mu.Unlock()
	return scCopy, true
}

// RecordCuratedObservedExample promotes a clean, AI-distilled & human-approved PlaybookExample into
// PlaybookBanditStore as a clickable observed candidate option (PickCount=0 until explicit human click!).
func (p *PlaybookBanditStore) RecordCuratedObservedExample(sceneTitle, sampleQuestion, humanReply string, extraKeywords []string) (PlaybookScene, bool) {
	title := strings.TrimSpace(sceneTitle)
	reply := strings.TrimSpace(humanReply)
	if title == "" || isNoisyOptionText(reply) {
		return PlaybookScene{}, false
	}
	segs := cleanReplySegments(strings.Split(strings.ReplaceAll(reply, "\r\n", "\n"), "\n"), true)
	if len(segs) == 0 {
		return PlaybookScene{}, false
	}
	q := strings.TrimSpace(sampleQuestion)
	if q == "" {
		q = title
	}
	p.mu.Lock()
	sc := p.findOrCreateSceneLocked("", q, title)
	appendUniqueSampleQuestion(sc, q)
	for _, k := range append(extractDomainAnchors(title+" "+q), extraKeywords...) {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		has := false
		for _, ex := range sc.Keywords {
			if ex == k {
				has = true
				break
			}
		}
		if !has && len(sc.Keywords) < 10 {
			sc.Keywords = append(sc.Keywords, k)
		}
	}
	recordObservedOptionLocked(sc, segs, "proposal_promoted")
	scCopy := clonePlaybookScene(*sc)
	p.persistLocked(true, fmt.Sprintf("playbook(proposal): promoted approved example into scene %s", scCopy.ID))
	p.mu.Unlock()
	return scCopy, true
}

// PurgeNoisyScenes cleans legacy noisy auto-collected scenes & options:
//   - Always preserves curated_* scenes and scenes with explicit human card selections;
//   - Migrates legacy silent_human PickCount into ObservedCount (eliminating fake graduations!);
//   - Removes options containing customer-specific named salutations, phones, dynamic codes, or empty media placeholders;
//   - Drops unpicked scenes lacking any semantic business domain anchor or consisting solely of chit-chat/system noise.
func (p *PlaybookBanditStore) PurgeNoisyScenes() PlaybookCleanupResult {
	p.mu.Lock()
	defer p.mu.Unlock()

	res := PlaybookCleanupResult{}
	kept := make([]PlaybookScene, 0, len(p.bank.Scenes))

	for _, sc := range p.bank.Scenes {
		if strings.HasPrefix(sc.ID, "curated_") {
			recomputeSceneProbabilities(&sc)
			kept = append(kept, sc)
			res.KeptScenes++
			continue
		}

		cleanOpts := make([]PlaybookOption, 0, len(sc.Options))
		hasExplicitHumanPick := false
		for _, o := range sc.Options {
			joined := strings.TrimSpace(strings.Join(o.Segments, "\n"))
			if isNoisyOptionText(joined) {
				res.RemovedOptions++
				continue
			}
			// Migrate legacy silent_human picks into ObservedCount so unverified silent scans never fake-graduate!
			if o.Source == "silent_human" && o.PickCount > 0 {
				o.ObservedCount += o.PickCount
				res.MigratedSilentPicks += o.PickCount
				o.PickCount = 0
			}
			if o.PickCount > 0 && o.Source != "silent_human" {
				hasExplicitHumanPick = true
			}
			cleanOpts = append(cleanOpts, o)
		}
		if len(cleanOpts) == 0 {
			res.RemovedScenes++
			continue
		}
		sc.Options = cleanOpts

		// Clean sample questions and check semantic domain anchors
		cleanSamples := make([]string, 0, len(sc.SampleQuestions))
		for _, sq := range sc.SampleQuestions {
			if !isNoisyQuestionText(sq) {
				cleanSamples = append(cleanSamples, sq)
			}
		}
		combinedMeta := sc.Title + " " + strings.Join(sc.Keywords, " ") + " " + strings.Join(cleanSamples, " ")
		anchors := extractDomainAnchors(combinedMeta)

		if !hasExplicitHumanPick {
			if len(anchors) == 0 {
				res.RemovedScenes++
				continue
			}
			if len(sc.SampleQuestions) > 0 && len(cleanSamples) == 0 {
				res.RemovedScenes++
				continue
			}
			if isNoisyQuestionText(sc.Title) && len(cleanSamples) == 0 {
				res.RemovedScenes++
				continue
			}
		}
		if len(cleanSamples) > 0 {
			sc.SampleQuestions = cleanSamples
		}
		// Refresh scene title/keywords when domain anchors are cleaner than old 2-gram fragments
		if !hasExplicitHumanPick && len(anchors) > 0 {
			if len(anchors) >= 2 && (strings.Contains(sc.Title, " / ") && len(extractDomainAnchors(sc.Title)) == 0) {
				sc.Title = strings.Join(anchors[:2], " / ")
			} else if len(extractDomainAnchors(sc.Title)) == 0 {
				sc.Title = anchors[0]
			}
			sc.Keywords = anchors
		}
		recomputeSceneProbabilities(&sc)
		kept = append(kept, sc)
		res.KeptScenes++
	}

	p.bank.Scenes = kept
	p.bank.PurgedAt = time.Now().Unix()
	res.RemainingScenes = len(kept)
	p.persistLocked(true, fmt.Sprintf("playbook(cleanup): removed %d noisy scenes, %d noisy options, migrated %d silent picks", res.RemovedScenes, res.RemovedOptions, res.MigratedSilentPicks))
	return res
}

// RecordCardSelection records an explicit human click/edit/manual-reply action on a Draft Review Card,
// updating frequencies, empirical probabilities, and syncing asynchronously to the private GitHub vault.
func (p *PlaybookBanditStore) RecordCardSelection(sceneID, optionID, customerQuery, intentTitle string, finalSegments []string, source string) (PlaybookScene, PlaybookOption, bool) {
	q := strings.TrimSpace(customerQuery)
	joined := strings.TrimSpace(strings.Join(finalSegments, "\n"))
	if isTrivialChatText(q) || isTrivialChatText(joined) {
		return PlaybookScene{}, PlaybookOption{}, false
	}
	if strings.TrimSpace(source) == "" {
		source = "card_picked"
	}

	p.mu.Lock()
	sc := p.findOrCreateSceneLocked(sceneID, q, intentTitle)
	appendUniqueSampleQuestion(sc, q)
	opt := recordOptionPickLocked(sc, optionID, finalSegments, source)
	scCopy := clonePlaybookScene(*sc)
	p.persistLocked(true, fmt.Sprintf("playbook(review): human picked %s in scene %s (%d picks)", opt.ID, scCopy.ID, scCopy.TotalSelections))
	p.mu.Unlock()
	return scCopy, opt, true
}

// GraduationSampleResult holds the outcome of strict graduation checking + weighted empirical probability sampling.
type GraduationSampleResult struct {
	Allowed         bool
	Scene           PlaybookScene
	SelectedOption  PlaybookOption
	MatchScore      float64
	AuditNote       string
	BlockReason     string
	ProbBreakdown   string
}

// EvaluateGraduationAndSample strictly enforces the graduation-only auto-reply iron law:
// ONLY when a scene has >= MinSamples (default 5) real human selections, matchScore >= MinScore (default 0.72),
// AutoEnabled == true, at least one human-validated sentence option (PickCount >= OptionMinPicks >= 1, !Disabled),
// AND the probabilistically drawn sentence passes live redline & outbound firewall checks, may it auto-send!
func (p *PlaybookBanditStore) EvaluateGraduationAndSample(
	cfg Config,
	scene *PlaybookScene,
	matchScore float64,
	redlineCheckFn func(segments []string) (violation string, blocked bool),
	rng *rand.Rand,
) GraduationSampleResult {
	res := GraduationSampleResult{MatchScore: matchScore}
	if scene == nil {
		res.BlockReason = "未命中仓库场景"
		return res
	}
	sc := clonePlaybookScene(*scene)
	recomputeSceneProbabilities(&sc)
	res.Scene = sc

	if !cfg.AIReplyProbAutoEnabled {
		res.BlockReason = "未开启成熟场景按概率自动发送"
		return res
	}
	if !sc.AutoEnabled {
		res.BlockReason = fmt.Sprintf("场景「%s」已手动锁定仅人工审核", sc.Title)
		return res
	}
	minSamples := effectiveSceneMinSamples(sc, cfg)
	if sc.TotalSelections < minSamples {
		res.BlockReason = fmt.Sprintf("场景「%s」尚未毕业（已累计人工选择 %d/%d 次，需满 %d 次才解锁概率自发）", sc.Title, sc.TotalSelections, minSamples, minSamples)
		return res
	}
	if matchScore < cfg.AIReplyProbAutoMinScore {
		res.BlockReason = fmt.Sprintf("场景「%s」匹配置信度 %.0f%% 低于毕业门禁 %.0f%%", sc.Title, matchScore*100, cfg.AIReplyProbAutoMinScore*100)
		return res
	}

	minOptPicks := cfg.AIReplyProbOptionMinPicks
	if minOptPicks < 1 {
		minOptPicks = 1
	}
	// Collect ONLY human-validated sentence options (PickCount >= minOptPicks >= 1, never 0-pick unverified AI sentences!)
	rawEligible := make([]PlaybookOption, 0, len(sc.Options))
	rawWeightSum := 0
	for _, opt := range sc.Options {
		if opt.Disabled || opt.PickCount < minOptPicks || len(opt.Segments) == 0 {
			continue
		}
		rawEligible = append(rawEligible, opt)
		rawWeightSum += opt.PickCount
	}
	if len(rawEligible) == 0 || rawWeightSum <= 0 {
		res.BlockReason = fmt.Sprintf("场景「%s」无满足最低选中次数（≥%d）的合格毕业句", sc.Title, minOptPicks)
		return res
	}

	// Noise floor filter: if at least one option >= 5%, exclude < 5% outlier noise
	hasMainstream := false
	for _, opt := range rawEligible {
		if float64(opt.PickCount)/float64(rawWeightSum) >= 0.05 {
			hasMainstream = true
			break
		}
	}
	eligible := make([]PlaybookOption, 0, len(rawEligible))
	weightSum := 0
	for _, opt := range rawEligible {
		if hasMainstream && float64(opt.PickCount)/float64(rawWeightSum) < 0.05 {
			continue
		}
		eligible = append(eligible, opt)
		weightSum += opt.PickCount
	}
	if len(eligible) == 0 || weightSum <= 0 {
		eligible = rawEligible
		weightSum = rawWeightSum
	}

	if rng == nil {
		rng = rand.New(rand.NewSource(time.Now().UnixNano()))
	}
	roll := rng.Intn(weightSum)
	acc := 0
	pickedIdx := 0
	for i, opt := range eligible {
		acc += opt.PickCount
		if roll < acc {
			pickedIdx = i
			break
		}
	}
	chosen := eligible[pickedIdx]

	// Live redline + outbound firewall check on the drawn sentence
	if err := validateOutboundChatSegments(chosen.Segments); err != nil {
		res.BlockReason = "抽中毕业句未通过物理出站防火墙: " + err.Error()
		return res
	}
	if redlineCheckFn != nil {
		if viol, blocked := redlineCheckFn(chosen.Segments); blocked {
			res.BlockReason = fmt.Sprintf("抽中毕业句与最新硬红线冲突（%s），已自动拦截降级人工审核", viol)
			return res
		}
	}

	parts := make([]string, 0, len(eligible))
	for i, opt := range eligible {
		pct := math.Round(float64(opt.PickCount) / float64(weightSum) * 100)
		parts = append(parts, fmt.Sprintf("选项#%d %.0f%%(%d次)", i+1, pct, opt.PickCount))
	}
	chosenPct := math.Round(float64(chosen.PickCount) / float64(weightSum) * 100)
	res.Allowed = true
	res.SelectedOption = chosen
	res.ProbBreakdown = strings.Join(parts, " / ")
	res.AuditNote = fmt.Sprintf("🎲 命中毕业场景「%s」（人工累计 %d 次 ≥ %d · 匹配 %.0f%%），按分布 [%s] 抽中选项#%d（%.0f%%）",
		sc.Title, sc.TotalSelections, minSamples, matchScore*100, res.ProbBreakdown, pickedIdx+1, chosenPct)
	return res
}

// ToggleSceneAuto toggles whether a scene is allowed to auto-send once graduated.
func (p *PlaybookBanditStore) ToggleSceneAuto(sceneID string, autoEnabled bool) (PlaybookScene, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.bank.Scenes {
		if p.bank.Scenes[i].ID == sceneID {
			p.bank.Scenes[i].AutoEnabled = autoEnabled
			p.bank.Scenes[i].UpdatedAt = time.Now().Format("2006-01-02 15:04:05")
			scCopy := clonePlaybookScene(p.bank.Scenes[i])
			p.persistLocked(true, fmt.Sprintf("playbook: toggle auto=%v on scene %s", autoEnabled, sceneID))
			return scCopy, nil
		}
	}
	return PlaybookScene{}, errors.New("未找到对应的话术场景")
}

// ToggleOptionDisabled enables or disables one reply option inside a scene.
func (p *PlaybookBanditStore) ToggleOptionDisabled(sceneID, optionID string, disabled bool) (PlaybookScene, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.bank.Scenes {
		if p.bank.Scenes[i].ID == sceneID {
			for j := range p.bank.Scenes[i].Options {
				if p.bank.Scenes[i].Options[j].ID == optionID {
					p.bank.Scenes[i].Options[j].Disabled = disabled
					recomputeSceneProbabilities(&p.bank.Scenes[i])
					p.bank.Scenes[i].UpdatedAt = time.Now().Format("2006-01-02 15:04:05")
					scCopy := clonePlaybookScene(p.bank.Scenes[i])
					p.persistLocked(true, fmt.Sprintf("playbook: toggle option %s disabled=%v", optionID, disabled))
					return scCopy, nil
				}
			}
			return PlaybookScene{}, errors.New("未找到对应的话术选项")
		}
	}
	return PlaybookScene{}, errors.New("未找到对应的话术场景")
}

// DeleteScene removes a scene cleanly from the local bank and syncs to the private vault.
func (p *PlaybookBanditStore) DeleteScene(sceneID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	kept := make([]PlaybookScene, 0, len(p.bank.Scenes))
	found := false
	for _, sc := range p.bank.Scenes {
		if sc.ID == sceneID {
			found = true
			continue
		}
		kept = append(kept, sc)
	}
	if !found {
		return errors.New("未找到对应的话术场景")
	}
	p.bank.Scenes = kept
	if p.bank.DeletedSceneIDs == nil {
		p.bank.DeletedSceneIDs = make(map[string]int64)
	}
	p.bank.DeletedSceneIDs[sceneID] = time.Now().Unix()
	p.persistLocked(true, "playbook: delete scene "+sceneID)
	return nil
}

// MergePlaybookBankJSON merges remote and local playbook_bank/scenes.json conflict-free by taking max pick counts
// per option and unioning scenes & observed turn keys, while strictly respecting PurgedAt cleanup epochs,
// DeletedSceneIDs tombstones, and silent_human PickCount->ObservedCount sanitization so stale clients never resurrect noise.
func MergePlaybookBankJSON(remoteRaw, localRaw []byte) []byte {
	var rem, loc PlaybookBank
	_ = json.Unmarshal(remoteRaw, &rem)
	_ = json.Unmarshal(localRaw, &loc)
	merged := mergePlaybookBanks(rem, loc)
	out, err := json.MarshalIndent(merged, "", "  ")
	if err != nil {
		return localRaw
	}
	return out
}

func sanitizeMergedOption(o PlaybookOption, isCurated bool) (PlaybookOption, bool) {
	if !isCurated && o.Source == "silent_human" {
		if o.PickCount > 0 {
			o.ObservedCount += o.PickCount
			o.PickCount = 0
		}
		if isNoisyOptionText(strings.Join(o.Segments, "\n")) {
			return o, false
		}
	}
	return o, true
}

func sceneHasExplicitHumanPick(sc PlaybookScene) bool {
	for _, o := range sc.Options {
		if o.PickCount > 0 && o.Source != "silent_human" {
			return true
		}
	}
	return false
}

func mergePlaybookBanks(rem, loc PlaybookBank) PlaybookBank {
	purgedAt := rem.PurgedAt
	if loc.PurgedAt > purgedAt {
		purgedAt = loc.PurgedAt
	}
	out := PlaybookBank{
		Version:          1,
		UpdatedAt:        time.Now().Format("2006-01-02 15:04:05"),
		PurgedAt:         purgedAt,
		DeletedSceneIDs:  make(map[string]int64),
		ObservedTurnKeys: make(map[string]int64),
		Scenes:           []PlaybookScene{},
	}
	for k, v := range rem.DeletedSceneIDs {
		out.DeletedSceneIDs[k] = v
	}
	for k, v := range loc.DeletedSceneIDs {
		if cur, ok := out.DeletedSceneIDs[k]; !ok || v > cur {
			out.DeletedSceneIDs[k] = v
		}
	}
	for k, v := range rem.ObservedTurnKeys {
		out.ObservedTurnKeys[k] = v
	}
	for k, v := range loc.ObservedTurnKeys {
		if cur, ok := out.ObservedTurnKeys[k]; !ok || v > cur {
			out.ObservedTurnKeys[k] = v
		}
	}
	byID := make(map[string]*PlaybookScene)
	order := make([]string, 0)
	addScene := func(sc PlaybookScene, sidePurgedAt int64, preferLocalMeta bool) {
		if _, deleted := out.DeletedSceneIDs[sc.ID]; deleted {
			return
		}
		isCurated := strings.HasPrefix(sc.ID, "curated_")
		// Sanitize legacy silent_human fake graduations & noisy options on every incoming scene!
		cleanOpts := make([]PlaybookOption, 0, len(sc.Options))
		for _, o := range sc.Options {
			if so, keep := sanitizeMergedOption(o, isCurated); keep {
				cleanOpts = append(cleanOpts, so)
			}
		}
		sc.Options = cleanOpts
		if len(sc.Options) == 0 {
			return
		}
		// If this side is older than the latest cleanup epoch (e.g. an un-purged GitHub copy or v2.0.x desktop),
		// NEVER resurrect unpicked/stale scenes from it — only keep curated_* or explicit human-picked scenes!
		if sidePurgedAt < out.PurgedAt && !isCurated && !sceneHasExplicitHumanPick(sc) {
			return
		}
		ex, ok := byID[sc.ID]
		if !ok {
			cp := clonePlaybookScene(sc)
			byID[sc.ID] = &cp
			order = append(order, sc.ID)
			return
		}
		if preferLocalMeta && sc.UpdatedAt >= ex.UpdatedAt {
			ex.AutoEnabled = sc.AutoEnabled
			if sc.Title != "" {
				ex.Title = sc.Title
			}
			if sc.MinSamplesOverride > 0 {
				ex.MinSamplesOverride = sc.MinSamplesOverride
			}
		}
		kwSet := make(map[string]struct{}, len(ex.Keywords))
		for _, k := range ex.Keywords {
			kwSet[k] = struct{}{}
		}
		for _, k := range sc.Keywords {
			if _, ok := kwSet[k]; !ok {
				kwSet[k] = struct{}{}
				ex.Keywords = append(ex.Keywords, k)
			}
		}
		for _, sq := range sc.SampleQuestions {
			appendUniqueSampleQuestion(ex, sq)
		}
		optByID := make(map[string]int, len(ex.Options))
		for i, o := range ex.Options {
			optByID[o.ID] = i
		}
		for _, o := range sc.Options {
			if idx, ok := optByID[o.ID]; ok {
				if o.PickCount > ex.Options[idx].PickCount {
					ex.Options[idx].PickCount = o.PickCount
				}
				if o.ObservedCount > ex.Options[idx].ObservedCount {
					ex.Options[idx].ObservedCount = o.ObservedCount
				}
				if o.Source != "" && o.Source != "silent_human" && (ex.Options[idx].Source == "" || ex.Options[idx].Source == "silent_human") {
					ex.Options[idx].Source = o.Source
				}
				if o.LastPickedAt > ex.Options[idx].LastPickedAt {
					ex.Options[idx].LastPickedAt = o.LastPickedAt
				}
				if preferLocalMeta && sc.UpdatedAt >= ex.UpdatedAt {
					ex.Options[idx].Disabled = o.Disabled
				}
			} else {
				oCopy := o
				oCopy.Segments = append([]string(nil), o.Segments...)
				ex.Options = append(ex.Options, oCopy)
			}
		}
		if sc.UpdatedAt > ex.UpdatedAt {
			ex.UpdatedAt = sc.UpdatedAt
		}
	}
	for _, sc := range rem.Scenes {
		addScene(sc, rem.PurgedAt, false)
	}
	for _, sc := range loc.Scenes {
		addScene(sc, loc.PurgedAt, true)
	}
	for _, id := range order {
		sc := byID[id]
		recomputeSceneProbabilities(sc)
		out.Scenes = append(out.Scenes, *sc)
	}
	return out
}

// MergeFromRemoteJSON merges a remote playbook bank JSON into memory and persists locally without re-queuing upload.
func (p *PlaybookBanditStore) MergeFromRemoteJSON(remoteRaw []byte) bool {
	var rem PlaybookBank
	if json.Unmarshal(remoteRaw, &rem) != nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	prevJSON, _ := json.Marshal(p.bank)
	p.bank = mergePlaybookBanks(rem, p.bank)
	nextJSON, _ := json.Marshal(p.bank)
	if string(prevJSON) == string(nextJSON) {
		return false
	}
	p.persistLocked(false, "")
	return true
}

func parseChatTimestampLoose(raw string) (time.Time, bool, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false, false
	}
	s = strings.ReplaceAll(s, "/", "-")
	dateLayouts := []string{
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-1-2 15:04:05",
		"2006-1-2 15:04",
	}
	for _, layout := range dateLayouts {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, true, true
		}
	}
	now := time.Now()
	if strings.HasPrefix(s, "昨天 ") || strings.HasPrefix(s, "前天 ") {
		daysAgo := 1
		rest := strings.TrimSpace(strings.TrimPrefix(s, "昨天 "))
		if strings.HasPrefix(s, "前天 ") {
			daysAgo = 2
			rest = strings.TrimSpace(strings.TrimPrefix(s, "前天 "))
		}
		for _, tl := range []string{"15:04:05", "15:04"} {
			if tm, err := time.ParseInLocation(tl, rest, time.Local); err == nil {
				d := now.AddDate(0, 0, -daysAgo)
				return time.Date(d.Year(), d.Month(), d.Day(), tm.Hour(), tm.Minute(), tm.Second(), 0, time.Local), true, true
			}
		}
	}
	// Month-day with time e.g. "12-04 15:02"
	for _, ml := range []string{"01-02 15:04:05", "01-02 15:04"} {
		if tm, err := time.ParseInLocation(ml, s, time.Local); err == nil {
			return time.Date(now.Year(), tm.Month(), tm.Day(), tm.Hour(), tm.Minute(), tm.Second(), 0, time.Local), true, true
		}
	}
	for _, tl := range []string{"15:04:05", "15:04"} {
		if tm, err := time.ParseInLocation(tl, s, time.Local); err == nil {
			return time.Date(2000, 1, 1, tm.Hour(), tm.Minute(), tm.Second(), 0, time.Local), false, true
		}
	}
	return time.Time{}, false, false
}

func chatTimestampsTooFarApart(t1Raw, t2Raw string, maxGap time.Duration) bool {
	t1, hasDate1, ok1 := parseChatTimestampLoose(t1Raw)
	t2, hasDate2, ok2 := parseChatTimestampLoose(t2Raw)
	if !ok1 || !ok2 {
		return false
	}
	if hasDate1 != hasDate2 {
		// Different date granularity (e.g. "昨天 15:02" vs "11:12" today) -> definitely cross-day!
		return true
	}
	if hasDate1 && hasDate2 {
		if t1.Year() != t2.Year() || t1.Month() != t2.Month() || t1.Day() != t2.Day() {
			return true
		}
		diff := t2.Sub(t1)
		if diff < 0 {
			diff = -diff
		}
		return diff > maxGap
	}
	// Time-of-day only: wrap-around past midnight (t2 < t1) or gap > maxGap -> reject!
	diff := t2.Sub(t1)
	return diff < 0 || diff > maxGap
}

// ExtractHumanQATurns extracts chronological, temporally-aligned (Customer Question Burst -> Human Reply Burst)
// pairs from scraped private chat messages. Enforces a 15-minute same-sender burst split and a 30-minute
// max question->reply gap so cross-day / unrelated topic greetings are NEVER mispaired!
type ObservedQATurn struct {
	CustomerText   string
	HumanSegments  []string
	LastSelfMid    string
	ContextSnippet string
}

func ExtractHumanQATurns(messages []ChatMessageContext) []ObservedQATurn {
	var turns []ObservedQATurn
	type burst struct {
		role      string
		texts     []string
		lastMid   string
		firstTime string
		lastTime  string
	}
	var bursts []burst
	for _, m := range messages {
		if m.Role == "system" {
			continue
		}
		t := strings.TrimSpace(m.Text)
		if t == "" {
			continue
		}
		mt := strings.TrimSpace(m.Time)
		if len(bursts) > 0 && bursts[len(bursts)-1].role == m.Role && !chatTimestampsTooFarApart(bursts[len(bursts)-1].lastTime, mt, 15*time.Minute) {
			bursts[len(bursts)-1].texts = append(bursts[len(bursts)-1].texts, t)
			if strings.TrimSpace(m.Mid) != "" {
				bursts[len(bursts)-1].lastMid = strings.TrimSpace(m.Mid)
			}
			if mt != "" {
				bursts[len(bursts)-1].lastTime = mt
			}
		} else {
			bursts = append(bursts, burst{
				role:      m.Role,
				texts:     []string{t},
				lastMid:   strings.TrimSpace(m.Mid),
				firstTime: mt,
				lastTime:  mt,
			})
		}
	}
	for i := 0; i+1 < len(bursts); i++ {
		if bursts[i].role != "customer" || bursts[i+1].role != "self" {
			continue
		}
		// Hard 30-minute temporal adjacency guard: NEVER pair overnight / stale messages into a Q&A!
		if chatTimestampsTooFarApart(bursts[i].lastTime, bursts[i+1].firstTime, 30*time.Minute) {
			continue
		}
		custText := strings.TrimSpace(strings.Join(bursts[i].texts, "\n"))
		humanSegs := bursts[i+1].texts
		if isTrivialChatText(custText) || isTrivialChatText(strings.Join(humanSegs, "\n")) {
			continue
		}
		var ctxLines []string
		start := i - 1
		if start < 0 {
			start = 0
		}
		for j := start; j <= i+1 && j < len(bursts); j++ {
			who := "客户"
			if bursts[j].role == "self" {
				who = "人工(我方)"
			}
			ctxLines = append(ctxLines, who+": "+strings.Join(bursts[j].texts, " / "))
		}
		turns = append(turns, ObservedQATurn{
			CustomerText:   custText,
			HumanSegments:  append([]string(nil), humanSegs...),
			LastSelfMid:    bursts[i+1].lastMid,
			ContextSnippet: strings.Join(ctxLines, "\n"),
		})
	}
	return turns
}
