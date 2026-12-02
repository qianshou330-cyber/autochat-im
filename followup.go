package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	followUpStateFileName  = "autoreply_followup_state.json"
	defaultFollowUpWindow  = "09:30-21:30"
	maxFollowUpBatchDrafts = 15
)

// FollowUpContactState tracks per-contact proactive follow-up anti-harassment state.
type FollowUpContactState struct {
	ChatID                string `json:"chat_id"`
	ContactName           string `json:"contact_name"`
	LastFollowUpAt        int64  `json:"last_followup_at"`
	LastFollowUpDate      string `json:"last_followup_date,omitempty"`
	ConsecutiveUnanswered int    `json:"consecutive_unanswered"`
	DoNotDisturb          bool   `json:"do_not_disturb"`
	LastCustomerMsgID     string `json:"last_customer_msg_id,omitempty"`
	UpdatedAt             string `json:"updated_at,omitempty"`
}

// FollowUpCandidate represents one silent customer recommended for proactive follow-up.
type FollowUpCandidate struct {
	ChatID                string  `json:"chat_id"`
	ContactName           string  `json:"contact_name"`
	MatchedKeyword        string  `json:"matched_keyword"`
	LastMsgTime           string  `json:"last_msg_time"`
	SilentDays            float64 `json:"silent_days"`
	LastSpeaker           string  `json:"last_speaker"`   // "customer" | "self" | "unknown"
	PeerReadFlag          int     `json:"peer_read_flag"` // 1=对方已读, 2=对方未读, 0=未知
	LastMsgSnippet        string  `json:"last_msg_snippet"`
	ConsecutiveUnanswered int     `json:"consecutive_unanswered"`
	RecommendedReason     string  `json:"recommended_reason"`
	PriorityScore         int     `json:"priority_score"`
	ArchiveMatched        bool    `json:"archive_matched,omitempty"`
}

// FollowUpSnapshot summarizes the proactive follow-up radar & ledger state for the UI.
type FollowUpSnapshot struct {
	AutoEnabled       bool                   `json:"auto_enabled"`
	ActiveWindow      string                 `json:"active_window"`
	WithinWindow      bool                   `json:"within_window"`
	DailySentCount    int                    `json:"daily_sent_count"`
	DailyCap          int                    `json:"daily_cap"`
	TodayDate         string                 `json:"today_date"`
	NextAutoAllowedAt string                 `json:"next_auto_allowed_at,omitempty"`
	LastScanAt        string                 `json:"last_scan_at,omitempty"`
	Candidates        []FollowUpCandidate    `json:"candidates"`
	DNDContacts       []FollowUpContactState `json:"dnd_contacts"`
	StoppedContacts   []FollowUpContactState `json:"stopped_contacts"`
	TotalTrackedCount int                    `json:"total_tracked_count"`
}

type followUpPersistedState struct {
	TodayDate      string                          `json:"today_date"`
	DailySentCount int                             `json:"daily_sent_count"`
	Contacts       map[string]FollowUpContactState `json:"contacts"`
}

// FollowUpStore persists private per-contact follow-up counters, cooldowns, and DND flags (0600).
type FollowUpStore struct {
	appDir string
	mu     sync.Mutex
	state  followUpPersistedState
}

var chinaFixedLoc = time.FixedZone("CST", 8*3600)

func chinaLocation() *time.Location {
	return chinaFixedLoc
}

func followUpNow() time.Time {
	return time.Now().In(chinaLocation())
}

func FollowUpStatePath(appDir string) string {
	return filepath.Join(appDir, followUpStateFileName)
}

func NewFollowUpStore(appDir string) *FollowUpStore {
	st := &FollowUpStore{
		appDir: appDir,
		state: followUpPersistedState{
			TodayDate: followUpNow().Format("2006-01-02"),
			Contacts:  make(map[string]FollowUpContactState),
		},
	}
	st.load()
	return st
}

func (s *FollowUpStore) load() {
	if s.appDir == "" {
		return
	}
	raw, err := os.ReadFile(FollowUpStatePath(s.appDir))
	if err != nil || len(raw) == 0 {
		return
	}
	var p followUpPersistedState
	if json.Unmarshal(raw, &p) != nil {
		return
	}
	if p.Contacts == nil {
		p.Contacts = make(map[string]FollowUpContactState)
	}
	s.mu.Lock()
	s.state = p
	s.mu.Unlock()
}

