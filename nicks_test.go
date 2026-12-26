package main

import (
	"context"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
)

func assertAllCleanChinese(t *testing.T, list []string) {
	t.Helper()
	seen := make(map[string]struct{}, len(list))
	for i, name := range list {
		if _, dup := seen[name]; dup {
			t.Fatalf("duplicate nickname %q at index %d", name, i)
		}
		seen[name] = struct{}{}
		rc := utf8.RuneCountInString(name)
		if rc < 2 || rc > 6 {
			t.Fatalf("unexpected rune length %d for %q", rc, name)
		}
		for _, r := range name {
			if !unicode.Is(unicode.Han, r) {
				t.Fatalf("expected clean Chinese characters only, got rune %q in %q", r, name)
			}
		}
	}
}

func TestGenerateChineseNicksDefault300AndAllChinese(t *testing.T) {
	for _, style := range []string{"mixed", "realname", "nickname"} {
		t.Run(style, func(t *testing.T) {
			got := GenerateChineseNicks(0, style, nil)
			if len(got) != DefaultNickCollectCount {
				t.Fatalf("style %s: got %d nicks, want default %d", style, len(got), DefaultNickCollectCount)
			}
			assertAllCleanChinese(t, got)
		})
	}
}

func TestGenerateReferrerAndNewbiePoolsZeroOverlap(t *testing.T) {
	exclude := make(map[string]struct{})

	// Round 1: 300 referrer + 300 newbie
	ref1 := GenerateChineseNicks(300, "mixed", exclude)
	for _, n := range ref1 {
		exclude[n] = struct{}{}
	}
	newbie1 := GenerateChineseNicks(300, "mixed", exclude)
	for _, n := range newbie1 {
		exclude[n] = struct{}{}
	}

	// Round 2: another 300 referrer + 300 newbie (total 600 + 600 = 1200)
	ref2 := GenerateChineseNicks(300, "realname", exclude)
	for _, n := range ref2 {
		exclude[n] = struct{}{}
	}
	newbie2 := GenerateChineseNicks(300, "nickname", exclude)

	allRef := append(ref1, ref2...)
	allNewbie := append(newbie1, newbie2...)
	if len(allRef) != 600 || len(allNewbie) != 600 {
		t.Fatalf("unexpected totals: ref=%d newbie=%d", len(allRef), len(allNewbie))
	}
	assertAllCleanChinese(t, allRef)
	assertAllCleanChinese(t, allNewbie)

	refSet := make(map[string]struct{}, len(allRef))
	for _, n := range allRef {
		refSet[n] = struct{}{}
	}
	for _, n := range allNewbie {
		if _, overlap := refSet[n]; overlap {
			t.Fatalf("found cross-pool overlap between referrer and newbie: %q", n)
		}
	}
}

func TestDedupeNickPoolsRemovesCrossOverlap(t *testing.T) {
	ref := []string{"林深", "阿鱼", "林深", "清风"}
	newbie := []string{"阿鱼", "小杜", "小明", "小杜", "林深"}
	cleanRef, cleanNewbie, removed := DedupeNickPools(ref, newbie)
	if removed != 2 {
		t.Fatalf("crossRemoved = %d, want 2", removed)
	}
	if len(cleanRef) != 3 || cleanRef[0] != "林深" || cleanRef[1] != "阿鱼" || cleanRef[2] != "清风" {
		t.Fatalf("unexpected cleanRef: %v", cleanRef)
	}
	if len(cleanNewbie) != 2 || cleanNewbie[0] != "小杜" || cleanNewbie[1] != "小明" {
		t.Fatalf("unexpected cleanNewbie: %v", cleanNewbie)
	}
}

