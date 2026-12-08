<img src="./build/linux/hesper.png" alt="Hesper Logo" width="96" height="96" />

# Hesper

### 长夜有星，数据有序。

> 一个纯粹、利落的跨平台数据库工作台。

基于 **Go + Wails v3 + Vue 3** 构建，面向 **MySQL、PostgreSQL、MariaDB、SQLite 与 Oracle**，专注流畅的日常查询、表数据浏览、安全网格行内编辑与远程加密连接体验。

---

## 核心特性

### 多引擎统一工作台

- **MySQL / MariaDB / PostgreSQL / SQLite**：统一操作习惯，并按引擎原生能力自动展现层级结构 (PostgreSQL 展示 Database → Schema → Table / View / Sequence；MariaDB 支持原生 Sequence；SQLite 直接打开本地数据库文件)。
- **Oracle (受限查询 + 可选事务网格编辑、对象清理、透明表设计器与流式 SQL / CSV / JSON 导入导出)**：纯 Go 驱动访问单个固定 `service` 的业务 PDB 或 Non-CDB，支持直连 TCP、SSH 隧道与 TCPS `verify-full` / mTLS 加密传输 (`prefer`/`require`/`verify-ca` 严格拒绝，校验失败绝不降级 TCP)，支持多 `owner` 目录浏览 (普通表、视图、物化视图与序列)、普通表与视图/物化视图实时只读分页浏览与结构查看 (视图/物化视图严格只读不可网格编辑)、视图与物化视图完整声明/查询正文查看与复制、只读序列元数据展示 (绝不调用 `NEXTVAL`)，以及独占会话内的受限单条 `SELECT` 查询 (支持表别名、`JOIN`、非递归 `WITH` CTE、`DISTINCT`、安全聚合、`GROUP BY`/`HAVING`、`IN`/`BETWEEN`/`LIKE`/`CASE`、`OFFSET ... FETCH ...`、`Execute-Once` 快照翻页、38 位 `NUMBER` 无损展示与显式中断断线；注：客户端 AST 校验与 `SET TRANSACTION READ ONLY` 仅约束调用方提交的 SQL 与外层会话事务，数据库端既有视图定义正文内调用的 `PRAGMA AUTONOMOUS_TRANSACTION` 自主事务函数或远程 DB Link 在服务端执行，不在客户端静态只读保证范围内)。新建 Oracle 配置默认只读 (支持只读浏览、查询、表设计器只读检查与 SQL 预览，以及流式 `.sql` / CSV / JSON 导出)；显式取消只读后开放参数化 (`:1`/`:2`) 事务网格编辑 (`INSERT`/`UPDATE`/`DELETE`，含表锁与物理对象身份/结构指纹复核、无稳定键仅新增、虚拟/自增/LOB 列只读保护与空字符串等价 `NULL` 提示)、对象清理 (`TRUNCATE TABLE` / `DROP TABLE|VIEW|MATERIALIZED VIEW|SEQUENCE` 五态报告与事后只读核对)、透明表设计器 (`CREATE TABLE` / `ALTER TABLE` 独立 `OracleDesignerExecutor` 通道)、流式 `.sql` 导入 (支持含独立 `/` 终结符的 PL/SQL 块，派发前拒绝 SQL*Plus 客户端指令，活跃事务内拒绝隐式提交 DDL) 以及流式 CSV / JSON 数据导入 (事务内 `LOCK TABLE ... IN ROW SHARE MODE NOWAIT` 与 `:1`/`:2` 参数化无损 `NUMBER` 批量写入)。自由 SQL 编辑器写入/DDL/PL/SQL、优雅取消 (`SupportsCancel=false`) 与 Oracle 19c 实库认证留待后续版本开放。
- **多方言 SQL 编辑器**：基于 CodeMirror 6，支持语法高亮 (含 Oracle PL/SQL 方言)、表与列自动补全，切换标签保留编辑历史、光标与分屏比例。
- **高效浏览与导航**：虚拟滚动对象树与数据网格，双击表开启实时浏览 (支持 `WHERE` 过滤、排序与 DDL 查看)，内置浅色 / 深色 / 跟随系统主题、多档字号与简体中文 / English 双语界面。