func (s *FollowUpStore) persistLocked() {
	if s.appDir == "" {
		return
	}
	b, err := json.MarshalIndent(s.state, "", "  ")
	if err == nil {
		_ = atomicWritePrivateFile(FollowUpStatePath(s.appDir), b)
	}
}

func (s *FollowUpStore) ensureTodayLocked(now time.Time) {
	today := now.In(chinaLocation()).Format("2006-01-02")
	if s.state.TodayDate != today {
		s.state.TodayDate = today
		s.state.DailySentCount = 0
	}
}

func (s *FollowUpStore) GetContact(chatID string) (FollowUpContactState, bool) {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return FollowUpContactState{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.state.Contacts[chatID]
	return st, ok
}

func (s *FollowUpStore) DailySentCount(now time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureTodayLocked(now)
	return s.state.DailySentCount
}

// RecordCustomerActivity resets ConsecutiveUnanswered back to 0 when the customer sends a new message.
func (s *FollowUpStore) RecordCustomerActivity(chatID, contactName, lastMsgID string) bool {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, exists := s.state.Contacts[chatID]
	if !exists && cur.ConsecutiveUnanswered == 0 {
		// Only create/mutate entries for tracked contacts or when we have a concrete message ID to remember
		return false
	}
	if lastMsgID != "" && cur.LastCustomerMsgID == lastMsgID && cur.ConsecutiveUnanswered == 0 {
		return false
	}
	changed := false
	if cur.ConsecutiveUnanswered > 0 {
		cur.ConsecutiveUnanswered = 0
		changed = true
	}
	if lastMsgID != "" && cur.LastCustomerMsgID != lastMsgID {
		cur.LastCustomerMsgID = lastMsgID
		changed = true
	}
	if strings.TrimSpace(contactName) != "" && cur.ContactName != contactName {
		cur.ContactName = strings.TrimSpace(contactName)
		changed = true
	}
	if changed {
		cur.UpdatedAt = followUpNow().Format("2006-01-02 15:04:05")
		s.state.Contacts[chatID] = cur
		s.persistLocked()
	}
	return changed
}

// RecordFollowUpSent atomically updates per-contact cooldown, unanswered counter, and daily quota.
func (s *FollowUpStore) RecordFollowUpSent(chatID, contactName string, now time.Time) FollowUpContactState {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return FollowUpContactState{}
	}
	if now.IsZero() {
		now = followUpNow()
	}
	nowCN := now.In(chinaLocation())
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureTodayLocked(nowCN)
	cur := s.state.Contacts[chatID]
	cur.ChatID = chatID
	if strings.TrimSpace(contactName) != "" {
		cur.ContactName = strings.TrimSpace(contactName)
	}
	cur.LastFollowUpAt = nowCN.Unix()
	cur.LastFollowUpDate = nowCN.Format("2006-01-02 15:04:05")
	cur.ConsecutiveUnanswered++
	cur.UpdatedAt = nowCN.Format("2006-01-02 15:04:05")
	s.state.Contacts[chatID] = cur
	s.state.DailySentCount++
	s.persistLocked()
	return cur
}

