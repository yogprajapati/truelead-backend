package tools

import (
	"context"
	"testing"
)

func TestStripJSONFences(t *testing.T) {
	cases := map[string]string{
		"{\"a\":1}":               "{\"a\":1}",
		"```json\n{\"a\":1}\n```": "{\"a\":1}",
		"```\n{\"a\":1}\n```":     "{\"a\":1}",
		"  {\"a\":1}  ":           "{\"a\":1}",
		"```json\n{\"a\":1}":      "{\"a\":1}", // missing closing fence
	}
	for input, want := range cases {
		got := StripJSONFences(input)
		if got != want {
			t.Errorf("StripJSONFences(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestGSTToolLookup_EmptyGSTNumber(t *testing.T) {
	// No GST number should short-circuit to "unavailable" without ever
	// touching the search tool or the LLM extractor (both nil here would
	// panic if actually called, which is exactly what this test guards).
	g := NewGSTTool(nil, nil)
	result, err := g.Lookup(context.Background(), GSTLookupArgs{CompanyName: "Acme", GSTNumber: ""})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Confidence != "low" || result.RegistrationStatus != GSTUnavailable {
		t.Errorf("expected low-confidence unavailable result, got: %+v", result)
	}
}

// Real GSTINs (as provided by the user) used to verify PAN/State
// derivation against actual, correctly-formed GST numbers, not synthetic
// ones that might not exercise the real character-position boundaries.
func TestPANFromGSTIN(t *testing.T) {
	cases := map[string]string{
		"24AAHCT9301K1Z7": "AAHCT9301K", // Technowire Data Science Limited
		"24AABCG6123E1Z5": "AABCG6123E", // Gujarat Infotech Limited
		"24AAHCB4689E1ZL": "AAHCB4689E", // Budventure Technologies Private Limited
		"":                "",
		"tooshort":        "",
	}
	for gstin, want := range cases {
		if got := panFromGSTIN(gstin); got != want {
			t.Errorf("panFromGSTIN(%q) = %q, want %q", gstin, got, want)
		}
	}
}

func TestStateFromGSTIN(t *testing.T) {
	cases := map[string]string{
		"24AAHCT9301K1Z7": "Gujarat", // all 3 real test leads are Ahmedabad, Gujarat companies
		"27ABCDE1234F1Z5": "Maharashtra",
		"29ABCDE1234F1Z5": "Karnataka",
		"":                "",
		"9":               "",
		"99ABCDE1234F1Z5": "", // not a recognized state code
	}
	for gstin, want := range cases {
		if got := stateFromGSTIN(gstin); got != want {
			t.Errorf("stateFromGSTIN(%q) = %q, want %q", gstin, got, want)
		}
	}
}
