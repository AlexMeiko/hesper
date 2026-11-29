# 04. 跨平台构建、验收规则与实测矩阵

本文档定义 **Windows 与 Linux (Ubuntu 24.04+、Debian 13+、CachyOS) 构建打包规范、Linux 图形兼容防护、核心能力验收规则与关键边界回归用例，以及各驱动版本真实数据库实测状态矩阵**。行为规则的权威定义统一见 [02-database-engine-design.md](./02-database-engine-design.md)。

---

## 1. 开发构建基线与跨平台打包

### 1.1 工具链与编译依赖
- **基础工具链**：Go `1.26+`、Node.js `22 LTS`、`pnpm 10+`、`wails3` CLI、Taskfile (`Taskfile.yml`)。
- **Ubuntu 24.04+ / Debian 13+**：`build-essential`, `pkg-config`, `libgtk-4-dev`, `libwebkitgtk-6.0-dev` (运行时仅依赖系统 `libgtk-4-1` 与 `libwebkitgtk-6.0-4`)。
- **CachyOS / Arch Linux**：`base-devel`, `pkgconf`, `gtk4`, `webkitgtk-6.0`。
- **Windows 10 / 11**：Go `1.26+` + Edge WebView2 Runtime (因 SQLite 采用纯 Go `modernc.org/sqlite`，Windows 编译无需 CGO)。

### 1.2 分发产物矩阵

| 平台 | 产物 | 构建方式与更新策略 |
| :--- | :--- | :--- |
| **Windows (`amd64`)** | `hesper-setup-x64.exe` (NSIS) + `Hesper-<ver>-windows-x86_64.zip` (含 `portable.flag`) | Taskfile + NSIS；安装版支持 Wails v3 内置签名更新器 |
| **Ubuntu 24.04+ / Debian 13+** | `hesper_<ver>_amd64.deb` | `nfpm` 打包并声明 GTK4 / WebKitGTK 6.0 / `libsecret-1-0` 依赖；检测到包管理器安装时仅提示升级命令 |
| **CachyOS / Arch Linux** | `PKGBUILD` (AUR `hesper-bin` / `hesper`) | CI 自动刷新校验和；原生复用系统 GTK4/WebKitGTK 6.0，包体极小 |
| **全 Linux 通用** | `Hesper-<ver>-x86_64.AppImage` | 精简 GTK4 + WebKitGTK 6.0 单二进制 AppImage (Type 2 FUSE3；`AppRun` 通过 `ldd -r` 预检并在缺库时弹出原生图形错误窗口) |
| **macOS** | `Hesper-universal.dmg` | Apple Silicon + Intel 通用二进制与公证 |

---

## 2. Linux 桌面兼容防护 (Ubuntu / Debian / CachyOS)

针对 Linux 下 **Wayland (GNOME / KDE Plasma / Hyprland) + NVIDIA 专有驱动** 可能导致 WebKitGTK 6.0 白屏或 `Error 71` 崩溃的问题，在 `main.go` 调用 Wails 初始化之前执行 `internal/platform/graphics_linux.go` 自检：
1. **显式配置与命令行覆盖**：支持 `--disable-dmabuf`、`--software-gl` 与独立轻文件 `graphics.json` (不依赖 `app.db` 即可在进程启动最早期读取)。
2. **启发式安全降级**：在 `自动` 模式下，检测到 NVIDIA 专有驱动且 `XDG_SESSION_TYPE=wayland` 时自动补齐 `__NV_DISABLE_EXPLICIT_SYNC=1`；若通过启动锁 `startup.lock` 发现上次启动在 3 秒内异常崩溃，下次自动降级启用 `WEBKIT_DISABLE_DMABUF_RENDERER=1` 并在设置页给出提示。
3. **非 WebGL 界面栈与桌面集成**：界面全面采用 CSS + DOM 虚拟滚动 (不强依赖 WebGL)，打包内置 `.desktop` 文件 (支持 `.db`/`.sqlite` 关联)，并在验收时覆盖 Ubuntu 24.04 (GNOME Wayland)、Debian 13、CachyOS (KDE Wayland + Hyprland) 下的 Fcitx5/IBus 中文输入法、剪贴板与 HiDPI 小数倍缩放。

