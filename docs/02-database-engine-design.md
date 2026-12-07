# 02. 数据库引擎与核心行为契约

本文档是 `Hesper` 中**驱动小接口拆分、取消与断线语义、只读与翻页契约、网格并发写入规则、以及对象清理的执行与结果报告**的**唯一权威定义**。前端交互与测试验收均以此处规则为准。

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

// 仅支持会话内原地切库的驱动（MySQL/MariaDB 的 USE）实现；PostgreSQL 不实现此接口而采用重建连接切库
type DatabaseSwitcher interface {
    SwitchDatabase(ctx context.Context, db string) error
}

// PostgreSQL 第二驱动验证暴露的最小增量接口：仅具备 Database -> Schema -> Table 层级的驱动实现（如 SET search_path）
type SchemaSwitcher interface {
    SwitchSchema(ctx context.Context, schema string) error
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
   - `ChangePlan` 仅保存预览时锁定的不可变数据 (`SourceRef`、可选物理对象标识 `ExpectedIdentity`、`SchemaFingerprint`、按固定顺序 **`Deletes → Updates → Inserts`** 排列的 `Steps`)。对 PostgreSQL，浏览读表在单次短只读事务内锁表并核对物理三元组 `(DatabaseOID, SchemaOID, RelationOID)` 与 `FieldDescriptions().TableOID`，未能核实身份时保留已读数据仅供查看但强制降级只读 (`CanWrite = false`, `TableIdentity = nil`)；预览与执行阶段对 PG 均强制校验完整非零 `ExpectedIdentity` (含纯新增草稿)：预览阶段校验失败直接返回 `ERR_SCHEMA_CHANGED` 且不签发 `planId`，执行阶段开启写事务后校验失败则返回 `ERR_SCHEMA_CHANGED` 并回滚。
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

## 5. 权威规则四：对象清理的执行与结果报告

库管理的清空表 (`TruncateTables`，单表与批量) 与删除对象 (`DropObjects`，覆盖表 / 视图 / 物化视图 / 序列) 按真实数据库的执行单位拆成若干步，执行结果统一写入下面的五态报告，不另造临时返回模型。

### 5.1 五态结果与执行报告 (`MigrationReport`)

每一步的执行结果必须诚实落入以下 **5 种状态之一**：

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
    Completion     StepCompletion   `json:"completion,omitempty"`     // PG DROP 已生效步骤：explicit 本步语句执行并提交，cascaded 由前序步骤删除
    Cascaded       []CascadedTarget `json:"cascaded,omitempty"`       // 本步目标中由其他步骤删除的目标及删除它的步骤，不论本步结果
    AlsoRemoved    []RemovedTarget  `json:"alsoRemoved,omitempty"`    // 本步提交的事务同时删除的其他步骤的已选目标
    ChangedTargets []string         `json:"changedTargets,omitempty"` // 本步无法确认仍是执行开始时那个对象的名称
}

