package cel_test

import (
	"errors"
	"testing"
	"time"

	"github.com/openfoundry/runtime/cel"
	"github.com/openfoundry/runtime/spi"
)

func TestEval_IntegerComparison(t *testing.T) {
	vars := map[string]any{"params": map[string]any{"quantity": 3}}
	got, err := cel.Eval("params.quantity > 0", vars)
	if err != nil {
		t.Fatalf("Eval err = %v, want nil", err)
	}
	if got != true {
		t.Fatalf("params.quantity > 0 = %v, want true", got)
	}

	got, err = cel.Eval("params.quantity == 3", vars)
	if err != nil {
		t.Fatalf("Eval err = %v, want nil", err)
	}
	if got != true {
		t.Fatalf("params.quantity == 3 = %v, want true", got)
	}
}

func TestEval_IllegalCELIsErrCelEval(t *testing.T) {
	_, err := cel.Eval("this is not valid CEL !!!", map[string]any{})
	if err == nil {
		t.Fatal("Eval illegal CEL err = nil, want ErrCelEval")
	}
	if !errors.Is(err, spi.ErrCelEval) {
		t.Errorf("Eval illegal CEL err = %v, want errors.Is ErrCelEval", err)
	}
	if errors.Is(err, spi.ErrPreconditionFailed) {
		t.Errorf("illegal CEL must not be ErrPreconditionFailed")
	}
}

func TestEval_SystemFieldAlias(t *testing.T) {
	book := spi.OntologyObject{
		spi.FieldID:       "b-1",
		spi.FieldTenantID: "t-1",
		"title":           "Three Body",
	}
	got, err := cel.Eval(`book.id == "b-1" && !has(book._tenantId)`, map[string]any{"book": book})
	if err != nil {
		t.Fatalf("Eval err = %v, want nil", err)
	}
	if got != true {
		t.Fatalf("alias/hide = %v, want true", got)
	}
}

func TestEval_NullFieldStaysNull(t *testing.T) {
	vars := map[string]any{
		"patient": map[string]any{
			"status":      "ACTIVE",
			"currentWard": nil,
		},
	}
	got, err := cel.Eval(`patient.currentWard != null && patient.currentWard.name == "Ward A"`, vars)
	if err != nil {
		t.Fatalf("Eval err = %v, want nil", err)
	}
	if got != false {
		t.Fatalf("null guard = %v, want false", got)
	}
}

func TestEval_NowPlusDuration(t *testing.T) {
	now := time.Date(2026, 11, 5, 8, 0, 0, 0, time.UTC)
	got, err := cel.Eval(`now + duration("PT2H")`, map[string]any{"now": now})
	if err != nil {
		t.Fatalf("Eval err = %v, want nil", err)
	}
	ts, ok := got.(time.Time)
	if !ok {
		t.Fatalf("result type = %T, want time.Time", got)
	}
	if !ts.Equal(now.Add(2 * time.Hour)) {
		t.Fatalf("timestamp = %s, want %s", ts, now.Add(2*time.Hour))
	}
}

func TestEval_DurationValue(t *testing.T) {
	got, err := cel.Eval(`duration("PT30M")`, nil)
	if err != nil {
		t.Fatalf("Eval err = %v, want nil", err)
	}
	if got != 30*time.Minute {
		t.Fatalf("duration = %v, want 30m", got)
	}
}

func TestEval_RFC3339StringStaysString(t *testing.T) {
	created := "2026-11-05T00:00:00Z"
	got, err := cel.Eval("created", map[string]any{"created": created})
	if err != nil {
		t.Fatalf("Eval err = %v, want nil", err)
	}
	if got != created {
		t.Fatalf("created = %v, want %s", got, created)
	}
}

func TestEval_TimeFieldStaysTimestamp(t *testing.T) {
	since := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	got, err := cel.Eval("book.since", map[string]any{
		"book": map[string]any{"since": since},
	})
	if err != nil {
		t.Fatalf("Eval err = %v, want nil", err)
	}
	ts, ok := got.(time.Time)
	if !ok {
		t.Fatalf("result type = %T, want time.Time", got)
	}
	if !ts.Equal(since) {
		t.Fatalf("since = %s, want %s", ts, since)
	}
}

