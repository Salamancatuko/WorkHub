# WorkHub：Windows 單檔系統匣 MCP 統一總機開發規格書

## 1. 專案目標

開發一個輕量、零依賴的 Windows 單一執行檔（`WorkHub.exe`），常駐於螢幕右下角系統匣，**全程不顯示黑底 CMD 視窗**。其核心功能是將本機多個 `stdio` 模式的 MCP 伺服器（如 AutoCAD、嘉立創 EDA）統一封裝成**單一對外 Streamable HTTP 介面**（`http://<區網IP>:9090/mcp`），供區域網路內的 Antigravity 連線呼叫。

---

## 2. 技術選型

* **開發語言：** Go（編譯為單一 `.exe`，免安裝 Node.js 或 Python 執行環境）。
* **隱藏視窗：** 編譯時使用 `-ldflags="-H windowsgui"`；啟動所有子程序（`os/exec`）時必須設定 `SysProcAttr{HideWindow: true}`，確保完全不彈出終端機視窗。
* **系統匣套件：** `fyne.io/systray`（或同級輕量 Windows Tray 套件）。
* **通訊協定：**
  * 對外（Server 端）：MCP **Streamable HTTP** 規範（單一 `/mcp` 端點，支援 JSON 回應與 SSE 串流）。
  * 對內（Client 端）：透過 `stdin/stdout` 與各軟體的本機 MCP 程式進行 JSON-RPC 2.0 通訊。
* **設定與日誌：** 讀取與 `WorkHub.exe` 同目錄下的 `config.json`，執行日誌輸出至同目錄的 `workhub.log`（支援簡易大小上限輪替）。

---

## 3. 核心功能規格

### 3.1 單一對外 MCP 聚合閘道

1. **統一入口與驗證：**
   * 監聽 `config.json` 指定的位址與埠號（預設 `0.0.0.0:9090`），對外暴露單一路徑 `/mcp`。
   * 強制驗證 `Authorization: Bearer <token>` 標頭；缺少或錯誤時回傳 `401 Unauthorized`。
2. **工具聚合與自動前綴（避免撞名）：**
   * 收到 `tools/list` 時，彙整所有「目前勾選啟用且健康」的子伺服器工具，自動加上 `<server_id>_` 前綴（例如 `cad_`、`jlc_`）回傳。
   * 收到 `tools/call` 時，依據前綴路由至對應的子伺服器，並於轉發前剝除前綴。
3. **單點容錯與逾時隔離：**
   * 各子伺服器獨立運作並具備獨立呼叫逾時設定（預設 `60s`，可於設定檔覆寫）。
   * 單一軟體未開啟、卡住或崩潰時，僅回傳該工具的錯誤訊息，**不可影響其他軟體或導致總機當機**。

### 3.2 系統匣介面與操作（極簡設計）

點擊或右鍵點擊右下角系統匣圖示，彈出以下精簡選單：

* **狀態列（唯讀）：** 顯示目前狀態與埠號（例如 `WorkHub :9090 - 運行中`）。圖示依狀態變色：綠燈（正常）、黃燈（部分後端異常）、紅燈（總機停止）。
* **軟體動態開關（勾選項目）：** 依 `config.json` 動態列出各軟體（例如 `[✓] AutoCAD`、`[✓] 嘉立創 EDA`）。
  * 勾選：啟動對應子程序並載入其工具。
  * 取消勾選：立即終止該子程序，並從對外工具清單移除（減少 AI 上下文 Token 消耗），同時向已連線的 Client 發送 `notifications/tools/list_changed`。
* **常用快捷動作：**
  * `複製連線網址`：將本機區網 IP 組合出的 `http://<LocalIP>:9090/mcp` 複製到剪貼簿。
  * `編輯設定檔`：以記事本開啟 `config.json`。
  * `重新載入設定`：重讀 `config.json` 並重啟變更的子伺服器。
  * `查看日誌`：以記事本開啟 `workhub.log`。
  * `開機自動啟動`（勾選項目）：讀寫目前使用者登錄檔 `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`，免系統管理員權限即可設定開機自啟。
  * `結束 (Quit)`：確實終止所有由總機啟動的子程序後再關閉程式，不留孤兒程序。

---

## 4. 設定檔格式範例（`config.json`）

程式首次啟動若找不到 `config.json`，應自動生成以下範本：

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

---

## 5. 編譯與驗收標準

### 編譯指令

```powershell
go build -ldflags="-H windowsgui -s -w" -o WorkHub.exe .
```

### 驗收清單

1. **無黑視窗：** 雙擊 `WorkHub.exe` 後，工作列完全不出現 CMD/PowerShell 視窗，僅在右下角系統匣顯示圖示。
2. **驗證安全：** 未帶 Token 請求 `http://127.0.0.1:9090/mcp` 時回傳 `401`。
3. **單一入口與前綴：** Antigravity 僅設定一個 `/mcp` 網址即可同時看到 `cad_*` 與 `jlc_*` 工具，並能成功呼叫。
4. **動態開關與隔離：** 在系統匣取消勾選 AutoCAD 後，Antigravity 重整僅剩嘉立創工具；結束 `WorkHub.exe` 後，工作管理員中無殘留的 MCP 子程序。