---

## 3. 核心能力验收规则与边界回归用例

原则：**四库共用同一套验收标准，各用适合自己方言的 SQL 与故障注入条件；不把模拟驱动通过算作真实数据库通过。**

### 3.1 核心能力验收规则表

| 能力域 | 可观察验收目标 (权威定义见 `02`) | 关键检验场景 (必须自动化覆测) |
| :--- | :--- | :--- |
| **查询 — 取消与断线** | `execID` 仅标识请求；须通过取消栅栏确认上次执行结束且迟到取消信号不会再影响下一条，才可复用同一物理连接，否则停止复用；界面准确区分“语句已取消”“原会话已丢失”“提交结果未知”。 | ① **迟到取消竞态**：取消 A 已通过校验，A 自然结束，B 已排队 → 验证迟到的取消信号不能停掉 B (若无法确认则停止复用旧连接并显式回报 `SessionLost`)；<br>② **会话保活**：取消慢查询后验证 MySQL/PG 原连接及临时表完好 (PG 事务内标 `AliveFailedTx`)；<br>③ **`COMMIT` 断线**：模拟发 `COMMIT` 后确认前断线，返回 `ERR_COMMIT_OUTCOME_UNKNOWN`。 |
| **查询 — 只读与翻页** | 区分客户端防误写与数据库真实权限 (SQLite 支持只读打开文件)；表浏览实时读取、按稳定键排序 (不承诺并发改排序值时不重不漏)；编辑器 SQL 只执行一次，翻页读有容量上限的快照，过期绝不自动重跑。 | ① **受限写入拒绝**：只读账号 (及客户端只读连接、SQLite `mode=ro`) 从编辑器写业务表被拒绝；<br>② **Execute-Once 验证**：在独立可写测试库执行带副作用语句 (如 `INSERT ... RETURNING *` 或触发计数器的语句) 并翻到第 2 页，校验数据库仅执行 1 次；<br>③ **上限与释放**：超大结果正确截断、关 Tab 释放缓存文件、过期返回 `ERR_RESULT_EXPIRED` 且不自动重跑。 |
| **网格写入** | 三维度独立判定 (允许写 / 行可唯一定位 / 批次可回滚)；改删要求显式主键或覆盖全表的非空唯一键；用可靠版本或约定原值检测并发冲突，区分冲突与未改变值；预览与执行共用参数化 `ChangePlan`；无稳定键有权限可新增；非事务表不开放“整批提交”。 | ① **SQLite 键边界**：显式 `INTEGER PRIMARY KEY` 允许更新/删除，**隐式 `rowid` 拒绝用于延迟提交**；<br>② **非事务表拒绝整批**：MySQL/MariaDB 的 MyISAM 表即使有主键也不开放整批提交 (返回 `ERR_BATCH_NON_TRANSACTIONAL`)；<br>③ **双会话冲突与 No-op 区分**：A 先改提交、B 后提交命中 `ERR_CONCURRENCY_CONFLICT` 回滚且保留 B 草稿；未改变值不误报冲突；<br>④ **无稳定键表**：允许按权限 `INSERT`，拒绝 `UPDATE`/`DELETE`。 |
| **库管理与 SQL 流式导入导出** | 点击库 / PG Schema / SQLite 进入右侧库管理总览 (`OverviewTab`)；`PreviewCleanup` / `PreviewExportSQL` / `PreviewImportSQL` 与执行共用 `OperationTargetSnapshot` 经 `AcquireOperation` 复核实际物理目标；批量清理按真实执行单位划分 (PG 默认 `RESTRICT` 合并多表为单条 `TRUNCATE TABLE t1, t2 RESTRICT`；SQLite 每表清空统一放进单表事务确保失败不留部分删除；PG `TRUNCATE`/PG `CASCADE`/SQLite `DELETE FROM` 与 `DROP TABLE` 标 `MayAffectOtherTables` 并在执行前检查同库已打开页提交中或 `unknown` 态；执行后先处理已确认步骤，若可能外溢步骤已生效或未知，同库其余未核实打开页含显式 `failed`/`not_run` 均保草稿标待刷新)，提供匹配操作的核对入口 (`DROP` 查对象、`TRUNCATE` 查数据)；多选表流式导出 `.sql` 承诺声明范围内的同方言往返保真、不做 Schema 重映射 (按依赖序建表并立即建 `StandaloneIndexes` → 装数据 → 建触发器与按读取到的 `(last_value, is_called)` 同步发号，覆盖 `SERIAL` 与 PG `IDENTITY ALWAYS` `OVERRIDING SYSTEM VALUE`，明确处理 `ExternalFKParents`，MySQL 先设 `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ` 再启只读快照 + PG 序列 MVCC 边界/非事务表提示，行数与字节双重切批、完整长文本/BLOB、MySQL `NO_BACKSLASH_ESCAPES` 无关字符串编码、SQLite 宽表分支复用与唯一临时文件替换)；库管理流式导入 `.sql` 统一消费 `sqlsplit.Scan`，确认框标明起始库、显式限定名不重映射与有限预览，专用连接先确认 `autocommit=1` 并从脚本第一句拦截不支持的 `autocommit` 切换与 `XA`，以连接真实事务态为准 (MySQL/MariaDB 显式事务内发送前即拒隐式提交语句，仅放行临时表 DDL；MariaDB 不凭报错后 `@@in_transaction=0` 跳过继续；回滚提示限定“事务性改动已回滚”)，`CancelTransfer` 经 `ExecutionCanceler` 与 `AbortInFlight` 兜底中断在途调用并禁止派发下一句，计数标「执行成功语句数」，凡可能产生持久副作用语句已发送 (`WriteSent`) 且遭遇传输错误无明确最终结果 (含部分回包断线及 `SELECT pg_catalog.setval(...)`) 均报 `outcome_unknown` 且优先于 `canceled`。 | ① **PG 默认 `RESTRICT` 同时清空父子表、SQLite 单表事务回滚 & 通用目标快照防错库**：同时勾选含外键的父表与子表且保持 `CASCADE` 关闭，验证生成单条 `TRUNCATE TABLE child, parent RESTRICT` (1 步、2 个目标) 并成功清空；另测预览后将同连接 ID 从 SQLite `a.db` 改指 `b.db` 时，清理与 `.sql` 导入执行端均拒报 `ERR_PLAN_INVALIDATED`；另测 SQLite 批量清空 `[父表, 中间表(失败), 子表(not_run)]` 时已打开的子表页被标待刷新，及 SQLite 删除触发器 `RAISE(FAIL, ...)` 报错时单表事务完整回滚不留部分删除；<br>② **PG 非连续身份主键 / `SERIAL` / 独立索引 (`StandaloneIndexes`) 往返 + 精确发号 (`101`)**：导出静止源库 PG 父表 (最大 ID `42`、源序列 `last_value=100, is_called=true, increment=1`，含 `GENERATED ALWAYS AS IDENTITY`、内联主键/唯一约束、普通 `SERIAL` 及被子表外键引用的独立唯一索引) 与子表，恢复至**另一个空数据库的同名 Schema**，断言建表不重复创建内联约束索引、独立唯一索引在子表建表前就绪且新插父表行精确返回 **`101`**；另测「仅数据」导入不改目标序列；<br>③ **SQLite 审计触发器往返不翻倍 & 宽表导出**：导出含 `AFTER INSERT` 审计触发器的 SQLite 表并完整往返恢复，断言业务表与审计表行数严格一致、审计行不翻倍；另测 `> 1000` 列宽表导出复用宽表投影不触及 2000 列上限；<br>④ **首句事务模式拦截、显式事务预拒、最终结果未知与等锁取消双态断言**：首句即含 `SET autocommit=0;` / `XA START` 立即在发送前拒报；PG 导入 `BEGIN; INSERT ...; <错误>; COMMIT;` 遇错即停回滚且不误报已提交；模拟 `COMMIT` 或 `SELECT pg_catalog.setval(...)` 收到部分字节后断线验证仍报 `outcome_unknown` (优先于 `canceled`)；MySQL/MariaDB 成对覆测显式事务内 `CREATE TEMPORARY TABLE` (放行) 与普通 `CREATE TABLE` (发送前即拒)，以及 SQLite 最外层 `SAVEPOINT`；**等锁取消双态验收**：等锁写语句 + 后续 `INSERT` 调用 `CancelTransfer`，两者均须无需等锁释放即退出且下一句未派发，并分别断言——收到服务端明确取消结果时终态为 **`canceled`**，旁路取消失败走 `AbortInFlight` 强断后无最终回执时终态为 **`outcome_unknown`** 且精确指向该等锁语句 (`RequireInspectDDL=true`)；<br>⑤ **MySQL 快照隔离级别、模式无关转义与四库边界回归**：MySQL `READ COMMITTED` 会话默认值下导出多张 InnoDB 表验证 `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ` 生效；MySQL/MariaDB 同一含反斜杠文本在默认与 `NO_BACKSLASH_ESCAPES` 两种模式下无损回灌；四库特殊值往返 (`BIGINT`/`DECIMAL`/空串/`NULL`/JSON/超长文本/大 `BLOB`/生成列)、单行超限报错、`COPY FROM stdin`/`psql` 元命令遇行号即停与取消清理唯一临时文件。 |
| **表设计器与 CSV / JSON 流式引擎** | 原子性由版本、存储引擎与具体 DDL 共同决定；逐步准确回报 `Applied` / `RolledBack` / `Failed` / `NotRun` / `OutcomeUnknown` 五态；确认丢失时禁止提示直接重试、须先核对结构；SQLite 同步恢复依赖视图及挂在视图上的 `INSTEAD OF` 触发器；在 `internal/transfer` 上扩展 CSV / JSON 流式读写。 | ① **确认丢失不诱导重试**：模拟 MySQL/MariaDB 改表确认前断线，报告 `StepOutcomeUnknown` 且 `RequireInspectDDL=true`；<br>② **多步非事务部分生效**：模拟 MySQL 多步 DDL 第 2 步失败，准确回报第 1 步 `Applied`、第 2 步 `Failed`；<br>③ **SQLite 可写视图全链路**：改表后既能查依赖视图，也能通过原 `INSTEAD OF` 触发器经视图修改底表；删除视图依赖列时验证整事务回滚。 |