func TestAmountTierRecognitionAndReplacement(t *testing.T) {
	tiers := DefaultAmountTiers()
	if len(tiers) != 3 {
		t.Fatalf("expected 3 default amount tiers, got %d", len(tiers))
	}
	if tiers[0] != (AmountTier{Recharge: "20000", RMB1: "3300", RMB2: "200"}) ||
		tiers[1] != (AmountTier{Recharge: "16000", RMB1: "2500", RMB2: "160"}) ||
		tiers[2] != (AmountTier{Recharge: "12000", RMB1: "2000", RMB2: "120"}) {
		t.Fatalf("unexpected default amount tiers: %+v", tiers)
	}

	tmpl := "👤 推荐人：鱼\n👤 新伙伴：杜\n充值金额：20000\n人民币：3300\n人民币：200"
	if !HasAmountFields(tmpl) {
		t.Fatalf("HasAmountFields must detect 充值金额 / 人民币")
	}
	if HasAmountFields("👤 推荐人：鱼\n👤 新伙伴：杜") {
		t.Fatalf("HasAmountFields must be false when no amount fields exist")
	}

	// Verify all 3 linked tiers replace cleanly
	wantByTier := []string{
		"👤 推荐人：林深\n👤 新伙伴：小杜\n充值金额：20000\n人民币：3300\n人民币：200",
		"👤 推荐人：林深\n👤 新伙伴：小杜\n充值金额：16000\n人民币：2500\n人民币：160",
		"👤 推荐人：林深\n👤 新伙伴：小杜\n充值金额：12000\n人民币：2000\n人民币：120",
	}
	for i, tier := range tiers {
		rendered := RenderMessageTemplateWithNewbie(tmpl, "acc1", "林深", "小杜", "12:00:00", 1, true, true)
		got, consumed := ApplyAmountTier(rendered, tier, 0)
		if consumed != 2 || got != wantByTier[i] {
			t.Fatalf("tier %d: consumed=%d got=%q, want=%q", i, consumed, got, wantByTier[i])
		}
	}

	// Verify emoji prefixes & trailing units like 元 are preserved intact
	unitTmpl := "💰 充值金额：20000元\n💵 人民币：3300元\n🎁 人民币：200元"
	gotUnit, consumedUnit := ApplyAmountTier(unitTmpl, tiers[2], 0)
	wantUnit := "💰 充值金额：12000元\n💵 人民币：2000元\n🎁 人民币：120元"
	if consumedUnit != 2 || gotUnit != wantUnit {
		t.Fatalf("unit template: consumed=%d got=%q want=%q", consumedUnit, gotUnit, wantUnit)
	}

	// Verify explicit placeholders work without doubling
	phTmpl := "充值金额：{充值金额}\n人民币：{人民币1}\n人民币：{人民币2}"
	gotPH, _ := ApplyAmountTier(phTmpl, tiers[1], 0)
	wantPH := "充值金额：16000\n人民币：2500\n人民币：160"
	if gotPH != wantPH {
		t.Fatalf("placeholder template: got=%q want=%q", gotPH, wantPH)
	}

	// Verify SplitByLine consistency using running rmbOffset across lines
	line1, c1 := ApplyAmountTier("充值金额：20000", tiers[1], 0)
	line2, c2 := ApplyAmountTier("人民币：3300", tiers[1], c1)
	line3, c3 := ApplyAmountTier("人民币：200", tiers[1], c1+c2)
	if line1 != "充值金额：16000" || line2 != "人民币：2500" || line3 != "人民币：160" || c1 != 0 || c2 != 1 || c3 != 1 {
		t.Fatalf("split-by-line mismatch: %q (%d), %q (%d), %q (%d)", line1, c1, line2, c2, line3, c3)
	}
}

