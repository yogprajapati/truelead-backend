package workflow

import (
	"strings"
	"testing"

	"github.com/yogprajapati/truelead-backend/models"
)

// Test data is a real company (Technowire Data Science Limited, Ahmedabad),
// with its real website and GSTIN as provided by the user.
func TestLeadSeedPrompt(t *testing.T) {
	full := leadSeedPrompt(models.Lead{
		CompanyName: "Technowire Data Science Limited",
		Website:     "https://technowire.in",
		GSTNumber:   "24AAHCT9301K1Z7",
		LinkedInURL: "https://in.linkedin.com/company/tridhya-tech",
	}, "Acme Analytics: AI-powered due-diligence tooling for enterprise finance teams.")
	for _, want := range []string{
		"Our Company: Acme Analytics: AI-powered due-diligence tooling for enterprise finance teams.",
		"Company Name: Technowire Data Science Limited",
		"Website: https://technowire.in",
		"GST Number: 24AAHCT9301K1Z7",
		"LinkedIn: https://in.linkedin.com/company/tridhya-tech",
	} {
		if !strings.Contains(full, want) {
			t.Errorf("expected prompt to contain %q, got:\n%s", want, full)
		}
	}

	minimal := leadSeedPrompt(models.Lead{CompanyName: "Technowire Data Science Limited"}, "")
	if !strings.Contains(minimal, "Company Name: Technowire Data Science Limited") {
		t.Errorf("expected minimal prompt to contain company name, got:\n%s", minimal)
	}
	for _, absent := range []string{"Our Company:", "Contact Person:", "Website:", "GST Number:", "LinkedIn:", "Facebook:"} {
		if strings.Contains(minimal, absent) {
			t.Errorf("expected minimal prompt to omit empty field %q, got:\n%s", absent, minimal)
		}
	}
}