### 事务网格行内编辑

- **双编辑模式切换**：支持「贴附气泡 (默认)」与「可关闭右侧常驻编辑面板」两种单元格编辑方式，支持无损词法 JSON 美化 / 压缩 (保留 64 位整数与键序)、`NULL` / `DEFAULT` / 空字符串精确切换，以及 `Space` 大窗全文编辑。
- **草稿暂存与同源事务提交**：修改、新增行与标记删除仅存于本地草稿 (支持多步撤销 / 重做)，通过 `Ctrl+S` 预览参数化 `ChangePlan` SQL 后在单事务内原子提交，提交前自动复核表结构指纹与并发冲突。
- **严格写入安全门禁**：无稳定键表仅允许按权限新增、拒绝改删；非事务引擎 (如 MyISAM) 与 SQLite 隐式 `rowid` 拒绝延迟整批提交；生产环境变更确认默认聚焦取消按钮，提交结果未知时锁定原目标并支持纯库值回读核对。

### 安全连接与加密传输

- **SSH 隧道**：支持 MySQL / MariaDB / PostgreSQL / Oracle 的密码、私钥文件 (含口令) 与本机 SSH Agent (Linux / macOS `SSH_AUTH_SOCK` 与 Windows OpenSSH Agent)，内置主机指纹首次确认与变更警示。
- **完整 TLS / mTLS**：MySQL / MariaDB / PostgreSQL 支持 `disable`、`prefer`、`require`、`verify-ca`、`verify-full` 五种模式；Oracle 支持 `disable` (TCP) 与 `verify-full` (TCPS / 可选双向 mTLS)，支持自定义 CA 根证书与客户端证书，严格模式校验目标数据库主机名且禁止明文降级。
- **安全凭据存储**：优先写入系统钥匙串 (Windows 凭据管理器 / Linux Secret Service)，无钥匙串环境自动降级至本地 AES-256-GCM 加密库。

### 独立会话与安全执行

- **会话隔离与精准取消**：每个查询标签独占独立数据库连接与事务上下文，元数据浏览不阻塞慢查询；取消仅中断当前语句，不影响同连接下的其他标签。
- **翻页不重跑 SQL**：编辑器查询结果写入快照供翻页浏览，避免带副作用的 SQL 被重复执行。
- **防误操作保护**：连接环境色标区分、只读保护模式 (SQLite 直达引擎级 `mode=ro` + `query_only`)、生产环境高危语句 (`DROP` / `TRUNCATE` / 无 `WHERE` 的 `UPDATE` 与 `DELETE`) 二次确认，以及写入断线后的结果未知提示。

### 高保真数据呈现

- `BIGINT` / `DECIMAL` 原样文本展示，避免精度丢失。
- 明确区分 `NULL` 与空字符串 `""`，支持不可见字符显示，长文本、JSON 与二进制 BLOB 支持弹窗预览与按需下载。
- 支持复制与导出为 TSV、CSV、大数保真 JSON 及按方言转义的 `INSERT SQL`。

### 流式 SQL 文件导出与导入

