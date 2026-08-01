package workflow

import "testing"

func TestValidateLookupPayload(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantErr bool
	}{
		{
			name:    "valid product company",
			raw:     `{"company_name":"Acme Analytics","business_model":"product","website":"https://acme.example.com"}`,
			wantErr: false,
		},
		{
			name:    "valid, business_model needs normalizing",
			raw:     `{"company_name":"Acme Analytics","business_model":"  Service  "}`,
			wantErr: false,
		},
		{
			name:    "missing company_name",
			raw:     `{"business_model":"service"}`,
			wantErr: true,
		},
		{
			name:    "blank company_name",
			raw:     `{"company_name":"   ","business_model":"service"}`,
			wantErr: true,
		},
		{
			name:    "invalid business_model",
			raw:     `{"company_name":"Acme Analytics","business_model":"nonprofit"}`,
			wantErr: true,
		},
		{
			name:    "malformed JSON",
			raw:     `{not json`,
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := validateLookupPayload([]byte(tc.raw))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("validateLookupPayload(%q) = nil error, want an error", tc.raw)
				}
				if doc != nil {
					t.Errorf("validateLookupPayload(%q) returned a non-nil doc alongside an error", tc.raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateLookupPayload(%q) unexpected error: %v", tc.raw, err)
			}
			if doc == nil {
				t.Fatalf("validateLookupPayload(%q) = nil doc, want a value", tc.raw)
			}
		})
	}
}

func TestValidateLookupPayload_NormalizesBusinessModelCase(t *testing.T) {
	doc, err := validateLookupPayload([]byte(`{"company_name":"Acme","business_model":"Hybrid"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if doc.BusinessModel != "hybrid" {
		t.Errorf("BusinessModel = %q, want %q", doc.BusinessModel, "hybrid")
	}
}
