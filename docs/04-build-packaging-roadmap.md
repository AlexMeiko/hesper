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
| **MySQL** | 5.7 / 8.0 / 8.4 | MyISAM 等非事务存储引擎的表不支持网格整批提交；MySQL 没有序列对象，不提供序列浏览。 |
| **PostgreSQL** | 12+ | 无 |
| **MariaDB** | 10.5+ / 11.x | MyISAM 等非事务存储引擎的表不支持网格整批提交。 |
| **SQLite** | 内嵌 `modernc.org/sqlite v1.63.0` (SQLite 3.54.1) | 只使用内嵌的这一个版本，不使用系统 SQLite；没有 Schema 与序列层级。 |

各数据库在分页、可编辑性、事务与对象清理上的行为边界以 [02](./02-database-engine-design.md) 为准。
