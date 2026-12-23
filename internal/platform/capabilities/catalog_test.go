package capabilities

import (
	"encoding/json"
	"testing"
)

func TestDefaultCatalogIsValid(t *testing.T) {
	catalog := Default()
	if err := catalog.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if catalog.CatalogVersion != CatalogVersion {
		t.Fatalf("catalog version = %q", catalog.CatalogVersion)
	}
}

func TestStageOneCapabilitiesAreHonest(t *testing.T) {
	catalog := Default()
	byID := make(map[string]Capability, len(catalog.Capabilities))
	for _, capability := range catalog.Capabilities {
		byID[capability.ID] = capability
	}

	sites, ok := byID["core.sites"]
	if !ok || sites.Status != StatusAvailable {
		t.Fatalf("core.sites must be available in stage 001: %+v", sites)
	}
	capabilities, ok := byID["core.capabilities"]
	if !ok || capabilities.Status != StatusAvailable {
		t.Fatalf("core.capabilities must be available: %+v", capabilities)
	}

	bundleCapability, ok := byID["core.bundle"]
	if !ok || bundleCapability.Status != StatusAvailable {
		t.Fatalf("core.bundle must be available in stage 002: %+v", bundleCapability)
	}

	collectionsCapability, ok := byID["core.collections"]
	if !ok || collectionsCapability.Status != StatusAvailable {
		t.Fatalf("core.collections must be available in stage 003: %+v", collectionsCapability)
	}

	mcpCapability, ok := byID["core.mcp"]
	if !ok || mcpCapability.Status != StatusAvailable {
		t.Fatalf("core.mcp must be available in stage 004: %+v", mcpCapability)
	}

	formsCapability, ok := byID["core.forms"]
	if !ok || formsCapability.Status != StatusAvailable {
		t.Fatalf("core.forms must be available in stage 005: %+v", formsCapability)
	}

	commerceCapability, ok := byID["core.commerce"]
	if !ok || commerceCapability.Status != StatusAvailable {
		t.Fatalf("core.commerce must be available in stage 011: %+v", commerceCapability)
	}

	domainsCapability, ok := byID["core.domains"]
	if !ok || domainsCapability.Status != StatusAvailable {
		t.Fatalf("core.domains must be available in stage 006: %+v", domainsCapability)
	}

	backupCapability, ok := byID["core.backup"]
	if !ok || backupCapability.Status != StatusAvailable {
		t.Fatalf("core.backup must be available in stage 006B: %+v", backupCapability)
	}

	seoCapability, ok := byID["core.seo"]
	if !ok || seoCapability.Status != StatusAvailable {
		t.Fatalf("core.seo must be available in stage 006C: %+v", seoCapability)
	}

	analyticsCapability, ok := byID["core.analytics"]
	if !ok || analyticsCapability.Status != StatusAvailable {
		t.Fatalf("core.analytics must be available in stage 006D: %+v", analyticsCapability)
	}

	plannedIDs := []string{}
	for _, id := range plannedIDs {
		capability, ok := byID[id]
		if !ok {
			t.Fatalf("%s must be listed as planned", id)
		}
		if capability.Status == StatusAvailable {
			t.Fatalf("%s must not claim availability yet", id)
		}
		if capability.Reason == "" {
			t.Fatalf("%s must explain why it is not available", id)
		}
	}

	marketplace, ok := byID["core.marketplace"]
	if !ok || marketplace.Status != StatusUnavailable {
		t.Fatalf("marketplace must be explicitly unavailable: %+v", marketplace)
	}
}

func TestCatalogJSONIsStable(t *testing.T) {
	body, err := json.Marshal(Default())
	if err != nil {
		t.Fatal(err)
	}
	var decoded Catalog
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Capabilities) != len(Default().Capabilities) {
		t.Fatal("catalog lost capabilities in JSON round trip")
	}
}

func TestValidateRejectsBrokenCatalogs(t *testing.T) {
	cases := map[string]Catalog{
		"bad id": {CatalogVersion: "1", Capabilities: []Capability{{ID: "sites", Version: "1.0.0", Status: StatusAvailable, Description: "x"}}},
		"duplicate": {CatalogVersion: "1", Capabilities: []Capability{
			{ID: "core.a", Version: "1.0.0", Status: StatusAvailable, Description: "x"},
			{ID: "core.a", Version: "1.0.0", Status: StatusAvailable, Description: "x"},
		}},
		"bad version":            {CatalogVersion: "1", Capabilities: []Capability{{ID: "core.a", Version: "v1", Status: StatusAvailable, Description: "x"}}},
		"planned without reason": {CatalogVersion: "1", Capabilities: []Capability{{ID: "core.a", Version: "0.0.0", Status: StatusPlanned, Description: "x"}}},
		"bad status":             {CatalogVersion: "1", Capabilities: []Capability{{ID: "core.a", Version: "1.0.0", Status: "soon", Description: "x"}}},
		"bad action":             {CatalogVersion: "1", Capabilities: []Capability{{ID: "core.a", Version: "1.0.0", Status: StatusAvailable, Description: "x", Actions: []string{"not_namespaced"}}}},
	}
	for name, catalog := range cases {
		t.Run(name, func(t *testing.T) {
			if err := catalog.Validate(); err == nil {
				t.Fatalf("expected an error for %s", name)
			}
		})
	}
}
