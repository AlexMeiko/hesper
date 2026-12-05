package mysql

import (
	"database/sql"
	"testing"

	"hesper/internal/dto"
)

func TestNormalizeMySQLDefaultExpr(t *testing.T) {
	strVal := func(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
	nullVal := sql.NullString{Valid: false}

	tests := []struct {
		name               string
		engine             dto.EngineType
		dataType           string
		colDef             sql.NullString
		extra              string
		nullable           bool
		noBackslashEscapes bool
		wantNil            bool
		want               string
	}{
		{
			name:     "mysql_null_default",
			engine:   dto.EngineMySQL,
			dataType: "varchar",
			colDef:   nullVal,
			nullable: true,
			wantNil:  true,
		},
		{
			name:     "mysql_string_default",
			engine:   dto.EngineMySQL,
			dataType: "varchar",
			colDef:   strVal("active"),
			nullable: false,
			want:     "'active'",
		},
		{
			name:     "mysql_empty_string_default",
			engine:   dto.EngineMySQL,
			dataType: "varchar",
			colDef:   strVal(""),
			nullable: false,
			want:     "''",
		},
		{
			name:     "mysql_string_with_quote",
			engine:   dto.EngineMySQL,
			dataType: "varchar",
			colDef:   strVal("O'Brien"),
			nullable: false,
			want:     "'O''Brien'",
		},
		{
			name:               "mysql_string_with_backslash_default_sql_mode",
			engine:             dto.EngineMySQL,
			dataType:           "varchar",
			colDef:             strVal(`a\b\`),
			nullable:           false,
			noBackslashEscapes: false,
			want:               `'a\\b\\'`,
		},
		{
			name:               "mysql_string_with_backslash_no_backslash_escapes",
			engine:             dto.EngineMySQL,
			dataType:           "varchar",
			colDef:             strVal(`a\b\`),
			nullable:           false,
			noBackslashEscapes: true,
			want:               `'a\b\'`,
		},
		{
			name:     "mysql_int_default",
			engine:   dto.EngineMySQL,
			dataType: "int",
			colDef:   strVal("42"),
			nullable: false,
			want:     "42",
		},
		{
			name:     "mysql_current_timestamp",
			engine:   dto.EngineMySQL,
			dataType: "timestamp",
			colDef:   strVal("CURRENT_TIMESTAMP"),
			extra:    "DEFAULT_GENERATED",
			nullable: false,
			want:     "CURRENT_TIMESTAMP",
		},
		{
			name:     "mysql_expression_default",
			engine:   dto.EngineMySQL,
			dataType: "varchar",
			colDef:   strVal("uuid()"),
			extra:    "DEFAULT_GENERATED",
			nullable: false,
			want:     "(uuid())",
		},
		{
			name:     "mysql_expression_already_balanced_outer_parens",
			engine:   dto.EngineMySQL,
			dataType: "varchar",
			colDef:   strVal("(uuid())"),
			extra:    "DEFAULT_GENERATED",
			nullable: false,
			want:     "(uuid())",
		},
		{
			name:     "mysql_expression_split_parens_needs_outer_wrap",
			engine:   dto.EngineMySQL,
			dataType: "int",
			colDef:   strVal("(1) + (2)"),
			extra:    "DEFAULT_GENERATED",
			nullable: false,
			want:     "((1) + (2))",
		},
		{
			name:     "mariadb_implicit_null_default",
			engine:   dto.EngineMariaDB,
			dataType: "varchar",
			colDef:   strVal("NULL"),
			nullable: true,
			wantNil:  true,
		},
		{
			name:     "mariadb_quoted_string_default",
			engine:   dto.EngineMariaDB,
			dataType: "varchar",
			colDef:   strVal("'active'"),
			nullable: false,
			want:     "'active'",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeMySQLDefaultExpr(tc.engine, tc.dataType, tc.colDef, tc.extra, tc.nullable, tc.noBackslashEscapes)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("expected nil, got %q", *got)
				}
				return
			}
			if got == nil {
				t.Fatalf("expected %q, got nil", tc.want)
			}
			if *got != tc.want {
				t.Fatalf("expected %q, got %q", tc.want, *got)
			}
		})
	}
}

func TestHasMySQLNoBackslashEscapes(t *testing.T) {
	if !hasMySQLNoBackslashEscapes("STRICT_TRANS_TABLES,NO_BACKSLASH_ESCAPES,NO_ENGINE_SUBSTITUTION") {
		t.Fatalf("expected true when NO_BACKSLASH_ESCAPES is present")
	}
	if !hasMySQLNoBackslashEscapes("no_backslash_escapes") {
		t.Fatalf("expected case-insensitive match")
	}
	if hasMySQLNoBackslashEscapes("STRICT_TRANS_TABLES,NO_ENGINE_SUBSTITUTION") {
		t.Fatalf("expected false when NO_BACKSLASH_ESCAPES is absent")
	}
	if hasMySQLNoBackslashEscapes("") {
		t.Fatalf("expected false for empty sql_mode")
	}
}

