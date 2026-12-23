# 03. 前端界面与交互设计

本文档定义**普通高频流程如何走短路径、异常与受限事实放在哪里提示、引导用户作出什么决定，以及前端状态归属**。关于取消、翻页、并发冲突判定与清理五态结果的权威规则，统一遵循 [02-database-engine-design.md](./02-database-engine-design.md)，本文件不重复定义底层语义。

---

## 1. 交互原则：高频操作走短路径

1. **零多余点击的高频路径**：
   - 双击对象树中的表 → 直接打开数据浏览标签页；
   - 在 SQL 编辑器按 `Ctrl+Enter` → 直接在下方显示结果网格；
   - 普通查询成功**绝不弹窗打扰**，仅在底部状态栏静默刷新耗时与行数；
   - SQL 变更预览、参数绑定表与执行明细默认收起，**按需展开**。
2. **上下文始终可辨**：
   - 顶部上下文条与 Tab 标题始终清晰显示“当前连接（含环境色标：红=生产 / 琥珀=测试 / 绿=开发）→ 目标库 / Schema”，避免看错库误操作。
3. **会改变下一步决定的事实，直接放在操作旁**：
   - 某张表不能改删、或仅支持新增、或不支持整批事务提交时，**直接在网格工具栏旁给出简明原因**，不等用户点保存才报错；
   - 清理操作不能整体回滚 (如 MySQL / MariaDB 的 `TRUNCATE`、`DROP` 会隐式提交) 时，在确认框中直接明示边界；
   - 一旦发生会话丢失、提交结果未知或清理结果未知，直接给出清晰下一步动作 (“重新连接”或“先刷新核对数据/结构”)，绝不诱导盲目重试。
4. **四库语义一致、按能力裁剪**：
   - PG / MySQL / MariaDB / SQLite 共用相同的按钮图标与含义；
   - 数据库不支持的对象类型（如 SQLite 的 Schema / 序列）直接不出现在对象树，前端不散落“按库名/版本号 `if/else`”的硬编码，全部消费后端返回的 `Capabilities` 与 `TableEditability`。

---

## 2. 主工作台布局（自建轻量多标签工作台）

```text
+----------------------------------------------------------------------------------+
| [连接+] [新建查询]  |  prod-pg (红标) / app_db / public  |  [快速跳转 Ctrl+K] [⚙] |
+----------------------+-----------------------------------------------------------+
| [对象浏览器] [过滤]   | [Query 1] [users (实时浏览)]                              |
|----------------------|-----------------------------------------------------------|
| ▼ prod-pg (PG 16)    |  1 | SELECT u.id, u.name, o.total                        |
|   ▼ app_db           |  2 | FROM users u                                         |
|     ▼ public         |  3 | JOIN orders o ON o.user_id = u.id                    |
|       • users        |  4 | WHERE u.status = 'active';                           |
|       • orders       |-----------------------------------------------------------|
|       👁 v_users     | [▶ 运行 Ctrl+Enter] [▶▶ 全部运行] [■ 停止 (Esc)] [历史]   |
|       # order_seq    |-----------------------------------------------------------|
| ▶ local-mysql        | [结果 1] [执行明细]    [一次性快照] [< 第 1 页 >] [200/页] |
| ▶ dev.sqlite         | +----+----------+----------+----------------------------+ |
|                      | | id | name     | total    | created_at                 | |
|                      | | 1  | 张三     | 128.50   | 2026-11-24 10:12:00        | |
|                      | | 2  | 李四     | NULL     | 2026-11-24 11:05:31        | |
|                      | +----+----------+----------+----------------------------+ |
|                      | 选中值预览 / 选区统计 | [¶ 空白符] [查看全文] [复制] [导出] |
+----------------------+-----------------------------------------------------------+
```

- **高密度桌面风与可调字号**：数据网格严格单行（行高由 `useSettingsStore.densityMetrics` 统一管理，支持紧凑 `28px` / 标准 `31px` / 舒适 `34px` 三档缩放，`#` 行号列左吸顶固定、支持行/列双虚拟化滚动与采样自动列宽）；对象树展平后由 `@tanstack/vue-virtual` 虚拟滚动渲染；外观主题支持跟随系统 / 亮色 / 暗色。
- **切页不丢状态**：已打开的查询与表浏览标签使用 `v-show` 保活（目前不设后台标签淘汰上限，关闭标签时立即销毁释放内存），切换标签保留 CodeMirror 6 撤销历史、光标、选区、分屏比例与网格手动列宽，并在激活/失活时显式保存与恢复编辑器及网格的滚动位置；仅在查询标签正在运行或 SQL 相对初始/上次执行内容有未执行修改时，关闭标签或断开连接前弹出二次确认。
- **可滚动完整值浮窗 (Value Inspector Modal)**：选中单元格按 `Space` (或双击只读查询结果与不可编辑单元格) 弹出独立纵向滚动的浮窗查看大文本、格式化 JSON 或按需流式查看/下载 BLOB；双击实时表浏览中的可编辑单元格则弹出贴附编辑气泡 (`CellPopoverEditor`)，并可一键展开至 `ValueInspector` 共享编辑缓冲；所有浮窗统一经 `BaseModal` 管理焦点进入、Tab 焦点陷阱与关闭后焦点恢复，提示条、状态徽标、进度条与生产环境逐字确认框分别复用 `components/ui/` 下的 `AlertBanner` / `Badge` / `ProgressBar` / `ProdConfirmGuard` 与 `styles/tokens.css` 语义令牌。

---

## 3. 前端状态归属（严格遵守“不自猜后端状态”）

