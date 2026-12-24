//go:build windows

package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"workhub/internal/config"
	"workhub/internal/gateway"
	"workhub/internal/logger"
	"workhub/internal/tray"
)

func main() {
	defaultConfigPath := resolveDefaultConfigPath()
	configPath := flag.String("config", defaultConfigPath, "path to config.json")
	flag.Parse()

	absConfigPath, err := filepath.Abs(*configPath)
	if err != nil {
		absConfigPath = *configPath
	}
	baseDir := filepath.Dir(absConfigPath)
	logPath := filepath.Join(baseDir, "workhub.log")

	log, err := logger.New(logPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to open log %s: %v\n", logPath, err)
		return
	}
	log.Infof("WorkHub starting (config=%s)", absConfigPath)

	cfg, created, err := config.EnsureAndLoad(absConfigPath)
	if err != nil {
		log.Errorf("load config failed: %v", err)
		// Still start with defaults so the tray opens in a usable state where the
		// user can edit config.json or open workhub.log.
		cfg = config.DefaultConfig()
	} else if created {
		log.Infof("created default config template at %s", absConfigPath)
	}

	mgr := gateway.NewManager(cfg, log)
	httpSrv := gateway.NewHTTPServer(mgr, log)

	var app *tray.App
	app = tray.NewApp(absConfigPath, logPath, log, mgr, httpSrv, func() {
		if err := httpSrv.Start(cfg.Listen); err != nil {
			log.Errorf("HTTP gateway start failed on %s: %v", cfg.Listen, err)
		}
		mgr.StartAll()
		app.RefreshStatus()
	})

	mgr.SetCallbacks(
		func() { app.RefreshStatus() },
		func() { httpSrv.BroadcastToolsListChanged() },
		func() { app.RebuildMenu() },
	)

	// Run tray message loop on main goroutine (required on Windows).
	app.Run()
}

func resolveDefaultConfigPath() string {
	exePath, err := os.Executable()
	if err != nil {
		return "config.json"
	}
	return filepath.Join(filepath.Dir(exePath), "config.json")
}
