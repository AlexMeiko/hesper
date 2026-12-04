package sqlsplit

import (
	"fmt"
	"strings"
	"testing"
)

func TestInspectDDL(t *testing.T) {
	tests := []struct {
		name         string
		dialect      Dialect
		sql          string
		wantScope    DDLScope
		wantVerb     string
		wantName     string
		wantDB       string
		wantSchema   string
		wantExtraDBs []string
		wantIsDropDB bool
		wantHasForce bool
	}{
		{
			name:         "pg_drop_database_unquoted_folds_ascii_lowercase",
			dialect:      DialectPostgres,
			sql:          "-- cleanup\nDROP DATABASE Blue_M2_2026;",
			wantScope:    DDLScopeDatabase,
			wantVerb:     "DROP",
			wantName:     "blue_m2_2026",
			wantIsDropDB: true,
		},
		{
			name:         "pg_drop_database_quoted_preserves_case_and_escaped_quotes",
			dialect:      DialectPostgres,
			sql:          `/* nested /* comment */ */ DROP DATABASE IF EXISTS "Blue""M2" WITH (FORCE);`,
			wantScope:    DDLScopeDatabase,
			wantVerb:     "DROP",
			wantName:     `Blue"M2`,
			wantIsDropDB: true,
			wantHasForce: true,
		},
		{
			name:         "pg_drop_database_quoted_unicode_is_exact",
			dialect:      DialectPostgres,
			sql:          `DROP DATABASE "Ärger_测试";`,
			wantScope:    DDLScopeDatabase,
			wantVerb:     "DROP",
			wantName:     "Ärger_测试",
			wantIsDropDB: true,
		},
		{
			name:         "pg_drop_database_shorthand_force_option",
			dialect:      DialectPostgres,
			sql:          `DROP DATABASE app_tmp (FORCE);`,
			wantScope:    DDLScopeDatabase,
			wantVerb:     "DROP",
			wantName:     "app_tmp",
			wantIsDropDB: true,
			wantHasForce: true,
		},
		{
			name:         "pg_drop_database_force_false_rejected_by_pg_grammar",
			dialect:      DialectPostgres,
			sql:          `DROP DATABASE app_tmp WITH (FORCE FALSE);`,
			wantScope:    DDLScopeDatabase,
			wantVerb:     "DROP",
			wantName:     "",
			wantIsDropDB: true,
			wantHasForce: false,
		},
		{
			name:         "mysql_drop_database_22_cjk_chars_66_bytes_is_valid",
			dialect:      DialectMySQL,
			sql:          "DROP DATABASE `一二三四五六七八九十一二三四五六七八九十一二`;",
			wantScope:    DDLScopeDatabase,
			wantVerb:     "DROP",
			wantName:     "一二三四五六七八九十一二三四五六七八九十一二",
			wantIsDropDB: true,
		},
		{
			name:         "mysql_drop_database_65_chars_rejected",
			dialect:      DialectMySQL,
			sql:          "DROP DATABASE `aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa`;",
			wantScope:    DDLScopeDatabase,
			wantVerb:     "DROP",
			wantName:     "",
			wantIsDropDB: true,
		},
		{
			name:         "pg_drop_database_unicode_escape_is_ambiguous_never_u",
			dialect:      DialectPostgres,
			sql:          `DROP DATABASE U&"foo\0062";`,
			wantScope:    DDLScopeDatabase,
			wantVerb:     "DROP",
			wantName:     "",
			wantIsDropDB: true,
		},
		{
			name:         "pg_drop_database_unicode_escape_with_uescape_is_ambiguous",
			dialect:      DialectPostgres,
			sql:          `DROP DATABASE u&"foo#0062" UESCAPE '#';`,
			wantScope:    DDLScopeDatabase,
			wantVerb:     "DROP",
			wantName:     "",
			wantIsDropDB: true,
		},
		{
			name:         "pg_drop_database_unquoted_non_ascii_is_ambiguous",
			dialect:      DialectPostgres,
			sql:          `DROP DATABASE Ärger;`,
			wantScope:    DDLScopeDatabase,
			wantVerb:     "DROP",
			wantName:     "",
			wantIsDropDB: true,
		},
		{
			name:         "pg_drop_database_unclosed_quote_is_ambiguous",
			dialect:      DialectPostgres,
			sql:          `DROP DATABASE "blue_m2`,
			wantScope:    DDLScopeDatabase,
			wantVerb:     "DROP",
			wantName:     "",
			wantIsDropDB: true,
		},
		{
			name:         "pg_drop_database_unexpected_trailing_token_is_ambiguous",
			dialect:      DialectPostgres,
			sql:          `DROP DATABASE foo bar;`,
			wantScope:    DDLScopeDatabase,
			wantVerb:     "DROP",
			wantName:     "",
			wantIsDropDB: true,
		},
		{
			name:         "pg_drop_database_unknown_option_is_ambiguous",
			dialect:      DialectPostgres,
			sql:          `DROP DATABASE foo WITH (FORCE 'false');`,
			wantScope:    DDLScopeDatabase,
			wantVerb:     "DROP",
			wantName:     "",
			wantIsDropDB: true,
		},
		{
			name:      "pg_create_database",
			dialect:   DialectPostgres,
			sql:       `CREATE DATABASE analytics_db OWNER postgres;`,
			wantScope: DDLScopeDatabase,
			wantVerb:  "CREATE",
			wantName:  "analytics_db",
		},
		{
			name:      "pg_create_schema",
			dialect:   DialectPostgres,
			sql:       `CREATE SCHEMA IF NOT EXISTS "Reporting";`,
			wantScope: DDLScopeSchema,
			wantVerb:  "CREATE",
			wantName:  "Reporting",
		},
		{
			name:       "pg_create_table_with_schema",
			dialect:    DialectPostgres,
			sql:        `CREATE UNLOGGED TABLE IF NOT EXISTS App.Orders (id int);`,
			wantScope:  DDLScopeObject,
			wantVerb:   "CREATE",
			wantName:   "orders",
			wantSchema: "app",
		},
		{
			name:      "pg_temp_table_ignored",
			dialect:   DialectPostgres,
			sql:       `CREATE TEMP TABLE scratch_tmp (id int);`,
			wantScope: DDLScopeNone,
		},
		{
			name:       "pg_materialized_view",
			dialect:    DialectPostgres,
			sql:        `DROP MATERIALIZED VIEW IF EXISTS public.mv_sales;`,
			wantScope:  DDLScopeObject,
			wantVerb:   "DROP",
			wantName:   "mv_sales",
			wantSchema: "public",
		},
		{
			name:         "mysql_drop_database_backtick",
			dialect:      DialectMySQL,
			sql:          "# drop old db\nDROP DATABASE IF EXISTS `Order_DB`;",
			wantScope:    DDLScopeDatabase,
			wantVerb:     "DROP",
			wantName:     "Order_DB",
			wantIsDropDB: true,
		},
		{
			name:         "mysql_drop_schema_is_database",
			dialect:      DialectMySQL,
			sql:          "DROP SCHEMA IF EXISTS shop_v2;",
			wantScope:    DDLScopeDatabase,
			wantVerb:     "DROP",
			wantName:     "shop_v2",
			wantIsDropDB: true,
		},
		{
			name:      "mysql_create_table_qualified_db",
			dialect:   DialectMySQL,
			sql:       "CREATE TABLE `billing`.`invoices` (id INT PRIMARY KEY);",
			wantScope: DDLScopeObject,
			wantVerb:  "CREATE",
			wantDB:    "billing",
			wantName:  "invoices",
		},
		{
			name:         "mysql_rename_table_cross_db_and_multi_pair",
			dialect:      DialectMySQL,
			sql:          "RENAME TABLE db1.old_users TO db2.users, `db3`.`t_a` TO `db4`.`t_b`;",
			wantScope:    DDLScopeObject,
			wantVerb:     "RENAME",
			wantDB:       "db1",
			wantName:     "old_users",
			wantExtraDBs: []string{"db2", "db3", "db4"},
		},
		{
			name:      "mysql_definer_view",
			dialect:   DialectMySQL,
			sql:       "CREATE ALGORITHM=UNDEFINED DEFINER=`root`@`localhost` SQL SECURITY DEFINER VIEW `sales`.`v_top` AS SELECT 1;",
			wantScope: DDLScopeObject,
			wantVerb:  "CREATE",
			wantDB:    "sales",
			wantName:  "v_top",
		},
		{
			name:      "sqlite_create_view_bracket_ident",
			dialect:   DialectSQLite,
			sql:       "CREATE VIEW IF NOT EXISTS [active users] AS SELECT 1;",
			wantScope: DDLScopeObject,
			wantVerb:  "CREATE",
			wantName:  "active users",
		},
		{
			name:      "non_ddl_select_ignored",
			dialect:   DialectPostgres,
			sql:       "SELECT * FROM pg_database;",
			wantScope: DDLScopeNone,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := InspectDDL(tc.sql, tc.dialect)
			if got.Scope != tc.wantScope {
				t.Fatalf("Scope = %q, want %q (got=%+v)", got.Scope, tc.wantScope, got)
			}
			if got.Verb != tc.wantVerb {
				t.Fatalf("Verb = %q, want %q", got.Verb, tc.wantVerb)
			}
			if got.TargetName != tc.wantName {
				t.Fatalf("TargetName = %q, want %q", got.TargetName, tc.wantName)
			}
			if got.TargetDB != tc.wantDB {
				t.Fatalf("TargetDB = %q, want %q", got.TargetDB, tc.wantDB)
			}
			if got.TargetSchema != tc.wantSchema {
				t.Fatalf("TargetSchema = %q, want %q", got.TargetSchema, tc.wantSchema)
			}
			if got.IsDropDB != tc.wantIsDropDB {
				t.Fatalf("IsDropDB = %v, want %v", got.IsDropDB, tc.wantIsDropDB)
			}
			if got.HasForce != tc.wantHasForce {
				t.Fatalf("HasForce = %v, want %v", got.HasForce, tc.wantHasForce)
			}
			if len(tc.wantExtraDBs) > 0 {
				if len(got.ExtraObjects) != len(tc.wantExtraDBs) {
					t.Fatalf("ExtraObjects = %+v, want DBs %v", got.ExtraObjects, tc.wantExtraDBs)
				}
				for i, wantDB := range tc.wantExtraDBs {
					if got.ExtraObjects[i].DB != wantDB {
						t.Fatalf("ExtraObjects[%d].DB = %q, want %q", i, got.ExtraObjects[i].DB, wantDB)
					}
				}
			}
		})
	}
}