| Pinia Store | 负责的状态（仅限 UI 态 + 后端确认状态镜像） |
| :--- | :--- |
| `useConnectionsStore` | 连接列表、在线态（`activeMap`）、并发连接去重与后端下发的 `Capabilities` |
| `useSchemaStore` | 左侧虚拟树已加载库/Schema/表对象与补全字典缓存，含在途请求去重及按连接代次/请求序号防乱序覆写 |
| `useWorkspaceStore` | 打开的 Tab (`BrowseTab` / `QueryTab` / `OverviewTab` / `DesignerTab` / `SchemaDiffTab` / `ERTab`)、统一 Tab 修改 Actions、未保存草稿关闭门禁、当前在途 `execID`、EXPLAIN 执行计划态、只读快照行 (`markRaw`)、以及**后端权威回报的 `SessionState`** (前端严禁自行推断事务是否已结束) |
| `useUiStore` | 全局 Toast 通知与全部浮窗状态（连接/设置/DDL/值预览/快速跳转/二次确认框），统一管理 `Esc` 关闭层级栈 |
| `useSettingsStore` | 外观主题 (跟随系统/亮色/暗色)、界面语言偏好 (`localePreference`: `system` / `zh-CN` / `en-US`，持久化于 `sqlm:locale`，结合后端 `AppInfo.systemLocale` 与 `navigator.languages` 自动检测并监听 `languagechange`，同步 `document.documentElement.lang`)、字号缩放与统一行高指标 (`densityMetrics`)、侧栏宽度、默认页大小、不可见空白符显示开关、单元格编辑方式 (`gridEditSurface`: 默认贴附气泡 / 可切右侧常驻可关闭面板) 及面板宽度、草稿新增行位置 (`draftInsertPosition`: 默认置顶 / 可切置底)、以及启动自动检查更新 (`autoCheckUpdates`, 默认开启) 与已忽略更新版本 (`ignoredUpdateVersion`) |
| `useGridEditStore` | 按 `tabId` 绑定读取页连接代次的未提交草稿 (增/改/删单元格)、Undo/Redo 栈、单飞行提交门禁、`unknown` 冻结摘要与原目标核对状态、分标签右侧编辑面板开关状态、以及气泡 / 右侧面板 / `ValueInspector` 三端共享编辑缓冲 |
| `useTransferStore` | 订阅 `transfer:progress` 后台进度事件、跟踪在途 SQL 与 CSV/JSON 导出/导入任务与取消请求，并在断开连接、删除连接或关闭库总览标签页时提供活跃传输二次确认门禁 |
| `useUpdaterStore` | 缓存当前运行版本元数据 (`appInfo`)、静默/手动 GitHub Releases 检查结果与错误、订阅 `updater:progress` 实时下载与校验进度、管理下载取消及已忽略版本可见性 (`hasVisibleUpdate`) |

> `frontend/bindings/` 由 `wails3 generate bindings` 自动生成，禁止手改；`frontend/src/api/types.ts` 仅导出纯 DTO 类型/枚举与无状态 URL 工具，与 `frontend/src/api/client.ts`（懒加载 Wails RPC 绑定与统一 `AppError` 归一化）解耦。

---

## 4. 核心流程与异常决策落点

### 4.1 对象浏览、连接管理与库管理总览 (`OverviewTab`)
- **连接配置**：支持 MySQL / PostgreSQL / MariaDB / SQLite / Oracle 五引擎切换与测试连接；Oracle 开放 SSH 隧道 (复用主机指纹确认与运行时密码/口令输入) 与 TLS `disable` (TCP) / `verify-full` (TCPS 与可选双向 mTLS)，表单禁用不支持的 `prefer`/`require`/`verify-ca` 并明示即使经 SSH 隧道也校验 Oracle 主机名且绝不降级 TCP，测试反馈、对象树提示、库总览徽标与查询标签胶囊一致展示真实 `TransportMode`；“只读模式”复选框旁明确注明：**此开关为客户端防误写护栏 (SQLite 可本地只读打开)，生产强只读请以数据库账号实际权限为准**；新建 Oracle 连接默认勾选只读模式，用户显式取消勾选后可开放参数化事务网格编辑与对象清理 (`TRUNCATE`/`DROP`)，同时明确提示 SQL 查询工作台始终保持受限只读查询。
- **对象树联动**：使用 `@tanstack/vue-virtual` 虚拟滚动渲染展平树，仅渲染驱动能力声明的对象层级：
  - 库节点与 PostgreSQL / Oracle Schema (Owner) 节点的左侧小箭头 `▸ / ▾` 仅用于展开 / 收起左侧树；
  - 点击库名、PostgreSQL / Oracle Schema 名或已连接的 SQLite 连接节点时，展开该节点并在右侧打开或复用该库的「库管理 (`OverviewTab`)」标签页 (同库复用不重复开；PG / Oracle 点击某 Schema 时定位至对应 Schema)；
  - 表节点双击打开实时浏览标签页，右键菜单提供实时浏览数据、查看表结构与 DDL、按当前方言生成模板新建查询、复制表名及清空/删除表 (只读连接下禁用)；Oracle 视图与物化视图 (带「物化」标识) 保持只读声明查看与复制，序列展示只读元数据提示并支持键盘可聚焦复制名称。