type MigrationReport struct {
    PlanAtomicity     DDLAtomicity          `json:"planAtomicity"`
    OverallStatus     string                `json:"overallStatus"` // 'succeeded' | 'rolled_back' | 'partial_applied' | 'failed' | 'outcome_unknown'
    StepResults       []MigrationStepResult `json:"stepResults"`
    RequireInspectDDL bool                  `json:"requireInspectDdl"` // 出现 StepOutcomeUnknown 时为 true，禁止提示直接重试
    Removal           *RemovalSummary       `json:"removal,omitempty"` // PG DROP：按删除记录去重的计数
}
```

整批的原子性 (`PlanAtomicity`) 由预览与执行共用的步骤划分决定：只有一步时为 `single_stmt`，即一条语句，例如 PostgreSQL 把所选的多张表合并成的一条 `TRUNCATE`；SQLite 只清空一张表时为 `transactional`，该表的清空在单表事务中执行，任一语句报错即整体回滚；超过一步时为 `non_atomic`，各步逐个执行，已生效的步骤不会因后续步骤失败而回滚。

> **核心安全原则**：只要任意步骤出现 `StepOutcomeUnknown` (可能产生持久副作用的 SQL 已发出，随后发生传输错误或连接中断，且未收到明确最终结果，含仅收到部分响应后断线)，`RequireInspectDDL` 必须为 `true`——**严禁在界面提示“直接重试”**，必须要求用户先按对应操作核对现状！

### 5.2 清理规则

- **预览与执行单源 + 后端目标快照校验**：后端提供轻量 `PreviewCleanup` 入口，与 `TruncateTables` / `DropObjects` 严格共用同一份 `buildCleanupSteps` 生成每步的显式目标列表 (`Targets`)、精确 SQL 与必要参数，同时返回不含凭据的通用目标快照 `OperationTargetSnapshot` (`ConnectionID`/`ConfigVersion`/`LifecycleEpoch`/`Engine`/`Host`/`Port`/`FilePath`/`Database`/`Schema`/`ReadOnly`，不触发读密码或 SSH 拨号，不引入 `PlanStore`/TTL/新锁)；执行时前端原样带回目标快照，后端直接复用 `session.Manager.AcquireOperation(..., expected)` 与 `expectedConfigVersion` 校验实际物理目标，一旦连接配置已改指另一库/文件 (如 SQLite `a.db` 改指 `b.db`) 即拒绝执行并要求重新预览。预览界面写明“按名称选择对象。预览不访问目标库，执行时核对连接并解析对象”，预览到执行之间不在目标库上加锁。
- **按真实数据库执行单位划分步骤并标注可能波及其他表 (`MayAffectOtherTables`)**：
  - **PostgreSQL**：
    - **影响范围**：
      - 批量清空多表时合并为单条 `TRUNCATE TABLE "schema"."t1", "schema"."t2" [RESTART IDENTITY] RESTRICT` (仅在用户显式勾选时才附加 `CASCADE`，默认关闭)，回报为“1 步、多目标” (`AtomicitySingleStmt`)，确保同时选中含外键父子表在默认 `RESTRICT` 下即可清空而不必开启 `CASCADE`。删除多个同类型对象且未启用遇错继续时同样可合并为 `DROP <KIND> "schema"."o1", "schema"."o2" RESTRICT`。`RESTRICT` 的边界：这条语句的目标之外、需要 `CASCADE` 才能移除的依赖对象会使数据库拒绝删除；分区、列拥有的序列等仍可能随所属对象删除 (预览提示见下一条)。
      - `MayAffectOtherTables`：不带 `ONLY` 的 `TRUNCATE` 默认包含分区与继承子表，所有 PG `TRUNCATE` 均为 `true`；`DROP` 含表或开启 `CASCADE` 时为 `true` (`RESTRICT` 下删除表同样会删除其分区，分区可能位于其他 Schema，也会删除列拥有的序列)，未开启 `CASCADE` 且只删视图、物化视图或序列时为 `false`。预览警告按所选类型区分：含表时提示“删除分区父表可能同时删除未选中的分区；列拥有的序列也可能随所属对象删除”，不含表但含普通视图时仅提示“列拥有的序列也可能随所属视图删除” (分区提示仅用于表)，执行报告只带 `MayAffectOtherTables` 标志。标志为 `true` 时，执行前对同一连接、同一库的全部浏览标签做网格门禁 (正在提交或提交结果未知的标签阻止执行，普通草稿保留)，执行后其余同库标签标为过期而不显示已删除，`DROP` 还会使同库其他 Schema 的对象树与补全缓存失效。
      - 同时选中视图与物化视图且保持 `RESTRICT` 时，两种对象无法写进同一条 `DROP`，二者之间又可能存在任一方向的依赖，因此改为逐对象各一步：预览列出的每条 SQL 与执行时完全一致，执行前在专用连接上读取所选对象之间的 `pg_depend` 依赖 (含经行类型及其数组类型、索引表达式、列默认值等随对象一并删除的附属对象形成的依赖)，按“依赖方先删”重排这些步骤 (遇错继续模式下的逐对象视图步骤同样处理)。默认遇错停止时，若所选对象之间存在循环依赖，逐条 `RESTRICT` 无论怎样排序都无法完成，此时在发出任何 `DROP` 前报错并列出这些对象 (同类对象提示先删除已选中的、依赖这组对象的其他对象，再只选这组对象重新发起，以便合并为一条 `DROP`；视图与物化视图互相依赖时提示只能勾选 `CASCADE`)；依赖读取失败同样在发出任何 `DROP` 前报错。可能被前序语句连带删除的后续分组改为逐对象各一步：勾选 `CASCADE` 时视图之后的物化视图，以及无论是否勾选 `CASCADE` 时表或视图之后的序列 (表或视图会连带删除其列拥有的序列，`RESTRICT` 下也是如此)。
    - **执行守护**：
      - `DROP` 在发出第一条语句前，于同一专用连接上用一条查询 (即同一份目录快照) 读取删除依据：各目标的 OID 与类型，以及按 `pg_depend` 推算出的每一步会连带删除的后续目标 (自动、内部与分区依赖，如列拥有的序列、分区；勾选 `CASCADE` 时还包括普通依赖；按 OID 对应到目标)；读取失败，或某个目标名已属于与所选类型不同的对象，即在发出任何 `DROP` 前报错。
      - `TRUNCATE` 与 `DROP` 的每一步都在自己的事务中执行，开启事务、设置等锁上限与解读 `COMMIT` 回执由驱动共用：显式 `BEGIN ISOLATION LEVEL READ COMMITTED` (使 `DROP` 后的复查能看到其他会话期间提交的 Schema 改名，不被 `REPEATABLE READ` 的旧快照挡住)，随后用 `set_config('lock_timeout', ..., true)` 为本事务设置等锁上限 (5 秒；会话已有更短的非零 `lock_timeout` 时取更短值，原值为 0 表示不限；它约束每一次锁等待，包括 `COMMIT` 时延迟检查的等锁，不是整批时限，事务结束即恢复)。`TRUNCATE` 在事务中只执行预览里的那一条语句，下面的 OID 与 Schema 守护只属于 `DROP`。
      - `DROP` 在加锁前读取一次目标 Schema 的 `pg_namespace` 行 (OID 与 `xmin`) 作为对照；该 Schema 已不存在时立即回滚并报“目标 Schema 已不存在、未发出 `DROP`”，不再加锁 (以免把原因报成锁或关系错误)，读取本身失败时保留原始错误。随后对该步每个目标只解析不执行一条读取它的查询 (协议层 Parse 未命名语句 `SELECT 1 FROM "schema"."name"`)，解析时取得的 `ACCESS SHARE` 锁持有到事务结束，期间这些关系不会被改名、移走或删除，所在 Schema 中也不会有其他关系占用这些名称。依据预测本步会连带删除、尚无删除记录的后续已选目标 (候选) 在这些目标之后按同样方式加锁，顺序固定为先本步目标、后候选。这种加锁不修改任何元数据，不触发 DDL 事件触发器，且只在执行时才检查权限，所以与 `DROP` 一样只需 Schema 的 `USAGE`，Schema 所有者仍可删除其他角色拥有的关系；表、视图、物化视图、序列都适用 (`LOCK TABLE` 不支持后两者，`COMMENT` 需要对象属主权限)。
      - 随后用同一条查询、同一份快照读取每个目标与候选的 OID、类型及其所属 Schema 的 OID 与 `xmin`，核对每个名称仍指向执行开始时的 OID 与类型。候选的名称已不指向原对象 (原名下找不到或换成另一 OID / 类型) 时，在发出 `DROP` 前回滚本步并报“本步预计会连带删除已选的…，但原名下未找到预期对象，本步未发送 DROP”，因为这条 `DROP` 可能连带删除无人核对过的同名对象。只有关系身份全部一致、且这一行的 Schema 与加锁前读到的那一行 (OID 与 `xmin`) 相同时才继续，并把它当作提交前复查的基准；Schema 名在加锁期间被改走再改回也会改变 `xmin`，据此判定锁可能落到了另一个 Schema 的同名对象上，在发出 `DROP` 前停止并报“加锁期间 Schema 变化、未发出 `DROP`”。通过后才发出预览中的 `DROP`。
      - 关系锁无法固定 Schema 名的指向，因为改名 Schema 不加任何锁，所以 `DROP` 之后、`COMMIT` 之前还要在同一事务中复查：每个目标的原 OID 都已不存在，且该 Schema 名仍对应 `DROP` 前核对的同一行 `pg_namespace` (OID 与 `xmin` 都不变)，否则回滚整步。名称已指向其他对象、复查不通过或无法加锁时停止该步，不删除任何对象，并在报告中说明原因 (无法加锁时明确写出没有发出 `DROP`)，提示刷新对象列表后重新预览。
    - **提交结果**：
      - `COMMIT` 发出前的任何失败都确定未生效 (记为失败、已回滚或未执行)。服务端对 `COMMIT` 明确回复 `ROLLBACK` 时记为已回滚；服务端以错误拒绝 `COMMIT` 时事务已结束且未生效，记为失败并保留原始 SQLSTATE；只有 `COMMIT` 已发出却未收到明确回执才记为结果未知。
      - 一次锁等待被上述上限结束 (`55P03` 且由锁超时本身触发，按错误的 `Routine` 字段识别，与服务端语言无关) 时记为 `ERR_LOCK_TIMEOUT`，报告写“等待数据库锁超时 (上限 N 秒)”，N 为本事务实际生效的上限。这也包括 `COMMIT`：触发器排入的延迟约束检查在 `COMMIT` 时执行，等锁超时后服务端拒绝提交，报告写“服务端拒绝了 COMMIT，整步已回滚”。其他 `55P03` (如 `NOWAIT` 拒绝) 只写“未能取得锁”。两者都保留原始 SQLSTATE，不自动重试。
      - 默认遇错停止；勾选遇错继续时，只有本步事务已确认结束才继续，后续步骤各自完整守护。
    - **报告归属**：
      - `DROP` 之后，候选中原 OID 已在本事务内消失的，就是本步已证明删除的已选目标；原 OID 仍在的 (例如其所属关系已变) 留给它自己的步骤。只有服务端明确回复提交成功后，服务才按原 OID 为本步的目标与这些候选各记一条删除记录 (一个原对象只有一条)；回滚、拒绝提交或 `COMMIT` 结果未知都不产生记录，执行前的依赖预测本身也从不计入。
      - 后续步骤的目标全部有记录时不发送任何语句，记为已生效 (`Completion=cascaded`)，之后占用旧名的新对象不受影响。只有部分目标有记录的合并步骤停止，不改写预览 SQL，并逐个名称说明已随第几步删除，其余目标写“本步未执行，现状未核实”。没有记录而原名下找不到或换了对象的目标按目标变化 (`ERR_SCHEMA_CHANGED`) 失败，查过原 OID 确已消失才写“原对象已不存在，无法确认删除来源”；执行前本就不存在的目标按普通失败处理。
      - 整批结束后，服务把删除记录一次性分配到报告：目标所在步骤不论已生效、失败还是未执行，都在 `Cascaded` 中列出由其他步骤删除的目标，删除它们的步骤在 `AlsoRemoved` 中列出，`Removal` 按记录去重计数，界面汇总为“N 个目标已确认删除。X 个显式删除步骤成功，另 Y 个目标随步骤 K 删除”。各步仍保持五态，未执行的步骤即使目标已被删除也仍是未执行。目标变化失败的步骤只在 `ChangedTargets` 中列出无法确认仍是原对象的名称：名称已指向其他对象或找不到对象，或所在 Schema 期间被改名、替换或删除 (Schema 被改走再改回也算，尽管其中的关系可能仍是原对象)；例如本步预计连带删除的候选被替换时只列该候选。报告记录的是原对象的去向；已打开的标签页只按名称匹配，无法知道名称现在指向哪个对象，界面的处理见 03 第 4.1 节。
  - **MySQL / MariaDB**：`` TRUNCATE TABLE `db`.`tbl` `` 与 `` DROP TABLE|VIEW|SEQUENCE `db`.`name` `` 均会隐式提交，仍按逐表/逐对象执行 (`AtomicitySingleStmt` / `AtomicityNonAtomic`) 并诚实回报已生效 / 失败 / 未执行 / 结果未知。
  - **SQLite**：清理专用连接与事后核对入口统一校验有效库名——空库名按 `main` 处理，接受 `MAIN` 等大小写形式，其他库名按原文拒绝 (`ERR_INVALID_ARGUMENT`，不发出任何清理或核对 SQL，此约束仅适用于清理与核对专用连接)。SQLite 不支持 `TRUNCATE TABLE`，每张表的清空**统一包裹在单表显式事务 (`BEGIN IMMEDIATE ... COMMIT`，任一报错立即 `ROLLBACK`)** 中执行 `DELETE FROM "main"."tbl"` (及勾选重置自增且 `"main".sqlite_master` 中存在 `sqlite_sequence` 时追加参数化 `DELETE FROM "main"."sqlite_sequence" WHERE name = ? COLLATE NOCASE`，单步失败后复查剩余行同样限定 `"main"."tbl"`)，防止删除触发器使用 `RAISE(FAIL, ...)` 导致单步失败后留下部分删除，也避免同名临时对象抢占名称解析；删除对象执行 `DROP TABLE "main"."tbl"` / `DROP VIEW "main"."view"`，预览展示与实际执行一致。由于 `DELETE FROM` 会触发适用的删除触发器，且启用外键时 `DELETE FROM` 与 `DROP TABLE` 隐式删行均可能触发 `ON DELETE` 动作波及其他表，SQLite 清空表与删表均标为 `MayAffectOtherTables=true` 并在确认前明示。
- **后端强门禁与未知核对**：
  - 客户端只读连接 (`ReadOnly=true`) 在后端直接拒绝 (`ERR_READ_ONLY_DENIED`)；每条清理语句执行出错时先记录其 `WriteSent()` 发送事实——只要语句已发送、发生传输错误且未收到服务端明确最终结果 (无论是否曾读到部分响应字节)，立即停止后续步骤并回报 `StepOutcomeUnknown` (`RequireInspectDDL=true`)。PG `DROP` 与 `TRUNCATE` 的每一步都在自己的事务中执行，这条规则作用于该事务的 `COMMIT`。界面须提供与操作匹配的报告专用只读核对入口：`DROP` 调用 `VerifyDropTargets`，`TRUNCATE` 调用 `VerifyCleanupTargets`，二者均绑定报告原 `TargetSnapshot`。
  - `VerifyDropTargets` 与 `VerifyCleanupTargets` 共用快照校验、SSH 凭据准备与租约获取流程：前端从报告的结果未知步骤选取待核对名称 (优先采用步骤返回的 `verifyTargets`，否则使用 `targets`，去重后提交)，后端经 `validateTargetSnapshot` 与 `AcquireOperation(..., &expected)` 校验目标快照并查询请求中的名称。对 SQLite 私有内存库 (`:memory:` 及驱动按私有内存库打开的等价形式)，因原内存库仅存在于原会话而无法跨连接核实，两个入口均在建立新连接前明确返回 `ERR_UNSUPPORTED` (“原内存库仅存在于原会话，无法通过独立连接核实”)，避免误开空内存库错报缺失。
  - `VerifyDropTargets` 在同一只读租约上调用驱动目录核对 (`driver.CatalogObjectChecker`)，仅返回请求目标的结果：同名对象当前可见及其类型 (`visible`)、当前账号目录中未见 (`not_found`)、无权核对 (`no_privilege`)、目录读取失败 (`failed`) 或未核对 (`not_checked`)。PostgreSQL 在步骤结果未知且本步已纳入受守护的已选连带候选 (如表拥有的序列或分区) 时，在未知步骤的 `verifyTargets` 中合并本步显式目标与这些候选 (步骤 `targets` 仍只表达实际 SQL 显式目标，删除归属和成功计数仍仅以已确认提交为准)。SQLite 目录核对在 `"main".sqlite_master` 中同时检查 `table`、`view`、`index` (同名索引归为“同名对象当前可见 (其他类型)”)。服务按请求顺序先保留已完成且带有明确 `visible`/`not_found` 观察的目标，再对其余目标归类错误或 `not_checked` (仅确认连接断开或会话丢失时标 `disconnected`)：若全部目标均已完成观察而仅结束只读事务 (`ROLLBACK`) 失败，则保留逐项结果并附带 `BatchWarning` 批次提示；若单条批量目录查询整体失败且无已完成观察，任何目标都不会被报为 `not_found`。即使看见同名对象也可能是事后重建的，原报告继续保留 `outcome_unknown`；快照缺失或失效时提示人工核实原目标。普通对象树仍使用现有列表接口。
  - `VerifyCleanupTargets` 不接受 SQL、筛选、偏移或排序。服务核对目标快照后，在固定到原目标的专用连接上逐表调用驱动的单表核对 (`driver.TableRowChecker`)：每张表一个只读事务，先把名称绑定到一个对象，使它在事务结束前不能被删除、改名或替换，确认它是表，然后只从这个对象读 `SELECT 1 FROM <逐段引用的名称> LIMIT 1`，不读业务列，也绝不经由视图或其他占用该名称的对象读取。PostgreSQL 先读 Schema 行 (`pg_namespace` 的 OID 与 `xmin`)，再在协议层 Parse 未命名语句 `SELECT 1 FROM "schema"."table"` 取得持有到事务结束的 `ACCESS SHARE` 锁 (不启动执行器，缺失直接返回 `target_missing`；递归定义视图等可能在取锁解析阶段先返回 `42P17` 等服务端错误)，名称解析成功后读取关系类型与所属 Schema 行并与加锁前对照：Schema 变化返回 `schema_changed`，非普通表/分区表 (包括未填充的物化视图) 直接返回 `kind_changed` 及实际类型且不执行 `DECLARE`；仅确认是普通表或分区表后才声明只读游标 (`DECLARE hesper_table_check NO SCROLL CURSOR FOR SELECT 1 FROM "schema"."table" LIMIT 1`)，声明后再次核对关系 OID、类型和 Schema 行仍一致，最后从该游标 `FETCH 1`。游标只从声明时绑定的关系取行，不再按名称解析，所以只从已核实的表取行 (规划期 `IMMUTABLE` 表达式求值仍在保证范围之外)；MySQL / MariaDB 在 `READ COMMITTED` 只读事务内先查目录类型，不是表即停止，否则用 `SELECT 1 FROM <名称> LIMIT 0` (不返回行) 取得持有到事务结束的元数据锁，在锁下再查一次类型，目录列为表才读取；SQLite 校验有效库名并在同一读事务内显式限定 `"main".sqlite_master` 与 `"main"."table"`，两条语句看到同一份文件快照。
  - 每条语句都绑定操作上下文，断开连接会立即结束正在等锁的核对，其后的目标不再发送任何语句，记为未核对。服务从租约持有的操作记录同步读取生命周期或 SSH 隧道中止原因，并保留驱动已确认的 `ERR_SESSION_LOST`；无论取消发生在派发前还是读取中，也无论位于首个还是后续目标，只有确认连接已断开时未核对项才标 `Disconnected=true` (“连接已断开，本表未核对”)，调用方取消、超时或前项出错导致的中止均标 `Disconnected=false` (“核对已中止，本表未核对”)。核对不另设等锁上限，沿用数据库会话自身的设置 (如 PostgreSQL 的 `lock_timeout`、MySQL / MariaDB 的 `lock_wait_timeout`)，与普通只读查询一致。`VerifyCleanupTargets` 的结果为：有可见行、无可见行、原名下未找到、类型已变化 (未读取)、目录中查不到而无法确认是表 (MySQL / MariaDB 只列出账号可访问的对象；未读取)、核对期间所属 Schema 被改名或替换 (PostgreSQL，未读取)、无权核对 (任一步骤因权限被拒绝都归入此项，保留服务端原文，PostgreSQL 另附 SQLSTATE)、读取失败或未核对。
  - 核对只说明读取当时当前账号可见的现状，报告内标注“本批核对完成于 …”：其他会话写入、删除或重建同名对象在结果上无法与原清理结果区分，所以核对不改写报告，结果未知的步骤仍为结果未知；核对也不改动已打开的标签、分页、筛选与草稿，报告保持打开。

---

## 6. 配套基础能力 (SSH / TLS、SQL 拆分与流式数据传输)

- **SSH 隧道池 (`internal/tunnel`)**：支持密码、私钥 (含 Passphrase) 与系统 SSH Agent；通过 `sshClient.DialContext` 直接注入 `pgx` / `mysql` / `go-ora` Dialer (不占本地监听端口)；每 30 秒心跳保活；Known Hosts 首次指纹确认持久化；隧道断线时同步将依赖它的活跃 `TabSession` 切入 `SessionLost`。
- **SSL/TLS**：MySQL / MariaDB / PostgreSQL 统一支持 `disable` / `prefer` / `require` / `verify-ca` / `verify-full` 与自定义 CA/Client 证书；Oracle 仅开放 `disable` (TCP) 与 `verify-full` (TCPS / 可选双向 mTLS)，严格拒绝 `prefer`/`require`/`verify-ca` 且绝不降级 TCP。
- **多方言 SQL 拆分器 (`internal/sqlsplit`)**：状态机跳过引号、注释、PG `` `$$tag$$` `` 美元引号、Oracle `q'...'` 替代引号与 PL/SQL 块内分号 (支持独立 `/` 行作为声明终结符)、SQLite `CREATE TRIGGER ... BEGIN ... END;` 复合块与 MySQL `DELIMITER`；输出每条语句的起止偏移、行号及粗分类 (识别 `COMMIT`、写语句、DDL 供会话保护与只读护栏使用)；同时提供增量流式扫描器 `Scan(io.Reader, Dialect, ScanOptions, onStmt)`，与 `Split` 共用同一状态机，自动剥离 UTF-8 BOM、强制单句 64 MiB 上限 (`ERR_STATEMENT_TOO_LARGE`)，并在对应行号以 `ERR_UNSUPPORTED` 拦截 PG `COPY ... FROM stdin;`、`psql` 元命令 (`\connect`/`\c`/`\set`/`\.`/`\i` 等)、MySQL 非 `DELIMITER` 客户端元命令 (`SOURCE`/`\.`/`\u`) 与 Oracle SQL*Plus 客户端指令/脚本变量 (`SET DEFINE`/`SPOOL`/`PROMPT`/`@script`/`&var` 等)。
- **流式 SQL 导出与导入 (`internal/transfer` + `driver.TableExportInspector` / `TxStateInspector` / `InFlightAborter`)**：
  - **覆盖引擎**：完整覆盖 MySQL / MariaDB / PostgreSQL / SQLite / Oracle 五引擎 (实现 Phase 3 五引擎完整对齐)。
  - **声明范围同方言往返导出 (`PreviewExportSQL` + `ExportTablesSQL`)**：
    - `PreviewExportSQL` 不建 `PlanStore`/TTL，返回通用 `OperationTargetSnapshot`、阻断导出的 `UnsupportedObjects` (如 PG 分区表 `relkind='p'`、表继承、自定义域/枚举/复合类型、排他约束 `contype='x'`、依赖外部函数的触发器或缺少所属序列 `SELECT` 权限；Oracle 视图/物化视图/分区表/外部表/嵌套表/临时表/IOT/回收站表及 `BFILE`/`LONG`/`LONG RAW`/`XMLTYPE`/`UDT`/`ANYDATA`/`VECTOR`/原生 `JSON` 列)、同库/同 Schema 缺失父表 `ExternalFKParents`、跨 Schema 外部父表前提 `CrossSchemaFKParents` 与快照提示 `SnapshotWarnings` (含 MyISAM 非事务表、PG 序列 MVCC 与 Oracle `ALL_SEQUENCES.LAST_NUMBER` 缓存边界)；仅数据导出 (`IncludeDDL=false`) 时拒绝 `IncludeDropTable=true` (`ERR_INVALID_ARGUMENT`)；检测到循环外键 (含数据导出时的自引用环) 直接在创建临时文件前拒绝。
    - 导出经 `withExpectedConfigVersion` + `AcquireOperation(..., expected)` 复核 `OperationTargetSnapshot`，在单连接一致读快照事务内执行：MySQL / MariaDB 必须先执行 `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ` 再执行 `START TRANSACTION WITH CONSISTENT SNAPSHOT, READ ONLY`；PostgreSQL 使用 `BEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY` (序列以导出读取时刻观察到的真实 `(last_value, is_called)` 同步，不退化为 `MAX(id)`)；SQLite 使用 `PRAGMA query_only = ON` + `BEGIN DEFERRED` 并复用 `maxPairedTypeofCols=1000` 宽表读取分支；Oracle 使用 `SET TRANSACTION READ ONLY` 单连接快照 (结束后统一回滚，绝不消耗源 `NEXTVAL`)。
    - 严格按四阶段写出：① 逆拓扑序 `DROP TABLE IF EXISTS` (仅 `IncludeDDL && IncludeDropTable`)；② 拓扑序 `PreTableSequences` → `CreateTableSQL` → `PostTableAlterSeqs` → `StandaloneIndexes` (排除约束支撑索引/autoindex 避免重复，保留供子表外键引用的独立唯一索引与 Oracle 表达式索引)；③ 拓扑序数据 `INSERT` (MySQL/PG/SQLite 行列+字节双重切批 `DefaultBatchRows=100`、上限 `500`、`DefaultMaxBatchBytes=4 MiB`；Oracle 按单行安全字面量写出，支持有界完整 `CLOB`/`NCLOB`/`BLOB`/`RAW` 并区分 `NULL` 与 `EMPTY_CLOB()`/`EMPTY_BLOB()`；五库统一强制单句 `64 MiB` 上限，跳过生成列，PG `IDENTITY ALWAYS` 附 `OVERRIDING SYSTEM VALUE`，MySQL/MariaDB 含 `\` 或控制字符字符串输出 `NO_BACKSLASH_ESCAPES` 无关的 `CONVERT(X'...' USING utf8mb4)`，完整抓回 BLOB/长文本并在截断无流引用时 fail-closed；Oracle Phase 3 结尾显式 `COMMIT;`)；④ 装载后 `PostDataTriggers` (防审计触发器翻倍，Oracle 触发器以独立 `/` 终结) 与 `IncludeDDL=true` 时的精确序列/身份列恢复 (`pg_catalog.setval` / `sqlite_sequence` / Oracle `ALTER TABLE ... MODIFY (... GENERATED ALWAYS AS IDENTITY (START WITH LIMIT VALUE))`)。使用目标目录唯一临时文件 (`os.CreateTemp`) 写出并 `Flush` → `Sync` → `Close` 后原子替换原文件；取消或失败仅删临时文件不伤原文件。
  - **流式 SQL 导入 (`PreviewImportSQL` + `ImportSQLFile` + `CancelTransfer`)**：
    - `PreviewImportSQL` 无密无拨号，读取有限预览 (前 8 KiB / 20 行) 并返回 `OperationTargetSnapshot`、文件身份校验字段 (`FileSizeBytes`/`FileModTimeNs`/`FileHeadSHA256`) 与生产确认名 `ConfirmTarget`；只读连接直接以 `ERR_READ_ONLY_DENIED` 拒绝；正式执行通过 `OperationTargetSnapshot` 与文件身份复核防错库与防中途改文件，显式限定对象名按原名执行、不做 Schema 重映射。
    - MySQL / MariaDB 先显式 `SET SESSION autocommit = 1`；从脚本首句起即拦截不支持的事务模式 (MySQL/MariaDB `SET ... autocommit ...` 与 `XA ...`，PostgreSQL `PREPARE TRANSACTION`/`COMMIT PREPARED`/`ROLLBACK PREPARED`)；Oracle 走独立可写 `SQLImportExecutor` (绝不放开自由 SQL 编辑器的 `Conn.Exec`)，支持标准 SQL 与含独立 `/` 终结符的 PL/SQL 块。进入显式/活跃事务后：PostgreSQL 以协议层 `PgConn().TxStatus()` 为权威；MySQL / MariaDB 在发送前预拒会隐式提交的 DDL，同时放行 `CREATE/DROP TEMPORARY TABLE` 并维持事务态，且出错前在显式事务内 (`wasInTx=true`) 时无视 `ContinueOnError` 立即中止；SQLite 将最外层 `SAVEPOINT` 纳入活跃事务态并核实 `ROLLBACK` 结果；Oracle 在活跃未提交事务内发送前即拒绝会隐式提交的 DDL (`CREATE`/`ALTER`/`DROP`/`TRUNCATE`/`GRANT`/`REVOKE`) 与歧义事务控制。`ContinueOnError` 仅在报错前后均确认处于事务外、连接健康且服务端返回明确拒绝错误时生效 (保留前 200 条明细 + 总失败数)；扫描至 EOF 仍有未提交事务时绝不自动提交，强制 `ROLLBACK` 并标为 `failed`。
    - 每条语句发送前 `ResetWireTracker()`，遇错在任何 `InspectTxState`/`ROLLBACK` 之前第一时间捕获 `writeSent := conn.WriteSent()`：可能产生持久副作用的语句 (含写/DDL/PL/SQL/`COMMIT`/`SELECT pg_catalog.setval(...)` 等) 若已发往网络且未收到明确服务端结果，一律标为 `outcome_unknown` (优先级高于 `canceled`) 并置 `RequireInspectDDL=true`、`UnknownStmtIndex` 与 `UnknownStmtLine`。`CancelTransfer(taskID)` 优先走旁路 `ExecutionCanceler.CancelInFlight`，失败、不支持或超时后走线程安全的 `InFlightAborter.AbortInFlight()` 唤醒阻塞 I/O，始终由任务协程独占完成收尾并调用 `lease.Release()`。进度与结果统一报告 `ExecutedSucceededStmts` (界面标「执行成功语句数」，严禁标「已提交数」) 与 `TxRolledBackOnError` (界面限定标「事务性改动已回滚」)。
- **流式 CSV / JSON 数据导出与导入 (`internal/transfer` + `driver.BulkCopyImporter` / `driver.OracleDataImporter`)**：
  - **覆盖引擎与格式**：完整覆盖 MySQL / MariaDB / PostgreSQL / SQLite / Oracle 五引擎，支持 `csv` (RFC 4180，可选分隔符 `,`/`;`/`\t`、首行列名、UTF-8 BOM、自定义 `NullToken`、`lf`/`crlf`)、`json_array` (流式 `bufio.Writer`，可选缩进美化) 与 `ndjson` (每行单条 JSON 对象)。复用 `transfer:progress` 100ms 节流进度事件、`CancelTransfer` 与统一 `TransferResult` (`Format`/`RowsImported`/`FailedRows`/`UsedFastCopy`/`RowErrors`)。
  - **流式导出 (`PreviewExportData` + `ExportTableData`)**：`PreviewExportData` 返回 `OperationTargetSnapshot`、目标表列元数据 (`Columns []ColumnDetail`)、`UnsupportedReasons` 与 `SnapshotWarnings`；正式导出复核 `OperationTargetSnapshot` 后在单连接一致性读快照内流式写出 (MySQL/MariaDB `REPEATABLE READ` + `WITH CONSISTENT SNAPSHOT, READ ONLY`、PostgreSQL `REPEATABLE READ READ ONLY`、SQLite `PRAGMA query_only = ON` + `BEGIN DEFERRED` + 1000+ 列宽表分支、Oracle `SET TRANSACTION READ ONLY` + `ORA-01466` 有界重试)；大整数 (`> 2^53`) 与 38 位小数全程无损传输 (绝不经过 `float64`)，按行完整抓取 BLOB/长文本 (截断且无 `StreamRef` 时 fail-closed)，校验用户所选列子集，写目标目录唯一临时文件并 `Flush` → `Sync` → `Close` 后原子替换原文件。
  - **流式导入 (`PreviewImportData` + `ImportTableData`)**：
    - `PreviewImportData` 严格仅读取前 64 KiB / 最多 20 行样例，通过 `TryWithIdleMetaConn` 在离线时不读密、不拨号获取可用目标表列元数据并生成建议列映射 (`SuggestedMappings`)，返回无损十进制字符串 `FileModTimeNs` 与生产确认目标名 `ConfirmTarget`。
    - `ImportTableData` 强制 `!ReadOnly` (`ERR_READ_ONLY_DENIED`)、`OperationTargetSnapshot` 与文件身份复核，按实表列元数据预拒 `VIRTUAL`/`STORED` 生成列与 `GENERATED ALWAYS` 身份列映射。流式解析 (`encoding/csv` 自动剥离 UTF-8 BOM；`json.NewDecoder` + `UseNumber()` 逐令牌流式解析 JSON Array / NDJSON，绝不整文件反序列化，强制单行字节上限)。
    - **原子写入与高速通道**：`ContinueOnError=false` 时在单事务内原子批量写入，任一行出错整体回滚；其中 **PostgreSQL 自动经 `driver.BulkCopyImporter.CopyFromRows` 走 `pgx.CopyFrom` 协议级高速通道并置 `UsedFastCopy=true`** (支持 `int64`/`pgtype.Numeric`/`bool`/`[]byte`/`time.Time`/`string`/`nil` 无损编码)。`ContinueOnError=true` 时切换为非原子行级错误隔离写入 (PostgreSQL 改用 Savepoint 隔离参数化 INSERT；MySQL / MariaDB / SQLite / Oracle 逐行容错记录前 200 条 1-based `ImportRowError` 与总 `FailedRows`)。Oracle 统一经独立可写 `driver.OracleDataImporter` 在事务内先执行 `LOCK TABLE "OWNER"."TABLE" IN ROW SHARE MODE NOWAIT` 并使用 `:1`/`:2` 与 `OracleNumberParam` 参数化写入，自由 SQL 编辑器 `Conn.Exec` 保持 100% 只读拦截。写入/提交遇错前第一时间捕获 `WriteSent()`，`outcome_unknown` 优先级高于 `canceled` 并置 `RequireInspectDDL=true`；取消路径经 `ExecutionCanceler` → `AbortInFlight()` → 任务协程独占 `lease.Release()`。
- **透明表设计器 (`internal/designer` + `driver.TableDesignInspector` / `driver.OracleDesignerExecutor`)**：
  - **覆盖引擎与同源规划**：完整覆盖 MySQL / MariaDB / PostgreSQL / SQLite / Oracle 五引擎。`PreviewTableDesign` 与 `ApplyTableDesign` 严格共用同一 `BuildPlan(...)` 生成每步精确 DDL (`Steps []MigrationStepPreview`)、原子性分级 (`AtomicityTransactional` / `AtomicitySingleStmt` / `AtomicityNonAtomic`)、`UnsupportedReasons` 阻断清单与 `Warnings`。不支持特性或生成列编辑在规划阶段即置 `CanApply=false` 明确阻断；Oracle 外键仅支持 `ON DELETE`、拒绝 `ON UPDATE`。
  - **SQLite 12 步安全表重建 (`sqlite_rebuild.go`)**：当变更超出 SQLite 原生 `ALTER TABLE` 能力 (修改列类型/可空/默认值/主键/外键/CHECK、调整列序或删除受引用/主键/索引列) 时，自动生成 `RequiresTableRebuild=true` 事务级重建计划并填充 `AffectedViews` 与 `AffectedTriggers`。执行前在事务外记录并关闭 `PRAGMA foreign_keys = OFF`，在 `BEGIN IMMEDIATE` 事务内复核 `OriginalFingerprint` 后按逆拓扑序删除依赖视图、建临时表、按 `OriginalName` 映射拷贝重命名列 (自动跳过生成列)、删旧表、重命名临时表、重建独立索引与表触发器、按依赖拓扑序原样重建全部依赖视图及其 `INSTEAD OF` 触发器、验证重建后依赖视图可解析、同步 `sqlite_sequence` 高水位并执行 `PRAGMA foreign_key_check`；提交前任一步骤或校验失败时尝试 `ROLLBACK` 整批——仅在回滚确认成功后报告 `rolled_back` (原表数据、依赖视图与 `INSTEAD OF` 触发器保持完好)，若提交确认丢失或回滚未获确认则诚实回报 `outcome_unknown` (`RequireInspectDDL=true`)；事务结束后在 `defer` 中尝试恢复 `PRAGMA foreign_keys = ON` 并查询复核，若恢复失败或无法确认则保留原 DDL 结果并附带清理诊断，同时关闭丢弃该物理连接避免脏状态复用。
  - **执行护栏与五态报告**：`ApplyTableDesign` 强制 `!ReadOnly` (`ERR_READ_ONLY_DENIED`)、`OperationTargetSnapshot` (`ERR_PLAN_INVALIDATED`)、生产红标 `ConfirmText == ConfirmTarget` 校验，并在 `OperationLease` 内重新探测实时结构复核 `OriginalFingerprint` (并发 DDL 发生时以 `ERR_SCHEMA_CHANGED` fail-closed 拦截)。每步发送前重置 wire tracker，遇错在任何回滚/探测前捕获 `WriteSent()`——已写网但未收到最终回执一律回报 `StepOutcomeUnknown` (`RequireInspectDDL=true`, `RecoveryFact="verify_table_ddl"`) 并中止后续步骤标记 `StepNotRun`；事务引擎确认回滚成功才标 `StepRolledBack` (`rolled_back`)，非原子引擎 (MySQL / MariaDB / Oracle 多步) 诚实回报 `partial_applied` (已执行步保持 `StepApplied`，失败步 `StepFailed`，未跑步 `StepNotRun`)。Oracle 经独立 `OracleDesignerExecutor.ExecOracleDesignerDDL` 执行，保持 SQL 编辑器 `Conn.Exec` 100% 只读拦截。
- **执行计划可视化分析 (`driver.QueryExplainer` + `QueryService.ExplainSQL`)**：
  - **严格只读估算与 Track A 隔离**：仅允许对单条只读 `SELECT` 查询执行 plan-only `EXPLAIN` (绝不运行 `EXPLAIN ANALYZE`，派发前经 `sqlsplit.Split` 拒绝空 SQL、多语句、DML/DDL/事务控制/PL/SQL 等非查询语句)，经 Track A 元数据池连接执行 (PostgreSQL 按需设置 `search_path`)，永不打扰查询标签页 Track B 的活跃事务、锁或临时表。Oracle 保持 `SupportsExplain=false` 并返回 `ERR_UNSUPPORTED` (避免 `EXPLAIN PLAN` 写入 `PLAN_TABLE`)。
  - **四引擎统一树模型 (`ExplainResult` / `ExplainNode`)**：MySQL 8.4 与 MariaDB 11.4 解析 `EXPLAIN FORMAT=JSON` (兼容双方 `query_block`/`nested_loop`/`ordering_operation`/`grouping_operation`/`attached_subqueries`/`cost_info` 结构并标注 `ALL` 全表扫描、`Using filesort`、`Using temporary`)；PostgreSQL 16 递归解析 `EXPLAIN (FORMAT JSON)` 树并标注 `Seq Scan`；SQLite 3.54.1 将 `EXPLAIN QUERY PLAN` 的 `(id, parent, notused, detail)` 还原为层级树并标注 `SCAN` 全表扫描与 `TEMP B-TREE`。
- **五引擎只读表结构对比 (`internal/schemadiff` + `SchemaDiffService.CompareSchemas`)**：
  - **复用表设计器元数据探测 (`driver.TableDesignInspector`)**：完整覆盖 MySQL / MariaDB / PostgreSQL / SQLite / Oracle 五引擎，100% 只读 (只读与可写连接均可对比，绝不写入源库或目标库)。支持整库/整 Schema 对比及单表对 (`SourceTable`/`TargetTable`) 对比，输出五态表分类 (`identical` / `only_in_source` / `only_in_target` / `modified` / `unsupported`) 以及列、索引、外键、CHECK 约束与表选项的逐项 `FieldChange` 差异。
  - **预览态同方言同步 DDL**：当源与目标同引擎 (含 MySQL / MariaDB 兼容) 时，复用 `internal/designer.BuildPlan` 按外键拓扑序生成 `only_in_source` 的 `CREATE TABLE`、为 `modified` 生成针对目标库/Schema 的 `ALTER TABLE` 或 SQLite 12 步安全重建脚本，对 `only_in_target` 仅输出注释态 `-- DROP TABLE ...;` 提醒、绝不静默删表；跨引擎对比设置 `SameEngine=false`、清空 `SyncSQL` 并返回明确警示。
- **五引擎只读可视化 ER 关系图 (`ERService.GetSchemaERGraph` + `ERBinding`)**:
  - **100% 只读元数据探测与安全校验**：复用 Track A 元数据池 (`MetaInspector.ListTables` + `driver.TableDesignInspector.InspectTableDesign`) 覆盖 MySQL 8.4 / MariaDB 11.4 / PostgreSQL 16 / SQLite 3.54.1 / Oracle 23ai/26ai Free 五引擎，只读与可写连接均可调用，绝不修改目标库；校验连接与目标库合法性 (强制校验 Oracle 固定 `service` 与 PostgreSQL / Oracle 非空 Schema)，按确定性顺序排序并强制 `MaxTables` 截断上限 (默认 `200`，硬上限 `500`，超限时置 `Truncated=true` 并附清晰提示)，单表缺少权限或元数据异常时记录告警并优雅降级而非令整图失败。
  - **精准基数推导与外键语义**：对每条外键生成确定性 `ID`，准确标注 `IsForeignKey` / `IsUnique` 与预估行数 `EstimatedRows`；仅当 `SourceColumns` 列集合匹配源表主键或非部分 (`WhereClause == ""`)、非表达式 (`!IsExpression`) 的 `UNIQUE` 索引时推断 `Cardinality="1:1"`，否则一律推断为 `"1:N"`；完整支持复合多列外键、自引用外键 (`SourceTable == TargetTable` 且 `!ExternalTarget`)；跨 Schema 外键引用同时置位 `CrossSchema=true` 与 `ExternalTarget=true`，而同 Schema 内因表筛选或 `MaxTables` 截断未包含在当前返回节点集中的目标表仅置位 `ExternalTarget=true` (`CrossSchema=false`)。

## Oracle 引擎支持与边界

Oracle 适配器使用纯 Go 驱动 `go-ora/v3 v3.0.1` (`CGO_ENABLED=0` 兼容)。每条物理连接独立协商登录 (`FAST LOGIN=FALSE`) 并通过普通账号可查的 `SYS_CONTEXT('USERENV', ...)` 与 `SYS.PRODUCT_COMPONENT_VERSION` 核验业务 PDB (`CON_ID >= 3`) 或 Non-CDB (`CON_ID = 0`) 身份，拒绝 `CDB$ROOT`、`PDB$SEED`、`SYS` 与特权连接。一个配置固定一个 `service` (`FixedDatabase: true`)，每连接 dialer 保持单次拨号与精确 `(host, port)` 目标校验，拒绝监听重定向与未授权二次拨号。

- **传输安全 (SSH 隧道与 TCPS `verify-full` / mTLS)**:
  - TLS 模式仅开放 `disable` (TCP，默认端口 `1521`) 与 `verify-full` (TCPS，默认端口 `2484`，支持自定义 CA 根证书与可选成对客户端证书/私钥 mTLS)。`prefer`、`require` 与 `verify-ca` 在 Save / Test / Resolve / Open 全路径 (含历史配置记录) 统一返回 `ERR_UNSUPPORTED`；`disable` 下传入证书路径或仅填写半对 mTLS 证书/私钥返回 `ERR_INVALID_ARGUMENT`。每条连接克隆独立 `tls.Config`，`ServerName` 严格绑定配置的 Oracle 目标主机 (`params.Host`，经 SSH 隧道转发时绝不使用跳板机或 `127.0.0.1`)，TLS 握手或校验失败绝不降级为 TCP；`TCPS (mTLS)` 仅在 TLS 握手实际向服务端发送客户端证书时上报。
  - SSH 隧道完整复用 `internal/tunnel` (`password` / `key` / `agent`、`HostKeyChallenge`、`SSHAuthPrompt`、运行时密钥与 `TunnelGen` 断线失效)。连接反馈与界面准确上报 6 种传输模式标签: `TCP`、`SSH+TCP`、`TCPS (verify-full)`、`TCPS (mTLS)`、`SSH+TCPS (verify-full)`、`SSH+TCPS (mTLS)`。
- **能力声明与只读/可写边界**: `HasDatabases=true`、`FixedDatabase=true`、`HasSchemas=true`、`SupportsViews=true`、`SupportsMatViews=true`、`SupportsSequences=true`、`ViewsDefinitionOnly=false`、`RestrictedReadOnlyQuery=true`、`SupportsCancel=false`、`SupportsExplain=false`、`SwitchDBReconnects=false`。
  - 新建 Oracle 连接在界面默认勾选 `readOnly=true`，允许只读浏览、受限查询、表设计器只读检查与 SQL 预览以及流式 `.sql` / CSV / JSON 导出 (`PreviewExportSQL`/`ExportTablesSQL`/`PreviewExportData`/`ExportTableData`)，此时网格写入 (`PreviewGridChanges`/`ApplyGridChanges`)、对象清理 (`PreviewCleanup`/`TruncateTables`/`DropObjects`)、表设计器应用 (`ApplyTableDesign`)、流式 `.sql` 导入 (`ImportSQLFile`) 与流式 CSV / JSON 导入 (`ImportTableData`) 在前后端均以 `ERR_READ_ONLY_DENIED` 拒绝。
  - 用户显式取消只读 (`readOnly=false`) 后，开放受控的参数化事务网格编辑、对象清理、透明表设计器 (`OracleDesignerExecutor`)、流式 `.sql` 导入与流式 CSV / JSON 导入 (实际操作仍受数据库账号真实权限约束)；无论 `readOnly` 取何值，自由 SQL 查询工作台的 `Conn.Exec` 始终拒绝写入/DDL/PL/SQL，表浏览、受限查询与流式导出均运行在 `SET TRANSACTION READ ONLY` 事务内并在结束后统一回滚。
- **参数化事务网格编辑 (`internal/changeset` + `driver/oracle/write.go`)**:
  - 复用 `TableWriteInspector`、`TableWriteStarter`、`TableWriteTx` 与 `PlanStore` 单持有者状态机，采用顺序唯一 Oracle 绑定参数 `:1`、`:2`、... 与双引号限定标识符 (`"OWNER"."TABLE"`)。
  - 写事务内先取得阻挡并发 DDL 的行共享表锁 (`LOCK TABLE ... IN ROW SHARE MODE NOWAIT`，锁冲突 `ORA-00054` 在派发任何 DML 前即报错)，随后复核目标持久物理身份 (`TableIdentity` 非零三元组，覆盖 PDB / Service / `ALL_USERS.USER_ID` / `ALL_OBJECTS.OBJECT_ID`) 与表结构指纹 (`SchemaFingerprint`)；无法核实身份或结构变化直接回滚返回 `ERR_SCHEMA_CHANGED`。
  - 按真实表约束、列类型与权限计算 `TableEditability` 与列级 `Insertable`/`Updatable`：显式主键或全列 `NOT NULL` 唯一键支持改/删/增，无稳定键表在具备写入权限时仅允许新增 (`RowIdentityNone`)，绝不以物理 `ROWID` 定位；虚拟列、`GENERATED ALWAYS` 身份列 (`identityKind="always"`) 与 LOB/LONG/BFILE/XMLTYPE/UDT/JSON/VECTOR 等非标量列标记不可编辑 (`by_default` 与 `by_default_on_null` 允许可写与 `DEFAULT`)；精确处理 Oracle `NUMBER`、`DATE`/`TIMESTAMP`、`CHAR` 尾空格与 `NULL`，对字符列传入空字符串字面量 (`""`) 在预览阶段以 `ERR_INVALID_ARGUMENT` 明确拦截并引导改用显式 `NULL` 模式 (避免 Oracle 静默将 `""` 转为 `NULL`)。
  - 写前重置 wire tracker；在 `WriteSent()` 后遭遇断线或未收到明确最终回执 (含部分响应断线或 `COMMIT` 不确定) 时一律返回 `ERR_COMMIT_OUTCOME_UNKNOWN`，禁止自动重试。
- **对象清理 (`TRUNCATE` / `DROP` 与五态报告)**:
  - 当 `!readOnly` 时开放 `PreviewCleanup`、`TruncateTables`、`DropObjects` 以及事后只读核对 (`VerifyCleanupTargets`、`VerifyDropTargets`)，严格共用单源 SQL 生成：
    - `TRUNCATE`: 离线预览阶段在不查库/不拨号前提下静态校验标识并生成 `TRUNCATE TABLE "OWNER"."TABLE"` (明确拒绝 `CASCADE`、`PURGE`、`RESTART IDENTITY` 等未开放后缀)；真实执行派发前再核验目标为本地普通表 (拒绝视图、物化视图容器表、外部表、回收站表等非普通表)；
    - `DROP`: 支持 `DROP TABLE|VIEW|MATERIALIZED VIEW|SEQUENCE "OWNER"."NAME"` (明确拒绝 `CASCADE CONSTRAINTS`、`PURGE` 等未开放后缀)，执行 `DROP TABLE` 派发前同样核验目标为本地普通表。
  - 预览与执行风险核查、执行单位与原子性：单目标为 `single_stmt`，多目标为 `non_atomic`。Oracle DDL 会在执行前自动隐式提交并按 `"OWNER"."NAME"` 名称解析目标，无法像 PostgreSQL 一样跨 DDL 持有表锁，也不存在多步整体回滚 (绝不宣称未发生的回滚，仅在存在真实回滚证据时报告 `rolled_back`)。预览阶段严格保持无密/无拨号契约：仅当已有空闲连接时复用空闲连接执行只读风险探测 (检查其他表入向阻断外键并设置 `MayAffectOtherTables`、依赖对象失效与 IDENTITY/触发器提示)；无空闲连接时跳过实时探测并输出相应提示，而不会主动读密或拨号。执行阶段基于 `OperationLease` 复核目标类型与外键/依赖风险 (保留 `MayAffectOtherTables` 布尔语义)；若 `WriteSent()` 后断线或未收到明确回执则置 `StepOutcomeUnknown` 并立即中止后续步骤，再由 `VerifyCleanupTargets` (核对目标表是否仍含数据行且排除非普通表与跨 owner 无权误判) 与 `VerifyDropTargets` (基于 `ALL_OBJECTS` 核对对象存在性与类型，对跨 owner 不可见对象绝不误判为已删除) 分别查看现状。
- **目录、视图/物化视图浏览与只读序列**: 全部目录查询仅访问 `SYS.ALL_*`，表列表排除物化视图底层容器表、外部表、回收站表与 IOT 溢出/映射辅助表 (`IOT_OVERFLOW`/`IOT_MAPPING`)。普通表与视图/物化视图均支持结构查看、`OFFSET :n ROWS FETCH NEXT :m ROWS ONLY` 实时分页浏览与受限 `FilterWhere` / `SELECT` 查询 (视图与物化视图严格保持只读不可网格编辑)。`ListViews` 返回并区分普通视图 (`view`, `SYS.ALL_VIEWS`) 与物化视图 (`matview`, `SYS.ALL_MVIEWS`)，`GetViewDefinition` 优先通过 `SYS.DBMS_METADATA.GET_DDL` 读取完整声明，无权时安全回退至 `SYS.ALL_VIEWS` (`TEXT_VC` 快速核验及有界 `LONG TEXT` 回退) 与 `SYS.ALL_MVIEWS.QUERY`，并按会话数据库字符集 (含 `AL32UTF8`、`ZHS16GBK` 等) 精确校验长度完整性。`ListSequences` 查询 `SYS.ALL_SEQUENCES` 返回只读元数据 (`min`/`max`/`inc`/`cache`/`cycle`/`last`)，绝不执行 `NEXTVAL`。

| 类别 | 数据来源与完整性 |
| --- | --- |
| `ddl` | `SYS.DBMS_METADATA.GET_DDL('VIEW' / 'MATERIALIZED_VIEW', ...)`。同一条查询在服务器检查 CLOB 长度，上限为 1,048,576 个 Oracle CLOB 长度单位。客户端核对收到的长度，再提供完整声明。 |
| `query_text` | 完整声明不可见 (如跨 owner 读者遇 `ORA-31603`) 时，分别回退读取 `SYS.ALL_VIEWS` (`TEXT_VC` 快速核验及有界 `LONG TEXT` 回退) 或 `SYS.ALL_MVIEWS.QUERY` 查询正文并按数据库字符集核实完整性，界面显示"查询正文"。 |

- **受限 SELECT 扩展与类型保真**: `internal/sqlsplit/oracle.go` 提供完整词法扫描 (含 `q'...'`、双引号标识符、注释) 与全 token 递归下降 AST 解析器 (绝不使用前缀匹配或黑名单)，支持表别名、`INNER / LEFT [OUTER] / RIGHT [OUTER] / FULL [OUTER] / CROSS JOIN`、非递归只读 `WITH` CTE、`SELECT DISTINCT`、安全聚合函数 (`COUNT`/`SUM`/`AVG`/`MIN`/`MAX`)、`GROUP BY`/`HAVING`、安全谓词与表达式 (`IN`/`NOT IN`/`BETWEEN`/`LIKE [ESCAPE]`/`CASE WHEN ... END`、四则运算与括号)、`ORDER BY` 以及 `FETCH FIRST` / `OFFSET ... ROWS FETCH NEXT ... ROWS ONLY`。执行前对 FROM、JOIN 与 CTE 中引用的每个对象逐一核验为可见的本地普通表、视图或物化视图 (仍拒绝同义词、外部表、回收站表与内部辅助表) 且仅投影安全标量列；在派发前直接拒绝多语句 Run All、DML/DDL、PL/SQL、`WITH FUNCTION` / `WITH PROCEDURE`、`FOR UPDATE`、DB Link (`@`)、自定义/包函数、序列 (`NEXTVAL`/`CURRVAL`) 以及含子查询的 `FilterWhere`。边界说明：客户端词法/AST 校验与 `SET TRANSACTION READ ONLY` 仅约束调用方提交的 SQL 与外层会话事务，不解析或改写数据库端既有视图定义正文；若目标视图在服务端定义内调用了包含 `PRAGMA AUTONOMOUS_TRANSACTION` 的自主事务函数或远程 DB Link，该服务端副作用或远端读取由数据库账号既有权限控制，不在客户端静态只读保证范围内。数值 `NUMBER`/`FLOAT` 按无损十进制文本与精确二进制编码往返；`DATE`/`TIMESTAMP`/`TZ`/`LTZ` 通过固定 `NLS_CALENDAR=GREGORIAN` 投影返回；LOB/LONG/XML/JSON/VECTOR/UDT/虚拟列在投影前明确拒绝。前端结果网格保留原文/TSV/CSV/大数保真 JSON 复制并禁用方言 `INSERT SQL` 生成。
- **中断与会话隔离**: 当前版本不宣称优雅取消 (`SupportsCancel=false`)；查询运行中执行"中断并断开该标签" (`CancelExecution` / `ForceAbortSession`) 会按 `execID` 与 `sessionEpoch` 原子切断物理 socket 并转入 `SessionLost`，需显式重连，且不影响元数据池与同连接的兄弟查询标签。流式 `.sql` / CSV / JSON 导出导入与透明表设计器已纳入统一契约；自由 SQL 编辑器写入/DDL/PL/SQL 与 Oracle 19c 实库兼容认证留待后续版本开放。
