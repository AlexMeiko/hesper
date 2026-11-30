# 02. 数据库引擎与核心行为契约

本文档是 `Hesper` 中**驱动小接口拆分、取消与断线语义、只读与翻页契约、网格并发写入规则、以及跨库改表迁移结果**的**唯一权威定义**。前端交互与测试验收均以此处规则为准。

---

## 1. 消费侧小接口与驱动注册模型

### 1.1 按消费方拆接口，不造胖接口
各数据库驱动实现体（`postgres`、`mysql`、`sqlite`、`fake`）是一个内聚的连接/引擎对象，但上层模块只依赖自己真正需要的小接口；**不需要为此新建额外连接、进程或中间转发服务**。

```go
package driver

import "context"

type EngineType string

const (
    EnginePostgres EngineType = "postgres"
    EngineMySQL    EngineType = "mysql"
    EngineMariaDB  EngineType = "mariadb"
    EngineSQLite   EngineType = "sqlite"
    EngineFake     EngineType = "fake"
)

// BoundStatement 显式绑定参数的 SQL 语句，供执行与预览严格共用
type BoundStatement struct {
    SQL  string
    Args []any
}

// 1. 供 session / bootstrap 使用的工厂入口（静态显式注册）
type Opener interface {
    Type() EngineType
    Open(ctx context.Context, cfg ResolvedConfig) (Conn, error)
}

// 2. 供 QueryService 消费的查询与取消接口
type QueryExecutor interface {
    Query(ctx context.Context, stmt BoundStatement) (RowStream, error)
    Exec(ctx context.Context, stmt BoundStatement) (ExecFact, error)
    BeginTx(ctx context.Context) (Tx, error)
}

type ExecutionCanceler interface {
    // 返回服务端取消信号是否已确认完成（false 表示信号可能仍在途，调用方须停止复用连接）
    CancelInFlight(ctx context.Context, controlConn Conn) (confirmed bool, err error)
}

// 3. 供 SchemaService 消费的基础元数据与表可编辑性判定接口
type MetaInspector interface {
    ServerFact(ctx context.Context) (ServerFact, error)
    Capabilities(serverVersion string) Capabilities
    ListDatabases(ctx context.Context) ([]DatabaseFact, error)
    ListSchemas(ctx context.Context, db string) ([]string, error)
    ListTables(ctx context.Context, db, schema string) ([]TableSummaryFact, error)
    GetTableDetail(ctx context.Context, db, schema, table string) (*TableDetailFact, error)
    GetTableDDL(ctx context.Context, db, schema, table string) (string, error)
    // 结合权限、显式键和存储引擎，由后端权威计算单表可编辑性
    InspectTableEditability(ctx context.Context, db, schema, table string, clientReadOnly bool) (TableEditability, error)
    ListViews(ctx context.Context, db, schema string) ([]ObjectFact, error)
    ListTriggers(ctx context.Context, db, schema, table string) ([]TriggerFact, error)
    FetchCompletionCatalog(ctx context.Context, db, schema string) (*CompletionCatalog, error)
}

// 可选能力接口：仅支持相应能力的驱动实现，不污染其他驱动
type SequenceInspector interface {
    ListSequences(ctx context.Context, db, schema string) ([]ObjectFact, error)
}

type RoutineInspector interface {
    ListRoutines(ctx context.Context, db, schema string) ([]ObjectFact, error)
}

// 仅支持会话内原地切库的驱动（MySQL/MariaDB 的 USE）实现；PostgreSQL 不实现此接口而采用重建连接切库
type DatabaseSwitcher interface {
    SwitchDatabase(ctx context.Context, db string) error
}

// PostgreSQL 第二驱动验证暴露的最小增量接口：仅具备 Database -> Schema -> Table 层级的驱动实现（如 SET search_path）
type SchemaSwitcher interface {
    SwitchSchema(ctx context.Context, schema string) error
}

// 4. 供改表迁移模块消费的独立接口（测试查询/取消时完全无需实现它）
type MigrationPlanner interface {
    BuildMigrationPlan(ctx context.Context, inspector MetaInspector, diff TableDiff) (*MigrationPlan, error)
}

type MigrationExecutor interface {
    ExecuteMigrationPlan(ctx context.Context, plan *MigrationPlan) (*MigrationReport, error)
}

// 5. 供预览格式化器消费的无状态方言工具
type DialectFormatter interface {
    QuoteIdent(ident string) string
    FormatPreviewSQL(stmt BoundStatement) string
}
```

> **事实与展示分离**：驱动只返回客观数据库事实（`*Fact`、能力标志、步骤执行事实），不拼装界面提示文案；面向前端的 `dto` 与本地化提示由 `internal/binding` 映射。

### 1.2 静态显式注册与四库分工
- `internal/driver/registry.go` 提供极简静态注册表，由 `internal/bootstrap` 显式注册 `postgres`、`mysql`（含 MariaDB 分支探测）、`sqlite` 及测试环境的 `fake`。
- **MySQL 与 MariaDB**：共享 `go-sql-driver/mysql` 底层连接与协议封装，建连后通过 `SELECT VERSION(), @@version_comment` 识别 `EngineMySQL` vs `EngineMariaDB` 与精确版本号，并将差异隔离在方言、能力判断与可选接口（如 MariaDB 实现 `SequenceInspector`）内。

---

## 2. 权威规则一：取消执行、断线与重连（`internal/session`）

`internal/session` 是所有外部数据库物理连接、执行调度与会话状态的唯一权威持有者。

### 2.1 双轨连接与状态定义
- **元数据池（Metadata Pool）**：按 `(connectionID, database)` 维护小型连接池（最大 2–3 条），专供对象树浏览、补全元数据刷新与 MySQL `KILL QUERY` 旁路控制，永不执行用户事务。
- **查询标签独占连接（Tab Session）**：每个查询 Tab 持有独立物理连接，维护权威会话状态：
  - `AliveIdle`：连接健康，不在事务中；
  - `AliveInTx`：连接健康，处于活跃事务中；
  - `AliveFailedTx`：连接健康，但处于事务报错中止态（如 PostgreSQL `25P02`），须 `ROLLBACK` 才能继续；
  - `SessionLost`：原物理连接已断开或因安全边界停止复用（原临时表、会话变量、锁与未提交事务均已失效）；
  - `CommitOutcomeUnknown`：`COMMIT` 已发出但在收到确认前断线或超时，**无法确认服务端是否提交**。

