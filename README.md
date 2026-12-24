# WorkHub

輕量、零依賴的 Windows 單一執行檔（`WorkHub.exe`）系統匣 MCP 統一總機。常駐於螢幕右下角系統匣，**全程不顯示黑底 CMD 視窗**，將本機多個 `stdio` 模式的 MCP 伺服器（例如 AutoCAD、嘉立創 EDA）聚合為單一對外 **Streamable HTTP** 端點（`http://<區網IP>:9090/mcp`），供區域網路內的 Antigravity 等 MCP 用戶端連線呼叫。

## 核心功能

* **單一入口與 Bearer 驗證：** 預設監聽 `0.0.0.0:9090`，僅暴露 `/mcp`，強制常量時間比對 `Authorization: Bearer <token>`（缺失或錯誤回傳 `401 Unauthorized`）。
* **Streamable HTTP + SSE 通知：** 支援 `POST /mcp`（JSON / SSE 回應與批處理）、`GET /mcp` SSE 長連線推播（`notifications/tools/list_changed`）以及 `DELETE /mcp` 結束會話。
* **工具聚合與自動前綴：** `tools/list` 彙整所有已勾選且健康後端的工具並加上 `<server_id>_` 前綴；`tools/call` 採用最長 ID 前綴優先匹配，轉發前自動剝除前綴。
* **單點容錯與逾時隔離：** 每個後端擁有獨立呼叫逾時設定（預設 `60s`）；單一軟體未啟動、逾時或崩潰僅回傳該工具錯誤，不影響其他後端或總機運作。
* **無黑窗與零孤兒程序：** 使用 `-ldflags="-H windowsgui -s -w"` 編譯，啟動子程序時設定 `HideWindow: true` 與 `CREATE_NO_WINDOW`，並透過 Windows Job Object（`JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`）確保停用或退出時連同子孫程序一併終止。
* **系統匣選單：**
  * 狀態列與綠/黃/紅燈圖示（正常 / 部分異常 / 停止）
  * 各後端動態勾選開關（取消勾選立即終止程序並推送 `notifications/tools/list_changed`）
  * `複製連線網址`（純 Win32 API 複製，無閃窗）
  * `編輯設定檔` / `重新載入設定`（差異熱重載，未變更後端不重啟）
  * `查看日誌`（自動輪替 `workhub.log`，上限 5 MB）
  * `開機自動啟動`（讀寫 `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`，免管理員權限）
  * `結束 (Quit)`

## 設定檔範例（`config.json`）

首次執行 `WorkHub.exe` 若同目錄找不到 `config.json`，會自動產生以下範本（亦支援記事本儲存的 UTF-8 BOM）：

```json
{
  "listen": "0.0.0.0:9090",
  "authToken": "請換成你的自訂密鑰",
  "servers": [
    {
      "id": "cad",
      "name": "AutoCAD",
      "enabled": true,
      "command": "uvx",
      "args": ["--from", "autocad-mcp-pro[com]", "autocad-mcp"],
      "timeoutSeconds": 180,
      "env": {
        "AUTOCAD_MCP_BACKEND": "com",
        "TOOL_PROFILE": "lean",
        "ALLOWED_PATHS": "D:\\CAD_Projects"
      }
    },
    {
      "id": "jlc",
      "name": "嘉立創 EDA",
      "enabled": true,
      "command": "node",
      "args": ["C:\\你的實際路徑\\easyeda-agent\\mcp\\src\\server.mjs"],
      "timeoutSeconds": 60,
      "env": {
        "EASYEDA_BIN": "C:\\你的實際路徑\\easyeda.exe"
      }
    }
  ]
}
```

## 測試與編譯

需使用 Windows 與 Go（純 Go、零 CGO）：

```powershell
go vet ./...
go test -v -count=1 ./...
go build -ldflags="-H windowsgui -s -w" -o WorkHub.exe .
```

## 使用方式

1. 下載 Release 中的 `WorkHub.exe`（或自行編譯）並雙擊執行。
2. 點擊右下角系統匣圖示，選擇 **編輯設定檔**，填入自訂 `authToken` 與各 MCP 伺服器的實際路徑。
3. 選擇 **重新載入設定** 套用變更。
4. 選擇 **複製連線網址**，於 Antigravity 中設定 `/mcp` URL 與 `Authorization: Bearer <token>` 即可使用。
5. 如需指定其他設定檔路徑，可使用參數 `WorkHub.exe -config <路徑>`。

## 專案結構

* `main.go` — 程式進入點與生命週期管理
* `internal/config` — `config.json` 範本生成、BOM 相容解析與驗證
* `internal/logger` — 執行緒安全輪替日誌（`workhub.log`）
* `internal/proc` — 無視窗子程序啟動與 Windows Job Object 清理
* `internal/mcp` — JSON-RPC 2.0 與 Stdio MCP 用戶端
* `internal/gateway` — 多後端聚合管理器與 Streamable HTTP `/mcp` 閘道
* `internal/winutil` — Win32 剪貼簿、區網 IP 偵測與開機自啟登錄檔操作
* `internal/tray` — 系統匣圖示生成與選單互動
