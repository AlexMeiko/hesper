# 04. 跨平台构建、打包与平台兼容

本文档定义 **Windows 与 Linux (Ubuntu 24.04+、Debian 13+、CachyOS) 构建打包规范、Linux 图形兼容防护，以及项目支持的数据库版本与已知限制**。行为规则的权威定义统一见 [02-database-engine-design.md](./02-database-engine-design.md)。

---

## 1. 开发构建基线与跨平台打包

### 1.1 工具链与编译依赖
- **基础工具链**：Go `1.27.4+` (以 `go.mod` 为准)、Node.js `22 LTS`、`pnpm 12+`、`wails3` CLI、Taskfile (`Taskfile.yml`)。
- **Ubuntu 24.04+ / Debian 13+**：`build-essential`, `pkg-config`, `libgtk-4-dev`, `libwebkitgtk-6.0-dev` (运行时仅依赖系统 `libgtk-4-1` 与 `libwebkitgtk-6.0-4`)。
- **CachyOS / Arch Linux**：`base-devel`, `pkgconf`, `gtk4`, `webkitgtk-6.0`。
- **Windows 10 / 11**：Go `1.27.4+` + Edge WebView2 Runtime (因 SQLite 采用纯 Go `modernc.org/sqlite`，Windows 编译无需 CGO)。

### 1.2 分发产物

GitHub Actions 工作流 `Build Desktop Clients` (`.github/workflows/go.yml`) 构建以下产物，推送 `v*` 标签时发布到 GitHub Release：

| 平台 | 产物 | 构建方式 |
| :--- | :--- | :--- |
| **Windows (`amd64`)** | `Hesper-<ver>-windows-x86_64.zip` 与 `SHA256SUMS-windows.txt` | 以 `CGO_ENABLED=0` 构建 `hesper.exe` 后打成 ZIP，包内只有 `hesper.exe`；在它的同级目录新建 `portable.flag` 即切换为便携模式 |
| **Linux (`x86_64`)** | `Hesper-<ver>-x86_64.AppImage` 与 `SHA256SUMS` | `scripts/package-appimage.sh` (`task package:appimage`) 用 `appimagetool` 打成 Type 2 AppImage，内含二进制、`.desktop` 文件、图标与 AppStream 元数据，运行时使用系统的 GTK4 与 WebKitGTK 6.0；`AppRun` 启动前用 `ldd -r` 检查缺失的库、过低的 GLIBC 与不匹配的符号，有问题时用 zenity、kdialog 或 xmessage 弹出错误窗口 (都没有时用 notify-send) 并退出 |

---

## 2. Linux 桌面兼容防护 (Ubuntu / Debian / CachyOS)

针对 Linux 下 **Wayland (GNOME / KDE Plasma / Hyprland) + NVIDIA 专有驱动** 可能导致 WebKitGTK 6.0 白屏或 `Error 71` 崩溃的问题，在 `main.go` 调用 Wails 初始化之前执行 `internal/platform/graphics_linux.go` 自检：
1. **显式配置与命令行覆盖**：配置目录中的 `graphics.json` (`mode` 取 `auto` / `disable_dmabuf` / `software`，不依赖 `app.db`，进程启动最早期即可读取) 与启动参数 `--disable-dmabuf`、`--software-gl` (同 `--safe-graphics`) 选择模式，启动参数优先：`disable_dmabuf` 设置 `WEBKIT_DISABLE_DMABUF_RENDERER=1`，`software` 另设 `WEBKIT_DISABLE_COMPOSITING_MODE=1`。
2. **自动模式**：Wayland 会话 (`XDG_SESSION_TYPE=wayland` 或设置了 `WAYLAND_DISPLAY`) 且检测到 NVIDIA 专有驱动 (`/proc/driver/nvidia/version`) 时，设置 `__NV_DISABLE_EXPLICIT_SYNC=1`。以上环境变量用户已设置时不覆盖。
3. **非 WebGL 界面栈与桌面集成**：界面全面采用 CSS + DOM 虚拟滚动 (不强依赖 WebGL)，AppImage 内置 `.desktop` 文件与图标。

---

## 3. 支持的数据库版本与已知限制

| 数据库 | 支持版本 | 已知限制 |
| :--- | :--- | :--- |
| **MySQL** | 5.7 / 8.0 / 8.4 | MyISAM 等非事务存储引擎的表不支持网格整批提交，流式 SQL 导出含 MyISAM 时提示非事务快照边界；MySQL DDL 会隐式提交，透明表设计器在多步变更时诚实标注 `non_atomic` 与五态结果；MySQL 没有序列对象，不提供序列浏览。 |
| **PostgreSQL** | 12+ | 流式 SQL 导出当前仅支持普通基表 (分区表 `relkind='p'`、表继承、自定义域/枚举/复合类型、排他约束与依赖外部函数的触发器在导出预览前明确阻断)；流式 SQL 导入拒绝 `COPY ... FROM stdin` 与 `psql` 元命令；流式 CSV / JSON 导入在单事务原子模式下自动启用 `pgx.CopyFrom` 二进制高速通道 (`continueOnError=true` 时自动切换 Savepoint 行隔离参数化 INSERT)；透明表设计器支持事务级原子建表与改表 (`transactional`)。 |
| **MariaDB** | 10.5+ / 11.x | MyISAM 等非事务存储引擎的表不支持网格整批提交，流式 SQL 导出含 MyISAM 时提示非事务快照边界；透明表设计器在多步 DDL 变更时诚实标注 `non_atomic` 与隐式提交边界。 |
| **SQLite** | 内嵌 `modernc.org/sqlite v1.63.0` (SQLite 3.54.1) | 只使用内嵌的这一个版本，不使用系统 SQLite；没有 Schema 与序列层级；透明表设计器超出原生 `ALTER TABLE` 能力的修改通过 12 步安全表重建 (`BEGIN IMMEDIATE` + 原样重建依赖视图与 `INSTEAD OF` 触发器 + `PRAGMA foreign_key_check`) 实现原子迁移与失败回滚。 |
| **Oracle** | 23ai / 26ai Free (19c 待后续实库认证) | 单固定 `service` 业务 PDB，自由 SQL 编辑器仅支持受限只读 `SELECT` (`SupportsCancel=false`)；新建连接默认只读 (支持浏览、受限查询、表设计器只读检查与 SQL 预览以及流式 `.sql` / CSV / JSON 导出)，显式取消只读后开放参数化事务网格编辑、对象清理、透明表设计器 (独立 `OracleDesignerExecutor` 通道，禁用 `ON UPDATE` 级联，多步 DDL 诚实标注非原子隐式提交)、流式 `.sql` 导入 (支持独立 `/` 终结的 PL/SQL 块，拒绝 SQL*Plus 指令与活跃事务内隐式提交 DDL；非普通表及 `BFILE`/`LONG`/`XMLTYPE`/`UDT`/`VECTOR` 在导出预览阻断) 与流式 CSV / JSON 导入 (`LOCK TABLE ... IN ROW SHARE MODE NOWAIT` + `:1`/`:2` 参数化无损 `NUMBER` 批量写入)；自由 SQL 编辑器写入/DDL/PL/SQL 留待后续版本开放。 |

各数据库在分页、可编辑性、事务、对象清理、透明表设计器与流式 SQL / CSV / JSON 导入导出上的行为边界以 [02](./02-database-engine-design.md) 为准。
