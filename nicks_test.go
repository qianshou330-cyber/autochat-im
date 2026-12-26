package main

import (
	"context"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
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
	if tiers[0] != (AmountTier{Recharge: "20000", RMB1: "3300", RMB2: "200", RMB3: "700,1400,2100,2800,3500"}) ||
		tiers[1] != (AmountTier{Recharge: "16000", RMB1: "2500", RMB2: "160", RMB3: "500,1000,1500,2000,2500"}) ||
		tiers[2] != (AmountTier{Recharge: "12000", RMB1: "2000", RMB2: "120", RMB3: "200,400,600,800,1000"}) {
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
	// Tier with explicit empty RMB3: 3rd RMB line (blank or numeric) must stay 100% untouched!
	tierNoRMB3 := AmountTier{Recharge: "12000", RMB1: "2000", RMB2: "120", RMB3: ""}

	// 1. Blank 3rd "人民币：" line with empty RMB3 + next-line custom "增值单：工作日5次，周末6次" must NOT prepend "120"!
	exactBug := "💠 充值金额：20000\n\n💰推荐人奖励人民币：3300\n💰上上级奖励人民币：200\n💰额外奖励人民币：\n增值单：工作日5次，周末6次"
	got, _ := ApplyAmountTier(exactBug, tierNoRMB3, 0)
	want := "💠 充值金额：12000\n\n💰推荐人奖励人民币：2000\n💰上上级奖励人民币：120\n💰额外奖励人民币：\n增值单：工作日5次，周末6次"
	if got != want {
		t.Fatalf("blank 3rd RMB (empty RMB3) + next-line custom copy:\n got=%q\nwant=%q", got, want)
	}

	// 2. Non-numeric custom text on the SAME line after "人民币：" or "充值金额：" must NEVER get digits prepended!
	sameLineCustom := "💠 充值金额：20000\n💰推荐人奖励人民币：3300\n💰额外奖励人民币：增值单：工作日5次，周末6次"
	got2, c2 := ApplyAmountTier(sameLineCustom, DefaultAmountTiers()[2], 0)
	want2 := "💠 充值金额：12000\n💰推荐人奖励人民币：2000\n💰额外奖励人民币：增值单：工作日5次，周末6次"
	if c2 != 1 || got2 != want2 {
		t.Fatalf("same-line non-numeric custom copy:\n got=%q\nwant=%q (consumed=%d)", got2, want2, c2)
	}

	// 3. 4th custom numeric "人民币：500" and 2nd custom "充值金额：888" must NOT be overwritten!
	extraNumeric := "💠 充值金额：20000\n💰推荐人奖励人民币：3300\n💰上上级奖励人民币：200\n💰三档奖励人民币：600\n💰第四行补助人民币：500\n📌 备用充值金额：888"
	fixedTier := AmountTier{Recharge: "12000", RMB1: "2000", RMB2: "120", RMB3: "800"}
	got4, _ := ApplyAmountTier(extraNumeric, fixedTier, 0)
	want4 := "💠 充值金额：12000\n💰推荐人奖励人民币：2000\n💰上上级奖励人民币：120\n💰三档奖励人民币：800\n💰第四行补助人民币：500\n📌 备用充值金额：888"
	if got4 != want4 {
		t.Fatalf("4th RMB / 2nd Recharge custom values must stay untouched:\n got=%q\nwant=%q", got4, want4)
	}

	// 4. Non-monetary count right after "人民币：" (e.g. "5次，周末6次") must NEVER be replaced!
	countText := "💠 充值金额：20000\n💰推荐人奖励人民币：3300\n💰增值单奖励人民币：5次，周末6次"
	got5, c5 := ApplyAmountTier(countText, DefaultAmountTiers()[2], 0)
	want5 := "💠 充值金额：12000\n💰推荐人奖励人民币：2000\n💰增值单奖励人民币：5次，周末6次"
	if c5 != 1 || got5 != want5 {
		t.Fatalf("non-currency counter unit must stay untouched:\n got=%q\nwant=%q (consumed=%d)", got5, want5, c5)
	}

	// 5. Blank tier.RMB2 must leave the 2nd "人民币：" line untouched (NOT fall back to RMB1!) while still filling 3rd slot!
	partialTier := AmountTier{Recharge: "12000", RMB1: "2000", RMB2: "", RMB3: "600"}
	got6, _ := ApplyAmountTier("💠 充值金额：20000\n💰推荐人奖励人民币：3300\n💰上上级奖励人民币：500\n💰三档奖励人民币：", partialTier, 0)
	want6 := "💠 充值金额：12000\n💰推荐人奖励人民币：2000\n💰上上级奖励人民币：500\n💰三档奖励人民币：600"
	if got6 != want6 {
		t.Fatalf("empty tier.RMB2 must not fall back to RMB1:\n got=%q\nwant=%q", got6, want6)
	}

	// 6. HasAmountFields must be false for non-numeric same-line custom copy or non-currency counts
	if HasAmountFields("💰额外奖励人民币：增值单：工作日5次，周末6次") {
		t.Fatalf("HasAmountFields must be false for non-numeric same-line custom RMB text")
	}
	if HasAmountFields("💰增值单奖励人民币：5次，周末6次") {
		t.Fatalf("HasAmountFields must be false for non-currency count line")
	}
}

func TestV225AmountTierRMB3RandomPoolAndBlankSlot(t *testing.T) {
	tiers := DefaultAmountTiers()
	rng := rand.New(rand.NewSource(42))

	// Verify each of the 3 default tiers samples strictly from its own exact RMB3 pool
	// and places the sampled number RIGHT ON the blank 3rd "人民币：" line (NEVER onto the next "增值单：" line!)
	expectedPools := map[string]map[string]bool{
		"20000": {"700": true, "1400": true, "2100": true, "2800": true, "3500": true},
		"16000": {"500": true, "1000": true, "1500": true, "2000": true, "2500": true},
		"12000": {"200": true, "400": true, "600": true, "800": true, "1000": true},
	}

	tmpl := "💠 充值金额：20000\n\n💰推荐人奖励人民币：3300\n💰上上级奖励人民币：200\n💰额外奖励人民币：\n增值单：工作日5次，周末6次"

	for _, tier := range tiers {
		seen := make(map[string]bool)
		allowed := expectedPools[tier.Recharge]
		for iter := 0; iter < 150; iter++ {
			resolved := ResolveAmountTier(tier, rng)
			if !allowed[resolved.RMB3] {
				t.Fatalf("tier %s sampled unexpected RMB3=%q", tier.Recharge, resolved.RMB3)
			}
			seen[resolved.RMB3] = true
			got, _, _ := ApplyAmountTierWithOffsets(tmpl, resolved, 0, 0)
			want := "💠 充值金额：" + resolved.Recharge + "\n\n💰推荐人奖励人民币：" + resolved.RMB1 + "\n💰上上级奖励人民币：" + resolved.RMB2 + "\n💰额外奖励人民币：" + resolved.RMB3 + "\n增值单：工作日5次，周末6次"
			if got != want {
				t.Fatalf("tier %s output mismatch:\n got=%q\nwant=%q", tier.Recharge, got, want)
			}
			if !strings.HasSuffix(got, "\n增值单：工作日5次，周末6次") {
				t.Fatalf("next-line custom copy must stay clean with zero prepended digits: %q", got)
			}
		}
		// Over 150 uniform draws from 5 candidates, all 5 values should appear
		if len(seen) != len(allowed) {
			t.Fatalf("tier %s expected all %d pool values to be sampled, got %v", tier.Recharge, len(allowed), seen)
		}
	}

	// Verify SplitByLine consistency across all 4 slots + 4th-line protection
	resolved16k := ResolveAmountTier(tiers[1], rand.New(rand.NewSource(7)))
	l1, r1, m1 := ApplyAmountTierWithOffsets("💠 充值金额：20000", resolved16k, 0, 0)
	l2, r2, m2 := ApplyAmountTierWithOffsets("💰推荐人奖励人民币：3300", resolved16k, r1, m1)
	l3, r3, m3 := ApplyAmountTierWithOffsets("💰上上级奖励人民币：200", resolved16k, r1+r2, m1+m2)
	l4, r4, m4 := ApplyAmountTierWithOffsets("💰额外奖励人民币：", resolved16k, r1+r2+r3, m1+m2+m3)
	l5, _, _ := ApplyAmountTierWithOffsets("💰第四行补助人民币：999", resolved16k, r1+r2+r3+r4, m1+m2+m3+m4)
	l6, _, _ := ApplyAmountTierWithOffsets("增值单：工作日5次，周末6次", resolved16k, r1+r2+r3+r4, m1+m2+m3+m4)
	if l1 != "💠 充值金额：16000" || l2 != "💰推荐人奖励人民币：2500" || l3 != "💰上上级奖励人民币：160" ||
		l4 != "💰额外奖励人民币："+resolved16k.RMB3 || l5 != "💰第四行补助人民币：999" || l6 != "增值单：工作日5次，周末6次" {
		t.Fatalf("SplitByLine RMB3 mismatch: %q | %q | %q | %q | %q | %q", l1, l2, l3, l4, l5, l6)
	}

	// Verify explicit {人民币3} placeholder works
	phGot, _ := ApplyAmountTier("充值金额：{充值金额}\n人民币：{人民币1}\n人民币：{人民币2}\n人民币：{人民币3}", resolved16k, 0)
	phWant := "充值金额：16000\n人民币：2500\n人民币：160\n人民币：" + resolved16k.RMB3
	if phGot != phWant {
		t.Fatalf("explicit {人民币3} mismatch: got=%q want=%q", phGot, phWant)
	}

	// Verify legacy pre-v2.2.5 config.json (no "rmb3" key) auto-backfills the 3 default pools,
	// whereas explicit "rmb3": "" saved by v2.2.5+ is preserved empty!
	tmp := t.TempDir()
	legacyPath := filepath.Join(tmp, "legacy_v224.json")
	legacyJSON := `{"amount_tiers":[{"recharge":"20000","rmb1":"3300","rmb2":"200"},{"recharge":"16000","rmb1":"2500","rmb2":"160"},{"recharge":"12000","rmb1":"2000","rmb2":"120"}]}`
	if err := os.WriteFile(legacyPath, []byte(legacyJSON), 0600); err != nil {
		t.Fatal(err)
	}
	legacyCfg, err := LoadConfig(legacyPath)
	if err != nil {
		t.Fatalf("LoadConfig legacy failed: %v", err)
	}
	if legacyCfg.AmountTiers[0].RMB3 != "700,1400,2100,2800,3500" ||
		legacyCfg.AmountTiers[1].RMB3 != "500,1000,1500,2000,2500" ||
		legacyCfg.AmountTiers[2].RMB3 != "200,400,600,800,1000" {
		t.Fatalf("legacy config should auto-backfill default RMB3 pools, got %+v", legacyCfg.AmountTiers)
	}

	explicitEmptyPath := filepath.Join(tmp, "explicit_empty.json")
	explicitEmptyJSON := `{"amount_tiers":[{"recharge":"20000","rmb1":"3300","rmb2":"200","rmb3":""},{"recharge":"16000","rmb1":"2500","rmb2":"160","rmb3":""},{"recharge":"12000","rmb1":"2000","rmb2":"120","rmb3":""}]}`
	if err := os.WriteFile(explicitEmptyPath, []byte(explicitEmptyJSON), 0600); err != nil {
		t.Fatal(err)
	}
	emptyCfg, err := LoadConfig(explicitEmptyPath)
	if err != nil {
		t.Fatalf("LoadConfig explicit empty failed: %v", err)
	}
	if emptyCfg.AmountTiers[0].RMB3 != "" || emptyCfg.AmountTiers[1].RMB3 != "" || emptyCfg.AmountTiers[2].RMB3 != "" {
		t.Fatalf("explicit empty rmb3 must stay empty, got %+v", emptyCfg.AmountTiers)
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