func TestV224AmountTierProtectsCustomCopyAndBlankRMB(t *testing.T) {
	tier3 := DefaultAmountTiers()[2] // 12000 / 2000 / 120

	// 1. Exact user regression: blank 3rd "人民币：" line followed by newline + custom "增值单：工作日5次，周末6次"
	// Previously "\s*" crossed "\n" and "(\d[\d,\.]*)?" matched empty string, prepending "120" onto "增值单：..."!
	exactBug := "💠 充值金额：20000\n\n💰推荐人奖励人民币：3300\n💰上上级奖励人民币：200\n💰额外奖励人民币：\n增值单：工作日5次，周末6次"
	got, consumed := ApplyAmountTier(exactBug, tier3, 0)
	want := "💠 充值金额：12000\n\n💰推荐人奖励人民币：2000\n💰上上级奖励人民币：120\n💰额外奖励人民币：\n增值单：工作日5次，周末6次"
	if consumed != 2 || got != want {
		t.Fatalf("blank 3rd RMB + next-line custom copy:\n got=%q\nwant=%q (consumed=%d)", got, want, consumed)
	}

	// 2. Non-numeric custom text on the SAME line after "人民币：" or "充值金额：" must NEVER get digits prepended!
	sameLineCustom := "💠 充值金额：20000\n💰推荐人奖励人民币：3300\n💰额外奖励人民币：增值单：工作日5次，周末6次"
	got2, c2 := ApplyAmountTier(sameLineCustom, tier3, 0)
	want2 := "💠 充值金额：12000\n💰推荐人奖励人民币：2000\n💰额外奖励人民币：增值单：工作日5次，周末6次"
	if c2 != 1 || got2 != want2 {
		t.Fatalf("same-line non-numeric custom copy:\n got=%q\nwant=%q (consumed=%d)", got2, want2, c2)
	}

	// 3. Only 1 numeric RMB line + blank 2nd RMB line followed by next-line custom text: NEVER prepend onto next line!
	twoLineBlank := "💠 充值金额：20000\n💰推荐人奖励人民币：3300\n💰额外奖励人民币：\n增值单：工作日5次，周末6次"
	got3, c3 := ApplyAmountTier(twoLineBlank, tier3, 0)
	want3 := "💠 充值金额：12000\n💰推荐人奖励人民币：2000\n💰额外奖励人民币：\n增值单：工作日5次，周末6次"
	if c3 != 1 || got3 != want3 {
		t.Fatalf("blank 2nd RMB line must stay untouched:\n got=%q\nwant=%q (consumed=%d)", got3, want3, c3)
	}

	// 4. 3rd custom numeric "人民币：500" and 2nd custom "充值金额：888" must NOT be overwritten!
	extraNumeric := "💠 充值金额：20000\n💰推荐人奖励人民币：3300\n💰上上级奖励人民币：200\n💰额外补助人民币：500\n📌 备用充值金额：888"
	got4, c4 := ApplyAmountTier(extraNumeric, tier3, 0)
	want4 := "💠 充值金额：12000\n💰推荐人奖励人民币：2000\n💰上上级奖励人民币：120\n💰额外补助人民币：500\n📌 备用充值金额：888"
	if c4 != 2 || got4 != want4 {
		t.Fatalf("3rd RMB / 2nd Recharge custom values must stay untouched:\n got=%q\nwant=%q (consumed=%d)", got4, want4, c4)
	}

	// 5. Non-monetary count right after "人民币：" (e.g. "5次，周末6次") must NEVER be replaced!
	countText := "💠 充值金额：20000\n💰推荐人奖励人民币：3300\n💰增值单奖励人民币：5次，周末6次"
	got5, c5 := ApplyAmountTier(countText, tier3, 0)
	want5 := "💠 充值金额：12000\n💰推荐人奖励人民币：2000\n💰增值单奖励人民币：5次，周末6次"
	if c5 != 1 || got5 != want5 {
		t.Fatalf("non-currency counter unit must stay untouched:\n got=%q\nwant=%q (consumed=%d)", got5, want5, c5)
	}

	// 6. Blank tier.RMB2 must leave the 2nd "人民币：" line untouched (NOT fall back to RMB1!)
	partialTier := AmountTier{Recharge: "12000", RMB1: "2000", RMB2: ""}
	got6, c6 := ApplyAmountTier("💠 充值金额：20000\n💰推荐人奖励人民币：3300\n💰上上级奖励人民币：500", partialTier, 0)
	want6 := "💠 充值金额：12000\n💰推荐人奖励人民币：2000\n💰上上级奖励人民币：500"
	if c6 != 1 || got6 != want6 {
		t.Fatalf("empty tier.RMB2 must not fall back to RMB1:\n got=%q\nwant=%q (consumed=%d)", got6, want6, c6)
	}

	// 7. HasAmountFields must be false for blank/non-numeric custom lines without explicit placeholders
	if HasAmountFields("💰额外奖励人民币：\n增值单：工作日5次，周末6次") {
		t.Fatalf("HasAmountFields must be false for blank/non-numeric custom RMB line")
	}
	if HasAmountFields("💰增值单奖励人民币：5次，周末6次") {
		t.Fatalf("HasAmountFields must be false for non-currency count line")
	}

	// 8. SplitByLine with ApplyAmountTierWithOffsets protects 2nd 充值金额 and 3rd 人民币 lines
	l1, r1, m1 := ApplyAmountTierWithOffsets("💠 充值金额：20000", tier3, 0, 0)
	l2, r2, m2 := ApplyAmountTierWithOffsets("💰推荐人奖励人民币：3300", tier3, r1, m1)
	l3, r3, m3 := ApplyAmountTierWithOffsets("💰上上级奖励人民币：200", tier3, r1+r2, m1+m2)
	l4, _, _ := ApplyAmountTierWithOffsets("💰额外奖励人民币：500", tier3, r1+r2+r3, m1+m2+m3)
	l5, _, _ := ApplyAmountTierWithOffsets("📌 备用充值金额：888", tier3, r1+r2+r3, m1+m2+m3)
	if l1 != "💠 充值金额：12000" || l2 != "💰推荐人奖励人民币：2000" || l3 != "💰上上级奖励人民币：120" ||
		l4 != "💰额外奖励人民币：500" || l5 != "📌 备用充值金额：888" {
		t.Fatalf("SplitByLine protection failed: %q | %q | %q | %q | %q", l1, l2, l3, l4, l5)
	}
}

