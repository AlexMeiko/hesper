# Hesper 设计文档目录

本项目是一款面向 **MySQL、PostgreSQL、MariaDB 和 SQLite** 的跨平台桌面数据库客户端，优先支持 **Windows (10/11)** 与 **Linux (Ubuntu 24.04+、Debian 13+、CachyOS)**。

四款数据库共用同一套工作台与高频交互语义；方言语法、对象类型、可编辑性与事务原子性由各驱动按真实数据库能力解释。各数据库的支持版本与已知限制见 [04 第 3 节](./04-build-packaging-roadmap.md#3-支持的数据库版本与已知限制)。

---

## 核心技术栈

| 维度 | 最终选型 | 说明 |
| :--- | :--- | :--- |
| **桌面框架** | **Wails v3** (v3.1+) | Go 后端 + 系统原生 WebView，多窗口/菜单/托盘/自动生成 TS Bindings |
| **后端语言与分层** | **Go 1.27.4+** (以 `go.mod` 为准) (`bootstrap → binding → service → repository / driver`) | Wails 锁死在 `bootstrap`/`binding`；`repository` 管本地配置库，`driver`/`session` 访问用户库 |
| **前端框架** | **Vue 3 + TypeScript + Vite + Pinia** | `<script setup>` 高效构建复杂桌面表单与工作台 |
| **工作台与重型组件** | **Tailwind CSS 4 + 自建轻量基础组件与标签栏/分屏 + CodeMirror 6 + `@tanstack/vue-virtual`** | 紧凑桌面 IDE 风格、方言 SQL 补全、行/列双虚拟滚动网格 |
| **数据库驱动** | `go-sql-driver/mysql` / `pgx/v5` / `modernc.org/sqlite` / `go-ora/v3` | 静态显式注册，底层驱动直连 (非 ORM)，SQLite 与 Oracle 纯 Go 免 CGO |
| **Linux 运行基线** | **GTK4 + WebKitGTK 6.0** | 覆盖 Ubuntu 24.04+、Debian 13+、CachyOS；AppImage 缺库时弹出原生图形错误窗口，内置 Wayland/NVIDIA 图形降级保护 |

---

## 共同用户体验基线

- **高频操作走短路径**：双击表直接浏览数据，在编辑器执行 SQL 直接看结果；当前连接与目标库始终可辨；普通查询成功不弹窗，SQL 预览与执行明细按需展开。
- **会改变下一步决定的事实放在操作旁**：表不可编辑时说明原因，清理不能整体回滚时在确认前明示，提交或清理结果未知时醒目提示先核对现状。
- **统一语义、按能力呈现**：四库保持相同的按钮含义，当前数据库不支持的对象 (如 SQLite 的 Schema / 序列) 不出现在对象树。

### Oracle 引擎支持与边界

Oracle 连接使用普通密码账号访问单个固定 `service` 的业务 PDB 或 Non-CDB，支持直连 TCP、SSH 隧道 (复用密码/私钥/SSH Agent、指纹确认与隧道代次失效) 与 TCPS `verify-full` / mTLS (严格校验目标数据库主机名且绝不降级 TCP，不支持 `prefer`/`require`/`verify-ca`)；支持按 `owner` 浏览可见普通表、视图、物化视图与序列，查看表结构/索引与视图/物化视图完整声明或查询正文 (只读查看与复制)，查看 `ALL_SEQUENCES` 只读序列元数据 (不调用 `NEXTVAL`)，带受限 `WHERE` 与稳定键排序的普通表与视图/物化视图实时分页浏览 (视图与物化视图严格只读不可网格编辑)，以及独立查询标签中的受限单条 `SELECT` 查询 (支持表别名、`INNER`/`LEFT`/`RIGHT`/`FULL`/`CROSS JOIN`、非递归 `WITH` CTE、`DISTINCT`、安全聚合、`GROUP BY`/`HAVING`、`IN`/`BETWEEN`/`LIKE`/`CASE`、`OFFSET ... FETCH ...`、`Execute-Once` 快照翻页、owner 切换、自动补全、无损 38 位 `NUMBER`/日期时间/RAW 展示与显式"中断并断开该标签"；注：客户端 AST 校验与 `SET TRANSACTION READ ONLY` 仅约束调用方提交的 SQL 与外层会话事务，数据库端既有视图定义正文内调用的 `PRAGMA AUTONOMOUS_TRANSACTION` 自主事务函数或远程 DB Link 在服务端执行，不在客户端静态只读保证范围内)。新建 Oracle 配置默认只读 (`readOnly=true`，允许只读浏览、查询、表设计器只读检查与 SQL 预览以及流式 `.sql` / CSV / JSON 导出，同时前后端拦截网格写入、对象清理、表设计器应用、`.sql` 导入与 CSV/JSON 导入)；用户显式关闭只读后开放参数化 (`:1`/`:2`) 事务网格编辑 (`INSERT`/`UPDATE`/`DELETE`，含表锁、物理对象身份与结构指纹复核、乐观并发冲突检测)、对象清理 (`TRUNCATE TABLE` / `DROP TABLE|VIEW|MATERIALIZED VIEW|SEQUENCE`、五态报告与 `VerifyCleanupTargets`/`VerifyDropTargets` 事后核对)、透明表设计器 (`CREATE TABLE` / `ALTER TABLE` 独立 `OracleDesignerExecutor` 通道，禁用 Oracle 不支持的 `ON UPDATE` 级联)、流式 `.sql` 导出与导入 (分离表/索引/触发器/自增身份列，支持有界完整 `CLOB`/`NCLOB`/`BLOB`/`RAW` 与独立 `/` 终结的 PL/SQL 块，派发前拒绝 SQL*Plus 指令并在活跃事务内拒绝隐式提交 DDL) 以及流式 CSV / JSON 数据导出与导入 (事务内 `LOCK TABLE ... IN ROW SHARE MODE NOWAIT` 与 `:1`/`:2` 参数化无损 `NUMBER` 批量写入)，而自由 SQL 查询工作台始终保持受限只读查询 (同时保持 `SupportsExplain=false`，防止 `EXPLAIN PLAN` 写入 `PLAN_TABLE`)，五引擎结构对比 (`Schema Diff`) 与可视化 ER 关系图 (`ERDiagramView`) 均支持对 Oracle 做 100% 只读结构探测与展示 (其中结构对比支持生成只读可复制的同步 DDL 预览)。自由 SQL 编辑器写入/DDL/PL/SQL、优雅取消 (`SupportsCancel=false`) 与 19c 实库兼容认证留待后续增量开放。

| 实测数据库 | 账号与场景 | 验证结果 |
| --- | --- | --- |
| Oracle AI Database 26ai Free (`23.26.4.0.0`, Linux amd64, 固定镜像 digest) | 受限只读读者 (`HESPER_QA`, 仅对象级 `READ`) 与业务所有者 (`HESPER_OWNER`, 只读与可选可写双路径) | CI 实库 `-race` 覆盖身份核验、SSH 隧道与 TCPS `verify-full`/mTLS 传输、多 owner 目录 (普通表、视图、物化视图、序列及 `IOT_OVERFLOW` 排除)、表浏览与类型矩阵 (含非默认欧洲 NLS/时区)、受限 `SELECT` (含 `JOIN`/CTE/聚合/负例拦截)、视图与物化视图 `query_text`/`GET_DDL`、只读序列目录、参数化事务网格写入 (`INSERT`/`UPDATE`/`DELETE`/并发冲突/回滚/无键仅新增/只读拦截)、`TRUNCATE`/`DROP` 对象清理与核对、流式 `.sql` 往返导出导入 (含父子 FK、独立索引、`IDENTITY ALWAYS`、`AFTER INSERT` 触发器不翻倍、有界 `CLOB`/`BLOB`/`EMPTY_CLOB()`、SQL*Plus 与事务内隐式提交 DDL 拒绝、只读导入拦截)，以及前端 → Wails → Oracle Free 全链路 E2E |

权限、受限语法、事务写入、对象清理与边界详见[数据库引擎设计](./02-database-engine-design.md#oracle-引擎支持与边界)。

---

## 文档导航 (单一事实源)

遵循**“同一条规则只在一处定义，其他文档引用它”**原则，各文档职责边界如下：

| 文档 | 职责 (本文件为以下内容的唯一权威来源) |
| :--- | :--- |
| [**README.md**](./README.md) | 四库产品范围、共同体验基线与文档导航 |
| [**01-system-architecture.md**](./01-system-architecture.md) | 技术栈清单、模块分层与依赖方向、小接口由谁消费、状态由谁持有、跨界通信通道与本地安全存储 |
| [**02-database-engine-design.md**](./02-database-engine-design.md) | 驱动接口与能力模型、取消与断线状态机、只读与翻页语义、网格写入与并发冲突规则、对象清理的执行与结果报告、透明表设计器迁移与 SQLite 12 步安全重建、EXPLAIN 执行计划树、五引擎结构对比与可视化 ER 关系图、流式 SQL 与 CSV/JSON 导入导出契约的**唯一权威定义** |
| [**03-ui-ux-and-frontend.md**](./03-ui-ux-and-frontend.md) | 高频短路径交互流程、异常提示落点与用户决策引导、前端状态归属与快捷键规范 |
| [**04-build-packaging-roadmap.md**](./04-build-packaging-roadmap.md) | 跨平台构建、打包与 Linux 桌面兼容，支持的数据库版本与已知限制 |