// SetDoNotDisturb toggles permanent follow-up exclusion for a contact.
func (s *FollowUpStore) SetDoNotDisturb(chatID, contactName string, dnd bool) FollowUpContactState {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return FollowUpContactState{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.state.Contacts[chatID]
	cur.ChatID = chatID
	if strings.TrimSpace(contactName) != "" {
		cur.ContactName = strings.TrimSpace(contactName)
	}
	cur.DoNotDisturb = dnd
	cur.UpdatedAt = followUpNow().Format("2006-01-02 15:04:05")
	s.state.Contacts[chatID] = cur
	s.persistLocked()
	return cur
}

// ResetContact clears unanswered count, cooldown, and DND for one contact (or all if chatID == "*").
func (s *FollowUpStore) ResetContact(chatID string) int {
	chatID = strings.TrimSpace(chatID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if chatID == "*" {
		n := len(s.state.Contacts)
		s.state.Contacts = make(map[string]FollowUpContactState)
		s.persistLocked()
		return n
	}
	if _, ok := s.state.Contacts[chatID]; !ok {
		return 0
	}
	delete(s.state.Contacts, chatID)
	s.persistLocked()
	return 1
}

// Snapshot builds a UI-ready FollowUpSnapshot combining config, daily stats, candidates, and DND/stopped lists.
func (s *FollowUpStore) Snapshot(cfg Config, now time.Time, lastScanAt string, candidates []FollowUpCandidate, nextAutoAt time.Time) FollowUpSnapshot {
	cfg.Normalize()
	if now.IsZero() {
		now = followUpNow()
	}
	nowCN := now.In(chinaLocation())
	s.mu.Lock()
	s.ensureTodayLocked(nowCN)
	dailySent := s.state.DailySentCount
	todayDate := s.state.TodayDate
	totalTracked := len(s.state.Contacts)
	dndList := make([]FollowUpContactState, 0)
	stoppedList := make([]FollowUpContactState, 0)
	for _, st := range s.state.Contacts {
		if st.DoNotDisturb {
			dndList = append(dndList, st)
		} else if st.ConsecutiveUnanswered >= cfg.AIReplyFollowUpMaxConsecutive {
			stoppedList = append(stoppedList, st)
		}
	}
	s.mu.Unlock()

	sort.Slice(dndList, func(i, j int) bool { return dndList[i].UpdatedAt > dndList[j].UpdatedAt })
	sort.Slice(stoppedList, func(i, j int) bool { return stoppedList[i].LastFollowUpAt > stoppedList[j].LastFollowUpAt })

	candsCopy := make([]FollowUpCandidate, len(candidates))
	copy(candsCopy, candidates)

	nextStr := ""
	if !nextAutoAt.IsZero() && nextAutoAt.After(nowCN) {
		nextStr = nextAutoAt.In(chinaLocation()).Format("15:04:05")
	}

	return FollowUpSnapshot{
		AutoEnabled:       cfg.AIReplyFollowUpAutoEnabled,
		ActiveWindow:      cfg.AIReplyFollowUpWindow,
		WithinWindow:      isWithinActiveWindow(cfg.AIReplyFollowUpWindow, nowCN),
		DailySentCount:    dailySent,
		DailyCap:          cfg.AIReplyFollowUpDailyCap,
		TodayDate:         todayDate,
		NextAutoAllowedAt: nextStr,
		LastScanAt:        lastScanAt,
		Candidates:        candsCopy,
		DNDContacts:       dndList,
		StoppedContacts:   stoppedList,
		TotalTrackedCount: totalTracked,
	}
}

// normalizeFollowUpWindow validates and normalizes an "HH:MM-HH:MM" active window string.
func normalizeFollowUpWindow(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(raw, "～", "-"), "~", "-"))
	s = strings.ReplaceAll(s, "：", ":")
	s = strings.ReplaceAll(s, " ", "")
	startMin, endMin, ok := parseWindowMinutes(s)
	if !ok {
		return defaultFollowUpWindow
	}
	return fmt.Sprintf("%02d:%02d-%02d:%02d", startMin/60, startMin%60, endMin/60, endMin%60)
}

func parseWindowMinutes(s string) (int, int, bool) {
	parts := strings.Split(s, "-")
	if len(parts) != 2 {
		return 0, 0, false
	}
	parseHHMM := func(p string) (int, bool) {
		p = strings.TrimSpace(p)
		hm := strings.Split(p, ":")
		if len(hm) != 2 {
			return 0, false
		}
		h, err1 := strconv.Atoi(hm[0])
		m, err2 := strconv.Atoi(hm[1])
		if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
			return 0, false
		}
		return h*60 + m, true
	}
	sm, ok1 := parseHHMM(parts[0])
	em, ok2 := parseHHMM(parts[1])
	if !ok1 || !ok2 || em <= sm {
		return 0, 0, false
	}
	return sm, em, true
}

// isWithinActiveWindow checks if now falls within the configured daytime window (default 09:30-21:30).
// Never permits overnight sending so customers are never disturbed late at night.
func isWithinActiveWindow(windowStr string, now time.Time) bool {
	norm := normalizeFollowUpWindow(windowStr)
	startMin, endMin, ok := parseWindowMinutes(norm)
	if !ok {
		startMin, endMin = 9*60+30, 21*60+30
	}
	cur := now.Hour()*60 + now.Minute()
	return cur >= startMin && cur <= endMin
}

