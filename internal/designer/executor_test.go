package designer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

// mockDesignerConn provides deterministic fault injection for five-state MigrationExecutor unit tests.
type mockDesignerConn struct {
	dialect       dto.EngineType
	liveSpec      *dto.TableDesignSpec
	inspectHook   func(call int) (*dto.TableDesignSpec, error)
	inspectCalls  int
	inspectErr    error
	execLog       []string
	oracleDDLLog  []string
	queryLog      []string
	writeSent     bool
	partialResp   bool
	closed        bool
	execHook      func(idx int, sql string) (driver.ExecFact, bool, bool, error)
	oracleDDLHook func(idx int, sql string) (bool, bool, error)
	queryHook     func(sql string) ([][]dto.CellValue, error)
}

func (c *mockDesignerConn) Ping(context.Context) error { return nil }
func (c *mockDesignerConn) Close() error {
	c.closed = true
	return nil
}
func (c *mockDesignerConn) ServerFact(context.Context) (driver.ServerFact, error) {
	return driver.ServerFact{DetectedType: c.dialect, ServerVersion: "mock-1.0"}, nil
}
func (c *mockDesignerConn) Capabilities(string) dto.Capabilities { return dto.Capabilities{} }
func (c *mockDesignerConn) Dialect() dto.EngineType              { return c.dialect }
func (c *mockDesignerConn) WriteSent() bool                      { return c.writeSent }
func (c *mockDesignerConn) WriteSentWithoutResponse() bool       { return c.writeSent && !c.partialResp }
func (c *mockDesignerConn) ResetWireTracker() {
	c.writeSent = false
	c.partialResp = false
}
func (c *mockDesignerConn) ClassifyError(err error, _ bool) *dto.AppError {
	if err == nil {
		return nil
	}
	var ae *dto.AppError
	if errors.As(err, &ae) {
		return ae
	}
	msg := err.Error()
	if strings.Contains(msg, "EOF") || strings.Contains(msg, "i/o timeout") {
		return dto.NewAppError(dto.ErrSessionLost, "connection dropped", msg)
	}
	return dto.NewAppError(dto.ErrInternal, msg, msg)
}

func (c *mockDesignerConn) InspectTableDesign(_ context.Context, _, _, _ string) (*dto.TableDesignSpec, error) {
	call := c.inspectCalls
	c.inspectCalls++
	if c.inspectHook != nil {
		return c.inspectHook(call)
	}
	if c.inspectErr != nil {
		return nil, c.inspectErr
	}
	return c.liveSpec, nil
}

func (c *mockDesignerConn) Query(_ context.Context, stmt driver.BoundStatement) (driver.RowStream, error) {
	c.queryLog = append(c.queryLog, stmt.SQL)
	if c.queryHook != nil {
		rows, err := c.queryHook(stmt.SQL)
		if err != nil {
			return nil, err
		}
		return &mockRowStream{rows: rows}, nil
	}
	return &mockRowStream{}, nil
}

func (c *mockDesignerConn) Exec(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	return c.ExecWithContext(ctx, stmt)
}

func (c *mockDesignerConn) ExecWithContext(_ context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	idx := len(c.execLog)
	c.execLog = append(c.execLog, stmt.SQL)
	if c.execHook != nil {
		fact, sent, partial, err := c.execHook(idx, stmt.SQL)
		c.writeSent = sent
		c.partialResp = partial
		return fact, err
	}
	c.writeSent = true
	return driver.ExecFact{AffectedRows: 1}, nil
}

func (c *mockDesignerConn) ExecOracleDesignerDDL(_ context.Context, sql string) error {
	idx := len(c.oracleDDLLog)
	c.oracleDDLLog = append(c.oracleDDLLog, sql)
	if c.oracleDDLHook != nil {
		sent, partial, err := c.oracleDDLHook(idx, sql)
		c.writeSent = sent
		c.partialResp = partial
		return err
	}
	c.writeSent = true
	return nil
}

type mockRowStream struct {
	rows [][]dto.CellValue
	pos  int
}

func (s *mockRowStream) Columns() []dto.ColumnMeta { return nil }
func (s *mockRowStream) Close() error              { return nil }
func (s *mockRowStream) Next(_ driver.BlobRegistrar) ([]dto.CellValue, bool, error) {
	if s.pos >= len(s.rows) {
		return nil, false, nil
	}
	r := s.rows[s.pos]
	s.pos++
	return r, true, nil
}

func makeThreeStepPGPlan(t *testing.T) *BuiltPlan {
	t.Helper()
	built, err := BuildPlan(PlanInput{
		Dialect: dto.EnginePostgres,
		Schema:  "public",
		Mode:    dto.TableDesignModeCreate,
		Draft: dto.TableDesignSpec{
			Table:   "audit",
			Comment: "Audit table",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "msg", DataType: "TEXT"},
			},
			Indexes: []dto.DesignerIndex{
				{Name: "idx_audit_msg", Columns: []string{"msg"}},
			},
		},
	})
	if err != nil || len(built.ExecSteps) != 3 {
		t.Fatalf("unexpected 3-step PG plan: err=%v len=%d", err, len(built.ExecSteps))
	}
	return built
}

func makeTwoStepMySQLPlan(t *testing.T) *BuiltPlan {
	t.Helper()
	orig := &dto.TableDesignSpec{
		Table:       "orders",
		Fingerprint: "fp-orders",
		Columns:     []dto.DesignerColumn{{Name: "id", DataType: "BIGINT", PrimaryKey: true}},
	}
	built, err := BuildPlan(PlanInput{
		Dialect:       dto.EngineMySQL,
		Database:      "app",
		Mode:          dto.TableDesignModeAlter,
		OriginalTable: "orders",
		Original:      orig,
		Draft: dto.TableDesignSpec{
			Table: "orders_v2",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "note", DataType: "VARCHAR(100)", Nullable: true},
			},
		},
	})
	if err != nil || len(built.ExecSteps) != 2 || built.Plan.PlanAtomicity != dto.AtomicityNonAtomic {
		t.Fatalf("unexpected 2-step MySQL plan: err=%v len=%d atom=%s", err, len(built.ExecSteps), built.Plan.PlanAtomicity)
	}
	return built
}

