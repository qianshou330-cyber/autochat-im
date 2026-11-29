package main

import (
	"testing"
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