func TestEval_HasRole(t *testing.T) {
	vars := map[string]any{
		"actor": map[string]any{
			"id":    "user-001",
			"roles": []string{"procurement_manager", "viewer"},
		},
	}
	got, err := cel.Eval(`actor.hasRole("procurement_manager")`, vars)
	if err != nil {
		t.Fatalf("Eval hasRole(present) err = %v, want nil", err)
	}
	if got != true {
		t.Fatalf("hasRole(present) = %v, want true", got)
	}
	got, err = cel.Eval(`actor.hasRole("supply_chain_admin")`, vars)
	if err != nil {
		t.Fatalf("Eval hasRole(absent) err = %v, want nil", err)
	}
	if got != false {
		t.Fatalf("hasRole(absent) = %v, want false", got)
	}
	if errors.Is(err, spi.ErrCelEval) {
		t.Fatal("false role must not be ErrCelEval")
	}
}

func TestEval_HasPermission(t *testing.T) {
	vars := map[string]any{
		"actor": map[string]any{
			"permissions": []any{
				map[string]any{"permission": "read", "resource": "patient"},
			},
		},
	}
	got, err := cel.Eval(`actor.hasPermission("read", "patient")`, vars)
	if err != nil {
		t.Fatalf("Eval err = %v, want nil", err)
	}
	if got != true {
		t.Fatalf("hasPermission(read) = %v, want true", got)
	}
	got, err = cel.Eval(`actor.hasPermission("write", "patient")`, vars)
	if err != nil {
		t.Fatalf("Eval err = %v, want nil", err)
	}
	if got != false {
		t.Fatalf("hasPermission(write) = %v, want false", got)
	}
}

func TestEval_Links(t *testing.T) {
	vars := map[string]any{
		"patient": map[string]any{
			"_id": "patient-001",
			"_links": map[string]any{
				"AdmittedTo": []any{
					map[string]any{"target": "ward-1"},
					map[string]any{"target": "ward-2"},
				},
				"Pinned": "once",
			},
		},
	}
	got, err := cel.Eval(`has_link(patient, "AdmittedTo")`, vars)
	if err != nil {
		t.Fatalf("has_link err = %v", err)
	}
	if got != true {
		t.Fatalf("has_link(AdmittedTo) = %v, want true", got)
	}
	got, err = cel.Eval(`has_link(patient, "OccupiesBed")`, vars)
	if err != nil {
		t.Fatalf("has_link missing err = %v", err)
	}
	if got != false {
		t.Fatalf("has_link(OccupiesBed) = %v, want false", got)
	}
	got, err = cel.Eval(`count_links(patient, "AdmittedTo")`, vars)
	if err != nil {
		t.Fatalf("count_links err = %v", err)
	}
	if got != int64(2) {
		t.Fatalf("count_links(AdmittedTo) = %v, want 2", got)
	}
	got, err = cel.Eval(`count_links(patient, "Pinned")`, vars)
	if err != nil {
		t.Fatalf("count_links scalar err = %v", err)
	}
	if got != int64(1) {
		t.Fatalf("count_links(Pinned) = %v, want 1", got)
	}
	got, err = cel.Eval(`count_links(patient, "OccupiesBed")`, vars)
	if err != nil {
		t.Fatalf("count_links missing err = %v", err)
	}
	if got != int64(0) {
		t.Fatalf("count_links(OccupiesBed) = %v, want 0", got)
	}
}

func TestEval_ValidateJsonSchema(t *testing.T) {
	bad, err := cel.Eval(
		`validateJsonSchema(params.value, params.schema)`,
		map[string]any{"params": map[string]any{
			"value":  3,
			"schema": `{"type":"string"}`,
		}},
	)
	if err != nil {
		t.Fatalf("inline schema err = %v", err)
	}
	if bad != false {
		t.Fatalf("inline mismatch = %v, want false", bad)
	}

	ok, err := cel.Eval(
		`validateJsonSchema(params.value, params.schema)`,
		map[string]any{"params": map[string]any{
			"value":  "book",
			"schema": "urn:json-schema:library/book",
		}},
	)
	if err != nil {
		t.Fatalf("uri schema err = %v", err)
	}
	if ok != true {
		t.Fatalf("uri schema = %v, want true", ok)
	}
}