func TestMigrationExecutor_FiveStateRegressions(t *testing.T) {
	exec := NewMigrationExecutor()
	ctx := context.Background()

	t.Run("State1_Succeeded_TransactionalPG", func(t *testing.T) {
		conn := &mockDesignerConn{dialect: dto.EnginePostgres}
		rep, err := exec.ExecuteBuiltPlan(ctx, conn, makeThreeStepPGPlan(t))
		if err != nil {
			t.Fatal(err)
		}
		if rep.OverallStatus != "succeeded" || rep.SucceededCount != 3 || rep.FailedCount != 0 || rep.UnknownCount != 0 || rep.RequireInspectDDL {
			t.Fatalf("unexpected succeeded report: %+v", rep)
		}
		for i, st := range rep.StepResults {
			if st.Outcome != dto.StepApplied {
				t.Errorf("step %d outcome = %s, want applied", i, st.Outcome)
			}
		}
		if conn.execLog[0] != "BEGIN" || conn.execLog[len(conn.execLog)-1] != "COMMIT" {
			t.Errorf("expected BEGIN...COMMIT framing, got: %v", conn.execLog)
		}
	})

	t.Run("State2_RolledBack_PGStep1FailsWithDefinitiveSQLRejection", func(t *testing.T) {
		conn := &mockDesignerConn{
			dialect: dto.EnginePostgres,
			execHook: func(idx int, sql string) (driver.ExecFact, bool, bool, error) {
				// idx 0=BEGIN, 1=step0, 2=step1 (fail), 3=ROLLBACK (succeed)
				if idx == 2 {
					return driver.ExecFact{}, true, true, &dto.AppError{
						Code: dto.ErrInvalidArgument, SQLState: "42710", Message: "duplicate index",
					}
				}
				return driver.ExecFact{}, true, true, nil
			},
		}
		rep, err := exec.ExecuteBuiltPlan(ctx, conn, makeThreeStepPGPlan(t))
		if err != nil {
			t.Fatal(err)
		}
		if rep.OverallStatus != "rolled_back" || rep.SucceededCount != 0 || rep.FailedCount != 1 || rep.RequireInspectDDL {
			t.Fatalf("expected rolled_back report: %+v", rep)
		}
		if rep.StepResults[0].Outcome != dto.StepRolledBack ||
			rep.StepResults[1].Outcome != dto.StepFailed ||
			rep.StepResults[2].Outcome != dto.StepNotRun {
			t.Fatalf("unexpected step outcomes: %v, %v, %v",
				rep.StepResults[0].Outcome, rep.StepResults[1].Outcome, rep.StepResults[2].Outcome)
		}
		if conn.execLog[len(conn.execLog)-1] != "ROLLBACK" {
			t.Errorf("expected explicit ROLLBACK, got %v", conn.execLog)
		}
	})

	t.Run("State2b_RolledBack_PGCommitRespondsRollbackTag", func(t *testing.T) {
		conn := &mockDesignerConn{
			dialect: dto.EnginePostgres,
			execHook: func(_ int, sql string) (driver.ExecFact, bool, bool, error) {
				if sql == "COMMIT" {
					return driver.ExecFact{CommandTag: "ROLLBACK"}, true, true, nil
				}
				return driver.ExecFact{}, true, true, nil
			},
		}
		rep, err := exec.ExecuteBuiltPlan(ctx, conn, makeThreeStepPGPlan(t))
		if err != nil {
			t.Fatal(err)
		}
		if rep.OverallStatus != "rolled_back" || rep.SucceededCount != 0 || rep.RequireInspectDDL {
			t.Fatalf("expected rolled_back when PG COMMIT answers ROLLBACK: %+v", rep)
		}
		for i, st := range rep.StepResults {
			if st.Outcome != dto.StepRolledBack {
				t.Errorf("step %d outcome=%s, want rolled_back", i, st.Outcome)
			}
		}
	})

	t.Run("State2c_RollbackFails_SetsRequireInspectDDL", func(t *testing.T) {
		conn := &mockDesignerConn{
			dialect: dto.EnginePostgres,
			execHook: func(idx int, sql string) (driver.ExecFact, bool, bool, error) {
				if idx == 2 {
					return driver.ExecFact{}, true, true, &dto.AppError{Code: dto.ErrSQLSyntax, SQLState: "42601", Message: "bad sql"}
				}
				if sql == "ROLLBACK" {
					return driver.ExecFact{}, true, false, errors.New("unexpected EOF")
				}
				return driver.ExecFact{}, true, true, nil
			},
		}
		rep, err := exec.ExecuteBuiltPlan(ctx, conn, makeThreeStepPGPlan(t))
		if err != nil {
			t.Fatal(err)
		}
		if rep.OverallStatus != "outcome_unknown" || !rep.RequireInspectDDL {
			t.Fatalf("when ROLLBACK fails, must set RequireInspectDDL=true & outcome_unknown: %+v", rep)
		}
	})

	t.Run("State3_PartialApplied_MySQLNonAtomicStep1Fails", func(t *testing.T) {
		conn := &mockDesignerConn{
			dialect: dto.EngineMySQL,
			execHook: func(idx int, _ string) (driver.ExecFact, bool, bool, error) {
				if idx == 1 {
					return driver.ExecFact{}, true, true, &dto.AppError{
						Code: dto.ErrInvalidArgument, SQLState: "42S01", Message: "Table 'orders_v2' already exists",
					}
				}
				return driver.ExecFact{}, true, true, nil
			},
		}
		rep, err := exec.ExecuteBuiltPlan(ctx, conn, makeTwoStepMySQLPlan(t))
		if err != nil {
			t.Fatal(err)
		}
		if rep.OverallStatus != "partial_applied" || rep.SucceededCount != 1 || rep.FailedCount != 1 || rep.RequireInspectDDL {
			t.Fatalf("expected partial_applied report: %+v", rep)
		}
		if rep.StepResults[0].Outcome != dto.StepApplied || rep.StepResults[1].Outcome != dto.StepFailed {
			t.Fatalf("unexpected outcomes: %+v", rep.StepResults)
		}
	})

	t.Run("State4_Failed_Step0DefinitiveRejection", func(t *testing.T) {
		conn := &mockDesignerConn{
			dialect: dto.EngineMySQL,
			execHook: func(idx int, _ string) (driver.ExecFact, bool, bool, error) {
				if idx == 0 {
					return driver.ExecFact{}, true, true, &dto.AppError{
						Code: dto.ErrSQLSyntax, SQLState: "42000", Message: "syntax error",
					}
				}
				return driver.ExecFact{}, true, true, nil
			},
		}
		rep, err := exec.ExecuteBuiltPlan(ctx, conn, makeTwoStepMySQLPlan(t))
		if err != nil {
			t.Fatal(err)
		}
		if rep.OverallStatus != "failed" || rep.SucceededCount != 0 || rep.FailedCount != 1 || rep.RequireInspectDDL {
			t.Fatalf("expected failed report: %+v", rep)
		}
		if rep.StepResults[0].Outcome != dto.StepFailed || rep.StepResults[1].Outcome != dto.StepNotRun {
			t.Fatalf("unexpected outcomes: %+v", rep.StepResults)
		}
	})

	t.Run("State5a_OutcomeUnknown_DropAfterWrite_ZeroResponseBytes", func(t *testing.T) {
		conn := &mockDesignerConn{
			dialect: dto.EngineMySQL,
			execHook: func(idx int, _ string) (driver.ExecFact, bool, bool, error) {
				if idx == 0 {
					// WriteSent=true, partialResp=false -> EOF before any response byte.
					return driver.ExecFact{}, true, false, errors.New("EOF")
				}
				return driver.ExecFact{}, true, true, nil
			},
		}
		rep, err := exec.ExecuteBuiltPlan(ctx, conn, makeTwoStepMySQLPlan(t))
		if err != nil {
			t.Fatal(err)
		}
		if rep.OverallStatus != "outcome_unknown" || !rep.RequireInspectDDL || rep.UnknownCount != 1 {
			t.Fatalf("expected outcome_unknown on DropAfterWrite: %+v", rep)
		}
		if rep.StepResults[0].Outcome != dto.StepOutcomeUnknown ||
			rep.StepResults[0].ErrorCode != dto.ErrCommitOutcomeUnknown ||
			rep.StepResults[1].Outcome != dto.StepNotRun {
			t.Fatalf("unexpected step outcomes on DropAfterWrite: %+v", rep.StepResults)
		}
		if len(conn.execLog) != 1 {
			t.Fatalf("must halt immediately after outcome_unknown, ran %d statements", len(conn.execLog))
		}
	})

	t.Run("State5b_OutcomeUnknown_DropAfterPartialResponse", func(t *testing.T) {
		conn := &mockDesignerConn{
			dialect: dto.EngineMySQL,
			execHook: func(idx int, _ string) (driver.ExecFact, bool, bool, error) {
				if idx == 1 {
					// WriteSent=true, partialResp=true -> partial response bytes followed by disconnect!
					return driver.ExecFact{}, true, true, errors.New("unexpected EOF")
				}
				return driver.ExecFact{}, true, true, nil
			},
		}
		rep, err := exec.ExecuteBuiltPlan(ctx, conn, makeTwoStepMySQLPlan(t))
		if err != nil {
			t.Fatal(err)
		}
		if rep.OverallStatus != "outcome_unknown" || !rep.RequireInspectDDL || rep.SucceededCount != 1 || rep.UnknownCount != 1 {
			t.Fatalf("expected outcome_unknown on DropAfterPartialResponse: %+v", rep)
		}
		if rep.StepResults[0].Outcome != dto.StepApplied || rep.StepResults[1].Outcome != dto.StepOutcomeUnknown {
			t.Fatalf("unexpected outcomes on DropAfterPartialResponse: %+v", rep.StepResults)
		}
	})

	t.Run("State5c_OutcomeUnknown_PGCommitDropAfterPartialResponse", func(t *testing.T) {
		conn := &mockDesignerConn{
			dialect: dto.EnginePostgres,
			execHook: func(_ int, sql string) (driver.ExecFact, bool, bool, error) {
				if sql == "COMMIT" {
					return driver.ExecFact{}, true, true, errors.New("unexpected EOF")
				}
				return driver.ExecFact{}, true, true, nil
			},
		}
		rep, err := exec.ExecuteBuiltPlan(ctx, conn, makeThreeStepPGPlan(t))
		if err != nil {
			t.Fatal(err)
		}
		if rep.OverallStatus != "outcome_unknown" || !rep.RequireInspectDDL || rep.UnknownCount != 3 {
			t.Fatalf("expected all steps outcome_unknown on COMMIT drop: %+v", rep)
		}
	})
}