func TestAccountSwitchDelayRangeAndCountdown(t *testing.T) {
	def := DefaultConfig()
	if def.AccountSwitchDelayMin != 180 || def.AccountSwitchDelayMax != 600 {
		t.Fatalf("expected default switch delay range 180~600, got %.1f~%.1f", def.AccountSwitchDelayMin, def.AccountSwitchDelayMax)
	}

	// Custom normalization when max < min
	c := DefaultConfig()
	c.AccountSwitchDelayMin = 300
	c.AccountSwitchDelayMax = 100
	c.Normalize()
	if c.AccountSwitchDelayMin != 300 || c.AccountSwitchDelayMax != 300 {
		t.Fatalf("expected max clamped up to min (300), got %.1f~%.1f", c.AccountSwitchDelayMin, c.AccountSwitchDelayMax)
	}

	// PickAccountSwitchDelay stays strictly within [180, 600] and produces varied random values
	seen := make(map[int]struct{})
	for i := 0; i < 200; i++ {
		v := PickAccountSwitchDelay(180, 600)
		if v < 180 || v > 600 {
			t.Fatalf("picked switch delay %.1f out of [180, 600]", v)
		}
		seen[int(v)] = struct{}{}
	}
	if len(seen) < 20 {
		t.Fatalf("expected varied random switch delays in [180, 600], got only %d distinct values", len(seen))
	}

	// Verify Chinese duration formatter
	if got := formatDurationCN(342); got != "5分42秒 (342秒)" {
		t.Fatalf("formatDurationCN(342) = %q", got)
	}
	if got := formatDurationCN(180); got != "3分 (180秒)" {
		t.Fatalf("formatDurationCN(180) = %q", got)
	}
	if got := formatDurationCN(45); got != "45秒" {
		t.Fatalf("formatDurationCN(45) = %q", got)
	}

	// Verify long countdown updates status and cancels instantaneously on Stop
	bot := NewBot(t.TempDir(), false)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	ok := bot.waitSwitchCountdown(ctx, 300, func(remain int) string {
		return "剩余 " + formatDurationCN(float64(remain))
	})
	elapsed := time.Since(start)
	if ok {
		t.Fatalf("expected waitSwitchCountdown to return false when canceled")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("expected immediate cancellation, took %v", elapsed)
	}
	if st, _ := bot.Snapshot(); st.StateText == "" {
		t.Fatalf("expected countdown StateText to be populated before cancel")
	}
}
