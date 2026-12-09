package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The adaptation reviewer's renderer tests (tools/adaptation-review,
// tests/test_expression_render.py) check that every function shape of this
// catalogue round-trips through the compact expression text. They read a
// copy of the exported catalogue; this test keeps that copy identical to
// what the contract exports. Regenerate it after a catalogue change with
// ADAPTATION_UPDATE_CATALOG_FIXTURE=1 go test ./cmd/adaptation-contract.
const catalogFixture = "../../tools/adaptation-review/tests/fixtures/rule_function_catalog.json"

func TestReviewerCatalogFixtureMatchesExportedCatalog(t *testing.T) {
	catalog, err := canonicalFunctionCatalog()
	if err != nil {
		t.Fatal(err)
	}
	exported, err := json.MarshalIndent(catalog, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	exported = append(exported, '\n')
	path := filepath.FromSlash(catalogFixture)
	if os.Getenv("ADAPTATION_UPDATE_CATALOG_FIXTURE") == "1" {
		if err := os.WriteFile(path, exported, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", catalogFixture, err)
	}
	if !bytes.Equal(stored, exported) {
		t.Fatalf("%s differs from the exported rule-function catalogue; regenerate it with ADAPTATION_UPDATE_CATALOG_FIXTURE=1", catalogFixture)
	}
}
