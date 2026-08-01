package workflow

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/yogprajapati/truelead-backend/models"
	"github.com/yogprajapati/truelead-backend/tools"
)

// validBusinessModels guards against the verification agent replying with
// anything other than the three shapes the frontend actually knows how to
// render (see CompanyResultCard.tsx).
var validBusinessModels = map[string]bool{
	models.BusinessModelProduct: true,
	models.BusinessModelService: true,
	models.BusinessModelHybrid:  true,
}

// validateLookupPayload parses the verification agent's raw JSON reply
// into a FirmographicLookupDoc and rejects it outright if it isn't usable —
// this is the runtime defense layer between an LLM's text output and
// MongoDB: a malformed or incomplete reply returns an error here and never
// reaches a repo Insert/Upsert call, so a bad LLM turn can never corrupt
// the shared, global lookup cache. json:"-" fields on FirmographicLookupDoc
// (UserID, LookupCount, etc.) are simply absent from the agent's reply and
// stay zero-valued here — the caller (CompanyLookupService.Lookup) fills
// them in afterward.
func validateLookupPayload(raw []byte) (*models.FirmographicLookupDoc, error) {
	var doc models.FirmographicLookupDoc
	if err := json.Unmarshal([]byte(tools.StripJSONFences(string(raw))), &doc); err != nil {
		return nil, fmt.Errorf("parse lookup payload: %w", err)
	}

	doc.CompanyName = strings.TrimSpace(doc.CompanyName)
	if doc.CompanyName == "" {
		return nil, fmt.Errorf("lookup payload: missing company_name")
	}

	doc.BusinessModel = strings.ToLower(strings.TrimSpace(doc.BusinessModel))
	if !validBusinessModels[doc.BusinessModel] {
		return nil, fmt.Errorf("lookup payload: invalid business_model %q (must be %q, %q, or %q)",
			doc.BusinessModel, models.BusinessModelProduct, models.BusinessModelService, models.BusinessModelHybrid)
	}

	return &doc, nil
}
