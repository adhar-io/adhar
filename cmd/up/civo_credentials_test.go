package up

import (
	"context"
	"encoding/json"
	"testing"

	"adhar-io/adhar/platform/config"
)

// The Civo Crossplane credential carries both shapes: the raw `token`
// provider-civo v0.1 reads, and the `credentials` JSON object upjet providers
// unmarshal — so a move to an upjet Civo provider needs no credential
// migration.
func TestTheCivoCrossplaneCredentialCarriesBothShapes(t *testing.T) {
	data, err := crossplaneCredentialData(context.Background(), dnsCivo, &config.ConfigProviderConfig{Token: "tok-123"})
	if err != nil {
		t.Fatal(err)
	}
	if string(data["token"]) != "tok-123" {
		t.Errorf("token = %q", data["token"])
	}
	var creds map[string]string
	if err := json.Unmarshal(data["credentials"], &creds); err != nil || creds["token"] != "tok-123" {
		t.Errorf("credentials = %q (%v), want {\"token\":\"tok-123\"}", data["credentials"], err)
	}
}