### 3.2 必跑边界回归用例 (源自 SQLite 3.38.2 实测验证)

此前已用 SQLite 3.38.2 内存库实测确认的三个真实边界问题，作为长期自动化回归基线：
1. **排序列并发修改边界**：表浏览按某列排序翻页期间修改该排序列值，观察跨页重复/漏读现象，回归校验界面与文档不做虚假“实时分页绝对不重不漏”承诺，而编辑器快照翻页不受并发写影响。
2. **`VACUUM` 重排隐式 `rowid` 回归**：构造无显式主键表并执行 `VACUUM` 复现隐式 `rowid` 指向变化；回归断言客户端对无显式主键的 SQLite 表**拒绝使用隐式 `rowid` 进行网格延迟更新/删除**，而对显式 `INTEGER PRIMARY KEY` 表稳定通过。
3. **视图 `INSTEAD OF` 触发器级联丢失回归**：构造含底表触发器 + 依赖视图 + 挂在视图上的 `INSTEAD OF UPDATE/INSERT` 触发器的 SQLite 库，执行表结构重建；回归断言**改表后不仅视图可查，通过该视图执行 `UPDATE/INSERT` 修改底表依然成功**，且删除视图引用列时整事务无损回滚。

---

## 4. 驱动与版本实测矩阵 (真实数据库 CI 追踪)