- **同方言往返保真流式导出 (`.sql`)**：完整覆盖 MySQL / MariaDB / PostgreSQL / SQLite / Oracle 五引擎。导出前通过轻量 `PreviewExportSQL` 检查不支持特性、循环外键与同库缺失父表 (支持一键补选) 及快照边界提示；采用单连接一致性读快照 (MySQL 显式先设 `REPEATABLE READ`，PostgreSQL 采用 `REPEATABLE READ READ ONLY` 并按导出时刻同步序列真实 `(last_value, is_called)`，SQLite 使用 `query_only` 读事务并复用 1000+ 列宽表分支，Oracle 使用 `SET TRANSACTION READ ONLY` 且绝不消耗源 `NEXTVAL`)，按逆序 `DROP`、拓扑序建表与独立索引 (`StandaloneIndexes`)、数据 `INSERT` (MySQL 使用 `NO_BACKSLASH_ESCAPES` 无关的 `CONVERT(X'...' USING utf8mb4)`，PG 保留 `IDENTITY ALWAYS` 的 `OVERRIDING SYSTEM VALUE`，Oracle 支持有界完整 `CLOB`/`NCLOB`/`BLOB`/`RAW` 并区分 `NULL` 与 `EMPTY_CLOB()`/`EMPTY_BLOB()`)、以及装载后触发器 (Oracle 附独立 `/` 终结符) 与序列/自增恢复 (Oracle 采用 `START WITH LIMIT VALUE`) 四阶段写出，先落目标目录唯一临时文件并 `Sync` 后原子替换。
- **统一 `sqlsplit.Scan` 流式导入 (`.sql`)**：与编辑器共享一套多方言切分状态机，支持大文件增量扫描、UTF-8 BOM 剥离、Oracle PL/SQL 块内 `;` 保留与独立 `/` 终结符，以及 64 MiB 单句上限；派发前直接拒绝 PG `COPY ... FROM stdin`、`psql`/MySQL 客户端元命令 (`\connect`/`SOURCE` 等) 与 Oracle SQL*Plus 指令 (`SET DEFINE`/`SPOOL`/`@script`/`&var` 等)。导入携带通用 `OperationTargetSnapshot` 防错库快照与文件身份校验，生产环境强制输入起始目标名并默认聚焦取消，只读连接直接拦截；首句即拦截 `SET autocommit` / `XA` / `PREPARE TRANSACTION`，显式事务内预拒隐式提交 DDL (MySQL 放行 `CREATE/DROP TEMPORARY TABLE`)，遇传输中断时先捕获 `WriteSent()` 诚实回报 `outcome_unknown` (精确定位语句号与行号)，支持运行中即时取消等锁/慢语句，界面严格标示「执行成功语句数」与「事务性改动已回滚」。

### 透明表设计器 (五引擎)

- **6 页签统一工作区 (`DesignerTab`)**：覆盖 MySQL / MariaDB / PostgreSQL / SQLite / Oracle 五引擎，支持「新建表」与「设计表 (修改结构)」双模式，可从库管理总览、对象浏览器树与实时表浏览工具栏一键进入，同表自动复用标签并在关闭含未应用草稿的标签前提示确认；只读连接允许以只读检查模式浏览全部 6 页签并预览 SQL，同时严格禁用 `[应用变更]`。
- **完整结构设计与引擎语义**：依次提供 **`列`** (新增/删除/重排、方言类型预设与自由输入、可空/主键/复合主键序、自增与 Identity 选择器、默认值、注释及只读生成列标识)、**`索引`** (`UNIQUE`/有序多列选择/方法/部分索引 `WHERE`)、**`外键`** (本表列/引用表列、`ON UPDATE`/`ON DELETE`，Oracle 自动禁用 `ON UPDATE`)、**`检查约束`** (命名 `CHECK` 表达式)、**`选项`** (表名与重命名、MySQL/MariaDB 引擎与字符集/排序规则、表注释、以及只读展示的表触发器与依赖视图/SQLite `INSTEAD OF` 触发器面板) 与 **`SQL 预览`** (与后端执行严格同源)。
- **SQLite 12 步安全表重建与五态安全执行**：SQLite 超出原生 `ALTER TABLE` 能力的变更自动生成 12 步安全表重建计划 (`PRAGMA foreign_keys = OFF` 外部开关与必然恢复、`BEGIN IMMEDIATE` 单事务、映射重命名列拷贝、按拓扑序原样删除并重建依赖视图及全部视图 `INSTEAD OF` 触发器、`PRAGMA foreign_key_check` 校验失败整体回滚)，并在 SQL 预览醒目展示 `RequiresTableRebuild` 横幅及受影响视图/触发器清单。全引擎在 `OperationLease` 内复核 `OriginalFingerprint` (并发 DDL 触发 `ERR_SCHEMA_CHANGED`) 与 `OperationTargetSnapshot` (`ERR_PLAN_INVALIDATED`)，生产红标强制逐字输入 `confirmTarget` 且默认聚焦取消；执行结果统一经共享五态 `DDLReportModal` (`applied` / `rolled_back` / `failed` / `not_run` / `outcome_unknown` + `WriteSent()` 断线护栏) 呈现，并自动刷新目录缓存与关联 `BrowseTab`。

