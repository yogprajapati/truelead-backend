package tools

import "testing"

func TestCacheKey(t *testing.T) {
	a := cacheKey("Acme Corp GST", 0)
	b := cacheKey("  acme corp gst  ", 0)
	if a != b {
		t.Errorf("cacheKey should normalize case/whitespace: %q != %q", a, b)
	}

	c := cacheKey("Different Query", 0)
	if a == c {
		t.Errorf("cacheKey should differ for different queries")
	}

	if len(a) != 64 {
		t.Errorf("expected a 64-char hex sha256 digest, got %d chars: %q", len(a), a)
	}
}

func TestCacheKey_NumVariantsAreIndependent(t *testing.T) {
	defaultKey := cacheKey("Acme Corp", 0)
	n20Key := cacheKey("Acme Corp", 20)
	if defaultKey == n20Key {
		t.Errorf("cacheKey(query, 0) and cacheKey(query, 20) must differ — a higher-count search must not be served from a default-count cache entry")
	}

	negativeKey := cacheKey("Acme Corp", -1)
	if negativeKey != defaultKey {
		t.Errorf("cacheKey(query, negative) should hash identically to cacheKey(query, 0) — both mean \"no explicit num\"")
	}
}