### 2.2 取消与连接复用栅栏（防迟到取消误杀下一条查询）
**核心规则：`execID` 只用于标识前端发起的某次执行请求，不能单独保证异步取消信号不命中下一条查询。**

考虑如下竞态场景：
> 取消请求 A 已通过 `activeExecID == A` 校验 → A 恰好在服务端收到取消信号前自然结束 → 同一 Tab 的查询 B 已排队准备复用该连接 → 迟到的 `KILL QUERY` / `CancelRequest` 到达服务端，把正在跑的 B 停掉了。

为此 `TabSession` 强制执行 **取消栅栏（Cancel Fence）** 与连接复用规则：
1. **登记在途取消**：一旦针对执行 `A` 的取消校验通过，在发送服务端取消指令前，`TabSession` 立即登记一个在途取消计数（`cancelFence`）并阻塞后续查询 `B` 进入该物理连接。
2. **安全复用前提**：**只有同时满足以下两个条件，才允许在同一物理连接上继续执行下一条查询 `B`**：
   - 上次执行 `A` 的驱动调用已经完全返回；
   - 发往服务端的取消信号已被明确确认落定，不会再迟到影响后续语句（例如：MySQL 旁路 `KILL QUERY` 已收到服务端响应，且 `A` 是在该响应返回之后退出，或 `KILL QUERY` 返回前 `A` 已受中断错误退出）。
3. **无法确认则停止复用（宁断勿误杀）**：
   - 对于无法确认取消信号何时到达/已被消费的场景（例如：PostgreSQL 的协议 `CancelRequest` 无服务端回包确认且 `A` 已自然完成导致信号可能仍在途；或旁路 `KILL QUERY` 超时未回包），`TabSession` **必须停止复用该物理连接**，主动关闭旧连接、将旧会话标记为 `SessionLost` 并明确告知界面，随后在用户确认或新会话中执行 `B`。
4. **MySQL / MariaDB 取消专项约束**：
   - 严禁通过直接 cancel 绑定在物理连接上的 `QueryContext` 来执行常规取消（`go-sql-driver/mysql` 会因此直接关闭底层 TCP 连接，销毁未提交事务与临时表）。
   - 常规取消必须先经由元数据连接池发送 `KILL QUERY <conn_id>` 等待服务端返回 `Error 1317`；仅当用户显式点击“强制断开”或服务端无响应超时后，才关闭连接并转入 `SessionLost`。

### 2.3 断线重连与 `COMMIT` 未知结果保护
- **禁止伪装无感重连**：物理连接中断后，即使新连接恢复了当前库或 `search_path`，**原临时表、会话变量、预编译语句与未提交事务均已丢失**。后端必须先进入 `SessionLost` 状态并通知前端，严禁静默重连后对外隐瞒会话已更换的事实。
- **`COMMIT` 与自动提交写入断线保护**：无论是自动提交模式下的写入/DDL 语句，还是显式 `COMMIT`（编辑器手写或 `Tx.Commit()`），只要请求字节已发往网络但在读取服务端确认前遭遇 EOF / 网络超时，后端**严禁断言“已回滚”或“已提交”且绝不自动重试**，必须切入 `CommitOutcomeUnknown` 并返回 `ERR_COMMIT_OUTCOME_UNKNOWN`。

```mermaid
sequenceDiagram
    participant UI as 前端 SQL Tab
    participant QS as QueryService
    participant TS as TabSession (含取消栅栏)
    participant Conn as Tab 独占物理连接
    participant Ctrl as 元数据/控制池

    UI->>QS: Execute(tabId, execID="A", sqlA)
    QS->>TS: Run("A", sqlA)
    TS->>Conn: Query(sqlA)
    UI->>QS: Cancel(tabId, execID="A")
    QS->>TS: Cancel("A") [校验 activeExecID == "A"]
    TS->>TS: 开启 cancelFence（阻止 B 立即复用 Conn）
    TS->>Ctrl: 发送服务端取消 (KILL QUERY / CancelRequest)
    alt 确认取消已落定（如 A 因中断报错退出且控制调用已返回）
        TS->>TS: 释放 cancelFence，保持 Conn 存活
        TS-->>UI: ERR_STATEMENT_CANCELED (原会话存活；PG事务内标 AliveFailedTx)
    else A 先自然结束，无法确认迟到取消信号不会命中 B
        TS->>Conn: Close() [停止复用，杜绝误杀 B]
        TS-->>UI: SessionLost (提示原会话已终止，B 不在旧连接上冒险执行)
    end
```

---

## 3. 权威规则二：只读语义与结果翻页

### 3.1 只读模式：区分客户端防误写与数据库真实权限
系统明确区分两层保护，文档与界面均不做混淆承诺：

| 层级 | 作用机制 | 真实边界 |
| :--- | :--- | :--- |
| **数据库真实权限（强只读权威）** | 数据库账号本身的 `GRANT` / 角色权限；以及 SQLite 的本地只读打开（`file:<path>?mode=ro` + `PRAGMA query_only = ON`） | **生产环境强只读必须以实际数据库账号权限为准**（SQLite 除外，其文件与引擎级只读在本地可靠生效）。 |
| **客户端防误写护栏（`read_only=true` 连接选项）** | ① 前端锁定写入入口；② 会话初始化下发只读参数（PG `default_transaction_read_only=on`、MySQL/MariaDB `SET SESSION transaction_read_only=1`）；③ 后端对显式写语句、DDL 与切回读写模式（如 `SET ... READ WRITE`）做拦截返回 `ERR_READ_ONLY_DENIED`。 | 用于防止人手误操作；但 MySQL 某些隐式提交 DDL 或存储过程内部写操作仍受数据库账号权限制约，客户端不会将其伪装成数据库权限隔离。 |

### 3.2 双路径翻页语义（表浏览 vs 编辑器任意 SQL）

| 路径 | 数据来源 | 翻页语义与诚实边界 |
| :--- | :--- | :--- |
| **表数据浏览（`BrowseTable`）** | 实时查库 | 按稳定排序键（优先显式主键 / 非空唯一键，用户指定排序列后追加稳定键作 tie-breaker）实时查询当前页。**明确声明**：实时表浏览在静态数据下顺序稳定，但**不保证并发修改（尤其是修改了排序列的值、或插入/删除前页记录）时跨页不重不漏**。 |
| **SQL 编辑器执行（`ExecuteQuery`）** | **Execute-Once（只执行一次）** + `internal/resultbuf` 快照 | 编辑器中的 SQL **只向数据库执行一次**，后续翻页全部从该次执行产出的 `ResultBuffer` 快照切片读取，确保带 `RETURNING` 或副作用函数的语句绝不被二次执行。 |