### 执行计划可视化分析 (EXPLAIN Tree)

- **四引擎只读计划树 (`MySQL 8.4` / `MariaDB 11.4` / `PostgreSQL 16` / `SQLite 3.54.1`)**：严格执行只读估算 `EXPLAIN` (绝不运行 `EXPLAIN ANALYZE` 且派发前拦截非 `SELECT` / 多语句 / 写语句)，经 Track A 元数据连接执行，绝不干扰当前查询标签页 Track B 的活跃事务或临时表；Oracle 遵循受限只读边界保持 `SupportsExplain=false` (禁用按钮并提示 `EXPLAIN PLAN` 可能写入 `PLAN_TABLE`)。
- **交互式执行计划树 (`ExplainPlanTree`)**：内置可折叠递归树展示节点类型 (`nodeType`)、表/别名、命中索引徽标、访问类型 (`accessType`)、估算代价 (`cost`)、行数 (`planRows`)、过滤/连接条件及性能警示胶囊 (`全表扫描` / `Using filesort` / `Using temporary` / `TEMP B-TREE`)，支持全部展开/折叠、`树形视图` 与 `原始计划` 切换及一键复制原始 JSON/文本计划。

### 五引擎表结构对比 (Schema Diff)

- **100% 只读全引擎结构对比**：完整覆盖 MySQL / MariaDB / PostgreSQL / SQLite / Oracle 五引擎 (只读与可写连接均可对比，绝不修改源库或目标库)。支持从库管理总览、对象浏览器库/Schema 右键菜单及 `Ctrl+K` 命令面板一键打开 `SchemaDiffTab`。
- **五态分类与细粒度并排差异**：自动将表归类为 `仅源库` / `仅目标库` / `有差异` / `一致` / `不支持`，提供顶部统计卡片与状态过滤，并排展示列定义、索引、外键、检查约束与表选项的具体字段变更。
- **同方言同步 DDL 预览与安全护栏**：同引擎 (及 MySQL/MariaDB 同系) 目标复用透明表设计器规划引擎按外键拓扑序生成预览同步脚本 (SQLite 超出原生 `ALTER` 范围时自动生成 12 步安全重建计划)，对仅存在于目标端的表仅输出注释态 `-- DROP TABLE ...;` 提示、绝不自动删表；支持一键复制同步 SQL 或在非 Oracle 引擎中直接打开至目标查询标签审阅；Oracle 目标与跨引擎对比明确给出受限只读 / 同方言边界说明。

### 可视化 ER 关系图 (五引擎)