func TestClassifyRollbackVsSavepoint(t *testing.T) {
	tests := []struct {
		sql     string
		dialect Dialect
		want    StatementKind
	}{
		{"ROLLBACK;", DialectPostgres, KindRollback},
		{"ROLLBACK WORK;", DialectPostgres, KindRollback},
		{"ROLLBACK TRANSACTION;", DialectPostgres, KindRollback},
		{"ROLLBACK TO sp1;", DialectPostgres, KindRollbackToSavepoint},
		{"ROLLBACK TO SAVEPOINT sp1;", DialectPostgres, KindRollbackToSavepoint},
		{"ROLLBACK WORK TO sp1;", DialectPostgres, KindRollbackToSavepoint},
		{"ROLLBACK TRANSACTION TO SAVEPOINT sp1;", DialectPostgres, KindRollbackToSavepoint},
		{"/* comment */ ROLLBACK TO SAVEPOINT s1;", DialectMySQL, KindRollbackToSavepoint},
		{"ROLLBACK TRANSACTION TO s1;", DialectSQLite, KindRollbackToSavepoint},
		{"ROLLBACK PREPARED 'gid_1';", DialectPostgres, KindOther},
	}

	for _, tc := range tests {
		got, _, _ := Classify(tc.sql, tc.dialect)
		if got != tc.want {
			t.Errorf("Classify(%q, %s) = %q, want %q", tc.sql, tc.dialect, got, tc.want)
		}
	}
}