**`ResultBuffer` 容量上限与释放契约**（内存与临时文件切换对界面透明）：
- **分级缓冲与上限**：小结果集（默认 ≤ 5,000 行且 ≤ 8 MiB）驻留内存；超过阈值自动溢写至本地缓存目录临时文件；单次执行设置可配置容量上限（默认 **50,000 行** 或 **64 MiB**），达上限时停止继续拉取并关闭数据库游标，返回 `truncatedByLimit: true`（提示用户缩小条件或使用流式导出）。
- **释放时机与过期规则**：同 Tab 下一次执行、Tab 关闭、连接关闭、应用退出时立即释放；非活跃 Tab 空闲超过 30 分钟或超出全局配额（默认 512 MiB）时按 LRU 回收。**快照过期后前端翻页返回 `ERR_RESULT_EXPIRED`，绝不自动重跑原 SQL**，须由用户显式点击重新执行。

---

## 4. 权威规则三：网格写入与并发冲突检测 (`internal/changeset` + `driver.TableWriteStarter`)

### 4.1 三维度独立判定 (`TableEditability`) 与列级能力
某张表在网格中允许哪些写入操作，由后端在 `TableWriteInspector.InspectWriteSchema` 中 fail-closed 计算并返回给前端：

```go
type RowIdentityKind string

const (
    RowIdentityNone          RowIdentityKind = "none"            // 无稳定唯一键
    RowIdentityPrimaryKey    RowIdentityKind = "primary_key"     // 真正非空唯一的显式主键
    RowIdentityUniqueNotNull RowIdentityKind = "unique_not_null" // 覆盖全表的显式非空唯一键
)

type TableEditability struct {
    CanWrite           bool            `json:"canWrite"`           // 连接非只读且为可写基表
    RowIdentity        RowIdentityKind `json:"rowIdentity"`        // 行可唯一定位方式
    KeyColumns         []string        `json:"keyColumns"`         // 构成稳定键的列名
    BatchTransactional bool            `json:"batchTransactional"` // 存储引擎是否支持整批原子回滚
    StorageEngine      string          `json:"storageEngine"`      // 如 InnoDB / MyISAM / heap / SQLite
    Reasons            []string        `json:"reasons,omitempty"`  // 受限原因事实码
}
```

**四库稳定键与可写性硬性约束**：
1. **稳定键完备性**：仅当 `RowIdentity` 为 **`primary_key`** 或 **`unique_not_null`** 且每条 `UPDATE` / `DELETE` 提供全部稳定键列的非空、未截断、非二进制、可比较原值时才允许改删；稳定键列绝不可因截断或二进制而从 `WHERE` 中省略。无稳定键表 (`RowIdentityNone`) 拒绝改删 (`ERR_ROW_NOT_IDENTIFIABLE`)，但若 `CanWrite == true` 仍允许网格 `INSERT`。
   - **SQLite 严格主键规则**：普通非 `STRICT` rowid 表上的 `TEXT PRIMARY KEY`、`INT PRIMARY KEY`、`INTEGER PRIMARY KEY DESC` 或未显式声明 `NOT NULL` 的复合主键在 SQLite 中允许重复 `NULL`，一律拒绝作为主键 (降级检索全列 `NOT NULL` 的非部分非表达式 `UNIQUE` 索引，均不满足则返回 `RowIdentityNone`)。仅以下四类主键可判为 `RowIdentityPrimaryKey`：(a) `WITHOUT ROWID` 表；(b) `STRICT` 表；(c) 单列精确 `INTEGER PRIMARY KEY` (`rowid` 别名，无 `origin="pk"` 自动索引)；(d) 全部主键列显式 `notnull = 1`。严禁使用隐式 `rowid` 延迟定位 (`VACUUM` 会重排 `rowid`)。
   - **PostgreSQL 索引键裁剪**：`PRIMARY KEY` 与 `UNIQUE NOT NULL` 均须按 `k.ord <= i.indnkeyatts` 排除 `INCLUDE (...)` 非键列，且排除部分索引 (`indpred IS NOT NULL`) 与表达式索引 (`attnum <= 0`)。
   - **MySQL / MariaDB 表达式索引安全**：`information_schema.STATISTICS.COLUMN_NAME` 必须按 `sql.NullString` 扫描，遇到函数/表达式索引立即排除，绝不阻断表结构探测；列可空映射采用 fail-closed `notNullMap`。
2. **列写入能力 (`Insertable` / `Updatable`)**：使用 PostgreSQL `attgenerated`/`attidentity`、MySQL `EXTRA` (`VIRTUAL GENERATED`/`STORED GENERATED`) 与 SQLite `PRAGMA table_xinfo` (`hidden=2/3`) 识别生成列与 `GENERATED ALWAYS AS IDENTITY` 列并标记只读；不可可靠比较类型 (`float`/`double`/`bytea`/`blob`/数组/复合/几何) 首版限制行内修改。前端仅消费后端下发的 `Insertable` / `Updatable` / `ReadOnlyReason`，不做方言判断。
3. **非事务表禁止整批提交**：MySQL / MariaDB 非 InnoDB (如 `MyISAM`) 标记 `BatchTransactional == false`，直接返回 `ERR_BATCH_NON_TRANSACTIONAL`。

### 4.2 六条核心执行边界与 `PlanStore` 单持有者状态机
1. **不可变 `ChangePlan` + `PlanStore` 状态机**：
   - `ChangePlan` 仅保存预览时锁定的不可变数据 (`SourceRef`、`SchemaFingerprint`、按固定顺序 **`Deletes → Updates → Inserts`** 排列的 `Steps`)。
   - `PlanStore` 唯一持有执行状态：`Ready → Preparing → Executing → Finished(Committed | NotCommitted | Unknown)`。仅建连前白名单可恢复错误 (SSH 主机指纹确认 `ERR_TUNNEL_FAILED + HostKeyChallenge`、SSH 凭据质询 `ERR_AUTH_FAILED + SSHAuthPrompt`、以及可明确识别的建连超时 `context.DeadlineExceeded` / `net.Error.Timeout()`) 释放回 `Ready` 并通过错误通道返回供前端 `runWithSSHChallenges` 复用同一 `planID`；其余所有失败 (含非超时连接错误如 SQLite 文件不存在、`BeginTableWrite` 锁超时/权限/SQLite busy、结构漂移、非事务引擎、上下文取消) 一律收口为 `Finished(NotCommitted)`。进入 `Executing` 后同一 `planID` 永久不可再执行；进入 `Finished` 立即释放 `Steps` 大负载，且 `defer` 清理严禁覆盖已写入的 `Finished` 终态。
   - **Wails 终态返回契约**：对于已产生明确执行终态 (`committed` / `not_committed` / `unknown`，含保留期内的终态缓存命中)，`ApplyGridChanges` 统一返回 `(resp, nil)`，确保前端 Promise 稳定读取 `resp.outcome`、`resp.conflictRowKey` 与 `resp.error`；仅交互式 SSH 质询、可重试建连超时及非法/过期/并发重入请求返回 `(zeroResp, appErr)`。