- **库管理总览 (`DatabaseOverviewView`)**：
  - 顶部展示连接环境色标、库名 (+ PG Schema 切换)、字符集 / 排序规则、对象统计、搜索框 (按名称 / 注释过滤)，以及 `[新建查询]`、`[导出 SQL]`、`[导入 SQL]`、`[刷新]` 快捷入口 (五引擎全部开放；`[导出 SQL]` 在只读与可写连接下均可用，`[导入 SQL]` 在只读连接下禁用)。对支持 Schema 的连接 (PostgreSQL)，侧栏点击 Schema、总览下拉框、工具栏刷新、`F5`、重试按钮、复用已有总览标签与后台 DDL 刷新共用同一确认规则与单标签递增操作序号：标签分别记录“用户期望查看的 Schema (`desiredSchema`)”与“已从最新列表确认可操作的 Schema (`schema`)”，侧栏点选 Schema 时在等待目录返回前立即记录在标签状态中并递增序号，切走其他标签仅取消抢回焦点而不中断原标签后台确认；只有确认 `schema` 仍在最新目录中后才加载对象、开放行/清理/复制操作以及显式目标的新建查询 (显式指定 Schema 入口连接就绪后重查目录并核实 PG 物理会话 `pg_catalog.current_schema()` 一致，仅连接/库默认入口沿用物理会话默认 `search_path` 而不覆盖为 `public`)；加载失败时保留 `desiredSchema`、清空 `schema` 与对象/选中状态并提供重试入口，同一失败请求仅由首个活跃调用方弹出一次带范围提示，对象加载失败在总览页单独显示失败与重试入口而非“暂无对象”；当 SQL Schema DDL 触发目录刷新，或手动/后台刷新后最新目录确认某 Schema 消失或 PG Schema OID 变化时，由目录 store 仅对已确认消失或 OID 变更的 Schema 统一清除对象与补全缓存并作废在途请求 (无操作 Schema DDL 如 `CREATE SCHEMA IF NOT EXISTS` 不误伤草稿与待核对状态)，同步将关联的 `OverviewTab` 转入未确认态、将关联 `BrowseTab` 标为待重读并锁住草稿与提交 (保留 `commitUnknown` 冻结摘要并标记原目标失效；PG 网格读取、预览与事务内锁表同步核对库/Schema/关系 OID)、关闭失效的侧栏右键菜单并使已打开的清理确认框失效。
  - 按驱动能力分页签展示 `表` / `视图` (含物化视图标识) / `序列` 虚拟列表 (名称、存储引擎、估算行数、元数据 / 注释)，每行右侧提供快捷操作 (`浏览` / `结构 DDL` / `查询` / `复制表名与 DDL` / `导出 SQL 文件` / `清空表` / `删除`；Oracle 视图与物化视图提供 `查看声明` / `复制视图声明` 且禁止浏览编辑，序列展示只读元数据与 `复制`；开启 Oracle 可写模式后表清空与各类对象删除入口通过 `CleanupConfirmModal` 开放且隐藏 Oracle 不支持的 `CASCADE`/`RESTART IDENTITY`，明确标示单语句/非原子 DDL 隐式提交边界；所有清理与删除入口在只读连接下保持禁用)；支持多选对象触发底部批量操作条 (`复制对象名` / `复制 DDL` 或 `复制视图声明` / `导出 SQL 文件` / `批量清空` / `批量删除`)；侧栏表节点右键菜单同步提供 `导出 SQL 文件` 入口 (五引擎全部开放)。
  - **高危清理门禁与逐步骤界面联动**：
    - 客户端只读连接直接禁用并说明原因；`TRUNCATE` / `DROP` 确认框展示由后端 `PreviewCleanup` 返回的**全部精确 SQL**、执行单位 (如 PostgreSQL 批量清空默认合并为单条 `TRUNCATE TABLE t1, t2 RESTRICT`，“一步多目标”，无需打开 `CASCADE`；`CASCADE` 默认关闭，显式勾选时红字警示) 及引擎边界 (MySQL/MariaDB DDL 隐式提交不可回滚；**SQLite 使用 `DELETE FROM` 清空表或 `DROP TABLE` 删表时，确认框明确提示触发器及启用外键时的 `ON DELETE` 动作可能波及所选表之外；PG 不带 `ONLY` 的 `TRUNCATE` 默认包含分区/继承子表**)。确认框同时持有预览返回的通用目标快照 `OperationTargetSnapshot`，连接配置或选项任意变化即重新预览；执行时若后端校验实际物理目标不匹配 (`ERR_PLAN_INVALIDATED`)，拒绝执行并引导重新预览。
    - 生产色标 (`red`) 下确认框强制要求手动输入目标表名或库名才解锁确认按钮，且默认聚焦「取消」，并将用户实际输入文本原样传给后端做无状态兜底校验。
    - **执行前阻断 + 收到最终报告后按步即时更新，并区分“显式目标”与“可能受影响对象” (不另造前端状态模型，无需逐步推送事件)**：
      - **执行前门禁**：普通操作检查显式目标对应 `BrowseTab` 是否正处于网格提交中 (`isSubmitting`) 或未核对 `unknown` (`isCommitUnknown`)；对标为 `MayAffectOtherTables` 的操作 (PG `TRUNCATE`；含表或开启 `CASCADE` 的 PG `DROP`，含表的 `DROP ... RESTRICT` 也会删除分区与列拥有的序列；SQLite `DELETE FROM` 与 `DROP TABLE`)，检查**同库所有已打开 `BrowseTab`** 的提交中或 `unknown` 状态并先阻断 (普通未提交草稿不阻断)。
      - **① 先按步骤处理已确认结果 (`step.targets`)**：报告记录原对象在哪一步被删除；标签页只按库、Schema 与名称匹配，仅凭名称无法判断标签现在对应哪个对象 (其他会话随时可能让新对象占用这个名称)，所以删除后同名的已打开标签保留草稿并标为待刷新，提示“当前对象需重新读取”，不标为已删除：
        - `Applied` 且由本步自己的语句完成的目标：`DROP` 的标签提示“「X」的原对象已在步骤 K 删除，当前对象需重新读取”，并刷新对象列表；`TRUNCATE` 立即刷新无草稿的 `BrowseTab`，含草稿的页标为需重载。
        - PG `DROP` 中原对象已由其他步骤删除的目标 (报告 `cascaded` 中的记录，不论本步已生效、失败还是未执行)：标签提示“「X」的原对象已随步骤 K 删除，当前对象需重新读取”。
        - 因目标变化失败 (`ERR_SCHEMA_CHANGED`) 的步骤只标记报告 `changedTargets` 列出的名称，提示“清理时未能确认「X」仍是本次清理开始时的对象，当前对象需重新读取”，同时重新加载对象列表；Schema 被改走再改回时原对象可能仍在，所以只说未能确认。本步其余目标保持原样，例如本步视图预计连带删除的已选物化视图被替换时，只标记该物化视图。
        - `OutcomeUnknown` 保留草稿与操作摘要、隐藏重试按钮，并提供**与操作匹配、绑定原执行目标快照的只读核对入口**：前端从报告的未知步骤选取待核对名称 (优先使用步骤返回的 `verifyTargets`，以一并覆盖 PG 提交未知时受守护的已选连带候选如列拥有的序列，否则使用 `targets`，去重后提交)，后端校验 `TargetSnapshot` 并查询请求中的名称。`DROP` 调用 `VerifyDropTargets`，逐项展示“同名对象当前可见 (类型)”、“当前账号目录中未见”、“无法核对”或“未核对”，快照缺失、失效或原目标为 SQLite 私有内存库时仅提示失败原因，原报告继续保留 `outcome_unknown` (普通对象树继续使用原有列表接口)；`TRUNCATE` 调用 `VerifyCleanupTargets`，在固定到报告原执行目标的专用连接上逐表先确认名称仍是一张表，再只从这张表最多读取一行常量，逐表显示结果及未读取/未核对原因：无权核对时显示“无权核对该目标”并附服务端原文 (PostgreSQL 含 SQLSTATE)；未核对项只在确认连接已断开时显示“连接已断开，本表未核对”，其余中止原因显示“核对已中止，本表未核对” (首表与后续表一致)。
        - 只有收到核对结果时才显示“本批核对完成于 …”，缺少快照或建连/请求失败时仅显示失败原因。核对沿用数据库会话的锁等待设置而不另设上限：会话没有设置较短的锁等待超时时，遇到其他会话持有的锁会持续等待；关闭或替换报告只会忽略之后返回的结果，不会中止核对；断开连接可以中止等待。核对成功也只说明读取当时当前账号可见的现状，不改写报告，结果未知的步骤仍为结果未知；核对不改动已打开的标签、分页、筛选与草稿，报告保持打开。
        - 报告逐步说明目标去向：显式执行成功的步骤列出同时删除的其他已选目标；合并步骤与未执行步骤逐个名称写明“已随步骤 K 删除”或“本步未执行，现状未核实”；汇总按删除记录去重计数，例如“3 个目标已确认删除。1 个显式删除步骤成功，另 2 个目标随步骤 1 删除”。
      - **② 若存在可能外溢 (`MayAffectOtherTables === true`) 的步骤已生效或结果未知**：同库中**其余尚未核实的所有已打开 `BrowseTab` (包括显式目标里处于 `failed` / `not_run` / `rolled_back` 的表，以及未选中的其他表)** 一律**保留普通未提交草稿并标记待刷新 (`stale`)**，绝不直接认定其已被删除，也不查依赖图。

