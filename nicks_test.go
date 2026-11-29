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