2. **受管操作租约 (`session.Manager.AcquireOperation`)**：
   - `PreviewGridChanges` 通过 `AcquireOperation(ctx, connID, db, nil)` 从本次租约直接取得 `SourceRef{ConnectionID, ConfigVersion, LifecycleEpoch, Target}`；`ApplyGridChanges` 传入 `&plan.Source`，锁内预登记可取消操作、锁外核对 `ResolvedConfig.ConfigVersion` 与目标后建连、回锁复查 `LifecycleEpoch` 与 `TunnelGen`。断连仅递增 `LifecycleEpoch` 并取消在途操作，不删除 `PlanStore` 终态记录。
3. **驱动原子保护与事务内 `SchemaFingerprint` 复核 (`TableWriteStarter` / `TableWriteTx`)**：
   - `BeginTableWrite` 在独立短连接上开启事务、取得表级保护 (PG `ACCESS SHARE`、MySQL/MariaDB `SHARED_READ` MDL、SQLite `BEGIN IMMEDIATE`) 并在同一事务内读取 `WriteSchema`，失败由驱动自行回滚。
   - `SchemaFingerprint` (SHA-256) 完整覆盖表属性与每列写入语义，包括完整 `Detail.ColumnType` (如 `DECIMAL(38,10)` vs `DECIMAL(38,2)`、`VARCHAR` 长度、`UNSIGNED`)、`HasDefault`、`DefaultValue`、`AutoIncrement`、`GeneratedKind`、`IdentityKind`、`Collation`、`Deterministic`、`SQLiteAffinity`、`WithoutRowID`、`Strict` 与比较策略；不一致直接回滚并返回 `ERR_SCHEMA_CHANGED`。
4. **驱动权威三态提交结果 (`CommitResult`)**：
   - `TableWriteTx.Commit(ctx)` 直接返回 `Committed | NotCommitted | Unknown`：仅按错误码与协议事实白名单判定 `NotCommitted` (PG 含 `pgx.ErrTxCommitRollback`、明确拒绝提交的 SQLSTATE 如 `22*`/`23*`/`25*`/`40000`/`40001`/`40002`/`40P01`/`42*`/`44*`/`53*`/`55*`；MySQL/MariaDB 含 `1048`/`1062`/`1205`/`1213`/`1290`/`1792`/`3819`/`4025` 及对应白名单 SQLSTATE)，**`40003` (`statement_completion_unknown`)**、连接/关停/内部异常、以及写包后任意断连或部分回包一律保守判 `Unknown` (`ERR_COMMIT_OUTCOME_UNKNOWN`, `RetrySafe: false`)；SQLite 采用本地文件提交错误码独立分类，不套用网络 `WriteSent` 规则。

### 4.3 分离新/原值绑定、No-op 剔除与方言原值校验谓词
- **互斥新值 (`NewCellValue`) 与独立原值 (`OriginalCellValue`)**：新值采用 `literal` / `null` / `default` 互斥模式；原值携带 `BrowseTable` 读取到的真实事实 (`Kind`, `Text`, `Truncated`, SQLite `StorageClass`)。
  - **SQLite 亲和性边界**：`BrowseTable` 同时读取 `typeof(<col>)` 填充 `StorageClass` 并在 `typeof == 'text'` 时保真返回原始文本 (防止 `DATETIME` 字符串被改写)。新值写入时 `TEXT`、无类型及 **`STRICT` 表的 `ANY` 列**保持原始输入文本 (含 `"000123"` 前导零与任意精度字符串；普通非 `STRICT` 表的 `ANY` 维持 `NUMERIC` 亲和性)；`NUMERIC`/`INTEGER` 列允许非数字文本 (如 ISO 时间戳、JSON) 原样按 `TEXT` 写入，对触发数值强转的数字字面量施加精确 `int64` 或严格 `big.Rat.SetFloat64(f)` 无舍入校验 (拒绝 `1e23` 等一切会舍入的数字并返回 `ERR_PRECISION_UNSUPPORTED`)；原值绑定按 `StorageClass` 忠实还原既有值 (如已有 `REAL 0.1`)，不套用新值精度限制。
- **No-op 剔除与 `UPDATE` `WHERE` 契约**：
  - 逐列比对新旧值 (严格区分 `NULL` vs `""` 与 SQLite `StorageClass`)，未变化单元格直接剔除；整行恢复原值则不生成 `UPDATE` (发 0 条写语句，不触发 `AFTER UPDATE` 触发器)。
  - 修改列原值为 `NULL` 时必须生成 `<col> IS NULL` (严禁生成 `= NULL` 或 `= ?`)；修改主键列本身时 `WHERE` 仍严格使用主键原值且不重复追加同一键列谓词。
- **按方言与排序规则生成精确比较谓词**：
  - **MySQL / MariaDB** (保持 `clientFoundRows=true` 核对 matched rows)：全部可编辑字符列 (含 `latin1` 等非 `utf8mb4` 列及 `utf8mb4_bin` 等 `PAD SPACE` 排序规则) 统一先转同字符集再逐字节比较：`CAST(CONVERT(<col> USING utf8mb4) AS BINARY) = CAST(CONVERT(? USING utf8mb4) AS BINARY)` (字符键列附加 `<col> = ?` 走索引)；MySQL `json` 采用 `CAST(<col> AS JSON) = CAST(? AS JSON)`。
  - **PostgreSQL**：`json` 采用 `<col>::text = $n`，`jsonb` 采用 `<col> = $n::jsonb`，非确定性排序字符列 (`!collisdeterministic`) 及 `citext` 采用 `<col>::text COLLATE "C" = $n` (键列附加 `<col> = $n`)。
  - **SQLite**：采用 `<col> COLLATE BINARY = ? AND typeof(<col>) = ?`，兼顾 `COLLATE NOCASE` 大小写敏感与动态存储类型区分。
