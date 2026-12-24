//go:build windows

package tray

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"fyne.io/systray"

	"workhub/internal/config"
	"workhub/internal/gateway"
	"workhub/internal/logger"
	"workhub/internal/mcp"
	"workhub/internal/winutil"
)

type App struct {
	configPath string
	logPath    string
	log        *logger.Logger
	manager    *gateway.Manager
	httpServer *gateway.HTTPServer
	onReadyCB  func()

	mu          sync.Mutex
	ready       bool
	stopMenuCh  chan struct{}
	statusItem  *systray.MenuItem
	serverItems map[string]*systray.MenuItem
	autoItem    *systray.MenuItem
	lastStatus  gateway.GatewayStatus
	lastPort    string
}

func NewApp(
	configPath string,
	logPath string,
	log *logger.Logger,
	manager *gateway.Manager,
	httpServer *gateway.HTTPServer,
	onReadyCB func(),
) *App {
	return &App{
		configPath:  configPath,
		logPath:     logPath,
		log:         log,
		manager:     manager,
		httpServer:  httpServer,
		onReadyCB:   onReadyCB,
		serverItems: make(map[string]*systray.MenuItem),
		lastStatus:  gateway.GatewayStatus(-1),
	}
}

// Run blocks on the Windows system tray message loop until Quit is selected.
func (a *App) Run() {
	systray.Run(a.onReady, a.onExit)
}

func (a *App) onReady() {
	a.mu.Lock()
	a.ready = true
	a.mu.Unlock()

	a.RebuildMenu()
	if a.onReadyCB != nil {
		go a.onReadyCB()
	}
}

func (a *App) onExit() {
	a.mu.Lock()
	a.ready = false
	if a.stopMenuCh != nil {
		close(a.stopMenuCh)
		a.stopMenuCh = nil
	}
	a.mu.Unlock()

	a.log.Infof("WorkHub shutting down...")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = a.httpServer.Stop(ctx)
	a.manager.Shutdown()
	a.log.Infof("WorkHub shutdown complete")
	_ = a.log.Close()
}

// RebuildMenu clears and rebuilds the tray menu from current manager snapshots.
func (a *App) RebuildMenu() {
	a.mu.Lock()
	if !a.ready {
		a.mu.Unlock()
		return
	}
	if a.stopMenuCh != nil {
		close(a.stopMenuCh)
	}
	stopCh := make(chan struct{})
	a.stopMenuCh = stopCh
	a.serverItems = make(map[string]*systray.MenuItem)
	a.lastStatus = gateway.GatewayStatus(-1)
	a.lastPort = ""

	systray.ResetMenu()

	// 1. Read-only status line.
	statusItem := systray.AddMenuItem("WorkHub - 啟動中...", "目前總機狀態")
	statusItem.Disable()
	a.statusItem = statusItem

	systray.AddSeparator()

	// 2. Dynamic backend server checkboxes.
	snaps := a.manager.ServerSnapshots()
	for _, snap := range snaps {
		item := systray.AddMenuItemCheckbox(formatServerTitle(snap), formatServerTooltip(snap), snap.Enabled)
		a.serverItems[snap.ID] = item
		serverID := snap.ID
		go a.watchServerToggle(stopCh, serverID, item)
	}

	if len(snaps) > 0 {
		systray.AddSeparator()
	}

	// 3. Common quick actions.
	copyURLItem := systray.AddMenuItem("複製連線網址", "複製區網 /mcp 連線網址至剪貼簿")
	editCfgItem := systray.AddMenuItem("編輯設定檔", "以記事本開啟 config.json")
	reloadCfgItem := systray.AddMenuItem("重新載入設定", "重讀 config.json 並套用變更")
	viewLogItem := systray.AddMenuItem("查看日誌", "以記事本開啟 workhub.log")

	systray.AddSeparator()

	// 4. Auto-start toggle (HKCU Run, no admin required).
	autoEnabled, err := winutil.IsAutoStartEnabled()
	if err != nil {
		a.log.Warnf("read autostart state failed: %v", err)
	}
	autoItem := systray.AddMenuItemCheckbox("開機自動啟動", "登入 Windows 時自動啟動 WorkHub", autoEnabled)
	a.autoItem = autoItem

	systray.AddSeparator()

	// 5. Quit.
	quitItem := systray.AddMenuItem("結束 (Quit)", "終止所有子程序並關閉 WorkHub")

	a.mu.Unlock()

	go a.watchAction(stopCh, copyURLItem, a.handleCopyURL)
	go a.watchAction(stopCh, editCfgItem, a.handleEditConfig)
	go a.watchAction(stopCh, reloadCfgItem, a.handleReloadConfig)
	go a.watchAction(stopCh, viewLogItem, a.handleViewLog)
	go a.watchAction(stopCh, autoItem, a.handleToggleAutoStart)
	go a.watchAction(stopCh, quitItem, func() { systray.Quit() })

	a.RefreshStatus()
}