func TestClassifyPGSchemaDDLTargets(t *testing.T) {
	tests := []struct {
		sql         string
		wantName    string
		wantExtra   []string
		wantCascade bool
	}{
		{"DROP SCHEMA analytics CASCADE;", "analytics", nil, true},
		{"DROP SCHEMA IF EXISTS s1, s2 CASCADE;", "s1", []string{"s2"}, true},
		{"DROP SCHEMA analytics RESTRICT;", "analytics", nil, false},
		{"CREATE SCHEMA IF NOT EXISTS analytics;", "analytics", nil, false},
		{"ALTER SCHEMA old_sch RENAME TO new_sch;", "old_sch", []string{"new_sch"}, false},
	}
	for _, tc := range tests {
		ddl := InspectDDL(tc.sql, DialectPostgres)
		if ddl.Scope != DDLScopeSchema {
			t.Fatalf("%q: Scope = %q, want %q", tc.sql, ddl.Scope, DDLScopeSchema)
		}
		if ddl.TargetName != tc.wantName {
			t.Fatalf("%q: TargetName = %q, want %q", tc.sql, ddl.TargetName, tc.wantName)
		}
		if ddl.HasCascade != tc.wantCascade {
			t.Fatalf("%q: HasCascade = %v, want %v", tc.sql, ddl.HasCascade, tc.wantCascade)
		}
		if len(ddl.ExtraObjects) != len(tc.wantExtra) {
			t.Fatalf("%q: ExtraObjects = %+v, want %v", tc.sql, ddl.ExtraObjects, tc.wantExtra)
		}
		for i, want := range tc.wantExtra {
			if ddl.ExtraObjects[i].Schema != want {
				t.Fatalf("%q: ExtraObjects[%d].Schema = %q, want %q", tc.sql, i, ddl.ExtraObjects[i].Schema, want)
			}
		}
	}
	if got := InspectDDL("DROP TABLE s1.t1 CASCADE;", DialectPostgres); !got.HasCascade {
		t.Fatalf("DROP TABLE ... CASCADE must set HasCascade=true, got %+v", got)
	}
	if got := InspectDDL("DROP TABLE s1.t1 RESTRICT;", DialectPostgres); got.HasCascade {
		t.Fatalf("DROP TABLE ... RESTRICT must keep HasCascade=false, got %+v", got)
	}

	// Long DROP TABLE / DROP SCHEMA statements exceeding the 128-token prefix cap must still detect CASCADE
	// (and full extra schema list) while ignoring commented or quoted "cascade".
	var tblTargets []string
	for i := 0; i < 50; i++ {
		tblTargets = append(tblTargets, fmt.Sprintf("s1.t_%d", i))
	}
	longDropTableCascade := "DROP TABLE " + strings.Join(tblTargets, ", ") + " CASCADE;"
	if got := InspectDDL(longDropTableCascade, DialectPostgres); !got.HasCascade {
		t.Fatalf("long DROP TABLE ... CASCADE (>128 tokens) must set HasCascade=true, got %+v", got)
	}
	longDropTableRestrict := "DROP TABLE " + strings.Join(tblTargets, ", ") + " /* CASCADE */ RESTRICT;"
	if got := InspectDDL(longDropTableRestrict, DialectPostgres); !got.HasCascade {
		t.Fatalf("truncated DROP TABLE modifier must conservatively set HasCascade=true, got %+v", got)
	}
	completeDropTableRestrict := "DROP TABLE " + strings.Join(tblTargets[:10], ", ") + " /* CASCADE */ RESTRICT;"
	if got := InspectDDL(completeDropTableRestrict, DialectPostgres); got.HasCascade {
		t.Fatalf("complete DROP TABLE ... /* CASCADE */ RESTRICT must keep HasCascade=false, got %+v", got)
	}

	var schTargets []string
	for i := 0; i < 80; i++ {
		schTargets = append(schTargets, fmt.Sprintf("sch_%d", i))
	}
	longDropSchemaCascade := "DROP SCHEMA " + strings.Join(schTargets, ", ") + " CASCADE;"
	if got := InspectDDL(longDropSchemaCascade, DialectPostgres); !got.HasCascade || got.TargetName != "sch_0" {
		t.Fatalf("long DROP SCHEMA ... CASCADE (>128 tokens): HasCascade=%v TargetName=%q, want true and sch_0", got.HasCascade, got.TargetName)
	}

	// PG Unicode-escaped identifiers (with optional UESCAPE) must be consumed completely so
	// subsequent comma-separated DROP targets are not missed.
	uniObj := InspectDDL(`DROP TABLE public.U&"ord\0065rs", archive.backlog RESTRICT;`, DialectPostgres)
	if uniObj.TargetSchema != "public" || uniObj.SchemaUnknown || uniObj.HasCascade {
		t.Fatalf("unicode object target should keep exact public schema without cascade: %+v", uniObj)
	}
	if len(uniObj.ExtraObjects) != 1 || uniObj.ExtraObjects[0].Schema != "archive" {
		t.Fatalf("expected archive in ExtraObjects after U& object ident, got %+v", uniObj.ExtraObjects)
	}

	uniEsc := InspectDDL(`DROP TABLE public.U&"ord!0065rs" UESCAPE '!', archive.backlog RESTRICT;`, DialectPostgres)
	if uniEsc.TargetSchema != "public" || len(uniEsc.ExtraObjects) != 1 || uniEsc.ExtraObjects[0].Schema != "archive" || uniEsc.HasCascade {
		t.Fatalf("expected UESCAPE target to continue parsing archive.backlog, got %+v", uniEsc)
	}

	uniSch := InspectDDL(`DROP TABLE U&"arch\0069ve".backlog, public.t1 RESTRICT;`, DialectPostgres)
	if !uniSch.SchemaUnknown || uniSch.TargetSchema != "" {
		t.Fatalf("unicode schema qualifier must fail closed to SchemaUnknown=true, got %+v", uniSch)
	}
	if len(uniSch.ExtraObjects) != 1 || uniSch.ExtraObjects[0].Schema != "public" {
		t.Fatalf("expected public in ExtraObjects after U& schema ident, got %+v", uniSch.ExtraObjects)
	}

	// PG Unicode-escaped DROP SCHEMA must NOT misreport "u" as TargetName and must continue parsing list.
	uniDropSch := InspectDDL(`DROP SCHEMA U&"arch\0069ve", s2 CASCADE;`, DialectPostgres)
	if uniDropSch.Scope != DDLScopeSchema || uniDropSch.TargetName != "" || !uniDropSch.HasCascade {
		t.Fatalf("unicode DROP SCHEMA must omit opaque TargetName (not 'u') and keep HasCascade=true, got %+v", uniDropSch)
	}
	if len(uniDropSch.ExtraObjects) != 1 || uniDropSch.ExtraObjects[0].Schema != "s2" {
		t.Fatalf("expected s2 in ExtraObjects after U& schema name, got %+v", uniDropSch.ExtraObjects)
	}

	uniDropSchEsc := InspectDDL(`DROP SCHEMA U&"arch!0069ve" UESCAPE '!', s2 RESTRICT;`, DialectPostgres)
	if uniDropSchEsc.Scope != DDLScopeSchema || uniDropSchEsc.TargetName != "" || uniDropSchEsc.HasCascade {
		t.Fatalf("unicode UESCAPE DROP SCHEMA RESTRICT unexpected result: %+v", uniDropSchEsc)
	}
	if len(uniDropSchEsc.ExtraObjects) != 1 || uniDropSchEsc.ExtraObjects[0].Schema != "s2" {
		t.Fatalf("expected s2 in ExtraObjects after U& UESCAPE schema name, got %+v", uniDropSchEsc.ExtraObjects)
	}

	// CodeRabbit r8 #5: 128-token prefix truncation ending on incomplete U& prefix must NOT emit schema "u",
	// while an ordinary complete schema named "u" preserves exact attribution.
	var truncSchemas []string
	for i := 1; i <= 62; i++ {
		truncSchemas = append(truncSchemas, fmt.Sprintf("s_%d", i))
	}
	truncSchemas = append(truncSchemas, `U&"arch\0069ve"`)
	truncDrop := InspectDDL("DROP SCHEMA "+strings.Join(truncSchemas, ", ")+" RESTRICT;", DialectPostgres)
	if truncDrop.Scope != DDLScopeSchema || truncDrop.TargetName != "s_1" || !truncDrop.HasCascade {
		t.Fatalf("truncated DROP SCHEMA ending in U& must keep conservative HasCascade=true, got %+v", truncDrop)
	}
	for _, extra := range truncDrop.ExtraObjects {
		if extra.Schema == "u" {
			t.Fatalf("truncated U& prefix MUST NOT emit false schema target 'u', got %+v", truncDrop.ExtraObjects)
		}
	}
	plainU := InspectDDL(`DROP SCHEMA u RESTRICT;`, DialectPostgres)
	if plainU.Scope != DDLScopeSchema || plainU.TargetName != "u" || plainU.HasCascade {
		t.Fatalf("ordinary schema named 'u' must keep exact TargetName='u', got %+v", plainU)
	}
	plainUList := InspectDDL(`DROP SCHEMA s1, u, s2 RESTRICT;`, DialectPostgres)
	if plainUList.Scope != DDLScopeSchema || plainUList.TargetName != "s1" || len(plainUList.ExtraObjects) != 2 ||
		plainUList.ExtraObjects[0].Schema != "u" || plainUList.ExtraObjects[1].Schema != "s2" {
		t.Fatalf("ordinary schema 'u' in list must keep exact ExtraObjects, got %+v", plainUList)
	}

	// CodeRabbit r8 #4 & r9 nitpick #1 / #3: HasTopLevelKeyword keeps '$' inside PG identifiers,
	// ignores dollar-quoted AS at depth 0, and ends PG '--' line comments at bare CR (\r).
	if !HasTopLevelKeyword(`CREATE TABLE report$tag$ AS SELECT set_config('search_path', 'public', false)`, DialectPostgres, "AS") {
		t.Fatalf("expected HasTopLevelKeyword to find AS after identifier report$tag$")
	}
	if !HasTopLevelKeyword(`CREATE TABLE report AS SELECT 1`, DialectPostgres, "AS") {
		t.Fatalf("expected HasTopLevelKeyword to find AS after identifier report")
	}
	if HasTopLevelKeyword(`SELECT $tag$ AS $tag$`, DialectPostgres, "AS") {
		t.Fatalf("expected HasTopLevelKeyword to ignore AS inside depth-0 tagged dollar-quoted string")
	}
	if HasTopLevelKeyword(`SELECT $$ AS $$`, DialectPostgres, "AS") {
		t.Fatalf("expected HasTopLevelKeyword to ignore AS inside depth-0 $$ dollar-quoted string")
	}
	if !HasTopLevelKeyword("CREATE TABLE report -- comment\rAS SELECT set_config('search_path', 'public', false)", DialectPostgres, "AS") {
		t.Fatalf("expected HasTopLevelKeyword to end PG line comment at bare CR and find AS")
	}
	crStmts := Split("SELECT 1 -- comment\r; SELECT 2", DialectPostgres)
	if len(crStmts) != 2 {
		t.Fatalf("expected PG Split to end line comment at bare CR and produce 2 statements, got %d (%+v)", len(crStmts), crStmts)
	}
	crDDL := InspectDDL("DROP TABLE -- comment\rarchive.orders RESTRICT;", DialectPostgres)
	if crDDL.Scope != DDLScopeObject || crDDL.TargetSchema != "archive" {
		t.Fatalf("expected PG InspectDDL to end line comment at bare CR and parse archive.orders, got %+v", crDDL)
	}

	// Long MySQL cross-DB DROP TABLE (>128 tokens) must preserve trailing database scopes.
	var mysqlTargets []string
	for i := 0; i < 40; i++ {
		mysqlTargets = append(mysqlTargets, fmt.Sprintf("live_db.t_%d", i))
	}
	mysqlTargets = append(mysqlTargets, "archive.old_orders")
	longMySQLDrop := "DROP TABLE " + strings.Join(mysqlTargets, ", ") + ";"
	gotMy := InspectDDL(longMySQLDrop, DialectMySQL)
	if gotMy.Scope != DDLScopeObject || gotMy.TargetDB != "live_db" {
		t.Fatalf("long MySQL DROP expected TargetDB=live_db, got %+v", gotMy)
	}
	foundArchive := false
	for _, extra := range gotMy.ExtraObjects {
		if extra.DB == "archive" {
			foundArchive = true
			break
		}
	}
	if !foundArchive {
		t.Fatalf("long MySQL DROP (>128 tokens) MUST preserve trailing archive DB in ExtraObjects, got %+v", gotMy.ExtraObjects)
	}
}