- **原子回滚与精确行数校验**：任一条 `UPDATE` / `DELETE` 命中 `AffectedRows == 0` 立即回滚并返回 `ERR_CONCURRENCY_CONFLICT` (附 `ConflictRowKey`)；`AffectedRows > 1` 立即回滚并返回 `ERR_ROW_NOT_IDENTIFIABLE`；单行 `INSERT` 同样强制校验 `AffectedRows == 1` (如 PG `BEFORE INSERT` 触发器 `RETURN NULL` 跳过导致影响 0 行，立即回滚整批并返回 `ERR_TX_ABORTED`)。

---

## 5. 权威规则四：跨库改表计划与五态迁移报告

### 5.1 原子性由“版本 + 存储引擎 + 具体 DDL”共同决定
引擎绝不按数据库大类一刀切声明原子性，而是由 `MigrationPlanner` 结合**目标版本号、表存储引擎、以及本次实际包含的 DDL 语句集合**精确判定：
- **PostgreSQL**：普通多步 `ALTER TABLE` 在事务内可整体回滚（`AtomicityTransactional`）；但若计划包含 `CREATE INDEX CONCURRENTLY`、`ALTER TYPE ... ADD VALUE` 等不可事务化语句，须明确标示非事务边界。
- **MySQL / MariaDB**：DDL 会触发隐式提交。同表列/索引改动在 **MySQL 8.0+ 且 InnoDB** 下合并为单条多子句 `ALTER TABLE` 时标为 `AtomicitySingleStmt`；而在 **MySQL 5.7**、**MyISAM**、或跨多条语句（如同时重建外键/触发器）时，必须标为 `AtomicityNonAtomic` 并在执行前明示风险。
- **SQLite**：在事务内执行表重建时标为 `AtomicityTransactional`，但须显式声明将受影响的依赖视图与视图触发器。

### 5.2 五态迁移报告（`MigrationReport`）

每一步 DDL 的执行结果必须诚实落入以下 **5 种状态之一**：

```go
type StepOutcome string

const (
    StepApplied        StepOutcome = "applied"         // 已收到数据库确认生效
    StepRolledBack     StepOutcome = "rolled_back"     // 已确认由数据库事务回滚
    StepFailed         StepOutcome = "failed"          // 已收到数据库报错，确认未生效
    StepNotRun         StepOutcome = "not_run"         // 因前序失败或中止而未发出
    StepOutcomeUnknown StepOutcome = "outcome_unknown" // SQL 已发出但收到确认前断线/超时，结果未知！
)

type MigrationStepResult struct {
    Index         int         `json:"index"`
    Targets       []string    `json:"targets,omitempty"` // 本步显式选中的目标对象列表 (支持 PG 合并单条 TRUNCATE/DROP 多目标)
    Title         string      `json:"title"`
    SQL           string      `json:"sql"`
    Outcome       StepOutcome `json:"outcome"`
    ErrorCode     string      `json:"errorCode,omitempty"`
    RawDBError    string      `json:"rawDbError,omitempty"`
    RecoveryFact  string      `json:"recoveryFact,omitempty"` // 供 binding 映射恢复指引
}

type MigrationReport struct {
    PlanAtomicity     DDLAtomicity          `json:"planAtomicity"`
    OverallStatus     string                `json:"overallStatus"` // 'succeeded' | 'rolled_back' | 'partial_applied' | 'failed' | 'outcome_unknown'
    StepResults       []MigrationStepResult `json:"stepResults"`
    RequireInspectDDL bool                  `json:"requireInspectDdl"` // 出现 StepOutcomeUnknown 时为 true，禁止提示直接重试
}
```