// RefreshStatus updates the tray icon, tooltip, status line, and per-server
// checkbox labels/states without tearing down the menu.
func (a *App) RefreshStatus() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.ready || a.statusItem == nil {
		return
	}

	status := a.manager.HealthStatus()
	port := extractPort(a.manager.ListenAddr())
	if status != a.lastStatus || port != a.lastPort {
		a.lastStatus = status
		a.lastPort = port

		var label string
		var icon []byte
		switch status {
		case gateway.StatusRunning:
			label = fmt.Sprintf("WorkHub :%s - 運行中", port)
			icon = IconGreen()
		case gateway.StatusDegraded:
			label = fmt.Sprintf("WorkHub :%s - 部分異常", port)
			icon = IconYellow()
		default:
			label = fmt.Sprintf("WorkHub :%s - 已停止", port)
			icon = IconRed()
		}

		a.statusItem.SetTitle(label)
		systray.SetTooltip(label)
		systray.SetIcon(icon)
	}

	for _, snap := range a.manager.ServerSnapshots() {
		item, ok := a.serverItems[snap.ID]
		if !ok {
			continue
		}
		item.SetTitle(formatServerTitle(snap))
		item.SetTooltip(formatServerTooltip(snap))
		if snap.Enabled {
			item.Check()
		} else {
			item.Uncheck()
		}
	}
}

func (a *App) watchServerToggle(stopCh <-chan struct{}, serverID string, item *systray.MenuItem) {
	for {
		select {
		case <-stopCh:
			return
		case <-item.ClickedCh:
			targetEnabled := true
			for _, snap := range a.manager.ServerSnapshots() {
				if snap.ID == serverID {
					targetEnabled = !snap.Enabled
					break
				}
			}
			go func() {
				if err := a.manager.SetServerEnabled(serverID, targetEnabled); err != nil {
					a.log.Warnf("[%s] toggle failed: %v", serverID, err)
				}
			}()
		}
	}
}

func (a *App) watchAction(stopCh <-chan struct{}, item *systray.MenuItem, fn func()) {
	for {
		select {
		case <-stopCh:
			return
		case <-item.ClickedCh:
			fn()
		}
	}
}

func (a *App) handleCopyURL() {
	url := winutil.BuildConnectURL(a.manager.ListenAddr())
	if err := winutil.CopyToClipboard(url); err != nil {
		a.log.Errorf("copy connect URL failed: %v", err)
		return
	}
	a.log.Infof("copied connect URL to clipboard: %s", url)
}

func (a *App) handleEditConfig() {
	if err := winutil.OpenInNotepad(a.configPath); err != nil {
		a.log.Errorf("open config in Notepad failed: %v", err)
	}
}

func (a *App) handleViewLog() {
	if err := winutil.OpenInNotepad(a.logPath); err != nil {
		a.log.Errorf("open log in Notepad failed: %v", err)
	}
}

func (a *App) handleReloadConfig() {
	a.log.Infof("reloading config from %s", a.configPath)
	cfg, _, err := config.EnsureAndLoad(a.configPath)
	if err != nil {
		a.log.Errorf("reload config failed: %v", err)
		return
	}

	listenChanged := a.manager.ReloadConfig(cfg)
	if listenChanged {
		a.log.Infof("listen address changed to %s, restarting HTTP listener", cfg.Listen)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = a.httpServer.Stop(ctx)
		cancel()
		if err := a.httpServer.Start(cfg.Listen); err != nil {
			a.log.Errorf("restart HTTP listener on %s failed: %v", cfg.Listen, err)
		}
	}
	a.RefreshStatus()
}

func (a *App) handleToggleAutoStart() {
	current, err := winutil.IsAutoStartEnabled()
	if err != nil {
		a.log.Errorf("read autostart state failed: %v", err)
		return
	}
	next := !current
	if err := winutil.SetAutoStart(next); err != nil {
		a.log.Errorf("set autostart=%v failed: %v", next, err)
		return
	}
	a.log.Infof("autostart set to %v", next)

	a.mu.Lock()
	item := a.autoItem
	a.mu.Unlock()
	if item != nil {
		if next {
			item.Check()
		} else {
			item.Uncheck()
		}
	}
}

func formatServerTitle(snap gateway.ServerSnapshot) string {
	if !snap.Enabled {
		return snap.Name
	}
	switch snap.State {
	case mcp.StateStarting:
		return snap.Name + " (啟動中)"
	case mcp.StateError:
		return snap.Name + " (異常)"
	default:
		return snap.Name
	}
}

func formatServerTooltip(snap gateway.ServerSnapshot) string {
	if !snap.Enabled {
		return fmt.Sprintf("%s: 已停用", snap.ID)
	}
	switch snap.State {
	case mcp.StateStarting:
		return fmt.Sprintf("%s: 啟動中", snap.ID)
	case mcp.StateHealthy:
		return fmt.Sprintf("%s: 正常 (%d 個工具)", snap.ID, snap.ToolCount)
	case mcp.StateError:
		if snap.LastError != "" {
			return fmt.Sprintf("%s: %s", snap.ID, snap.LastError)
		}
		return fmt.Sprintf("%s: 異常", snap.ID)
	default:
		return snap.ID
	}
}

func extractPort(listenAddr string) string {
	_, port, err := net.SplitHostPort(strings.TrimSpace(listenAddr))
	if err != nil || port == "" {
		return "9090"
	}
	return port
}