// parseTioSendTime parses Tio-IM's chatList sendtime / timestamp fields into a time.Time.
func parseTioSendTime(raw string, loc *time.Location) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	if loc == nil {
		loc = chinaLocation()
	}
	// Pure numeric Unix timestamp (seconds or milliseconds)
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n > 1e12 {
			return time.UnixMilli(n).In(loc), true
		}
		if n > 1e9 {
			return time.Unix(n, 0).In(loc), true
		}
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006/01/02 15:04:05",
		"2006/01/02 15:04",
		time.RFC3339,
	} {
		if layout == time.RFC3339 {
			if t, err := time.Parse(layout, s); err == nil {
				return t.In(loc), true
			}
		} else {
			if t, err := time.ParseInLocation(layout, s, loc); err == nil {
				return t, true
			}
		}
	}
	return time.Time{}, false
}

// effectiveFollowUpKeywords returns dedicated follow-up keywords if configured, or reuses AIReplyKeywords.
func effectiveFollowUpKeywords(cfg Config) []string {
	if kws := ParseKeywordList(cfg.AIReplyFollowUpKeywords); len(kws) > 0 {
		return kws
	}
	return ParseKeywordList(cfg.AIReplyKeywords)
}

func buildArchiveProfileNames(memArchive string) []string {
	if strings.TrimSpace(memArchive) == "" {
		return nil
	}
	chunks := SplitMemoryArchiveChunks(memArchive)
	names := make([]string, 0, 16)
	seen := make(map[string]struct{})
	for _, ch := range chunks {
		if ch.Kind != "profile" {
			continue
		}
		t := strings.TrimSpace(ch.Title)
		if t == "" {
			continue
		}
		if _, ok := seen[t]; !ok {
			seen[t] = struct{}{}
			names = append(names, t)
		}
	}
	return names
}

func trimNameHonorific(s string) string {
	for _, suf := range []string{"先生", "女士", "老师", "阿姨", "老板", "哥哥", "姐姐", "叔叔", "哥", "姐", "叔", "姨", "总"} {
		if strings.HasSuffix(s, suf) {
			trimmed := strings.TrimSuffix(s, suf)
			if len([]rune(trimmed)) >= 2 {
				return trimmed
			}
		}
	}
	return s
}

func contactMatchesArchiveProfile(contactName string, profileTitles []string) bool {
	if len(profileTitles) == 0 {
		return false
	}
	lc := strings.ToLower(strings.TrimSpace(contactName))
	tokens := extractContactNameKeys(contactName)
	for _, tok := range append([]string(nil), tokens...) {
		if stem := trimNameHonorific(tok); stem != tok {
			tokens = append(tokens, stem)
		}
	}
	for _, title := range profileTitles {
		lt := strings.ToLower(title)
		for _, tok := range tokens {
			if len([]rune(tok)) >= 2 && strings.Contains(lt, strings.ToLower(tok)) {
				return true
			}
		}
		for _, pKey := range extractContactNameKeys(title) {
			stem := trimNameHonorific(pKey)
			if len([]rune(stem)) >= 2 && strings.Contains(lc, strings.ToLower(stem)) {
				return true
			}
		}
	}
	return false
}