> **核心安全原则**：只要任意步骤出现 `StepOutcomeUnknown` (可能产生持久副作用的 SQL 已发出，随后发生传输错误或连接中断，且未收到明确最终结果，含仅收到部分响应后断线)，`RequireInspectDDL` 必须为 `true`——**严禁在界面提示“直接重试”**，必须要求用户先按对应操作核对现状！
>
> **库管理对象清理 (`TRUNCATE` / `DROP`) 复用契约**：单表与批量清空表 (`TruncateTables`)、删除对象 (`DropObjects`，覆盖表 / 视图 / 物化视图 / 序列) 直接复用上述五态 `StepOutcome` 与 `MigrationStepResult` / `MigrationReport` 语义结构，不另造临时返回模型：
> - **预览与执行单源 + 后端目标快照校验**：后端提供轻量 `PreviewCleanup` 入口，与 `TruncateTables` / `DropObjects` 严格共用同一份 `buildCleanupSteps` 生成每步的显式目标列表 (`Targets`)、精确 SQL 与必要参数，同时返回不含凭据的通用目标快照 `OperationTargetSnapshot` (`ConnectionID`/`ConfigVersion`/`LifecycleEpoch`/`Engine`/`Host`/`Port`/`FilePath`/`Database`/`Schema`/`ReadOnly`，不触发读密码或 SSH 拨号，不引入 `PlanStore`/TTL/新锁)；执行时前端原样带回目标快照，后端直接复用 `session.Manager.AcquireOperation(..., expected)` 与 `expectedConfigVersion` 校验实际物理目标，一旦连接配置已改指另一库/文件 (如 SQLite `a.db` 改指 `b.db`) 即拒绝执行并要求重新预览。
> - **按真实数据库执行单位划分步骤并标注可能波及其他表 (`MayAffectOtherTables`)**：
>   - **PostgreSQL**：批量清空多表时合并为单条 `TRUNCATE TABLE "schema"."t1", "schema"."t2" [RESTART IDENTITY] RESTRICT` (仅在用户显式勾选时才附加 `CASCADE`，默认关闭)，回报为“1 步、多目标” (`AtomicitySingleStmt`)，确保同时选中含外键父子表在默认 `RESTRICT` 下即可清空而不必开启 `CASCADE`；由于不带 `ONLY` 的 `TRUNCATE` 默认包含分区与继承子表，所有 PG `TRUNCATE` 以及开启 `CASCADE` 的 PG `DROP` 均标为 `MayAffectOtherTables=true`。删除多个同类型对象且未启用遇错继续时同样可合并为 `DROP <KIND> "schema"."o1", "schema"."o2" RESTRICT`，绝不静默级联删未选依赖对象。同时选中视图与物化视图且保持 `RESTRICT` 时，两种对象无法写进同一条 `DROP`，二者之间又可能存在任一方向的依赖，因此改为逐对象各一步：预览列出的每条 SQL 与执行时完全一致，执行前在专用连接上读取所选对象之间的 `pg_depend` 依赖 (含经行类型及其数组类型、索引表达式、列默认值等随对象一并删除的附属对象形成的依赖)，按“依赖方先删”重排这些步骤 (遇错继续模式下的逐对象视图步骤同样处理)。默认遇错停止时，若所选对象之间存在循环依赖，逐条 `RESTRICT` 无论怎样排序都无法完成，此时在发出任何 `DROP` 前报错并列出这些对象 (同类对象提示先删除已选中的、依赖这组对象的其他对象，再只选这组对象重新发起，以便合并为一条 `DROP`；视图与物化视图互相依赖时提示只能勾选 `CASCADE`)；依赖读取失败同样在发出任何 `DROP` 前报错。可能被前序语句连带删除的后续分组改为逐对象各一步：勾选 `CASCADE` 时视图之后的物化视图，以及无论是否勾选 `CASCADE` 时表或视图之后的序列 (表或视图会连带删除其列拥有的序列，`RESTRICT` 下也是如此)。PG `DROP` 在发出第一条语句前，于同一专用连接上用一条查询 (即同一份目录快照) 读取删除依据：各目标的 OID 与类型，以及按 `pg_depend` 推算出的每一步会连带删除的后续目标 (自动、内部与分区依赖，如列拥有的序列、分区；勾选 `CASCADE` 时还包括普通依赖；按 OID 对应到目标)；读取失败，或某个目标名已属于与所选类型不同的对象，即在发出任何 `DROP` 前报错。每一步在自己的事务中执行 (显式 `BEGIN ISOLATION LEVEL READ COMMITTED`，使 `DROP` 后的复查能看到其他会话期间提交的 Schema 改名，不被 `REPEATABLE READ` 的旧快照挡住)：先在加锁前读取一次目标 Schema 的 `pg_namespace` 行 (OID 与 `xmin`) 作为加锁前的对照；该 Schema 已不存在时立即回滚并报“目标 Schema 已不存在、未发出 `DROP`”，不再加锁 (以免把原因报成锁或关系错误)，读取本身失败时保留原始错误；随后对该步每个目标只解析不执行一条读取它的查询 (协议层 Parse 未命名语句 `SELECT 1 FROM "schema"."name"`)，解析时取得的 `ACCESS SHARE` 锁持有到事务结束，期间这些关系不会被改名、移走或删除，所在 Schema 中也不会有其他关系占用这些名称。这种加锁不修改任何元数据，不触发 DDL 事件触发器，且只在执行时才检查权限，所以与 `DROP` 一样只需 Schema 的 `USAGE`，Schema 所有者仍可删除其他角色拥有的关系；表、视图、物化视图、序列都适用 (`LOCK TABLE` 不支持后两者，`COMMENT` 需要对象属主权限)。随后用同一条查询、同一份快照读取每个目标的 OID、类型及其所属 Schema 的 OID 与 `xmin`，核对每个名称仍指向执行开始时的 OID 与类型；只有关系身份全部一致、且这一行的 Schema 与加锁前读到的那一行 (OID 与 `xmin`) 相同时才继续 (把它当作提交前复查的基准；Schema 名在加锁期间被改走再改回也会改变 `xmin`，据此判定锁可能落到了另一个 Schema 的同名对象上，在发出 `DROP` 前停止并报“加锁期间 Schema 变化、未发出 `DROP`”，与下文 `DROP` 后复查不一致而“整步回滚”相区分)，通过后才发出预览中的 `DROP`。关系锁无法固定 Schema 名的指向，因为改名 Schema 不加任何锁，所以 `DROP` 之后、`COMMIT` 之前还要在同一事务中复查：每个目标的原 OID 都已不存在，且该 Schema 名仍对应 `DROP` 前核对的同一行 `pg_namespace` (OID 与 `xmin` 都不变，改名后再改回也会改变 `xmin`)，否则回滚整步。名称已指向其他对象、复查不通过或无法加锁时停止该步，不删除任何对象，并在报告中说明原因 (无法加锁时明确写出没有发出 `DROP`)，提示刷新对象列表后重新预览。目标不存在 (`42P01`) 或已被替换时，只有原对象执行前存在、某个已生效的前序步骤按依据会连带删除它、且按原 OID 复查确已消失，才记为已生效；执行前本就不存在、没有前序步骤能连带删除它、原对象仍在 (例如被其他会话改名) 或复查失败的目标，一律按失败处理。由于每一步都在事务中，`COMMIT` 发出前的任何失败都确定未生效 (记为失败、已回滚或未执行)；服务端对 `COMMIT` 明确回复 `ROLLBACK` 时记为已回滚；只有 `COMMIT` 已发出却未收到明确结果才记为结果未知。
>   - **MySQL / MariaDB**：`TRUNCATE TABLE \`db\`.\`tbl\`` 与 `DROP TABLE|VIEW|SEQUENCE \`db\`.\`name\`` 均会隐式提交，仍按逐表/逐对象执行 (`AtomicitySingleStmt` / `AtomicityNonAtomic`) 并诚实回报已生效 / 失败 / 未执行 / 结果未知。
>   - **SQLite**：SQLite 不支持 `TRUNCATE TABLE`，每张表的清空**统一包裹在单表显式事务 (`BEGIN IMMEDIATE ... COMMIT`，任一报错立即 `ROLLBACK`)** 中执行 `DELETE FROM "tbl"` (及勾选重置自增且 `sqlite_sequence` 存在时追加参数化 `DELETE FROM sqlite_sequence WHERE name = ?`)，防止删除触发器使用 `RAISE(FAIL, ...)` 导致单步失败后留下部分删除；删除对象执行 `DROP TABLE "tbl"` / `DROP VIEW "view"`。由于 `DELETE FROM` 会触发适用的删除触发器，且启用外键时 `DELETE FROM` 与 `DROP TABLE` 隐式删行均可能触发 `ON DELETE` 动作波及其他表，SQLite 清空表与删表均标为 `MayAffectOtherTables=true` 并在确认前明示。
> - **后端强门禁与未知核对**：客户端只读连接 (`ReadOnly=true`) 在后端直接拒绝 (`ERR_READ_ONLY_DENIED`)；每条清理语句执行出错时先记录其 `WriteSent()` 发送事实——只要语句已发送、发生传输错误且未收到服务端明确最终结果 (无论是否曾读到部分响应字节)，立即停止后续步骤并回报 `StepOutcomeUnknown` (`RequireInspectDDL=true`)，界面须提供与操作匹配的核对入口 (`DROP` 核对对象是否存在、`TRUNCATE` 核对表数据)。PG `DROP` 的每一步在自己的事务中执行，这条规则作用于该事务的 `COMMIT`。

