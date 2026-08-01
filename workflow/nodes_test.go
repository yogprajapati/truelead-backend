package workflow

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/yogprajapati/truelead-backend/tools"
)

func TestSplitRecommendationOutput(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		wantRecs  string
		wantEmail string
	}{
		{
			name:      "well-formed",
			input:     "RECOMMENDATIONS:\n- point one\n- point two\n\nEMAIL:\nHi there,\nBest regards",
			wantRecs:  "- point one\n- point two",
			wantEmail: "Hi there,\nBest regards",
		},
		{
			name:      "missing marker falls back to whole text as recommendations",
			input:     "Just some free text with no structure",
			wantRecs:  "Just some free text with no structure",
			wantEmail: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recs, email := splitRecommendationOutput(tc.input)
			if recs != tc.wantRecs {
				t.Errorf("recommendations = %q, want %q", recs, tc.wantRecs)
			}
			if email != tc.wantEmail {
				t.Errorf("email = %q, want %q", email, tc.wantEmail)
			}
		})
	}
}

func TestExtractCompanyProfile(t *testing.T) {
	cases := []struct {
		name     string
		seedText string
		want     string
	}{
		{
			name:     "present, followed by per-lead fields",
			seedText: "Our Company: Acme Analytics builds AI due-diligence tools.\n\nCompany Name: Prospect Co\nWebsite: https://prospect.example.com\n",
			want:     "Acme Analytics builds AI due-diligence tools.",
		},
		{
			name:     "absent (no company profile was set for this batch)",
			seedText: "Company Name: Prospect Co\nWebsite: https://prospect.example.com\n",
			want:     "",
		},
		{
			name:     "present with no trailing blank line (profile is the whole remaining text)",
			seedText: "Our Company: Acme Analytics builds AI due-diligence tools.",
			want:     "Acme Analytics builds AI due-diligence tools.",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractCompanyProfile(tc.seedText)
			if got != tc.want {
				t.Errorf("extractCompanyProfile(%q) = %q, want %q", tc.seedText, got, tc.want)
			}
		})
	}
}

func TestParseFinancialData_ValidJSON(t *testing.T) {
	leadID := bson.NewObjectID()
	now := time.Now().UTC()
	text := `{"legal_name":"Acme Pvt Ltd","registration_status":"active","address":"123 Main St","incorporation_date":"2020-01-01","confidence":"high"}`

	data := parseFinancialData(leadID, now, text)

	if data.LegalName != "Acme Pvt Ltd" {
		t.Errorf("LegalName = %q, want %q", data.LegalName, "Acme Pvt Ltd")
	}
	if data.Confidence != "high" {
		t.Errorf("Confidence = %q, want %q", data.Confidence, "high")
	}
	if data.Summary != text {
		t.Errorf("Summary should always retain the raw text, got %q", data.Summary)
	}
}

func TestParseFinancialData_MalformedJSONFallsBackToSummary(t *testing.T) {
	leadID := bson.NewObjectID()
	now := time.Now().UTC()
	text := "The company appears to be registered but I couldn't find precise details."

	data := parseFinancialData(leadID, now, text)

	if data.LegalName != "" || data.Confidence != "" {
		t.Errorf("expected empty structured fields on malformed JSON, got: %+v", data)
	}
	if data.Summary != text {
		t.Errorf("Summary = %q, want raw text preserved %q", data.Summary, text)
	}
}

func TestParseResearchData_ValidJSON(t *testing.T) {
	leadID := bson.NewObjectID()
	now := time.Now().UTC()
	text := `{"summary":"Acme is a widget maker.","source_urls":["https://acme.example.com"],` +
		`"industry":"Manufacturing","founded_year":"2010","employee_range":"51-200",` +
		`"products":"Widgets and gadgets","key_people":"Jane Doe (CEO)",` +
		`"headquarters":"Ahmedabad, India","recent_news":"Opened a new factory"}`

	data := parseResearchData(leadID, now, text)

	if data.Summary != "Acme is a widget maker." {
		t.Errorf("Summary = %q", data.Summary)
	}
	if data.Industry != "Manufacturing" || data.FoundedYear != "2010" || data.EmployeeRange != "51-200" {
		t.Errorf("core fields wrong: %+v", data)
	}
	if data.Products != "Widgets and gadgets" || data.KeyPeople != "Jane Doe (CEO)" {
		t.Errorf("products/key_people wrong: %+v", data)
	}
	if data.Headquarters != "Ahmedabad, India" || data.RecentNews != "Opened a new factory" {
		t.Errorf("headquarters/recent_news wrong: %+v", data)
	}
	if len(data.SourceURLs) != 1 || data.SourceURLs[0] != "https://acme.example.com" {
		t.Errorf("SourceURLs = %v", data.SourceURLs)
	}
}

