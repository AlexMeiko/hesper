package bootstrap

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"hesper/internal/binding"
	"hesper/internal/changeset"
	"hesper/internal/config"
	"hesper/internal/driver"
	"hesper/internal/driver/mysql"
	"hesper/internal/driver/oracle"
	"hesper/internal/driver/postgres"
	"hesper/internal/driver/sqlite"
	"hesper/internal/dto"
	"hesper/internal/repository"
	"hesper/internal/resultbuf"
	"hesper/internal/secret"
	"hesper/internal/service"
	"hesper/internal/session"
	"hesper/internal/tunnel"
)

func init() {
	application.RegisterEvent[dto.SessionStateEvent]("session:state_changed")
	application.RegisterEvent[dto.TransferProgressEvent]("transfer:progress")
	application.RegisterEvent[dto.UpdateDownloadProgress]("updater:progress")
}

// Run is the application Composition Root.
// Wails v3 application lifecycle, dependency wiring, and window creation live strictly here.
func Run(paths config.Paths, assets fs.FS) error {
	// 1. Local metadata database (app.db) — completely isolated from user target DBs.
	localDB, err := repository.OpenLocalDB(paths.DBPath)
	if err != nil {
		return fmt.Errorf("open local repository: %w", err)
	}

	// 2. Credential store (OS Keyring with encrypted file fallback; opt-in file-only mode for isolated tests or headless server).
	var secretStore *secret.Store
	if os.Getenv("HESPER_SECRET_BACKEND") == "file" {
		secretStore = secret.NewFileOnlyStore(paths.ConfigDir)
	} else {
		secretStore = secret.NewStore(paths.ConfigDir)
	}

	// 3. Static driver registry — built-in engines explicitly registered.
	reg := driver.NewRegistry()
	reg.Register(mysql.NewOpener(dto.EngineMySQL))
	reg.Register(mysql.NewOpener(dto.EngineMariaDB))
	reg.Register(postgres.NewOpener())
	reg.Register(sqlite.NewOpener())
	reg.Register(oracle.NewOpener())

	// 4. Execute-Once result snapshot buffer (memory -> disk spill with hard cap + TTL).
	resMgr := resultbuf.NewManager(resultbuf.Options{
		SpillDir: paths.ResultDir,
	})

	// 5. Pure Go application services, dedicated-connection session manager, and SSH tunnel pool.
	connSvc := service.NewConnectionService(localDB, secretStore, nil, resMgr)
	sessMgr := session.NewManager(reg, connSvc.ResolveConfig)
	tunnelMgr := tunnel.NewManager(localDB, sessMgr.MarkConnectionLost)
	connSvc.SetSessionManager(sessMgr)
	connSvc.SetTunnelManager(tunnelMgr)

	schemaSvc := service.NewSchemaService(sessMgr)
	schemaSvc.SetTargetSnapshotInspector(connSvc.InspectTargetSnapshot)
	schemaSvc.SetSSHSecretPreparer(connSvc.PrepareRuntimeSSHCredential)
	querySvc := service.NewQueryService(sessMgr, resMgr, localDB)
	querySvc.SetSSHSecretPreparer(connSvc.PrepareRuntimeSSHCredential)
	planStore := changeset.NewPlanStore(changeset.PlanStoreOptions{})
	changeSvc := service.NewChangeService(sessMgr, localDB, planStore)
	changeSvc.SetSSHSecretPreparer(connSvc.PrepareRuntimeSSHCredential)
	transferSvc := service.NewTransferService(sessMgr)
	transferSvc.SetTargetSnapshotInspector(connSvc.InspectTargetSnapshot)
	transferSvc.SetSSHSecretPreparer(connSvc.PrepareRuntimeSSHCredential)
	designerSvc := service.NewDesignerService(sessMgr)
	designerSvc.SetTargetSnapshotInspector(connSvc.InspectTargetSnapshot)
	designerSvc.SetSSHSecretPreparer(connSvc.PrepareRuntimeSSHCredential)
	schemaDiffSvc := service.NewSchemaDiffService(sessMgr)
	schemaDiffSvc.SetTargetSnapshotInspector(connSvc.InspectTargetSnapshot)
	schemaDiffSvc.SetSSHSecretPreparer(connSvc.PrepareRuntimeSSHCredential)
	erSvc := service.NewERService(sessMgr)
	erSvc.SetTargetSnapshotInspector(connSvc.InspectTargetSnapshot)
	erSvc.SetSSHSecretPreparer(connSvc.PrepareRuntimeSSHCredential)
	updaterSvc := service.NewUpdaterService(service.UpdaterServiceOptions{})

	// 6. Thin Wails v3 boundary adapters.
	connBinding := binding.NewConnectionBinding(connSvc)
	schemaBinding := binding.NewSchemaBinding(schemaSvc)
	queryBinding := binding.NewQueryBinding(querySvc)
	changeBinding := binding.NewChangeBinding(changeSvc)
	transferBinding := binding.NewTransferBinding(transferSvc)
	designerBinding := binding.NewDesignerBinding(designerSvc)
	schemaDiffBinding := binding.NewSchemaDiffBinding(schemaDiffSvc)
	erBinding := binding.NewERBinding(erSvc)
	updaterBinding := binding.NewUpdaterBinding(updaterSvc)
	streamBinding := binding.NewStreamBinding(querySvc)

	// Optional port override for headless `-tags server` mode.
	serverPort := 8080
	if p := os.Getenv("HESPER_PORT"); p != "" {
		if parsed, convErr := strconv.Atoi(p); convErr == nil && parsed > 0 {
			serverPort = parsed
		}
	}

	// 7. Create Wails v3 application.
	app := application.New(application.Options{
		Name:        "Hesper",
		Description: "Lightweight cross-platform desktop database workbench for MySQL, PostgreSQL, MariaDB & SQLite",
		LogLevel:    slog.LevelWarn,
		Services: []application.Service{
			application.NewService(connBinding),
			application.NewService(schemaBinding),
			application.NewService(queryBinding),
			application.NewService(changeBinding),
			application.NewService(transferBinding),
			application.NewService(designerBinding),
			application.NewService(schemaDiffBinding),
			application.NewService(erBinding),
			application.NewService(updaterBinding),
			application.NewServiceWithOptions(streamBinding, application.ServiceOptions{
				Route: "/stream",
			}),
		},
		Assets: application.AssetOptions{
			Handler: application.AssetFileServerFS(assets),
		},
		MarshalError: marshalAppError,
		Server: application.ServerOptions{
			Host:         "127.0.0.1",
			Port:         serverPort,
			ReadTimeout:  10 * time.Minute,
			WriteTimeout: 10 * time.Minute,
			IdleTimeout:  10 * time.Minute,
		},
		OnShutdown: func() {
			updaterSvc.CancelAll()
			transferSvc.CancelAll()
			sessMgr.CloseAll()
			tunnelMgr.CloseAll()
			resMgr.CloseAll()
			_ = localDB.Close()
		},
	})

	sessMgr.SetOnStateChanged(func(evt dto.SessionStateEvent) {
		app.Event.Emit("session:state_changed", evt)
	})
	transferSvc.SetOnProgress(func(evt dto.TransferProgressEvent) {
		app.Event.Emit("transfer:progress", evt)
	})
	updaterSvc.SetOnProgress(func(evt dto.UpdateDownloadProgress) {
		app.Event.Emit("updater:progress", evt)
	})
	updaterSvc.SetURLOpener(func(rawURL string) error {
		return app.Browser.OpenURL(rawURL)
	})

	var windowIcon []byte
	if assets != nil {
		windowIcon, _ = fs.ReadFile(assets, "hesper-logo.png")
	}
	mainWin := app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:             "main",
		Title:            "Hesper",
		Width:            1360,
		Height:           860,
		MinWidth:         960,
		MinHeight:        640,
		Frameless:        true,
		BackgroundColour: application.NewRGB(248, 250, 252),
		URL:              "/",
		Linux: application.LinuxWindow{
			Icon: windowIcon,
		},
	})

	binding.AttachSQLiteFilePicker(connBinding, func() (string, error) {
		return app.Dialog.OpenFile().
			AttachToWindow(mainWin).
			SetTitle("选择 SQLite 数据库文件").
			AddFilter("SQLite 数据库 (*.db, *.sqlite, *.sqlite3)", "*.db;*.sqlite;*.sqlite3;*.db3").
			AddFilter("所有文件 (*.*)", "*").
			PromptForSingleSelection()
	})

	binding.AttachLocalFilePicker(connBinding, func(kind string) (string, error) {
		dlg := app.Dialog.OpenFile().AttachToWindow(mainWin)
		switch kind {
		case "tls_ca":
			dlg.SetTitle("选择 TLS CA 证书文件").
				AddFilter("证书文件 (*.pem, *.crt, *.cer)", "*.pem;*.crt;*.cer")
		case "tls_cert":
			dlg.SetTitle("选择客户端 TLS 证书文件").
				AddFilter("证书文件 (*.pem, *.crt, *.cer)", "*.pem;*.crt;*.cer")
		case "tls_key":
			dlg.SetTitle("选择客户端 TLS 私钥文件").
				AddFilter("私钥文件 (*.key, *.pem)", "*.key;*.pem")
		case "ssh_key":
			dlg.SetTitle("选择 SSH 私钥文件").
				ShowHiddenFiles(true)
		default:
			dlg.SetTitle("选择文件")
		}
		return dlg.AddFilter("所有文件 (*.*)", "*").PromptForSingleSelection()
	})

	binding.AttachExportSQLPathPicker(transferBinding, func(defaultFilename string) (string, error) {
		dlg := app.Dialog.SaveFile().
			AttachToWindow(mainWin).
			SetMessage("选择导出 SQL 文件保存位置").
			AddFilter("SQL 脚本 (*.sql)", "*.sql").
			AddFilter("所有文件 (*.*)", "*")
		if strings.TrimSpace(defaultFilename) != "" {
			dlg.SetFilename(defaultFilename)
		}
		return dlg.PromptForSingleSelection()
	})

	binding.AttachImportSQLFilePicker(transferBinding, func() (string, error) {
		return app.Dialog.OpenFile().
			AttachToWindow(mainWin).
			SetTitle("选择要导入的 SQL 脚本文件").
			AddFilter("SQL 脚本 (*.sql)", "*.sql").
			AddFilter("所有文件 (*.*)", "*").
			PromptForSingleSelection()
	})

	binding.AttachExportDataPathPicker(transferBinding, func(defaultFilename, format string) (string, error) {
		dlg := app.Dialog.SaveFile().
			AttachToWindow(mainWin).
			SetMessage("选择导出数据文件保存位置")
		switch strings.ToLower(strings.TrimSpace(format)) {
		case string(dto.DataFormatJSONArray):
			dlg.AddFilter("JSON 数组文件 (*.json)", "*.json")
		case string(dto.DataFormatNDJSON):
			dlg.AddFilter("NDJSON 文件 (*.ndjson, *.jsonl)", "*.ndjson;*.jsonl")
		default:
			dlg.AddFilter("CSV 表格文件 (*.csv)", "*.csv")
		}
		dlg.AddFilter("所有文件 (*.*)", "*")
		if strings.TrimSpace(defaultFilename) != "" {
			dlg.SetFilename(defaultFilename)
		}
		return dlg.PromptForSingleSelection()
	})

	binding.AttachImportDataFilePicker(transferBinding, func() (string, error) {
		return app.Dialog.OpenFile().
			AttachToWindow(mainWin).
			SetTitle("选择要导入的 CSV / JSON 数据文件").
			AddFilter("数据文件 (*.csv, *.tsv, *.json, *.ndjson, *.jsonl)", "*.csv;*.tsv;*.json;*.ndjson;*.jsonl").
			AddFilter("CSV / TSV 文件 (*.csv, *.tsv)", "*.csv;*.tsv").
			AddFilter("JSON / NDJSON 文件 (*.json, *.ndjson, *.jsonl)", "*.json;*.ndjson;*.jsonl").
			AddFilter("所有文件 (*.*)", "*").
			PromptForSingleSelection()
	})

	binding.AttachUpdateSavePathPicker(updaterBinding, func(defaultName string) (string, error) {
		dlg := app.Dialog.SaveFile().
			AttachToWindow(mainWin).
			SetMessage("选择更新安装包保存位置").
			AddFilter("安装包文件 (*.zip, *.AppImage, *.dmg)", "*.zip;*.AppImage;*.dmg").
			AddFilter("所有文件 (*.*)", "*")
		if strings.TrimSpace(defaultName) != "" {
			dlg.SetFilename(defaultName)
		}
		return dlg.PromptForSingleSelection()
	})

	return app.Run()
}

// marshalAppError guarantees structured *dto.AppError JSON reaches the Vue frontend cleanly.
func marshalAppError(err error) []byte {
	if err == nil {
		return nil
	}
	var appErr *dto.AppError
	if errors.As(err, &appErr) && appErr != nil {
		if data, mErr := json.Marshal(appErr); mErr == nil {
			return data
		}
	}
	fallback := dto.NewAppError(dto.ErrInternal, err.Error(), "")
	data, _ := json.Marshal(fallback)
	return data
}
