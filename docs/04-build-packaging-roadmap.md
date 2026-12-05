# 04. 跨平台构建、打包与平台兼容

本文档定义 **Windows 与 Linux (Ubuntu 24.04+、Debian 13+、CachyOS) 构建打包规范、Linux 图形兼容防护、应用内更新校验机制，以及项目支持的数据库版本与已知限制**。行为规则的权威定义统一见 [02-database-engine-design.md](./02-database-engine-design.md)。

---

## 1. 开发构建基线与跨平台打包

### 1.1 工具链与编译依赖
- **基础工具链**：Go `1.27.4+` (以 `go.mod` 为准)、Node.js `22 LTS`、`pnpm 12+`、`wails3` CLI、Taskfile (`Taskfile.yml`)。
- **Ubuntu 24.04+ / Debian 13+**：`build-essential`, `pkg-config`, `libgtk-4-dev`, `libwebkitgtk-6.0-dev` (运行时仅依赖系统 `libgtk-4-1` 与 `libwebkitgtk-6.0-4`)。
- **CachyOS / Arch Linux**：`base-devel`, `pkgconf`, `gtk4`, `webkitgtk-6.0`。
- **Windows 10 / 11**：Go `1.27.4+` + Edge WebView2 Runtime (因 SQLite 采用纯 Go `modernc.org/sqlite`，Windows 编译无需 CGO)。

### 1.2 分发产物

GitHub Actions 工作流 `Build Desktop Clients` (`.github/workflows/go.yml`) 在 Linux 与 Windows 构建任务中通过 `-ldflags` 注入 `hesper/internal/version.Version`、`Commit` 与 `BuildDate`，构建以下产物并在推送 `v*` 标签时发布到 GitHub Release：

| 平台 | 产物 | 构建方式 |
| :--- | :--- | :--- |
| **Windows (`amd64`)** | `Hesper-<ver>-windows-x86_64.zip` 与 `SHA256SUMS-windows.txt` | 以 `CGO_ENABLED=0` 构建 `hesper.exe` 后打成 ZIP，包内只有 `hesper.exe`；在它的同级目录新建 `portable.flag` 即切换为便携模式 |
| **Linux (`x86_64`)** | `Hesper-<ver>-x86_64.AppImage` 与 `SHA256SUMS` | `scripts/package-appimage.sh` (`task package:appimage`) 用 `appimagetool` 打成 Type 2 AppImage，内含二进制、`.desktop` 文件、图标与 AppStream 元数据，运行时使用系统的 GTK4 与 WebKitGTK 6.0；`AppRun` 启动前用 `ldd -r` 检查缺失的库、过低的 GLIBC 与不匹配的符号，有问题时用 zenity、kdialog 或 xmessage 弹出错误窗口 (都没有时用 notify-send) 并退出 |

### 1.3 应用内更新检查与 SHA-256 校验下载

应用内置 `internal/updater` 与 `UpdaterBinding` / `useUpdaterStore`，提供基于 GitHub Releases 的版本检查与校验下载能力：

1. **版本比对与静默检查**：启动时默认依据本地偏好 `autoCheckUpdates` 静默查询 `https://api.github.com/repos/AlexMeiko/hesper/releases/latest`，按 SemVer 2.0.0 规则比对预发布与正式版本；仓库尚无 Release (`404`) 或离线断网时不弹窗打扰。
2. **严格主机白名单与重定向校验**：API 元数据拉取 (`<= 2 MiB`)、校验清单拉取 (`<= 256 KiB`)、安装包流式下载 (`<= 512 MiB`) 及所有 HTTP 重定向 (`CheckRedirect`) 均强制校验 HTTPS 与官方 GitHub 域名白名单；浏览器打开外部发布页 (`OpenReleaseURL`) 仅允许 `https://github.com/AlexMeiko/hesper/...`。
3. **强制 SHA-256 校验与原子落盘**：仅当当前平台资产在发布页 `SHA256SUMS` / `SHA256SUMS-windows.txt` 中匹配到合法 64 位 SHA-256 摘要时才开放直连下载；下载流先写入目标目录唯一临时文件并实时计算摘要，核对一致且 `Sync` 后原子替换目标路径，若校验失败、取消或发生 I/O 错误则立即删除临时文件且不覆写已有文件。Hesper **绝不自动执行**下载的安装包，由用户按平台手动解压或替换运行；Linux 下载的 `.AppImage` 默认不附加可执行权限，启动前需按实际保存路径手动赋予执行权限，例如 `chmod u+x -- "Hesper-0.6.0-x86_64.AppImage"`。

### 1.4 跨平台系统语言检测与多语言支持 (纯 Go，零 CGO)

应用支持 `zh-CN` (简体中文) 与 `en-US` (English) 双语界面，默认在首次启动时自动跟随操作系统语言，并可在「偏好设置 -> 语言 / Language」手动切换并持久化于 `localStorage` (`sqlm:locale`)：

1. **Windows (`internal/platform/locale_windows.go`)**：以纯 Go `CGO_ENABLED=0` 方式懒加载 `kernel32.dll`，优先通过 `GetUserPreferredUILanguages` 读取用户首选 UI 显示语言，回退 `GetUserDefaultLocaleName` 及 POSIX 环境变量 (`LC_ALL`/`LC_MESSAGES`/`LANG`/`LANGUAGE`)，并与 `internal/platform/locale_common.go` 共用归一化逻辑，无需额外 CGO 依赖。
2. **Linux / Unix (`internal/platform/locale_unix.go`)**：按 POSIX 优先级依次读取 `LC_ALL` → `LC_MESSAGES` → `LANG` → `LANGUAGE`，将 `zh_CN.UTF-8` 等标签归一化为 BCP-47 形式 (`zh-CN`)，并安全忽略 `C` / `POSIX` / `C.UTF-8`。
3. **前端回退与响应式切换**：后端在 `UpdaterService.GetAppInfo` 中通过 `AppInfo.systemLocale` 下发操作系统语言，前端 `useSettingsStore` 结合浏览器/WebView `navigator.languages` 与 `languagechange` 事件在 `system` 模式下实时解析有效界面语言 (`zh*` → `zh-CN`，其余 → `en-US`)。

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
