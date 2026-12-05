package admin

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestValidateConfigIndexerTransport(t *testing.T) {
	for _, tc := range []struct {
		name      string
		kind      string
		transport string
		invalid   bool
	}{
		{name: "regular by default"},
		{name: "legacy Newznab row", transport: config.IndexerTransportImpersonate},
		{name: "native Newznab row", kind: config.IndexerKindNewznab, transport: config.IndexerTransportImpersonate},
		{name: "Zilean Torznab row", kind: config.IndexerKindZilean, transport: config.IndexerTransportImpersonate},
		{name: "unknown transport", transport: "unknown", invalid: true},
		{name: "Stremio backend", kind: config.IndexerKindStremio, transport: config.IndexerTransportImpersonate, invalid: true},
		{name: "built-in backend", kind: config.IndexerKindCardigann, transport: config.IndexerTransportImpersonate, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{Indexers: []config.Indexer{{
				ID: "test-indexer", URL: "https://indexer.example", Kind: tc.kind, Transport: tc.transport,
			}}}
			errs := ValidateConfigSections(cfg, []string{"indexers"})
			if invalid := hasField(errs, "indexers[0].transport"); invalid != tc.invalid {
				t.Fatalf("transport validation errors = %v, want invalid=%t", errs, tc.invalid)
			}
		})
	}
}