func TestExtractSavepointAction(t *testing.T) {
	tests := []struct {
		sql        string
		dialect    Dialect
		wantAction SavepointAction
		wantName   string
	}{
		{"SAVEPOINT sp1;", DialectPostgres, SavepointCreate, "sp1"},
		{"SAVEPOINT SP1;", DialectPostgres, SavepointCreate, "sp1"},
		{`SAVEPOINT "SpMixed";`, DialectPostgres, SavepointCreate, "SpMixed"},
		{"RELEASE SAVEPOINT sp1;", DialectPostgres, SavepointRelease, "sp1"},
		{"RELEASE sp1;", DialectPostgres, SavepointRelease, "sp1"},
		{"ROLLBACK TO SAVEPOINT sp1;", DialectPostgres, SavepointRollbackTo, "sp1"},
		{"ROLLBACK WORK TO sp1;", DialectPostgres, SavepointRollbackTo, "sp1"},
		{"ROLLBACK TRANSACTION TO SAVEPOINT SP1;", DialectPostgres, SavepointRollbackTo, "sp1"},
		{"ROLLBACK;", DialectPostgres, SavepointNone, ""},
		{"SAVEPOINT 'sp1';", DialectSQLite, SavepointCreate, "sp1"},
		{"SAVEPOINT 'Sp''Quoted';", DialectSQLite, SavepointCreate, "sp'quoted"},
		{"RELEASE 'sp1';", DialectSQLite, SavepointRelease, "sp1"},
		{"RELEASE SAVEPOINT 'Sp''Quoted';", DialectSQLite, SavepointRelease, "sp'quoted"},
		{"ROLLBACK TO 'sp1';", DialectSQLite, SavepointRollbackTo, "sp1"},
		{"ROLLBACK TRANSACTION TO SAVEPOINT 'Sp''Quoted';", DialectSQLite, SavepointRollbackTo, "sp'quoted"},
		{"SAVEPOINT '';", DialectSQLite, SavepointCreate, ""},
		{"RELEASE '';", DialectSQLite, SavepointRelease, ""},
		{"ROLLBACK TO '';", DialectSQLite, SavepointRollbackTo, ""},
		{`SAVEPOINT "";`, DialectSQLite, SavepointCreate, ""},
		{"SAVEPOINT 'Ä';", DialectSQLite, SavepointCreate, "Ä"},
		{"SAVEPOINT 'ä';", DialectSQLite, SavepointCreate, "ä"},
		{"RELEASE 'Ä';", DialectSQLite, SavepointRelease, "Ä"},
		{"RELEASE 'ä';", DialectSQLite, SavepointRelease, "ä"},
		{"SAVEPOINT 'SpASCII';", DialectSQLite, SavepointCreate, "spascii"},
		{"SAVEPOINT 'sp1';", DialectPostgres, SavepointNone, ""},
		{"SAVEPOINT 'sp1';", DialectMySQL, SavepointNone, ""},
		{`SAVEPOINT "";`, DialectPostgres, SavepointNone, ""},
	}
	for _, tc := range tests {
		act, name := ExtractSavepointAction(tc.sql, tc.dialect)
		if act != tc.wantAction || name != tc.wantName {
			t.Fatalf("ExtractSavepointAction(%q) = (%q, %q), want (%q, %q)", tc.sql, act, name, tc.wantAction, tc.wantName)
		}
	}
}
