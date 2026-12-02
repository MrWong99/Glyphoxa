package auth

import (
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/fieldcap"
)

// TestEdgeCapNotBelowHandlerCap pins the ADR-0069 rule for this package's
// handlers: the Field Cap declared on a request field is never tighter than the
// cap the handler behind it enforces (the internal/rpc pairs test cannot see
// this package's unexported caps).
func TestEdgeCapNotBelowHandlerCap(t *testing.T) {
	maxLen, _ := fieldcap.MustCap("glyphoxa.management.v1.RenameTenantRequest.name")
	if maxLen < maxTenantNameRunes {
		t.Errorf("RenameTenantRequest.name max_len = %d, below the handler's cap %d", maxLen, maxTenantNameRunes)
	}
}