- **100% 只读全引擎关系可视化 (`ERTab`)**：完整覆盖 MySQL / MariaDB / PostgreSQL / SQLite / Oracle 五引擎 (只读与可写连接均可查看，零新增第三方前端依赖)。可从库管理总览顶部 `[ER 图]`、对象浏览器库/Schema 右键菜单 `查看 ER 图` 以及 `Ctrl+K` 命令面板一键打开，同 `(连接, 库, Schema)` 自动复用标签页并支持 PostgreSQL / Oracle Schema 快速切换。
- **确定性层级排布与精准基数推导**：后端基于 `TableDesignInspector` 探测表列、主键、唯一索引与外键 (支持自引用、复合外键、跨 Schema / 外部目标标注、`MaxTables` 截断保护与单表缺权容错)，仅在源外键列集合匹配主键或非部分、非表达式 `UNIQUE` 索引时判定 `1:1`，其余判定 `1:N`。前端纯 TypeScript 布局引擎 (`erLayout.ts`) 按外键父子依赖将父表置于子表上游 (支持环路确定性回退与孤立表网格排布)，动态按相对坐标选取左右锚点绘制平滑三次贝塞尔曲线与自引用弧线。
- **交互画布与独立导出**：支持画布拖拽平移、滚轮与工具栏缩放 (`25%-200%` 与一键适配画布)、拖拽表卡片实时重算 SVG 连线、表/列实时搜索高亮 (未匹配项自动淡化)、点击表或外键连线高亮一跳邻域并在底部详情栏展示约束名、列映射、`1:1`/`1:N`、`ON UPDATE`/`ON DELETE` 与外部目标徽标；卡片内置 `[浏览]` 与 `[设计]` 快捷跳转，支持切换 `显示类型` / `仅显示键列`，以及一键复制 Mermaid `erDiagram` 代码与导出 XML 安全自包含 `.svg` 矢量图。

### 流式 CSV / JSON 数据导出与导入

- **五引擎统一流式数据导出 (`CSV` / `JSON Array` / `NDJSON`)**：覆盖 MySQL / MariaDB / PostgreSQL / SQLite / Oracle 五引擎 (只读与可写连接均可导出)。支持自定义列子集、CSV 分隔符 (`,` / `;` / `Tab`)、首行列名、UTF-8 BOM、`NULL` 标记、LF/CRLF 换行符及 JSON 缩进美化；采用单连接一致性读快照、超过 `2^53` 的大整数与 38 位小数无损序列化 (绝不经过 `float64`)、按行完整抓回 BLOB/长文本 (截断无流引用 fail-closed)，先写目标目录唯一临时文件并 `Sync` 后原子替换原文件，支持实时行/字节进度与运行中取消。
- **流式数据导入与 PostgreSQL `pgx.CopyFrom` 高速通道**：前段采样预览 (`PreviewImportData`) 严格限制读取前 64 KiB / 20 行且离线不拨号不读密，提供交互式列映射 (自动禁用并标示 `VIRTUAL`/`STORED` 生成列与 `GENERATED ALWAYS` 身份列)。支持单事务原子导入 (遇错整体回滚，PostgreSQL 下自动启用 `pgx.CopyFrom` 二进制高速流式通道) 与非原子遇错继续模式 (`ContinueOnError`，PG 切入 Savepoint 行隔离参数化 INSERT，记录前 200 条 1-based 行号错误明细)；Oracle 走独立可写参数化批量导入器 (`LOCK TABLE ... IN ROW SHARE MODE NOWAIT` + `:1`/`:2` + 无损 `NUMBER`)，保持自由 SQL 编辑器只读边界不变。全链路强制 `OperationTargetSnapshot` 防错库校验、文件变更检测、只读拦截、生产环境目标名确认及 `WriteSent()` `outcome_unknown` 保护，完成后自动刷新关联 `BrowseTab` 与目录缓存。

### 应用内更新检查与 SHA-256 校验下载

- **静默检查与 SemVer 2.0.0 版本比对**：应用启动时默认按「启动时自动检查更新」偏好静默查询 GitHub Releases (离线或网络受限时静默吞掉错误，绝不弹窗或弹 Toast 打扰)，也可在「偏好设置 -> 应用版本与更新」随时手动触发检查；检测到新版本时在顶部工具栏展示可点击更新徽标，并支持一键忽略指定版本或随时恢复提醒。
- **HTTPS 白名单与强制 SHA-256 校验下载**：后端对 API 请求、校验和清单 (`SHA256SUMS` / `SHA256SUMS-windows.txt`)、安装包下载以及每一次 HTTP 重定向均严格限制 HTTPS 与 GitHub 官方域名白名单，并在应用内提供带实时进度与取消按钮的下载体验；下载内容先写入目标目录唯一临时文件并强制完成 SHA-256 校验后再原子替换保存，校验失败或取消时自动清理临时文件、绝不覆写已有文件，且**绝不自动执行下载的安装包** (由用户手动解压或替换运行)。发布页跳转同样经后端白名单校验，仅允许打开官方仓库 `https://github.com/AlexMeiko/hesper/...` 链接。