### 4.2 SQL 编辑器（CodeMirror 6）
- **日常短路径**：自动按当前连接加载 PG / MySQL / MariaDB / SQLite 方言高亮；打开标签、切换库/Schema 或在编辑器内执行 `USE` 切库后自动刷新补全字典；选中文本执行选中，未选中将光标位置转为 UTF-8 字节偏移交由后端 `sqlsplit.StatementAtCursor` 定位单条执行 (`Ctrl+Enter`)，`Ctrl+Shift+Enter` 执行全部。工具栏提供 `[执行计划 (EXPLAIN)]` 按钮：当 `capabilities.supportsExplain === true` (MySQL / MariaDB / PostgreSQL / SQLite) 时在 Track A 元数据连接上生成只读估算计划并于结果区新增「执行计划」子标签，以 `ExplainPlanTree` 呈现可折叠节点树、命中索引徽标、代价/估算行数、过滤与连接条件、琥珀色性能警示胶囊 (`全表扫描` / `Using filesort` / `Using temporary` / `TEMP B-TREE`)、全部展开/折叠及 `树形视图`/`原始计划` 切换与一键复制；当 `capabilities.supportsExplain === false` (Oracle) 时禁用按钮并明示 `Oracle EXPLAIN PLAN 可能写入 PLAN_TABLE，受限查询模式已禁用`。
- **高危 SQL 保护 (后端单一事实来源)**：对生产色标 (`red`) 连接执行无 `WHERE` 的 `UPDATE`/`DELETE`、`DROP`、`TRUNCATE` (含 `EXPLAIN ANALYZE`、MariaDB `ANALYZE <DML>`、MySQL/MariaDB `/*! ... */` / `/*M! ... */` 可执行注释及 PostgreSQL `WITH d AS (DELETE ...)` 数据修改 CTE) 时，由后端 `QueryService.ExecuteSQL` 在标签操作锁内对实际将运行的同一批解析语句及实时目标上下文做校验 (读取连接安全配置失败时 fail-closed 中止执行；MySQL/MariaDB 优先通过协议层 `CLIENT_SESSION_TRACK` / `SESSION_TRACK_SCHEMA` / `SESSION_TRACK_STATE_CHANGE` 直接从原语句 OK/EOF 包跟踪当前数据库、受护系统变量与 `sql_mode` 状态，不向用户连接插入合成 `SELECT DATABASE()`，从而完全保持 `ROW_COUNT()` / `LAST_INSERT_ID()` / `FOUND_ROWS()` 与告警语义与原生连接一致；当协议跟踪不可用、被会话关闭、修改 `session_track_system_variables` 移出受护监控列表、或 `CALL` / 动态 `EXECUTE` 报告会话状态变化且当前引擎与权限无法经独立控制连接 (在单次快照中同时核对物理实例 `@@server_uuid`、目标线程 `PROCESSLIST_ID` / `PS_CURRENT_THREAD_ID()` / 连接属性 `hesper_sid`、实时 `PROCESSLIST_DB` 与 `performance_schema.variables_by_thread` 受护变量，库名变化时同步并推进上下文版本，实例/会话不匹配、缺行或证据矛盾时 fail-closed；会话在保持基础守卫有效的前提下重新开启 `session_track_state_change` 并恢复监控名单后，自动恢复持续状态跟踪) 核实受护变量仍有效时 (保留该语句本身成功结果并立即作废上下文以拦截同批次及后续普通/高危查询)、MySQL/MariaDB 失败的 `CALL` (无论同库或跨库均因 ERR 包无法证明退出后的最终数据库而保留原始 SQL 错误并置未知)、或可就地切库引擎 (`MySQL/MariaDB`) 切库/删库后核实失败/取消时，均立即推进上下文版本并将当前库置为未核实 `currentDbKnown=false`、阻断后续 SQL 直到在工具栏重新切换数据库或重新连接恢复 (PostgreSQL 取消删除其他数据库不影响当前物理连接所绑定的库)；PostgreSQL 在签发与消费确认时均向同一物理连接实查当前 Schema 与含隐式 `pg_temp` 的有效 `search_path`)，返回 `requiresConfirm`、命中语句、按实际执行顺序排列的完整待执行语句列表 (`confirmStatements`)、实时数据库 (`currentDb` 显式为空串时视为当前无数据库)/Schema/有序有效 `search_path` (含上下文是否变化标记与变更前数据库/有效路径) 及与连接/标签/库/Schema/有效 `search_path`/单调上下文版本/语句绑定的 `confirmToken`。前端先按 `sessionEpoch` 核实并同步最新上下文 (包括显式清空后的空库状态与 `currentDbKnown=false`，仅在字段未返回时保留旧值) 后再弹出 `ConfirmDialog` (默认聚焦取消按钮并锁定 Tab 焦点)，对库名、Schema 名及当前/历史路径项保留完整空白字符 (不折叠连续空格)；单句执行保留单句预览并展示实时数据库/Schema/有效 `search_path`，多语句批次则明确标示“批次开始时的数据库 / Schema”，按后端选定的实际顺序展示完整批次 (长批次与长语句支持折叠展开，每条均可查看) 并突出高危项，若检测到签发前执行上下文变化则在框内显式提示并展示变更前后信息，供用户知情核对后再原样携带 `confirmToken` 重新发送；若确认期间上下文或有效 `search_path` 发生变化，后端仅返回 `ERR_PLAN_INVALIDATED` 且不自动附带新令牌、不执行 SQL，前端同步最新上下文并展示错误，须由用户核对目标后重新运行并确认。若 PostgreSQL 事务尚未执行首次取快照查询或处于失败态 (`SessionAliveFailedTx`)，后端为避免提前占用事务首快照或误用未核实上下文，会以 `ERR_PLAN_INVALIDATED` 拒绝签发或消费生产高危确认；用户可先执行一条常规查询核实上下文，或先执行 `ROLLBACK` / 结束当前事务后再重新运行确认。
- **停止执行与三类异常的落点区分**（底层语义见 [02 第 2 节](./02-database-engine-design.md#2-权威规则一取消执行断线与重连internalsession)）：

| 后端确认状态 | 展示位置 | 给用户的明确下一步决策 |
| :--- | :--- | :--- |
| **语句已取消**（`ERR_STATEMENT_CANCELED`） | 结果区顶部温和信息条（不弹窗） | 说明“语句已取消，原会话存活”；若 PG 处于 `AliveFailedTx`，在信息条旁直接放置 **`[执行 ROLLBACK]`** 按钮。 |
| **原会话已丢失**（`ERR_SESSION_LOST`） | 编辑器顶部醒目橙色横幅 + 状态栏提示 | 明确说明“原连接已中断或停止复用，临时表与未提交事务已失效”，提供 **`[在新会话中重连]`** 按钮，由用户确认后继续。 |
| **提交结果未知**（`ERR_COMMIT_OUTCOME_UNKNOWN`） | 阻断式高危警示框 + 持久横幅 | 明确说明“`COMMIT` 已发出但确认丢失，无法判断是否已提交”，**不提供自动重试按钮**，引导用户先核对数据后再重建会话。 |

### 4.3 数据结果网格（自建轻量网格 + `@tanstack/vue-virtual` 行/列双虚拟化）
1. **翻页与状态提示**（底层语义见 [02 第 3.2 节](./02-database-engine-design.md#32-双路径翻页语义表浏览-vs-编辑器任意-sql)）：
   - **表浏览 Tab**：实时查库、按稳定键排序分页，支持顶部 `WHERE` 快捷筛选条与服务端列排序；
   - **编辑器结果 Tab**：从后端一次性快照切片翻页。触及容量上限时，在翻页条旁显示轻提示“仅预览前 N 行，如需全量请导出”；快照过期（`ERR_RESULT_EXPIRED`）时在翻页区直接给出 **`[重新执行 SQL]`** 按钮（绝不静默重跑）。
2. **单元格保真渲染、智能列宽与框选复制**：
   - 单元格统一由 `CellText` 渲染并保持简洁纯文字无胶囊排版：`NULL` 以纯灰色斜体显示、空串以无框淡灰 `""` 显示、有值内容一律使用主色；被后端截断的超长文本在单元格和预览栏显式标示 `截断` 徽标；底部提供「`¶ 空白符`」开关按需显示空格 `·` / 制表符 `→` / 换行 `↵` / 零宽字符 (复制原文不混入可视化符号)；`BIGINT`/`DECIMAL` 按前 100 行采样自动扩宽 (默认上限 `420px`) 并支持双击分隔线 Auto-Fit；单击单元格在底栏预览完整值，按 `Space` (或双击只读结果 / 不可编辑单元格) 弹出可滚动浮窗查看或编辑长文本/JSON/BLOB，双击可编辑表浏览单元格则按偏好打开贴附编辑气泡或右侧常驻面板。
   - **导出边界诚实提示**：支持矩形框选复制为 TSV / CSV / JSON / SQL `INSERT`。`INSERT SQL` 按当前引擎方言引用表名与列名（PostgreSQL / SQLite 使用双引号 `"`，MySQL / MariaDB 使用反引号 `` ` ``；自定义 SQL 无表名时附带占位注释提示）；当导出范围包含截断文本、BLOB 十六进制预览，或使用 TSV（制表符/换行转空格）与 CSV/TSV（`NULL` 与 `""` 均输出为空）时，在菜单文案及复制后的 Toast 中明确提示边界，避免误认为无损导出。
3. **网格写入与双形态单元格编辑** (底层判定见 [02 第 4 节](./02-database-engine-design.md#4-权威规则三网格写入与并发冲突检测-internalchangeset--drivertablewritestarter))：
   - 前端直接消费后端返回的 `TableEditability`：
     - **只读连接 / 无写权限**：锁定全部编辑入口，旁注“只读模式 / 无写权限”；
     - **无稳定唯一键 (含 SQLite 仅隐式 `rowid` 表)**：允许点击 `[+ 新增行]` (若有写权限)，锁定单元格修改与删行，旁注“无显式主键或非空唯一键，仅支持浏览与新增”；
     - **非事务存储引擎表 (如 MySQL/MariaDB MyISAM)**：旁注“MyISAM 为非事务表，首版不支持整批回滚提交”，引导使用 SQL 编辑器操作；
     - **可编辑表**：支持在偏好设置中切换 **贴附气泡 (`CellPopoverEditor`，默认)** 与 **右侧常驻面板 (`CellEditorDrawer`，支持拖动调宽与 `×` 关闭；打开时单击单元格同步内容不抢焦点，关闭后双击或按 `Enter`/`F2` 自动重新显示)**；两者均与 `ValueInspector` 共享同一 `NewCellValue` 缓冲，显式切换 `文本` / `NULL` / `DEFAULT` (仅新增行) 并支持无损词法 JSON 格式化；Oracle 可写表在网格状态栏、草稿栏与 `ChangePlanModal` 中明确提示字符列空字符串 `""` 在服务端等价于 `NULL` 以及 `:1`/`:2` 参数化事务提交与表锁复核；新增草稿行默认置顶 (可在设置中切换置底)；改后单元格按改/增/删语义着色，底部常驻 `待提交变更 | [撤销] [重做] [预览并提交 Ctrl+S] [放弃]`；点击预览先打开 `ChangePlanModal` 并发起一次同源 `PreviewGridChanges` (生产环境默认聚焦 `[取消]`)；提交期间单飞行门禁锁死重复触发与重载；若命中并发冲突 (`ERR_CONCURRENCY_CONFLICT`)，保留草稿并按 `conflictRowKey` 高亮定位冲突行；若提交结果未知 (`unknown`)，冻结草稿摘要、主网格仅展示数据库原值回读，须由用户核对原目标并显式确认后解除阻断。

### 4.4 流式 SQL 文件导出与导入 (`SqlExportModal` / `SqlImportModal`)
- **导出弹窗 (`SqlExportModal.vue`)**：五引擎统一开放 (只读与可写连接均可导出)。打开或变更所选表 / 导出选项时调用轻量 `PreviewExportSQL`，展示阻断导出的不支持对象原因 (`unsupportedObjects`)、同库/同 Schema 缺失外键父表 (`externalFkParents`，提供一键 `[补选缺失父表]` 按钮) 与跨 Schema 前提 (`crossSchemaFkParents`)、以及快照一致性警示 (`snapshotWarnings`，含 MyISAM、PG 序列 MVCC 与 Oracle `ALL_SEQUENCES.LAST_NUMBER` 缓存边界)；Oracle 连接另在弹窗内提示 `SET TRANSACTION READ ONLY` 快照、分离建表/独立索引/装载后 `/` 触发器、`START WITH LIMIT VALUE` 与有界 LOB 语义；仅勾选「包含表结构」时允许勾选 `DROP TABLE IF EXISTS` (取消包含结构时自动清除并禁用)；携带 `targetSnapshot` 执行并展示实时表/行/字节进度与 `[取消导出]` 按钮；目标变化返回 `ERR_PLAN_INVALIDATED` 时提示重新预览。
- **导入弹窗 (`SqlImportModal.vue`)**：五引擎统一开放。选文件后调用 `PreviewImportSQL` 展示文件路径、大小、起始库/Schema 与有限前段预览 (绝不整文件载入内存)，并明确警示显式限定对象名按原名执行不做 Schema 重映射且脚本内 `USE`/`SET search_path` 可能作用其他库或 Schema (Oracle 连接另提示支持含独立 `/` 终结符的 PL/SQL 块、派发前拒绝 SQL*Plus 指令与活跃事务内拒绝隐式提交 DDL)；手动修改文件路径自动清除旧预览直至重新加载预览；只读连接顶部红框明确阻断并禁用提交；生产色标 (`red`) 下强制输入 `confirmTarget` 解锁 (缺 `confirmTarget` 时 fail-closed) 且默认聚焦 `[取消]`；运行中支持实时进度与 `[取消导入]`，并阻止按 `Esc` 误关弹窗；进度与结果严格标示「执行成功语句数」(绝不标「已提交数」)，显式事务出错回滚限定标示「事务性改动已回滚」，出现 `outcome_unknown` 时置顶红条标出精确语句号与行号、锁定再次导入直至用户显式勾选人工核对确认并提供一键复制错误明细，导入完成后自动刷新 `schemaStore` 目录缓存。

### 4.5 流式 CSV / JSON 数据导出与导入 (`DataExportModal` / `DataImportModal`)
- **统一入口**：在实时表浏览工具栏 (`TableBrowseView.vue`)、库管理表行溢出菜单 (`DatabaseOverviewView.vue`) 与对象树表右键菜单 (`ExplorerSidebar.vue`) 同步提供 `[导出 CSV/JSON]` (五引擎只读与可写均开放) 与 `[导入 CSV/JSON]` (五引擎可写连接开放，只读连接禁用并附明确只读提示)。
- **数据导出弹窗 (`DataExportModal.vue`)**：支持 `CSV` / `JSON Array` / `NDJSON` 格式切换，按格式展示 CSV 分隔符 (`,`/`;`/`\t`)、首行列名、UTF-8 BOM、`NULL` 标记、LF/CRLF 换行符与 JSON 美化开关；打开时调用 `PreviewExportData` 展示列勾选清单 (支持全选/清空/自定义子集)、阻断原因 (`unsupportedReasons`) 与快照边界提示 (`snapshotWarnings`)；携带 `targetSnapshot` 流式导出并实时显示已处理行数、已写入字节与 `[取消]` 按钮 (运行期间拦截 `Esc` 误关)，收到 `ERR_PLAN_INVALIDATED` 时清空旧预览并引导点击 `[重新预览]`。
- **数据导入弹窗 (`DataImportModal.vue`)**：选文件后调用离线 `PreviewImportData` 展示前段有界采样表 (<= 20 行 / 64 KiB) 与**交互式列映射表** (源列 → 目标表列下拉选择 + 跳过复选框，自动标示并禁用 `VIRTUAL`/`STORED` 生成列与 `GENERATED ALWAYS` 身份列，校验重复映射与空映射)；`continueOnError` 明确区分单事务原子回滚 (PostgreSQL 下自动启用 `pgx.CopyFrom` 高速通道并显示提示) 与非原子逐行容错继续；只读连接顶部红框明确阻断，生产色标 (`red`) 连接强制逐字输入 `confirmTarget` 解锁且默认聚焦 `[取消]`；运行中展示实时字节/行进度与 `[取消导入]`；结果面板呈现已导入行数、失败行数、PostgreSQL `pgx.CopyFrom` 徽标、1-based `rowErrors` 行级错误明细表 (含一键复制错误明细) 及 `outcome_unknown` 高危红条 (需勾选人工核对后方可重试)，并在导入完成后自动刷新目标表对应的干净 `BrowseTab` (含草稿的标签仅标为待刷新以防覆盖本地草稿) 与 `schemaStore` 对象列表。

### 4.6 透明表设计器 (`TableDesignerView`)
- **统一入口与一等标签页 (`DesignerTab`)**：在库管理总览顶部提供 `[新建表]`、表行与溢出菜单提供 `[设计表]`，对象浏览器树在库/Schema/单文件连接节点提供 `[新建表]`、表节点及右键菜单提供 `[设计表]`，实时表浏览工具栏同步提供 `[设计表]`。支持 `create` (`新建表`) 与 `alter` (`设计表: <table>`) 双模式，同 `(connId, db, schema, table)` 自动复用已有标签，存在未应用修改时在标签栏显示脏标记并在关闭前二次确认；只读连接允许以「只读检查模式」打开并完整查看 6 个页签及预览 SQL，同时禁用 `[应用变更]` 并展示只读提示。
- **固定 6 页签结构**：
  1. **`列` (`columns`)**：新增/删除/上下重排列，提供按方言定制的数据类型预设与自由输入、可空/主键/复合主键序、按引擎映射的 `AUTO_INCREMENT`/`AUTOINCREMENT`/`IDENTITY` 选择器、默认值表达式与列注释；生成列 (`VIRTUAL`/`STORED`) 明确标示只读徽标与生成表达式并锁定编辑。
  2. **`索引` (`indexes`)**：新增/删除索引，支持 `UNIQUE` 开关、基于当前列定义的有序多列选择器、方言索引方法与 PG/SQLite 部分索引 `WHERE` 条件；主键索引与表达式索引以只读方式展示。
  3. **`外键` (`foreign_keys`)**：新增/删除外键，支持本表多列选择、引用 Schema/父表/父表列以及 `ON UPDATE`/`ON DELETE` 选择器；Oracle 连接下明确提示并禁用 `ON UPDATE`。
  4. **`检查约束` (`checks`)**：新增/删除命名 `CHECK` 表达式。
  5. **`选项` (`options`)**：表名编辑 (创建/重命名)、MySQL/MariaDB 存储引擎/字符集/排序规则、SQLite `STRICT`/`WITHOUT ROWID`、表注释，以及底部只读面板展示当前表的全部触发器与依赖视图 (醒目标注 SQLite 依赖视图上的 `INSTEAD OF` 触发器)。
  6. **`SQL 预览` (`sql_preview`)**：调用 `PreviewTableDesign` 展示与执行严格同源的分步 DDL、`PlanAtomicity` 徽标 (`事务原子` / `单条语句` / `非原子多步`)、**SQLite `RequiresTableRebuild` 横幅** (列出所有受影响并原样重建的依赖视图与含 `INSTEAD OF` 在内的触发器)、`warnings` 警告、`unsupportedReasons` 阻断项、`[复制 SQL]` 与 `[应用变更]`。
- **安全应用与五态结果联动**：生产色标 (`red`) 连接点击 `[应用变更]` 时弹出二次确认框，强制逐字输入后端签发的 `confirmTarget` 且默认聚焦 `[取消]`；遇 `ERR_SCHEMA_CHANGED` 或 `ERR_PLAN_INVALIDATED` 时置顶提示并引导点击 `[重新加载最新表结构]`；执行完成后统一经共享 `DDLReportModal` 展示五态结果 (`全部生效` / `已全部回滚` / `部分已生效` / `执行失败` / `存在结果未知步骤` + `requireInspectDdl` 结构核对指引)，同步刷新 `schemaStore` 目录缓存、将受影响的已打开 `BrowseTab` 标为待重载 (保留本地草稿)，并在成功应用后将 `create` 标签平滑切换为 `alter` 模式并重载最新表结构。

### 4.7 五引擎结构对比 (`SchemaDiffView`)
- **多入口直达与只读工作区 (`SchemaDiffTab`)**：在库管理总览顶部提供 `[结构对比]`、对象浏览器库/Schema/SQLite 节点右键菜单提供 `结构对比`、`Ctrl+K` 命令面板提供 `结构对比 (Schema Diff)`，点击即打开或复用 `kind: 'schema_diff'` 标签页 (五引擎只读与可写连接均开放)。
- **源/目标选择与五态筛选**：顶部提供源端与目标端级联选择器 (连接 -> 数据库 -> PG/Oracle Schema) 与一键 `[互换]`，点击 `[开始对比]` 调用 `api.compareSchemas`；结果顶部展示五态统计卡片 (`仅源库` / `仅目标库` / `有差异` / `一致` / `不支持`)、状态筛选胶囊与表名搜索。
- **细粒度并排差异与同步 DDL 预览**：左侧列出筛选后的表清单及差异计数/SQLite `需重建` 标识；右侧主区并排展示列、索引、外键、检查约束与表选项的具体字段变更 (`targetValue -> sourceValue`)、不支持原因及本表同步 SQL 片段；底部可折叠「同步 DDL 预览」面板提供 `[复制同步 SQL]` 与 `[在查询标签打开]`——非 Oracle 同方言目标可一键打开至目标查询标签审阅，Oracle 目标保持只读复制并禁用打开至查询标签 (明示自由 SQL 编辑器为受限只读)，跨引擎对比清晰提示仅同方言目标自动生成同步 DDL。

### 4.8 五引擎可视化 ER 关系图 (`ERDiagramView`)
- **多入口直达与只读工作区 (`ERTab`)**：在库管理总览顶部提供 `[ER 图]`、对象浏览器库/Schema/SQLite 节点右键菜单提供 `查看 ER 图`、`Ctrl+K` 命令面板提供 `查看 ER 图 (ER Diagram)`，按 `(connectionId, database, schema)` 自动复用已有 `kind: 'er'` 标签页并遵循 `isPendingTeardown` 拆连接门禁 (五引擎只读与可写连接均开放)。
- **纯 TypeScript 布局与导出引擎 (`utils/erLayout.ts`，零新增第三方依赖)**：采用确定性拓扑层级算法将外键父表置于子表上游 (支持循环引用确定性回退，并将孤立表排布于下方无重叠网格)，根据卡片实时相对 X 坐标动态选择左/右列锚点生成平滑三次贝塞尔连线与自引用弧线；支持一键导出自包含且严格 XML 转义的独立 `.svg` 矢量图，以及合法转义的 Mermaid `erDiagram` 代码 (`||--||` 表示 `1:1`，`}o--||` 表示 `1:N`，跨 Schema / 外部目标以清晰注释记录)。
- **交互画布、详情检视与诚实状态横幅**：顶部工具栏提供 PG/Oracle Schema 切换器、搜索框 (淡化非匹配卡片并高亮匹配表与相连外键)、`显示类型` / `仅显示键列` 开关、`自动布局`、缩放 `-`/`+`/`适配画布` (`25%-200%` 滚轮缩放)、`复制 Mermaid`、`导出 SVG` / 复制源码与刷新；画布支持拖拽背景平移、拖拽表卡片实时重算 SVG 路径，点击表或外键连线高亮一跳邻域并在底部详情栏展示约束名、列映射 (`src -> tgt`)、`1:1`/`1:N`、`ON UPDATE`/`ON DELETE` 及 `跨 Schema` / 外部目标徽标；表卡片头部内置 `[浏览]` (`openTableBrowse`) 与 `[设计]` (`openTableDesigner`) 快捷跳转，顶部对 `truncated` 表数截断、后端 `warnings`、跨 Schema / 外部目标外键及空库/错误状态给出清晰诚实提示。

### 4.9 应用版本与安全更新检查 (`TopBar` / `SettingsModal`)
- **启动静默检查与顶部轻量提醒**：`App.vue` 挂载后在 Wails 运行时下异步拉取 `appInfo` 并订阅 `updater:progress` 事件 (卸载时严格取消订阅)，当 `settings.autoCheckUpdates === true` 时静默执行一次 `checkForUpdates({ silent: true })`，离线或网络超时绝不弹出错误框或 Toast。检测到未忽略的新版本时，`TopBar` 在偏好设置图标左侧展示可点击胶囊徽标 (`更新 vX.Y.Z`)，点击直接打开 `SettingsModal`。
- **偏好设置「应用版本与更新」面板 (`SettingsModal.vue`)**：展示当前版本、短 Commit、构建时间与运行平台 (`OS/Arch`)，提供「启动时自动检查更新」开关与 `[检查更新]` 按钮，覆盖五类明确状态：已是最新 (`当前已是最新版本`)、仓库尚无正式发布 (`暂未发布正式版本`)、发现新版本 (纯文本可折叠滚动更新说明、平台匹配安装包与大小、`SHA-256` 校验徽标、`[下载并校验安装包]`、`[打开发布页]` 与 `[忽略此版本]`/`[取消忽略]`)、下载与校验进度条 (已下载/总字节、百分比、`正在校验 SHA-256` 提示与 `[取消下载]`)、以及校验通过后的本地保存路径展示与 `[复制路径]` (明确提示 Hesper 绝不自动执行下载文件)。发布页链接统一交由后端 `OpenReleaseURL` 校验并打开。

### 4.10 多语言国际化与系统语言自动检测 (`i18n` / `SettingsModal`)
- **零依赖强类型双语引擎 (`frontend/src/i18n/`)**：内置 `zh-CN` (简体中文) 与 `en-US` (English) 双语词典，按 `locales/core.ts` (`core.*`)、`locales/workbench.ts` (`wb.*`) 与 `locales/tools.ts` (`tools.*`) 三个命名空间维护，通过 `defineLocaleMessages` 在编译期及 `i18n.spec.ts` 单测中强制校验 100% 键集合与 `{param}` 占位符一致，确保安全关键文案 (如 `执行成功语句数` / `Succeeded statements`、`事务性改动已回滚` / `Transactional changes rolled back`) 在双语下保持同样严谨的语义边界。
- **首次启动系统语言自动检测**：当 `localStorage` 中尚无 `sqlm:locale` 记录时，默认启用 `localePreference = 'system'`，优先消费后端 `GetAppInfo` 返回的操作系统语言 (`AppInfo.systemLocale`) 并结合 WebView/浏览器 `navigator.languages` / `navigator.language` 归一化判定 (`C`/`POSIX`/`C.UTF-8` 安全跳过，`zh*` 映射为 `zh-CN`，其余映射为 `en-US`)，并在运行期监听 `window` 的 `languagechange` 事件自动更新。
- **偏好设置手动切换**：在「偏好设置 (`Ctrl+,`) -> 语言 / Language」面板提供 `跟随系统 (自动)` / `简体中文` / `English` 三项切换，实时展示当前检测到的系统语言；切换后立即响应式更新工作台视图、工具页、新打开的弹窗与 `document.documentElement.lang` (无需重启)，并持久化至 `localStorage` (`sqlm:locale`)。

---

## 5. 快捷键规范 (统一由 `composables/useShortcuts.ts` 管理)

通过 `composables/useShortcuts.ts` 单一全局监听分派，严格遵守“**有浮窗打开时 `Esc` 仅关闭最顶层浮窗，绝不误取消后台运行中的查询**”的优先级规则，将 `Mod` 在 Windows/Linux 映射为 `Ctrl`，在 macOS 自动映射为 `Cmd`：

| 快捷键 | 功能 | 当前状态 |
| :--- | :--- | :--- |
| `Esc` | 优先关闭最顶层浮窗 (含贴附气泡与当前表浏览页的右侧编辑面板)；提交进行中不可绕过阻断；无浮窗时取消当前运行中的查询 | 已实现 |
| `Mod + .` | 取消当前运行中的查询 | 已实现 |
| `Mod + K` | 全局快速跳转 (连接 / 表 / 视图 / 命令) | 已实现 |
| `Mod + N` | 当前连接下新建 SQL 查询 Tab | 已实现 |
| `Mod + W` | 关闭当前 Tab (含未清空/运行中 SQL 或待提交草稿时二次确认；提交进行中禁止关闭) | 已实现 |
| `Mod + ,` | 打开偏好设置浮窗 | 已实现 |
| `F5` | 刷新当前实时表浏览标签页 | 已实现 |
| `Mod + Enter` | 执行选中 SQL / 光标所在单条 SQL | 已实现 (CodeMirror) |
| `Mod + Shift + Enter` | 顺序执行编辑器内全部 SQL | 已实现 (CodeMirror) |
| `Mod + C` / `Space` | 网格复制选中原文 / 浮窗查看或编辑完整单元格 | 已实现 (DataGrid) |
| `Enter` / `F2` | 实时表浏览选中单元格打开贴附气泡或聚焦右侧编辑面板 | 已实现 (DataGrid) |
| `Mod + S` | 实时表浏览应用当前格并打开变更预览 | 已实现 |
| `Mod + Z` / `Mod + Shift + Z` | 网格草稿撤销 / 重做 (文本框聚焦时保留原生撤销) | 已实现 |
| `Mod + Shift + N` | 将选中可空单元格快速置为 `NULL` | 已实现 (DataGrid) |