// BuildFollowUpCandidates scans Tio-IM's chatList and returns prioritized silent contacts eligible for proactive follow-up.
func BuildFollowUpCandidates(
	scanRes chatListScanResult,
	cfg Config,
	store *FollowUpStore,
	memArchive string,
	activeDraftChatIDs map[string]bool,
	now time.Time,
) []FollowUpCandidate {
	cfg.Normalize()
	if now.IsZero() {
		now = followUpNow()
	}
	nowLoc := now.Location()
	keywords := effectiveFollowUpKeywords(cfg)
	if len(keywords) == 0 {
		return []FollowUpCandidate{}
	}
	ignores := ParseKeywordList(cfg.AIReplyIgnoreKeywords)
	profileTitles := buildArchiveProfileNames(memArchive)

	minSilenceDays := float64(cfg.AIReplyFollowUpSilenceDays)
	cooldownDur := time.Duration(cfg.AIReplyFollowUpCooldownDays) * 24 * time.Hour
	maxConsec := cfg.AIReplyFollowUpMaxConsecutive

	candidates := make([]FollowUpCandidate, 0)
	for _, c := range scanRes.Items {
		if strings.TrimSpace(c.ID) == "" || strings.TrimSpace(c.Name) == "" {
			continue
		}
		if cfg.AIReplyPrivateOnly && c.ChatMode != 1 {
			continue
		}
		// Never touch chats with active unread red dots — Red-Dot responder has absolute priority.
		if c.NotReadCount > 0 {
			continue
		}
		if activeDraftChatIDs != nil && activeDraftChatIDs[c.ID] {
			continue
		}
		if _, ignored := MatchAnyKeyword(c.Name, ignores); ignored {
			continue
		}
		hitKw, matched := MatchAnyKeyword(c.Name, keywords)
		if !matched {
			continue
		}

		// Anti-harassment ledger checks
		var st FollowUpContactState
		if store != nil {
			st, _ = store.GetContact(c.ID)
			if st.DoNotDisturb {
				continue
			}
			if st.ConsecutiveUnanswered >= maxConsec {
				continue
			}
			if st.LastFollowUpAt > 0 {
				lastFU := time.Unix(st.LastFollowUpAt, 0).In(nowLoc)
				if now.Sub(lastFU) < cooldownDur {
					continue
				}
			}
		}

		lastTime, okTime := parseTioSendTime(c.SendTime, nowLoc)
		if !okTime {
			continue
		}
		silentDays := now.Sub(lastTime).Hours() / 24.0
		if silentDays < minSilenceDays {
			continue
		}
		silentRounded := math.Round(silentDays*10) / 10

		lastSpeaker := "unknown"
		if scanRes.CurrUID != "" && c.LastMsgUID != "" {
			if c.LastMsgUID == scanRes.CurrUID {
				lastSpeaker = "self"
			} else {
				lastSpeaker = "customer"
			}
		}

		archiveMatched := contactMatchesArchiveProfile(c.Name, profileTitles)

		// Priority ranking: customer-last-spoke > VIP archive > 3~14d golden window > self-read-no-reply > stale
		score := 50
		if lastSpeaker == "customer" {
			score += 40
		} else if lastSpeaker == "self" {
			if c.ToReadFlag == 1 {
				score += 15
			} else if c.ToReadFlag == 2 {
				score += 5
			}
		}
		if archiveMatched {
			score += 30
		}
		if silentDays >= minSilenceDays && silentDays <= 14 {
			score += 25
		} else if silentDays > 14 && silentDays <= 30 {
			score += 12
		} else if silentDays > 30 {
			score -= 15
		}
		if st.ConsecutiveUnanswered == 0 {
			score += 10
		} else {
			score -= 10 * st.ConsecutiveUnanswered
		}

		var reason string
		switch lastSpeaker {
		case "customer":
			reason = fmt.Sprintf("对方最后发言已静默 %.1f 天", silentRounded)
		case "self":
			if c.ToReadFlag == 1 {
				reason = fmt.Sprintf("我方发言对方已读未回 %.1f 天", silentRounded)
			} else if c.ToReadFlag == 2 {
				reason = fmt.Sprintf("我方发言对方未读已静默 %.1f 天", silentRounded)
			} else {
				reason = fmt.Sprintf("我方发言后静默 %.1f 天", silentRounded)
			}
		default:
			reason = fmt.Sprintf("已静默 %.1f 天", silentRounded)
		}
		if archiveMatched {
			reason += " · 档案重点对象"
		}
		if st.ConsecutiveUnanswered > 0 {
			reason += fmt.Sprintf("（此前已回访 %d 次未回）", st.ConsecutiveUnanswered)
		}

		candidates = append(candidates, FollowUpCandidate{
			ChatID:                c.ID,
			ContactName:           c.Name,
			MatchedKeyword:        hitKw,
			LastMsgTime:           lastTime.Format("2006-01-02 15:04"),
			SilentDays:            silentRounded,
			LastSpeaker:           lastSpeaker,
			PeerReadFlag:          c.ToReadFlag,
			LastMsgSnippet:        truncateRunes(strings.TrimSpace(c.MsgResume), 48),
			ConsecutiveUnanswered: st.ConsecutiveUnanswered,
			RecommendedReason:     reason,
			PriorityScore:         score,
			ArchiveMatched:        archiveMatched,
		})
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].PriorityScore != candidates[j].PriorityScore {
			return candidates[i].PriorityScore > candidates[j].PriorityScore
		}
		return candidates[i].SilentDays < candidates[j].SilentDays
	})
	return candidates
}