func TestMigrationExecutor_SafetyGatesAndOracleRouting(t *testing.T) {
	exec := NewMigrationExecutor()
	ctx := context.Background()

	t.Run("ErrReadOnlyDenied_BlocksBeforeAnyExec", func(t *testing.T) {
		conn := &mockDesignerConn{dialect: dto.EnginePostgres}
		_, err := exec.Execute(ctx, conn, ExecuteInput{
			PlanInput: PlanInput{
				Dialect:  dto.EnginePostgres,
				Mode:     dto.TableDesignModeCreate,
				ReadOnly: true,
				Draft:    dto.TableDesignSpec{Table: "t1", Columns: []dto.DesignerColumn{{Name: "id", DataType: "INT", PrimaryKey: true}}},
			},
		})
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
			t.Fatalf("expected ErrReadOnlyDenied, got %v", err)
		}
		if len(conn.execLog) != 0 {
			t.Fatalf("expected 0 SQL executed, got %v", conn.execLog)
		}
	})

	t.Run("ErrSchemaChanged_OnFingerprintMismatch", func(t *testing.T) {
		conn := &mockDesignerConn{
			dialect: dto.EnginePostgres,
			liveSpec: &dto.TableDesignSpec{
				Table:       "items",
				Fingerprint: "fp-live-changed",
				Columns:     []dto.DesignerColumn{{Name: "id", DataType: "INT", PrimaryKey: true}},
			},
		}
		_, err := exec.Execute(ctx, conn, ExecuteInput{
			PlanInput: PlanInput{
				Dialect:       dto.EnginePostgres,
				Schema:        "public",
				Mode:          dto.TableDesignModeAlter,
				OriginalTable: "items",
				Draft: dto.TableDesignSpec{
					Table: "items",
					Columns: []dto.DesignerColumn{
						{OriginalName: "id", Name: "id", DataType: "INT", PrimaryKey: true},
						{Name: "extra", DataType: "TEXT", Nullable: true},
					},
				},
			},
			OriginalFingerprint: "fp-preview-stale",
		})
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrSchemaChanged {
			t.Fatalf("expected ErrSchemaChanged, got %v", err)
		}
		if len(conn.execLog) != 0 {
			t.Fatalf("must send 0 DDL on fingerprint mismatch, got %v", conn.execLog)
		}
	})

	t.Run("RedProductionConfirmTextEnforced", func(t *testing.T) {
		conn := &mockDesignerConn{dialect: dto.EnginePostgres}
		baseIn := ExecuteInput{
			PlanInput: PlanInput{
				Dialect: dto.EnginePostgres,
				Schema:  "public",
				Mode:    dto.TableDesignModeCreate,
				Draft:   dto.TableDesignSpec{Table: "prod_orders", Columns: []dto.DesignerColumn{{Name: "id", DataType: "INT", PrimaryKey: true}}},
			},
			IsProduction: true,
			ConfirmText:  "wrong_name",
		}
		_, err := exec.Execute(ctx, conn, baseIn)
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument || !strings.Contains(ae.Message, "确认文本") {
			t.Fatalf("expected ErrInvalidArgument identifying confirmation text mismatch, got %v", err)
		}
		if len(conn.execLog) != 0 {
			t.Fatalf("must send 0 DDL when ConfirmText mismatches")
		}

		// Positive control: exact ConfirmTarget succeeds!
		baseIn.ConfirmText = "prod_orders"
		rep, err := exec.Execute(ctx, conn, baseIn)
		if err != nil || rep.OverallStatus != "succeeded" {
			t.Fatalf("expected exact ConfirmText to succeed: rep=%+v err=%v", rep, err)
		}
	})

	t.Run("OracleRoutesStrictlyThroughOracleDesignerExecutor", func(t *testing.T) {
		conn := &mockDesignerConn{dialect: dto.EngineOracle}
		rep, err := exec.Execute(ctx, conn, ExecuteInput{
			PlanInput: PlanInput{
				Dialect: dto.EngineOracle,
				Schema:  "HESPER_OWNER",
				Mode:    dto.TableDesignModeCreate,
				Draft: dto.TableDesignSpec{
					Table:   "ORA_TEST",
					Comment: "Oracle table",
					Columns: []dto.DesignerColumn{{Name: "ID", DataType: "NUMBER(18)", PrimaryKey: true}},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if rep.OverallStatus != "succeeded" || len(conn.oracleDDLLog) != 2 || len(conn.execLog) != 0 {
			t.Fatalf("expected Oracle DDL via OracleDesignerExecutor ONLY (never Conn.Exec): rep=%+v oraLog=%d execLog=%d",
				rep, len(conn.oracleDDLLog), len(conn.execLog))
		}
	})

	t.Run("SQLiteFKCheckViolationRollsBackAndRestoresForeignKeysPragma", func(t *testing.T) {
		orig := &dto.TableDesignSpec{
			Table:       "items",
			Fingerprint: "fp-sq",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "cat_id", DataType: "INTEGER", Nullable: true},
			},
		}
		draft := cloneTableDesignSpec(*orig)
		draft.ForeignKeys = []dto.DesignerForeignKey{
			{Name: "fk_cat", Columns: []string{"cat_id"}, RefTable: "categories", RefColumns: []string{"id"}},
		}
		built, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: "items", Original: orig, Draft: draft,
		})
		if err != nil || !built.SQLiteRebuild {
			t.Fatalf("expected SQLite rebuild plan: err=%v rebuild=%v", err, built.SQLiteRebuild)
		}

		conn := &mockDesignerConn{
			dialect: dto.EngineSQLite,
			queryHook: func(sql string) ([][]dto.CellValue, error) {
				if strings.Contains(sql, "foreign_keys") {
					return [][]dto.CellValue{{{Text: "1"}}}, nil
				}
				if strings.Contains(sql, "foreign_key_check") {
					return [][]dto.CellValue{{{Text: "items"}, {Text: "1"}, {Text: "categories"}, {Text: "0"}}}, nil
				}
				return nil, nil
			},
		}

		rep, err := exec.ExecuteBuiltPlan(ctx, conn, built)
		if err != nil {
			t.Fatal(err)
		}
		if rep.OverallStatus != "rolled_back" || rep.FailedCount != 1 || rep.RequireInspectDDL {
			t.Fatalf("expected rolled_back on FK check violation: %+v", rep)
		}
		lastIdx := len(rep.StepResults) - 1
		for i := 0; i < lastIdx; i++ {
			if rep.StepResults[i].Outcome != dto.StepRolledBack {
				t.Errorf("prior step %d outcome=%s, want rolled_back", i, rep.StepResults[i].Outcome)
			}
		}
		if rep.StepResults[lastIdx].Outcome != dto.StepFailed {
			t.Errorf("FK check step outcome=%s, want failed", rep.StepResults[lastIdx].Outcome)
		}
		// Verify canonical connection-level PRAGMA foreign_keys = OFF ran before BEGIN IMMEDIATE
		// and PRAGMA foreign_keys = ON ran in defer AFTER ROLLBACK!
		if len(conn.execLog) < 4 ||
			conn.execLog[0] != "PRAGMA foreign_keys = OFF" ||
			conn.execLog[1] != "BEGIN IMMEDIATE" ||
			conn.execLog[len(conn.execLog)-2] != "ROLLBACK" ||
			conn.execLog[len(conn.execLog)-1] != "PRAGMA foreign_keys = ON" {
			t.Fatalf("unexpected SQLite PRAGMA/tx lifecycle: %v", conn.execLog)
		}
	})

	t.Run("CanceledBeforeStepDispatchWithFailedRollback_KeepsUndispatchedStepNotRun", func(t *testing.T) {
		cancelCtx, cancel := context.WithCancel(ctx)
		conn := &mockDesignerConn{
			dialect: dto.EnginePostgres,
			execHook: func(idx int, sql string) (driver.ExecFact, bool, bool, error) {
				// idx 0=BEGIN, idx 1=step0 succeeds then cancels context before step1 is dispatched!
				if idx == 1 {
					cancel()
					return driver.ExecFact{}, true, true, nil
				}
				if sql == "ROLLBACK" {
					return driver.ExecFact{}, true, false, errors.New("unexpected EOF")
				}
				return driver.ExecFact{}, true, true, nil
			},
		}
		rep, err := exec.ExecuteBuiltPlan(cancelCtx, conn, makeThreeStepPGPlan(t))
		if err != nil {
			t.Fatal(err)
		}
		if rep.OverallStatus != "outcome_unknown" || !rep.RequireInspectDDL || rep.UnknownCount != 1 {
			t.Fatalf("expected step 0 unknown and steps 1..2 not_run: %+v", rep)
		}
		if rep.StepResults[0].Outcome != dto.StepOutcomeUnknown ||
			rep.StepResults[1].Outcome != dto.StepNotRun ||
			rep.StepResults[2].Outcome != dto.StepNotRun {
			t.Fatalf("undispatched step 1 must stay StepNotRun when canceled before dispatch: %+v", rep.StepResults)
		}
	})

	t.Run("PGAlterLocksTableAndReverifiesFingerprintInsideTx", func(t *testing.T) {
		origSpec := &dto.TableDesignSpec{
			Table:       "items",
			Schema:      "public",
			Fingerprint: "fp-v1",
			Columns:     []dto.DesignerColumn{{OriginalName: "id", Name: "id", DataType: "integer", PrimaryKey: true}},
		}
		driftedSpec := &dto.TableDesignSpec{
			Table:       "items",
			Schema:      "public",
			Fingerprint: "fp-v2-concurrent",
			Columns:     []dto.DesignerColumn{{OriginalName: "id", Name: "id", DataType: "integer", PrimaryKey: true}},
		}
		conn := &mockDesignerConn{
			dialect: dto.EnginePostgres,
			inspectHook: func(call int) (*dto.TableDesignSpec, error) {
				if call == 0 {
					return origSpec, nil // pre-tx inspect matches!
				}
				return driftedSpec, nil // post-LOCK TABLE inside tx detects concurrent DDL!
			},
		}
		_, err := exec.Execute(ctx, conn, ExecuteInput{
			PlanInput: PlanInput{
				Dialect:       dto.EnginePostgres,
				Schema:        "public",
				Mode:          dto.TableDesignModeAlter,
				OriginalTable: "items",
				Draft: dto.TableDesignSpec{
					Table: "items",
					Columns: []dto.DesignerColumn{
						{OriginalName: "id", Name: "id", DataType: "integer", PrimaryKey: true},
						{Name: "tag", DataType: "text", Nullable: true},
					},
				},
			},
			OriginalFingerprint: "fp-v1",
		})
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrSchemaChanged {
			t.Fatalf("expected ErrSchemaChanged after post-LOCK fingerprint drift, got %v", err)
		}
		if len(conn.execLog) != 3 ||
			conn.execLog[0] != "BEGIN" ||
			conn.execLog[1] != `LOCK TABLE "public"."items" IN ACCESS EXCLUSIVE MODE NOWAIT` ||
			conn.execLog[2] != "ROLLBACK" {
			t.Fatalf("expected BEGIN -> LOCK TABLE -> ROLLBACK with 0 DDL steps sent, got: %v", conn.execLog)
		}
	})

	t.Run("SQLiteAlterReverifiesFingerprintAfterBeginImmediateAndRestoresForeignKeys", func(t *testing.T) {
		origSpec := &dto.TableDesignSpec{
			Table:       "items",
			Fingerprint: "fp-sq-v1",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{OriginalName: "title", Name: "title", DataType: "TEXT", Nullable: true},
			},
		}
		driftedSpec := &dto.TableDesignSpec{
			Table:       "items",
			Fingerprint: "fp-sq-v2-concurrent",
			Columns:     origSpec.Columns,
		}
		conn := &mockDesignerConn{
			dialect: dto.EngineSQLite,
			inspectHook: func(call int) (*dto.TableDesignSpec, error) {
				if call == 0 {
					return origSpec, nil
				}
				return driftedSpec, nil
			},
			queryHook: func(sql string) ([][]dto.CellValue, error) {
				if sql == "PRAGMA foreign_keys" {
					return [][]dto.CellValue{{{Text: "1"}}}, nil
				}
				return nil, nil
			},
		}
		_, err := exec.Execute(ctx, conn, ExecuteInput{
			PlanInput: PlanInput{
				Dialect:       dto.EngineSQLite,
				Database:      "main",
				Mode:          dto.TableDesignModeAlter,
				OriginalTable: "items",
				Draft: dto.TableDesignSpec{
					Table: "items",
					Columns: []dto.DesignerColumn{
						{OriginalName: "id", Name: "id", DataType: "INTEGER", PrimaryKey: true},
						{OriginalName: "title", Name: "title", DataType: "TEXT", Nullable: false},
					},
				},
			},
			OriginalFingerprint: "fp-sq-v1",
		})
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrSchemaChanged {
			t.Fatalf("expected ErrSchemaChanged after SQLite post-BEGIN IMMEDIATE drift, got %v", err)
		}
		if len(conn.execLog) != 4 ||
			conn.execLog[0] != "PRAGMA foreign_keys = OFF" ||
			conn.execLog[1] != "BEGIN IMMEDIATE" ||
			conn.execLog[2] != "ROLLBACK" ||
			conn.execLog[3] != "PRAGMA foreign_keys = ON" {
			t.Fatalf("expected PRAGMA OFF -> BEGIN IMMEDIATE -> ROLLBACK -> PRAGMA ON with 0 DDL steps sent, got: %v", conn.execLog)
		}
	})

	t.Run("SQLiteRestoreForeignKeysFailure_PreservesSucceededAndClosesDirtyConn", func(t *testing.T) {
		orig := &dto.TableDesignSpec{
			Table:       "items",
			Fingerprint: "fp-sq-restore",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "title", DataType: "TEXT", Nullable: true},
			},
		}
		draft := cloneTableDesignSpec(*orig)
		draft.Columns[1].Nullable = false
		built, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: "items", Original: orig, Draft: draft,
		})
		if err != nil || !built.SQLiteRebuild {
			t.Fatalf("expected SQLite rebuild plan: err=%v rebuild=%v", err, built.SQLiteRebuild)
		}

		pragmaQueries := 0
		var opOrder []string
		conn := &mockDesignerConn{
			dialect: dto.EngineSQLite,
			execHook: func(_ int, sql string) (driver.ExecFact, bool, bool, error) {
				if sql == "COMMIT" || sql == "PRAGMA foreign_keys = ON" || sql == "PRAGMA foreign_keys = OFF" {
					opOrder = append(opOrder, "EXEC:"+sql)
				}
				return driver.ExecFact{}, true, true, nil
			},
			queryHook: func(sql string) ([][]dto.CellValue, error) {
				if sql == "PRAGMA foreign_keys" {
					pragmaQueries++
					opOrder = append(opOrder, fmt.Sprintf("QUERY:%s#%d", sql, pragmaQueries))
					if pragmaQueries == 1 {
						return [][]dto.CellValue{{{Text: "1"}}}, nil // initially ON
					}
					return [][]dto.CellValue{{{Text: "0"}}}, nil // failed to restore ON!
				}
				return nil, nil
			},
		}
		rep, err := exec.ExecuteBuiltPlan(ctx, conn, built)
		if err != nil {
			t.Fatal(err)
		}
		if rep.OverallStatus != "succeeded" {
			t.Fatalf("confirmed COMMIT outcome must be preserved when post-commit PRAGMA restore fails: %+v", rep)
		}
		if !strings.Contains(rep.SaveWarning, "PRAGMA foreign_keys = ON") {
			t.Fatalf("expected clear diagnostic in SaveWarning, got %q", rep.SaveWarning)
		}
		if !conn.closed {
			t.Fatalf("dirty connection with foreign_keys=OFF MUST be closed and discarded")
		}
		// Verify exact ordering: initial QUERY -> PRAGMA OFF -> COMMIT -> PRAGMA ON -> verification QUERY#2!
		wantOrder := []string{
			"QUERY:PRAGMA foreign_keys#1",
			"EXEC:PRAGMA foreign_keys = OFF",
			"EXEC:COMMIT",
			"EXEC:PRAGMA foreign_keys = ON",
			"QUERY:PRAGMA foreign_keys#2",
		}
		if strings.Join(opOrder, " | ") != strings.Join(wantOrder, " | ") {
			t.Fatalf("PRAGMA restore ordering mismatch:\ngot:  %v\nwant: %v", opOrder, wantOrder)
		}
	})

	t.Run("SQLitePostBeginDriftWithRestoreForeignKeysFailure_AttachesDiagToAppError", func(t *testing.T) {
		origSpec := &dto.TableDesignSpec{
			Table:       "items",
			Fingerprint: "fp-sq-drift-1",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{OriginalName: "title", Name: "title", DataType: "TEXT", Nullable: true},
			},
		}
		driftedSpec := &dto.TableDesignSpec{
			Table:       "items",
			Fingerprint: "fp-sq-drift-2",
			Columns:     origSpec.Columns,
		}
		pragmaQueries := 0
		conn := &mockDesignerConn{
			dialect: dto.EngineSQLite,
			inspectHook: func(call int) (*dto.TableDesignSpec, error) {
				if call == 0 {
					return origSpec, nil
				}
				return driftedSpec, nil
			},
			queryHook: func(sql string) ([][]dto.CellValue, error) {
				if sql == "PRAGMA foreign_keys" {
					pragmaQueries++
					if pragmaQueries == 1 {
						return [][]dto.CellValue{{{Text: "1"}}}, nil
					}
					return [][]dto.CellValue{{{Text: "0"}}}, nil // restore failed!
				}
				return nil, nil
			},
		}
		_, err := exec.Execute(ctx, conn, ExecuteInput{
			PlanInput: PlanInput{
				Dialect:       dto.EngineSQLite,
				Database:      "main",
				Mode:          dto.TableDesignModeAlter,
				OriginalTable: "items",
				Draft: dto.TableDesignSpec{
					Table: "items",
					Columns: []dto.DesignerColumn{
						{OriginalName: "id", Name: "id", DataType: "INTEGER", PrimaryKey: true},
						{OriginalName: "title", Name: "title", DataType: "TEXT", Nullable: false},
					},
				},
			},
			OriginalFingerprint: "fp-sq-drift-1",
		})
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrSchemaChanged {
			t.Fatalf("expected ErrSchemaChanged, got %v", err)
		}
		if !conn.closed {
			t.Fatalf("expected dirty SQLite conn to be closed when PRAGMA restore fails on error return")
		}
		if !strings.Contains(ae.Detail, "PRAGMA foreign_keys = ON") || !strings.Contains(ae.SaveWarning, "PRAGMA foreign_keys = ON") {
			t.Fatalf("expected PRAGMA restore failure diagnostic attached to AppError Detail & SaveWarning, got detail=%q saveWarning=%q", ae.Detail, ae.SaveWarning)
		}
	})

	t.Run("InTxFingerprintDrift_DistinguishesRollbackConfirmedVsRollbackFailed", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			dialect dto.EngineType
		}{
			{name: "SQLite", dialect: dto.EngineSQLite},
			{name: "Postgres", dialect: dto.EnginePostgres},
		} {
			t.Run(tc.name, func(t *testing.T) {
				origSpec := &dto.TableDesignSpec{
					Table:       "items",
					Schema:      "public",
					Fingerprint: "fp-v1",
					Columns: []dto.DesignerColumn{
						{OriginalName: "id", Name: "id", DataType: "INTEGER", PrimaryKey: true},
						{OriginalName: "title", Name: "title", DataType: "TEXT", Nullable: true},
					},
				}
				driftedSpec := &dto.TableDesignSpec{
					Table:       "items",
					Schema:      "public",
					Fingerprint: "fp-v2",
					Columns:     origSpec.Columns,
				}
				conn := &mockDesignerConn{
					dialect: tc.dialect,
					inspectHook: func(call int) (*dto.TableDesignSpec, error) {
						if call == 0 {
							return origSpec, nil
						}
						return driftedSpec, nil
					},
					execHook: func(_ int, sql string) (driver.ExecFact, bool, bool, error) {
						if sql == "ROLLBACK" {
							return driver.ExecFact{}, true, false, errors.New("rollback timeout")
						}
						return driver.ExecFact{}, true, true, nil
					},
					queryHook: func(sql string) ([][]dto.CellValue, error) {
						if sql == "PRAGMA foreign_keys" {
							return [][]dto.CellValue{{{Text: "1"}}}, nil
						}
						return nil, nil
					},
				}
				_, err := exec.Execute(ctx, conn, ExecuteInput{
					PlanInput: PlanInput{
						Dialect:       tc.dialect,
						Database:      "main",
						Schema:        "public",
						Mode:          dto.TableDesignModeAlter,
						OriginalTable: "items",
						Draft: dto.TableDesignSpec{
							Table: "items",
							Columns: []dto.DesignerColumn{
								{OriginalName: "id", Name: "id", DataType: "INTEGER", PrimaryKey: true},
								{OriginalName: "title", Name: "title", DataType: "TEXT", Nullable: false},
							},
						},
					},
					OriginalFingerprint: "fp-v1",
				})
				var ae *dto.AppError
				if !errors.As(err, &ae) || ae.Code != dto.ErrSchemaChanged {
					t.Fatalf("%s expected ErrSchemaChanged, got %v", tc.name, err)
				}
				if !conn.closed {
					t.Fatalf("%s expected dirty conn closed when drift ROLLBACK fails", tc.name)
				}
				if !strings.Contains(ae.Message, "回滚清理失败") || strings.Contains(ae.Message, "已确认回滚") {
					t.Fatalf("%s message must distinguish rollback failure from confirmed rollback: %q", tc.name, ae.Message)
				}
				if !strings.Contains(ae.Detail, "rollback_err=rollback timeout") {
					t.Fatalf("%s detail must include rollback diagnostic: %q", tc.name, ae.Detail)
				}
			})
		}
	})

	t.Run("SQLiteSequenceReadAndRestoreFailures_ReportIndependentlyWithoutBlamingSteps", func(t *testing.T) {
		orig := &dto.TableDesignSpec{
			Table:       "items",
			Fingerprint: "fp-sq-seq",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "INTEGER", PrimaryKey: true, AutoIncrement: true},
				{OriginalName: "title", Name: "title", DataType: "TEXT", Nullable: true},
			},
		}
		draft := cloneTableDesignSpec(*orig)
		draft.Columns[1].Nullable = false
		built, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: "items", Original: orig, Draft: draft,
		})
		if err != nil || !built.SQLiteRebuild || !built.SQLitePreserveAutoInc {
			t.Fatalf("expected SQLite rebuild preserving AutoInc: err=%v built=%+v", err, built)
		}

		// Case 1: Pre-step sqlite_sequence read failure keeps ALL steps StepNotRun (never blames Step 0!).
		connReadFail := &mockDesignerConn{
			dialect: dto.EngineSQLite,
			queryHook: func(sql string) ([][]dto.CellValue, error) {
				if sql == "PRAGMA foreign_keys" {
					return [][]dto.CellValue{{{Text: "1"}}}, nil
				}
				if strings.Contains(sql, "sqlite_sequence") {
					return nil, errors.New("sqlite_sequence read locked")
				}
				return nil, nil
			},
		}
		repRead, err := exec.ExecuteBuiltPlan(ctx, connReadFail, built)
		if err != nil {
			t.Fatal(err)
		}
		if repRead.OverallStatus != "failed" || repRead.FailedCount != 0 || repRead.RequireInspectDDL {
			t.Fatalf("pre-step sqlite_sequence read failure unexpected report: %+v", repRead)
		}
		for i, sr := range repRead.StepResults {
			if sr.Outcome != dto.StepNotRun || sr.RawDBError != "" {
				t.Errorf("undispatched step %d must remain StepNotRun without error attribution: %+v", i, sr)
			}
		}
		if !strings.Contains(repRead.SaveWarning, "sqlite_sequence") {
			t.Fatalf("expected SaveWarning to report sqlite_sequence read failure, got %q", repRead.SaveWarning)
		}

		// Case 2: Post-step sqlite_sequence restore failure rolls back ALL executed steps cleanly
		//         without blaming the passed final PRAGMA foreign_key_check step!
		seqSelectCalls := 0
		connWriteFail := &mockDesignerConn{
			dialect: dto.EngineSQLite,
			queryHook: func(sql string) ([][]dto.CellValue, error) {
				if sql == "PRAGMA foreign_keys" {
					return [][]dto.CellValue{{{Text: "1"}}}, nil
				}
				if strings.Contains(sql, "sqlite_master") && strings.Contains(sql, "sqlite_sequence") {
					return [][]dto.CellValue{{{Text: "1"}}}, nil
				}
				if strings.Contains(sql, "SELECT seq FROM") {
					seqSelectCalls++
					if seqSelectCalls == 1 {
						return [][]dto.CellValue{{{Text: "42"}}}, nil // origSeq = 42
					}
					return [][]dto.CellValue{{{Text: "10"}}}, nil // rebuilt curSeq = 10 < 42 -> triggers UPDATE
				}
				return nil, nil
			},
			execHook: func(_ int, sql string) (driver.ExecFact, bool, bool, error) {
				if strings.Contains(sql, "sqlite_sequence") {
					return driver.ExecFact{}, true, true, errors.New("sqlite_sequence update failed")
				}
				return driver.ExecFact{}, true, true, nil
			},
		}
		repWrite, err := exec.ExecuteBuiltPlan(ctx, connWriteFail, built)
		if err != nil {
			t.Fatal(err)
		}
		if repWrite.OverallStatus != "rolled_back" || repWrite.FailedCount != 0 || repWrite.RequireInspectDDL {
			t.Fatalf("post-step sqlite_sequence restore failure unexpected report: %+v", repWrite)
		}
		for i, sr := range repWrite.StepResults {
			if sr.Outcome != dto.StepRolledBack || sr.RawDBError != "" || sr.ErrorCode != "" {
				t.Errorf("executed step %d must be cleanly StepRolledBack without false error attribution: %+v", i, sr)
			}
		}
		if !strings.Contains(repWrite.SaveWarning, "sqlite_sequence") {
			t.Fatalf("expected SaveWarning to report sqlite_sequence restore failure, got %q", repWrite.SaveWarning)
		}
	})

	t.Run("SQLitePreStepViewColumnReadFailureWithFailedRollback_ReportsFailedAndClosesDirtyConn", func(t *testing.T) {
		orig := &dto.TableDesignSpec{
			Table:       "items",
			Fingerprint: "fp-pre-view",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{OriginalName: "note", Name: "note", DataType: "TEXT", Nullable: true},
			},
			DependentViews: []dto.DesignerDependentView{
				{
					Name:       "v_items",
					Definition: "CREATE VIEW v_items AS SELECT id, note FROM items",
					InsteadOfTriggers: []dto.DesignerTrigger{
						{
							Name:       "trg_v_upd",
							Definition: "CREATE TRIGGER trg_v_upd INSTEAD OF UPDATE OF note ON v_items BEGIN UPDATE items SET note = NEW.note WHERE id = OLD.id; END",
						},
					},
				},
			},
		}
		draft := cloneTableDesignSpec(*orig)
		draft.Columns[1].Nullable = false
		built, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: "items", Original: orig, Draft: draft,
		})
		if err != nil || !built.SQLiteRebuild {
			t.Fatalf("expected SQLite rebuild plan: err=%v built=%+v", err, built)
		}

		conn := &mockDesignerConn{
			dialect: dto.EngineSQLite,
			queryHook: func(sql string) ([][]dto.CellValue, error) {
				if sql == "PRAGMA foreign_keys" {
					return [][]dto.CellValue{{{Text: "1"}}}, nil
				}
				if strings.Contains(sql, "table_info") {
					return nil, errors.New("pre-step table_info read failed")
				}
				return nil, nil
			},
			execHook: func(_ int, sql string) (driver.ExecFact, bool, bool, error) {
				if sql == "ROLLBACK" {
					return driver.ExecFact{}, true, false, errors.New("rollback cleanup failed")
				}
				return driver.ExecFact{}, true, true, nil
			},
		}
		rep, err := exec.ExecuteBuiltPlan(ctx, conn, built)
		if err != nil {
			t.Fatal(err)
		}
		if rep.OverallStatus != "failed" || rep.RequireInspectDDL || rep.UnknownCount != 0 || rep.FailedCount != 0 {
			t.Fatalf("pre-step view column capture failure (even with failed ROLLBACK) must stay failed with RequireInspectDDL=false: %+v", rep)
		}
		for i, sr := range rep.StepResults {
			if sr.Outcome != dto.StepNotRun {
				t.Errorf("undispatched step %d must be StepNotRun, got %s", i, sr.Outcome)
			}
		}
		if !conn.closed {
			t.Fatalf("dirty connection must be closed when pre-step ROLLBACK fails")
		}
		if !strings.Contains(rep.SaveWarning, "回滚清理失败") || !strings.Contains(rep.SaveWarning, "rollback cleanup failed") {
			t.Fatalf("expected SaveWarning to record rollback cleanup failure, got %q", rep.SaveWarning)
		}
	})
}