### 5.3 SQLite 含视图与 `INSTEAD OF` 触发器的安全表重建流程
当 SQLite 需要重建表结构 (修改列类型、约束、顺序等) 时，仅保留底表触发器是不够的：经 SQLite 3.38.2 / 3.45.1 实测，`DROP VIEW` 会级联静默删除挂在该视图上的所有 `INSTEAD OF` 触发器，导致原可写视图失效。

完整事务重建步骤如下：
1. **收集依赖对象**：
   - 底表关联的 `index` 与底表 `trigger`；
   - 所有直接或间接引用底表的 `view` 定义 (按依赖拓扑序)；
   - **所有挂在上述受影响视图上的 `INSTEAD OF` 触发器** (`SELECT name, sql FROM sqlite_master WHERE type='trigger' AND tbl_name IN (<affected_views>)`)。
2. 读取 `PRAGMA foreign_keys` 原值；若为开启态，在事务外执行 `PRAGMA foreign_keys = OFF;` (`defer` 保证无论成功或失败均恢复原值)。
3. `BEGIN IMMEDIATE;`
4. 按逆依赖序 `DROP VIEW` 暂删所有受影响视图 (避免后续 `DROP TABLE` / `ALTER TABLE RENAME` 在 `legacy_alter_table=OFF` 下触发引用报错)。
5. 创建新结构临时表 `_tmp_rebuild_<table>_<ts>` 并按精确列映射迁移数据 (`INSERT INTO _tmp (...) SELECT ... FROM <table>`)。
6. `DROP TABLE <table>;` → `ALTER TABLE _tmp RENAME TO <table>;`
7. 重建底表所有 `index` 与底表 `trigger`。
8. 按正依赖序重建所有暂删的 `view`，并对每个视图执行 `EXPLAIN SELECT * FROM <view> LIMIT 0` 校验列引用完整性 (若用户删除了视图依赖列，此处立刻报错并整事务 `ROLLBACK`，返回冲突视图名)。
9. **按序恢复所有收集到的视图 `INSTEAD OF` 触发器**。
10. 执行 `PRAGMA foreign_key_check;` (外键违背则整事务 `ROLLBACK`)。
11. `COMMIT;` (若 `COMMIT` 阶段断线则汇报 `StepOutcomeUnknown`)。
12. 恢复原 `PRAGMA foreign_keys` 设置。

---

## 6. 配套基础能力 (SSH / TLS、SQL 拆分、流式导入导出)