状态取值约定：`已验证` (CI 自动化全绿) / `待验证` (已纳入支持范围但尚未跑通实测) / `不适用` (该数据库无此特性)。

| 验证顺序 | 数据库与版本 | 定位 | 取消与断线 | 只读与翻页 | 网格写入 (含键/引擎) | 库管理与 SQL 导入导出 | 表设计器 (含部分失败) | 实测备注 |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **1** | **MySQL 8.4 (InnoDB)** | 默认首验版本 | **已验证** | **已验证** | **已验证** (前后端全链路) | 待验证 | 待验证 | `mysql:8.4` 真实容器实测通过 (含 `utf8mb4_0900_ai_ci` 与 `utf8mb4_bin` `PAD SPACE` 尾空格冲突、`DECIMAL(38,10)->(38,2)` 指纹防漂移、No-op 触发器、表达式索引、MyISAM 拒批、部分回包与 SSH 断隧 `Unknown`，以及前端 → Wails v3 → MySQL 8.4 实库气泡编辑、并发冲突高亮、MyISAM/无主键 UI 门禁、INSERT 反斜杠回放与 `Error.cause` 端到端验证) |
| **1** | **MySQL 8.0 / 5.7** | 主力 / 承诺下限 | 待验证 | 待验证 | 待验证 | 待验证 | 待验证 | 5.7 无原子 DDL，另需覆盖 MyISAM 非事务表完整写入验收 |
| **2** | **PostgreSQL 16** | 第二个验证驱动 | **已验证** | **已验证** | **已验证** (前后端全链路) | 待验证 | 待验证 | `postgres:16` 实测通过 (含 `PK/UNIQUE INCLUDE` 裁剪、部分/表达式索引排除、`json`/`jsonb`/非确定性 ICU 排序校验、`IDENTITY ALWAYS`/`STORED`、`DEFERRABLE` 提交拒错 `NotCommitted`、SSH+mTLS 质询复用 `planID` 与中途断隧 `Unknown`，以及前端 → Wails v3 → PostgreSQL 16 非默认 Schema 气泡编辑、并发冲突高亮、无主键新增提交与 `Error.cause` 端到端验证) |
| **2** | **PostgreSQL 17 / 14 / 12** | 主力 / 承诺下限 | 待验证 | 待验证 | 待验证 | 待验证 | 待验证 | 需在 CI 矩阵中补测 |
| **3** | **MariaDB 11.4** | 主力验证版本 | **已验证** | **已验证** | **已验证** (前后端全链路) | 待验证 | 待验证 | `mariadb:11.4` 实测通过 (含原生 `SEQUENCE`、`utf8mb4_bin` `PAD SPACE` 冲突、`DECIMAL` 精度指纹、No-op 触发器、MyISAM 拒批与部分回包 `Unknown`，以及前端 → Wails v3 → MariaDB 11.4 实库气泡编辑、并发冲突高亮、MyISAM/无主键 UI 门禁、INSERT 反斜杠回放与 `Error.cause` 端到端验证) |
| **3** | **MariaDB 10.5** | 承诺下限 | 待验证 | 待验证 | 待验证 | 待验证 | 待验证 | 需在 CI 矩阵中补测 |
| **4** | **SQLite (内嵌 `3.54.1`)** | 内嵌单版本 | **已验证** | **已验证** | **已验证** (前后端全链路) | 待验证 | 待验证 | 纯 Go `modernc.org/sqlite v1.63.0` 真实文件库实测通过 (含 `STRICT`/`WITHOUT ROWID`/`INTEGER PRIMARY KEY` 正例、可空主键反例、`table_xinfo` 生成列、No-op 触发器、`COLLATE NOCASE`/`typeof`/`DATETIME` 原文保真、精度边界、`mode=ro`、`VACUUM` 回归，以及前端 → Wails v3 → SQLite 实库提交与 `Error.cause` 端到端验证) |

> 注：非事务引擎 (MyISAM) 用例仅适用于 MySQL / MariaDB，对 PostgreSQL 与 SQLite 标为 `不适用`；`SEQUENCE` 浏览仅适用于 PostgreSQL 与 MariaDB，对 MySQL 与 SQLite 标为 `不适用`；**绝不把 `driver/fake` 模拟驱动通过算作真实数据库通过**。