func TestStripBalancedOuterParens(t *testing.T) {
	cases := map[string]string{
		"(`price` >= 0)":                   "`price` >= 0",
		"((`price` >= 0))":                 "(`price` >= 0)",
		"(`a` > 0) and (`b` > 0)":          "(`a` > 0) and (`b` > 0)",
		"(`label` <> ')')":                 "`label` <> ')'",
		"price >= 0":                       "price >= 0",
		"(`a` = '(') and (`b` = ')')":      "(`a` = '(') and (`b` = ')')",
	}
	for in, want := range cases {
		if got := stripBalancedOuterParens(in); got != want {
			t.Errorf("stripBalancedOuterParens(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestComputeMySQLDesignFingerprint_DeterministicAndSensitive(t *testing.T) {
	def0 := "0"
	base := &dto.TableDesignSpec{
		Dialect:        dto.EngineMySQL,
		Database:       "app",
		Table:          "orders",
		Engine:         "InnoDB",
		Charset:        "utf8mb4",
		Collation:      "utf8mb4_0900_ai_ci",
		Comment:        "orders table",
		CreateTableSQL: "CREATE TABLE `orders` (`id` bigint NOT NULL, PRIMARY KEY (`id`));",
		Columns: []dto.DesignerColumn{
			{OriginalName: "id", Name: "id", DataType: "bigint", PrimaryKey: true, PrimaryKeyOrdinal: 1, DefaultExpr: &def0},
		},
		Indexes:     []dto.DesignerIndex{{OriginalName: "PRIMARY", Name: "PRIMARY", Unique: true, IsPrimary: true, Columns: []string{"id"}}},
		ForeignKeys: []dto.DesignerForeignKey{},
		Checks:      []dto.DesignerCheck{{OriginalName: "chk_id", Name: "chk_id", Expression: "`id` >= 0"}},
	}

	fp1 := computeMySQLDesignFingerprint(base)
	fp2 := computeMySQLDesignFingerprint(base)
	if len(fp1) != 64 || fp1 != fp2 {
		t.Fatalf("expected stable 64-char sha256 fingerprint, got %q / %q", fp1, fp2)
	}

	modified := *base
	modified.Comment = "updated comment"
	fp3 := computeMySQLDesignFingerprint(&modified)
	if fp3 == fp1 {
		t.Fatalf("expected fingerprint to change when table comment changes")
	}

	// Volatile AUTO_INCREMENT=N table option changes from live INSERTs must NOT invalidate fingerprint.
	withAutoInc1 := *base
	withAutoInc1.CreateTableSQL = "CREATE TABLE `orders` (`id` bigint NOT NULL AUTO_INCREMENT, PRIMARY KEY (`id`)) ENGINE=InnoDB AUTO_INCREMENT=10 DEFAULT CHARSET=utf8mb4;"
	withAutoInc2 := *base
	withAutoInc2.CreateTableSQL = "CREATE TABLE `orders` (`id` bigint NOT NULL AUTO_INCREMENT, PRIMARY KEY (`id`)) ENGINE=InnoDB AUTO_INCREMENT=99999 DEFAULT CHARSET=utf8mb4;"
	withoutAutoInc := *base
	withoutAutoInc.CreateTableSQL = "CREATE TABLE `orders` (`id` bigint NOT NULL AUTO_INCREMENT, PRIMARY KEY (`id`)) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;"
	fpA1 := computeMySQLDesignFingerprint(&withAutoInc1)
	fpA2 := computeMySQLDesignFingerprint(&withAutoInc2)
	fpA0 := computeMySQLDesignFingerprint(&withoutAutoInc)
	if fpA1 != fpA2 || fpA1 != fpA0 {
		t.Fatalf("expected AUTO_INCREMENT=N invariance: %s vs %s vs %s", fpA1, fpA2, fpA0)
	}

	// Quoted COMMENT containing AUTO_INCREMENT=N MUST still affect fingerprint!
	commentA := *base
	commentA.CreateTableSQL = "CREATE TABLE `orders` (`id` bigint NOT NULL, PRIMARY KEY (`id`)) ENGINE=InnoDB COMMENT='AUTO_INCREMENT=1';"
	commentB := *base
	commentB.CreateTableSQL = "CREATE TABLE `orders` (`id` bigint NOT NULL, PRIMARY KEY (`id`)) ENGINE=InnoDB COMMENT='AUTO_INCREMENT=2';"
	if computeMySQLDesignFingerprint(&commentA) == computeMySQLDesignFingerprint(&commentB) {
		t.Fatalf("expected quoted COMMENT text containing AUTO_INCREMENT=N to remain hashed")
	}
}

func TestExtractMySQLOnUpdateExpr(t *testing.T) {
	cases := map[string]string{
		"DEFAULT_GENERATED on update CURRENT_TIMESTAMP":    "CURRENT_TIMESTAMP",
		"on update CURRENT_TIMESTAMP(6)":                   "CURRENT_TIMESTAMP(6)",
		"DEFAULT_GENERATED ON UPDATE CURRENT_TIMESTAMP(3)": "CURRENT_TIMESTAMP(3)",
		"on update current_timestamp()":                    "current_timestamp()",
		"on update current_timestamp(6)":                   "current_timestamp(6)",
		"auto_increment":                                   "",
		"DEFAULT_GENERATED":                                "",
		"":                                                 "",
	}
	for extra, want := range cases {
		if got := extractMySQLOnUpdateExpr(extra); got != want {
			t.Errorf("extractMySQLOnUpdateExpr(%q) = %q, want %q", extra, got, want)
		}
	}
}