func TestParseResearchData_MalformedJSONFallsBackToSummaryAndRegexURLs(t *testing.T) {
	leadID := bson.NewObjectID()
	now := time.Now().UTC()
	text := "I looked at https://acme.example.com and https://news.example.com/acme but found little else."

	data := parseResearchData(leadID, now, text)

	if data.Summary != text {
		t.Errorf("Summary = %q, want raw text preserved", data.Summary)
	}
	if data.Industry != "" {
		t.Errorf("expected empty structured fields on malformed JSON, got Industry=%q", data.Industry)
	}
	want := []string{"https://acme.example.com", "https://news.example.com/acme"}
	if len(data.SourceURLs) != 2 || data.SourceURLs[0] != want[0] || data.SourceURLs[1] != want[1] {
		t.Errorf("SourceURLs = %v, want %v (regex fallback)", data.SourceURLs, want)
	}
}

func TestFormatMergedSummary_OmitsEmptyAndUnavailableFields(t *testing.T) {
	r := researchExtraction{Summary: "Acme makes widgets.", Industry: "Manufacturing"}
	f := tools.GSTLookupResult{
		LegalName:          "Acme Pvt Ltd",
		RegistrationStatus: tools.GSTUnavailable, // should be omitted, not printed literally
		Address:            "",                   // empty, should be omitted
		Confidence:         "low",
	}

	out := formatMergedSummary(r, f)

	if !strings.Contains(out, "Acme makes widgets.") {
		t.Errorf("expected research summary in output, got:\n%s", out)
	}
	if !strings.Contains(out, "Industry: Manufacturing") {
		t.Errorf("expected Industry field in output, got:\n%s", out)
	}
	if !strings.Contains(out, "Legal Name: Acme Pvt Ltd") {
		t.Errorf("expected Legal Name field in output, got:\n%s", out)
	}
	if strings.Contains(out, "Registration Status") {
		t.Errorf("expected Registration Status (data unavailable) to be omitted, got:\n%s", out)
	}
	if strings.Contains(out, "Address:") {
		t.Errorf("expected empty Address to be omitted, got:\n%s", out)
	}
}

// This test exists because a live run showed a model returning "products"
// and "key_people" as JSON arrays instead of strings, which made
// json.Unmarshal fail for the *entire* researchExtraction object (not just
// those two fields) — silently discarding every other field the model did
// find. flexibleString must accept both shapes.
func TestFlexibleString_AcceptsStringOrArray(t *testing.T) {
	var viaString flexibleString
	if err := json.Unmarshal([]byte(`"Widgets and gadgets"`), &viaString); err != nil {
		t.Fatalf("unmarshal string: %v", err)
	}
	if viaString != "Widgets and gadgets" {
		t.Errorf("viaString = %q", viaString)
	}

	var viaArray flexibleString
	if err := json.Unmarshal([]byte(`["Widgets","Gadgets","Consulting"]`), &viaArray); err != nil {
		t.Fatalf("unmarshal array: %v", err)
	}
	if viaArray != "Widgets, Gadgets, Consulting" {
		t.Errorf("viaArray = %q", viaArray)
	}

	// The actual failure mode observed live: an object with a mix of
	// plain strings and arrays must unmarshal as a whole, not fail
	// entirely because of the array-typed fields.
	fullObject := `{"summary":"A widget company.","products":["Widgets","Gadgets"],"key_people":"Jane Doe (CEO)","industry":"Manufacturing"}`
	ext := parseResearchJSON(fullObject)
	if ext.Summary != "A widget company." {
		t.Errorf("Summary = %q, want the full object to parse successfully", ext.Summary)
	}
	if string(ext.Products) != "Widgets, Gadgets" {
		t.Errorf("Products = %q", ext.Products)
	}
	if string(ext.KeyPeople) != "Jane Doe (CEO)" {
		t.Errorf("KeyPeople = %q", ext.KeyPeople)
	}
	if string(ext.Industry) != "Manufacturing" {
		t.Errorf("Industry = %q", ext.Industry)
	}
}