- **SSH 隧道池 (`internal/tunnel`)**：支持密码、私钥 (含 Passphrase) 与系统 SSH Agent；通过 `sshClient.DialContext` 直接注入 `pgx` / `mysql` Dialer (不占本地监听端口)；每 30 秒心跳保活；Known Hosts 首次指纹确认持久化；隧道断线时同步将依赖它的活跃 `TabSession` 切入 `SessionLost`。
- **SSL/TLS**：统一 `disable` / `prefer` / `require` / `verify-ca` / `verify-full` 与自定义 CA/Client 证书。
- **唯一多方言 SQL 拆分器 (`internal/sqlsplit`)**：编辑器使用的 `Split(string, Dialect)` 与导入使用的增量流式扫描器 `Scan(io.Reader, Dialect, ...)` 统一落在 `internal/sqlsplit` 内共用同一套方言词法与复合语句状态机，跳过引号、注释、PG `` `$$tag$$` `` 美元引号、MySQL `DELIMITER` 与复合触发器块，输出每条语句的起止偏移、行号及粗分类 (`BEGIN`/`COMMIT`/`ROLLBACK`/写语句/DDL/`StartsNextTx`)；遇到未支持的 `COPY ... FROM stdin` 数据段或 `psql` / MySQL 客户端元命令 (如 `\connect`、`\.`、`SOURCE`) 时立即在该行报错停止，严禁当作普通 SQL 跳过后继续。
- **流式导入导出 (`internal/transfer`)**：纯后端流式引擎，零 Wails 依赖，导入端只消费 `internal/sqlsplit.Scan` 产出的完整语句，通过节流进度回调向 `TransferBinding` 推送 `transfer:progress`；导入/导出预览与执行共用通用目标快照 `OperationTargetSnapshot` (由 `AcquireOperation(..., expected)` 复核实际物理目标，不存计划无 TTL)。`CancelTransfer` 先禁止派发下一语句/表，再通过已有 `ExecutionCanceler` 中断在途数据库调用；若旁路取消失败或超时，则调用专用连接上可安全唤醒阻塞 I/O 的中断入口 (`AbortInFlight`，触发底层 `connCancel` 与 socket 立即超时，避免 `OperationLease.Context()` 无法单独打断 PG/MySQL 的 `connCtx`)，并始终由任务协程独占完成收尾与 `lease.Release()`：
  - **多选表流式导出 `.sql` (声明范围内的同方言往返保真)**：
    - **往返保真定义、Schema 作用域与分阶段写出**：明确承诺「同方言、在声明支持的表结构范围内，可恢复原始数据与约束」；**不做 Schema 重映射或 SQL 字符串改写**，自产文件头注明源库与源 Schema，显式限定名按原名执行 (适用于清空重建当前目标或恢复至另一个空数据库的同名 Schema)。通过轻量 `PreviewExportSQL` 与正式导出共用驱动专用 `TableExportInspector` 分离建表 DDL、所属序列定义与状态、外键依赖、独立索引 (`StandaloneIndexes`)、表触发器与列元信息 (不直接照搬展示用 `GetTableDDL`)；仅在包含结构 (`IncludeDDL=true`) 时允许勾选 `DROP TABLE IF EXISTS`。导出严格按四阶段顺序写出：① 逆依赖序 `DROP TABLE IF EXISTS` (子表先于父表)；② 按父表先于子表拓扑序建每张表——普通 `SERIAL`/`BIGSERIAL` 先建所属序列再 `CREATE TABLE` 并绑定 `OWNED BY`，**每建完一张表立即建好尚未由建表语句创建的独立索引 (`StandaloneIndexes`)** (不重复输出已由 `PRIMARY KEY` / 内联 `UNIQUE` / `SHOW CREATE TABLE` 自动生成的索引，同时保留供子表外键引用的独立唯一索引)；③ 按父表先于子表拓扑序写批量 `INSERT` (跳过 `VIRTUAL`/`STORED` 生成列；PostgreSQL `GENERATED ALWAYS AS IDENTITY` 必须保留原值并输出 `OVERRIDING SYSTEM VALUE`)；④ 装载后统一写表触发器 (防止数据回放再次触发审计写入)，并在完整含结构恢复 (`IncludeDDL=true`) 时按导出期间采得的**源序列 `(last_value, is_called)`** (及 SQLite `sqlite_sequence` 真实 `seq`) 恢复后续发号状态；「仅数据」导入已有表时默认不改目标序列。对循环外键依赖或当前范围无法可靠处理的结构特性 (如分区表、表继承、自定义域/枚举类型、排他约束、PG 依赖外部函数的触发器、无序列读权限)，导出前明确指出具体对象并拒绝；若存在指向未选中表的外部外键 (`ExternalFKParents`)，`PreviewExportSQL` 在开始前返回缺失父表列表供补选或在允许继续时明确标为「目标库须已存在外部父表」的恢复前提。
    - **一致性快照保证**：多表导出在同一专用只读连接上开启单一读快照事务——**MySQL / MariaDB 必须先在专用连接上执行 `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ` 再执行 `START TRANSACTION WITH CONSISTENT SNAPSHOT, READ ONLY`** (防止继承服务端 `READ COMMITTED` 导致忽略 `WITH CONSISTENT SNAPSHOT`)；PostgreSQL 执行 `BEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY` (**表数据来自同一读快照，序列恢复的是读取序列时观察到的 `(last_value, is_called)`，因 PG 序列变更不受表数据 MVCC 快照约束，不为此额外加锁**)；SQLite 执行 `PRAGMA query_only = ON` + `BEGIN DEFERRED`。若所选表包含 `MyISAM` 等非事务表无法保证跨表同一时点一致性，在预览、导出前与结果中明确提示 (同时声明此功能面向所选表迁移，不替代整库逻辑备份工具)。
    - **可兑现的流式上限、模式无关字面量与安全落盘**：批量 `INSERT` 同时受 **行数 (`BatchRows`) 与编码后字节数 (`MaxBatchBytes`)** 双重限制，与导入单句字节上限 (`ImportMaxStmtBytes`) 保持一致；若单行本身超限则立即指出表名与原因并失败，绝不导出自身读不回来的文件。长文本与 `BLOB` 必须抓取完整原始字节后序列化，严禁输出 `CellValue.Text` 的截断预览；MySQL / MariaDB 字符串采用与目标 `NO_BACKSLASH_ESCAPES` 设置无关的写法 (不含反斜杠与控制字符的普通文本用单引号双写 `''`，含反斜杠或控制字符的 UTF-8 文本输出 `CONVERT(X'<hex>' USING utf8mb4)`)；SQLite 导出复用 `BrowseTable` 的宽表投影策略 (`<= 1000` 列投影值与 `typeof`，`> 1000` 列仅投影防 `DATETIME` 改写的文本保真表达式并由驱动原始值推断存储类，避免超过默认 2000 列上限)。写入先使用目标目录唯一临时文件 (`os.CreateTemp`)，全部 `Flush` + `Sync` + `Close` 成功后才替换目标文件，取消或失败时清理临时文件并完整保留原文件。
  - **库管理流式导入 `.sql`**：支持 Hesper 自产 `.sql` 文件与已声明的普通方言 SQL 脚本，预览 (`PreviewImportSQL`) 与执行 (`ImportSQLFile`) 共用 `OperationTargetSnapshot` 经 `AcquireOperation(..., expected)` 绑定实际物理目标，在起始库 / 起始 Schema 的独立隔离连接上按 `sqlsplit.Scan` 增量执行 (显式限定名按原名执行，不受 `SET search_path` 改写)；客户端只读连接严格拦截。
    - **权威事务状态判定、首句事务模式拦截与遇错继续边界**：
      - 专用导入连接启动时先确认 MySQL / MariaDB 处于 `autocommit = 1`；**无论当前是否在显式事务内，从脚本第一句起就在发送前拒绝不支持的事务模式** (`SET ... autocommit = 0/OFF` 等修改 `autocommit` 的语句、`XA ...`、PG 两阶段提交 `PREPARE/COMMIT/ROLLBACK TRANSACTION`)，避免脚本绕过 `BEGIN` 隐式开启事务导致收尾误报成功。
      - 「跳过错误继续 (`ContinueOnError`)」**仅可用于在报错前与报错后均确认处于显式事务外、连接仍健康且服务端明确返回拒绝错误的语句**。事务状态**以可确认的连接/服务端状态为准，SQL 粗分类仅作辅助**：PostgreSQL 读取协议层 `PgConn().TxStatus()` (`'I'`/`'T'`/`'E'`)；MySQL / MariaDB 显式事务内**在发送前即拒绝已知会隐式提交的语句 (如普通 `CREATE TABLE`/`ALTER`/`DROP`/`TRUNCATE`) 或不能可靠判定边界的语句**，仅放行明确不提交的 `CREATE TEMPORARY TABLE`/`DROP TEMPORARY TABLE`，且 MariaDB 严禁仅凭报错后的 `@@in_transaction=0` 跳过继续 (错误本身可能已终止事务)；SQLite 将最外层 `SAVEPOINT` 纳入活跃事务态。显式事务内任一语句出错立即停止并执行 `ROLLBACK`，文件结束仍有活跃事务绝不替用户提交；**绝不把一次成功的 `ROLLBACK` 当成隐式提交后先前写入已撤销的证明，仅在确认未发生隐式提交且活跃事务确已回滚成功时才汇报「事务性改动已回滚」(不向写过 MyISAM 等非事务表的用户承诺所有改动都已撤销)**。
    - **取消、最终结果未知判定与计数语义**：严格区分「用户请求取消」与「数据库已确认未生效」；在执行任何状态探测或 `ROLLBACK` 前，必须先保存出错语句的 `WriteSent()` 发送事实——**只要可能产生持久副作用的语句已发送 (含写/DDL/`COMMIT` 以及无法排除持久副作用的语句如 `SELECT pg_catalog.setval(...)`，不维护穷尽函数黑名单)、随后发生传输错误、且未收到服务端明确最终结果 (无论是否曾收到过部分响应字节)，即判定 `outcome_unknown` 且优先级高于 `canceled`**，必须保留精确语句序号与行号并置 `RequireInspectDDL = true`。进度与结果统一使用「执行成功语句数」，严禁标为「已提交数」。
  - **CSV / JSON 流式读写**：复用同一套 `internal/transfer` 任务状态机、进度事件与 `useTransferStore` (PostgreSQL 导入优先走 `pgx.CopyFrom`)。