### 多语言界面 (简体中文 / English)

- **首次启动自动跟随系统语言**：默认采用「跟随系统 (自动)」(`system`) 策略，启动时优先读取原生操作系统语言 (Windows 通过纯 Go `kernel32.dll` `GetUserPreferredUILanguages` 优先读取用户首选 UI 显示语言，回退 `GetUserDefaultLocaleName` 及 POSIX 环境变量；Linux/Unix 按 `LC_ALL` → `LC_MESSAGES` → `LANG` → `LANGUAGE` 读取并安全忽略 `C`/`POSIX`) 并结合 WebView/浏览器 `navigator.languages` 自动匹配 (`zh*` 映射为 `zh-CN`，其余语言映射为 `en-US`)，运行期亦响应系统语言变更事件 (`languagechange`)。
- **偏好设置即时手动切换**：可在「偏好设置 (`Ctrl+,`) -> 语言 / Language」中随时切换 `跟随系统 (自动)`、`简体中文` 或 `English` (界面同步展示当前检测到的系统语言)，无需重启即刷新工作台视图、工具页及新打开的弹窗，并将偏好持久化至 `localStorage` (`sqlm:locale`) 与 `<html lang>` 属性。

---

## 常用快捷键

| 快捷键 | 功能 |
| :--- | :--- |
| `Ctrl+Enter` | 执行当前 SQL 语句 |
| `Ctrl+S` | 预览并提交当前表浏览页的未提交草稿 |
| `Ctrl+Z` / `Ctrl+Shift+Z` | 撤销 / 重做表浏览草稿修改 |
| `Enter` / `F2` / 双击 | 编辑当前选中单元格 (按设置打开贴附气泡或展开右侧编辑面板) |
| `Space` | 大窗查看或编辑单元格完整内容 |
| `Esc` | 优先关闭顶层弹窗 / 还原并收起编辑浮窗或右侧面板；无浮层时取消运行中的查询 |
| `Ctrl+.` | 取消当前运行中的查询 |
| `Ctrl+K` | 打开命令面板 |
| `Ctrl+N` | 新建查询标签页 |
| `Ctrl+W` | 关闭当前标签页 |
| `Ctrl+,` | 打开偏好设置 |
| `F5` | 刷新当前表浏览页 |

---

## 从源码构建

### 环境要求

- **Go**：`1.27+`
- **Node.js / pnpm**：Node `22+` / pnpm `12+`
- **Wails v3 CLI** (仅修改 Go 绑定方法时需要)：
  ```bash
  go install github.com/wailsapp/wails/v3/cmd/wails3@v3.1.0
  ```
- **Linux 桌面编译依赖** (Ubuntu 24.04+ / Debian 13+)：
  ```bash
  sudo apt-get install -y build-essential pkg-config libgtk-4-dev libwebkitgtk-6.0-dev
  ```

### 编译步骤

```bash
# 1. 构建前端资源 (编译 Go 二进制时通过 go:embed 内嵌)
cd frontend && pnpm install && pnpm build && cd ..

# 2. 构建 Linux 桌面端 (可选再执行 bash scripts/package-appimage.sh 打包 AppImage)
go build -tags production -trimpath -ldflags="-s -w" -o bin/hesper .

# 3. 交叉编译 Windows x86_64 桌面端 (纯 Go，无需 CGO；先嵌入桌面图标资源 .syso)
go run github.com/wailsapp/wails/v3/cmd/wails3@v3.1.0 generate syso \
  -arch amd64 -icon build/windows/icon.ico \
  -manifest build/windows/wails.exe.manifest -info build/windows/info.json \
  -out rsrc_windows_amd64.syso
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 \
  go build -tags production -trimpath -ldflags="-s -w -H=windowsgui" -o bin/hesper.exe .

# 可选：构建无头 HTTP Server 模式，通过浏览器访问完整工作台
go build -tags server -trimpath -ldflags="-s -w" -o bin/hesper-server .
```

