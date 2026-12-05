package postgres

import (
	"testing"

	"hesper/internal/dto"
)

func TestDecodePGFKAction(t *testing.T) {
	cases := map[string]string{
		"a": "NO ACTION",
		"r": "RESTRICT",
		"c": "CASCADE",
		"n": "SET NULL",
		"d": "SET DEFAULT",
		"":  "NO ACTION",
	}
	for code, want := range cases {
		if got := decodePGFKAction(code); got != want {
			t.Errorf("decodePGFKAction(%q) = %q, want %q", code, got, want)
		}
	}
}

func TestFormatPGDeferrable(t *testing.T) {
	if got := formatPGDeferrable(false, false); got != "" {
		t.Errorf("formatPGDeferrable(false, false) = %q, want empty", got)
	}
	if got := formatPGDeferrable(false, true); got != "" {
		t.Errorf("formatPGDeferrable(false, true) = %q, want empty", got)
	}
	if got := formatPGDeferrable(true, false); got != "DEFERRABLE INITIALLY IMMEDIATE" {
		t.Errorf("formatPGDeferrable(true, false) = %q, want DEFERRABLE INITIALLY IMMEDIATE", got)
	}
	if got := formatPGDeferrable(true, true); got != "DEFERRABLE INITIALLY DEFERRED" {
		t.Errorf("formatPGDeferrable(true, true) = %q, want DEFERRABLE INITIALLY DEFERRED", got)
	}
}

func TestFormatPGFKModifierAndDelSetCols(t *testing.T) {
	if got := formatPGFKModifier(true); got != "" {
		t.Errorf("formatPGFKModifier(true) = %q, want empty", got)
	}
	if got := formatPGFKModifier(false); got != "NOT VALID" {
		t.Errorf("formatPGFKModifier(false) = %q, want NOT VALID", got)
	}

	attMap := map[int16]string{1: "tenant_id", 2: "parent_id", 3: "sub_id"}
	if got := mapPGAttNumsToNames(nil, attMap); got != nil {
		t.Errorf("expected nil for empty attNums, got %v", got)
	}
	got := mapPGAttNumsToNames([]int16{3, 2}, attMap)
	if len(got) != 2 || got[0] != "sub_id" || got[1] != "parent_id" {
		t.Errorf("mapPGAttNumsToNames([3,2]) = %v, want [sub_id parent_id]", got)
	}
}

func TestDecodePGTriggerType(t *testing.T) {
	tests := []struct {
		tgType     int16
		wantTiming string
		wantEvent  string
	}{
		{tgType: 2 | 4, wantTiming: "BEFORE", wantEvent: "INSERT"},
		{tgType: 16 | 8, wantTiming: "AFTER", wantEvent: "DELETE OR UPDATE"},
		{tgType: 64 | 4 | 16, wantTiming: "INSTEAD OF", wantEvent: "INSERT OR UPDATE"},
		{tgType: 32, wantTiming: "AFTER", wantEvent: "TRUNCATE"},
	}
	for _, tc := range tests {
		timing, event := decodePGTriggerType(tc.tgType)
		if timing != tc.wantTiming || event != tc.wantEvent {
			t.Errorf("decodePGTriggerType(%d) = (%q, %q), want (%q, %q)", tc.tgType, timing, event, tc.wantTiming, tc.wantEvent)
		}
	}
}

func TestExtractPGCheckExpression(t *testing.T) {
	tests := []struct {
		in       string
		wantExpr string
		wantMod  string
	}{
		{"CHECK ((price >= 0))", "(price >= 0)", ""},
		{"CHECK (qty > 0)", "qty > 0", ""},
		{"CHECK ((a > 0) AND (b > 0))", "(a > 0) AND (b > 0)", ""},
		{"CHECK (status <> ')')", "status <> ')'", ""},
		{"CHECK ((\"col\" > 0))", "(\"col\" > 0)", ""},
		{"CHECK ((price >= 0)) NOT VALID", "(price >= 0)", "NOT VALID"},
		{"CHECK ((price >= 0)) NO INHERIT", "(price >= 0)", "NO INHERIT"},
		{"CHECK ((status <> 'NOT VALID')) NO INHERIT NOT VALID", "(status <> 'NOT VALID')", "NO INHERIT NOT VALID"},
	}
	for _, tc := range tests {
		gotExpr, gotMod := extractPGCheckDefinition(tc.in)
		if gotExpr != tc.wantExpr || gotMod != tc.wantMod {
			t.Errorf("extractPGCheckDefinition(%q) = (%q, %q), want (%q, %q)", tc.in, gotExpr, gotMod, tc.wantExpr, tc.wantMod)
		}
	}
}

func TestDecodePGTriggerStatus(t *testing.T) {
	cases := map[string]string{
		"O": "ENABLED",
		"D": "DISABLED",
		"R": "REPLICA",
		"A": "ALWAYS",
	}
	for code, want := range cases {
		if got := decodePGTriggerStatus(code); got != want {
			t.Errorf("decodePGTriggerStatus(%q) = %q, want %q", code, got, want)
		}
	}
}

func TestComputePGDesignFingerprint_IncludesOIDAndRelFileNode(t *testing.T) {
	spec := &dto.TableDesignSpec{
		Dialect:  dto.EnginePostgres,
		Database: "appdb",
		Schema:   "public",
		Table:    "orders",
		Engine:   "heap",
		TableIdentity: &dto.TableIdentity{
			DatabaseOID: 16384,
			SchemaOID:   2200,
			RelationOID: 40001,
		},
		Columns: []dto.DesignerColumn{
			{OriginalName: "id", Name: "id", DataType: "bigint", PrimaryKey: true, PrimaryKeyOrdinal: 1, IdentityKind: "by_default", AutoIncrement: true},
		},
		Indexes:     []dto.DesignerIndex{},
		ForeignKeys: []dto.DesignerForeignKey{},
		Checks:      []dto.DesignerCheck{},
	}

	fp1 := computePGDesignFingerprint(spec, 50001)
	fp2 := computePGDesignFingerprint(spec, 50001)
	if len(fp1) != 64 || fp1 != fp2 {
		t.Fatalf("expected stable 64-char sha256 fingerprint, got %q / %q", fp1, fp2)
	}

	// Changing relfilenode (e.g. VACUUM FULL / TRUNCATE / table rewrite) must change fingerprint!
	fpRelFileChanged := computePGDesignFingerprint(spec, 50002)
	if fpRelFileChanged == fp1 {
		t.Fatalf("expected fingerprint to change when relfilenode changes")
	}

	// Drop-and-recreate under same name (different RelationOID) must change fingerprint!
	specRecreated := *spec
	specRecreated.TableIdentity = &dto.TableIdentity{
		DatabaseOID: 16384,
		SchemaOID:   2200,
		RelationOID: 40009,
	}
	fpOIDChanged := computePGDesignFingerprint(&specRecreated, 50001)
	if fpOIDChanged == fp1 {
		t.Fatalf("expected fingerprint to change when RelationOID changes")
	}
}