> **便携模式**：在可执行文件同级目录新建空文件 `portable.flag`，应用配置与历史记录将保存到同目录 `data/` 下，而非系统用户配置目录。
>
> **Linux 图形兼容**：如在 Wayland 或 NVIDIA 环境下遇到渲染异常，可使用 `--disable-dmabuf` 或 `--software-gl` 启动参数。
>
> **发布运维说明**：已内置基于 GitHub Releases 的应用内版本检查与 SHA-256 校验下载 (下载后由用户手动替换运行，绝不自动执行)；就地静默自替换热更新与 macOS `.dmg` 代码签名/公证仍属后续发布运维规划项。

---

## 运行测试

```bash
# Go 后端单元测试与 SQLite 集成测试
go test -race -count=1 ./internal/...

# 前端单元测试 (Vitest)
pnpm --dir frontend test
```

如需运行 MySQL 8.4 / PostgreSQL 16 / MariaDB 11.4 真库与 SSH + TLS/mTLS 集成测试及四库前端 → Wails 端到端验收：

```bash
./scripts/gen-test-tls-certs.sh
docker compose -f docker-compose.test.yml -f docker-compose.tls.test.yml up -d --wait
HESPER_REQUIRE_REAL_DB=1 go test -v -race -count=1 ./internal/...
bash scripts/run-gate2-e2e.sh
docker compose -f docker-compose.test.yml -f docker-compose.tls.test.yml down -v
rm -rf test/.tls-certs
```

---

## 目录结构

```text
hesper/
├── main.go                 # 程序入口与前端资源嵌入
├── internal/
│   ├── bootstrap/          # Wails 生命周期与依赖装配
│   ├── binding/            # 前端 RPC 绑定与二进制流式接口
│   ├── service/            # 连接、查询、元数据、网格变更与五引擎 ER 图编排
│   ├── changeset/          # 事务变更计划、结构指纹复核与单持有者状态机
│   ├── designer/           # 五引擎透明表设计器规划、SQLite 12 步安全表重建与五态执行引擎
│   ├── schemadiff/         # 五引擎只读表结构对比与同方言预览同步 DDL 生成引擎
│   ├── transfer/           # 纯 Go 流式 SQL 与 CSV/JSON 导入导出引擎 (同方言保真、PG CopyFrom、拓扑排序与事务护栏)
│   ├── tunnel/             # SSH 隧道池、通道适配、Known Hosts 与 Agent
│   ├── session/            # 会话管理、取消栅栏与状态同步
│   ├── driver/             # 共享 TLS/mTLS 与四库驱动实现
│   ├── resultbuf/          # 查询结果快照与磁盘溢写缓存
│   ├── sqlsplit/           # 多方言 SQL 切分与高危语句识别
│   ├── platform/           # Linux 图形兼容自检与跨平台纯 Go 系统语言检测
│   ├── repository/         # 本地 SQLite 配置与历史存储
│   ├── secret/             # 系统钥匙串与加密回退凭据库
│   ├── updater/            # GitHub Releases 更新检查、SemVer 2.0.0 比对与 SHA-256 校验下载器
│   └── version/            # 编译期 ldflags 注入的版本号、Commit 与构建时间元数据
├── frontend/               # Vue 3 + TypeScript + Pinia + CodeMirror 6
├── scripts/                # AppImage 打包、测试证书与端到端验收脚本
└── docs/                   # 系统架构、引擎契约、交互规范与支持版本
```

更多系统架构、引擎契约与支持版本请查阅 [docs/](docs/README.md)。

---

## 开源许可

本项目基于 [Apache License 2.0](LICENSE) 开源发布。
