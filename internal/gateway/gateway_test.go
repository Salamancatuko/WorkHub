//go:build windows

package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"workhub/internal/config"
	"workhub/internal/logger"
	"workhub/internal/mcp"
)

// TestHelperProcess acts as a fake stdio MCP server subprocess (and optional
// grandchild sleeper) so integration tests exercise real Windows processes and
// Job Object termination without external runtimes.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("WORKHUB_TEST_HELPER") != "1" {
		return
	}
	role := os.Getenv("WORKHUB_HELPER_ROLE")
	if role == "grandchild" {
		time.Sleep(120 * time.Second)
		os.Exit(0)
	}

	if pidFile := os.Getenv("WORKHUB_PID_FILE"); pidFile != "" {
		selfPID := os.Getpid()
		var grandPID int
		if role == "cad" {
			// Spawn a grandchild running the same test binary in grandchild mode.
			cmd := exec.Command(os.Args[0], "-test.run=TestHelperProcess")
			cmd.Env = append(os.Environ(), "WORKHUB_TEST_HELPER=1", "WORKHUB_HELPER_ROLE=grandchild")
			if err := cmd.Start(); err == nil {
				grandPID = cmd.Process.Pid
			}
		}
		_ = os.WriteFile(pidFile, []byte(fmt.Sprintf("%d,%d", selfPID, grandPID)), 0o644)
	}

	reader := bufio.NewReader(os.Stdin)
	for {
		line, err := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var req mcp.Request
			if jerr := json.Unmarshal(line, &req); jerr == nil && mcp.HasID(req.ID) {
				switch req.Method {
				case "initialize":
					writeHelperResp(req.ID, map[string]any{
						"protocolVersion": "2025-03-26",
						"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
						"serverInfo":      map[string]any{"name": role, "version": "1.0.0"},
					})
				case "tools/list":
					tools := helperToolsForRole(role)
					writeHelperResp(req.ID, map[string]any{"tools": tools})
				case "tools/call":
					var p mcp.CallToolParams
					_ = json.Unmarshal(req.Params, &p)
					switch {
					case role == "slow" && p.Name == "hang":
						time.Sleep(5 * time.Second)
						writeHelperResp(req.ID, textResult("late"))
					case role == "crash" && p.Name == "boom":
						os.Exit(2)
					case p.Name == "big":
						writeHelperResp(req.ID, textResult(strings.Repeat("X", 140*1024)))
					default:
						writeHelperResp(req.ID, textResult(fmt.Sprintf("%s:%s:%s", role, p.Name, string(p.Arguments))))
					}
				default:
					writeHelperResp(req.ID, map[string]any{})
				}
			}
		}
		if err != nil {
			os.Exit(0)
		}
	}
}

func helperToolsForRole(role string) []map[string]any {
	schema := map[string]any{"type": "object", "properties": map[string]any{}}
	switch role {
	case "cad":
		return []map[string]any{
			{"name": "draw", "description": "Draw CAD shape", "inputSchema": schema},
			{"name": "big", "description": "Return >128KB payload", "inputSchema": schema},
		}
	case "cad_pro":
		return []map[string]any{
			{"name": "draw", "description": "Draw CAD Pro shape", "inputSchema": schema},
		}
	case "jlc":
		return []map[string]any{
			{"name": "place", "description": "Place PCB part", "inputSchema": schema},
		}
	case "slow":
		return []map[string]any{
			{"name": "hang", "description": "Hang past timeout", "inputSchema": schema},
		}
	case "crash":
		return []map[string]any{
			{"name": "boom", "description": "Crash process", "inputSchema": schema},
		}
	default:
		return nil
	}
}

func textResult(text string) map[string]any {
	return map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": text},
		},
	}
}

func writeHelperResp(id json.RawMessage, result any) {
	rb, _ := json.Marshal(result)
	resp := mcp.Response{
		JSONRPC: "2.0",
		ID:      id,
		Result:  rb,
	}
	b, _ := json.Marshal(resp)
	_, _ = os.Stdout.Write(append(b, '\n'))
}

func helperServerCfg(id, role, pidFile string, timeoutSec int) config.ServerConfig {
	env := map[string]string{
		"WORKHUB_TEST_HELPER": "1",
		"WORKHUB_HELPER_ROLE": role,
	}
	if pidFile != "" {
		env["WORKHUB_PID_FILE"] = pidFile
	}
	return config.ServerConfig{
		ID:             id,
		Name:           role,
		Enabled:        true,
		Command:        os.Args[0],
		Args:           []string{"-test.run=TestHelperProcess"},
		TimeoutSeconds: timeoutSec,
		Env:            env,
	}
}

func TestGatewayEndToEnd(t *testing.T) {
	dir := t.TempDir()
	log, err := logger.New(filepath.Join(dir, "workhub.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	cadPIDFile := filepath.Join(dir, "cad.pids")
	jlcPIDFile := filepath.Join(dir, "jlc.pids")

	cfg := &config.Config{
		Listen:    "127.0.0.1:0",
		AuthToken: "test-secret-token",
		Servers: []config.ServerConfig{
			helperServerCfg("cad", "cad", cadPIDFile, 10),
			helperServerCfg("cad_pro", "cad_pro", "", 10),
			helperServerCfg("jlc", "jlc", jlcPIDFile, 10),
			helperServerCfg("slow", "slow", "", 1),
			helperServerCfg("crash", "crash", "", 10),
		},
	}

	mgr := NewManager(cfg, log)
	httpSrv := NewHTTPServer(mgr, log)
	mgr.SetCallbacks(nil, func() {
		httpSrv.BroadcastToolsListChanged()
	}, nil)

	if err := httpSrv.Start("127.0.0.1:0"); err != nil {
		t.Fatalf("httpSrv.Start failed: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Stop(ctx)
		mgr.Shutdown()
	}()

	baseURL := "http://" + httpSrv.Addr() + "/mcp"
	mgr.StartAll()

	// Wait until all 5 backends report healthy.
	waitFor(t, 10*time.Second, "all backends healthy", func() bool {
		snaps := mgr.ServerSnapshots()
		if len(snaps) != 5 {
			return false
		}
		for _, s := range snaps {
			if s.State != mcp.StateHealthy {
				return false
			}
		}
		return true
	})

	if got := mgr.HealthStatus(); got != StatusRunning {
		t.Fatalf("expected StatusRunning, got %v", got)
	}

	// 1. Auth checks: missing and wrong token return 401.
	for name, auth := range map[string]string{"missing": "", "wrong": "Bearer bad"} {
		resp := doPOST(t, baseURL, auth, "", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s token: got HTTP %d, want 401", name, resp.StatusCode)
		}
	}

	authHeader := "Bearer test-secret-token"

	// 2. Initialize + notifications/initialized.
	initResp := doPOST(t, baseURL, authHeader, "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	initBody, _ := io.ReadAll(initResp.Body)
	_ = initResp.Body.Close()
	if initResp.StatusCode != http.StatusOK {
		t.Fatalf("initialize got %d: %s", initResp.StatusCode, string(initBody))
	}
	sessionID := initResp.Header.Get("Mcp-Session-Id")
	if sessionID == "" {
		t.Fatalf("expected Mcp-Session-Id header")
	}
	if !strings.Contains(string(initBody), `"listChanged":true`) {
		t.Fatalf("initialize missing listChanged capability: %s", string(initBody))
	}

	notifResp := doPOST(t, baseURL, authHeader, sessionID, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	_ = notifResp.Body.Close()
	if notifResp.StatusCode != http.StatusAccepted {
		t.Fatalf("notifications/initialized got %d, want 202", notifResp.StatusCode)
	}

	// 3. Aggregated tools/list with prefixing.
	tools := listToolNames(t, baseURL, authHeader, sessionID)
	for _, want := range []string{"cad_draw", "cad_big", "cad_pro_draw", "jlc_place", "slow_hang", "crash_boom"} {
		if !tools[want] {
			t.Fatalf("missing tool %q in %v", want, tools)
		}
	}

	// 4. Longest-prefix routing (cad_pro_draw vs cad_draw).
	res := callTool(t, baseURL, authHeader, sessionID, "cad_pro_draw", `{"x":1}`)
	if res.IsError || !strings.Contains(firstText(res), `cad_pro:draw:{"x":1}`) {
		t.Fatalf("unexpected cad_pro_draw result: %+v (%s)", res, firstText(res))
	}
	res = callTool(t, baseURL, authHeader, sessionID, "cad_draw", `{"x":2}`)
	if res.IsError || !strings.Contains(firstText(res), `cad:draw:{"x":2}`) {
		t.Fatalf("unexpected cad_draw result: %+v (%s)", res, firstText(res))
	}

	// 5. Large payload (>128KB) exceeds bufio.Scanner default 64KB limit.
	res = callTool(t, baseURL, authHeader, sessionID, "cad_big", `{}`)
	if res.IsError || len(firstText(res)) != 140*1024 {
		t.Fatalf("large payload failed: isError=%v len=%d", res.IsError, len(firstText(res)))
	}

	// 6. Single-point fault isolation: timeout and crash do not break jlc_place.
	res = callTool(t, baseURL, authHeader, sessionID, "slow_hang", `{}`)
	if !res.IsError {
		t.Fatalf("expected timeout error for slow_hang, got %+v", res)
	}
	res = callTool(t, baseURL, authHeader, sessionID, "crash_boom", `{}`)
	if !res.IsError {
		t.Fatalf("expected crash error for crash_boom, got %+v", res)
	}
	waitFor(t, 5*time.Second, "status degraded after crash", func() bool {
		return mgr.HealthStatus() == StatusDegraded
	})
	res = callTool(t, baseURL, authHeader, sessionID, "jlc_place", `{"ref":"U1"}`)
	if res.IsError || !strings.Contains(firstText(res), `jlc:place:{"ref":"U1"}`) {
		t.Fatalf("jlc_place should stay healthy after sibling crash: %+v (%s)", res, firstText(res))
	}

	// 7. Open SSE stream, disable cad, verify tools/list_changed notification and
	// termination of BOTH cad child PID and grandchild PID.
	cadPID, cadGrandPID := readPIDPair(t, cadPIDFile)
	if !isProcessAlive(cadPID) || !isProcessAlive(cadGrandPID) {
		t.Fatalf("expected cad (%d) and grandchild (%d) alive before disable", cadPID, cadGrandPID)
	}

	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, baseURL, nil)
	sseReq.Header.Set("Authorization", authHeader)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseReq.Header.Set("Mcp-Session-Id", sessionID)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("SSE GET failed: %v", err)
	}
	defer sseResp.Body.Close()

	notifCh := make(chan string, 4)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "data: ") {
				notifCh <- line
			}
		}
	}()

	// Small pause to guarantee SSE handler registered before broadcasting.
	time.Sleep(150 * time.Millisecond)

	if err := mgr.SetServerEnabled("cad", false); err != nil {
		t.Fatalf("SetServerEnabled(cad, false) failed: %v", err)
	}

	select {
	case msg := <-notifCh:
		if !strings.Contains(msg, "notifications/tools/list_changed") {
			t.Fatalf("unexpected SSE message: %s", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for notifications/tools/list_changed over SSE")
	}

	tools = listToolNames(t, baseURL, authHeader, sessionID)
	if tools["cad_draw"] || !tools["jlc_place"] {
		t.Fatalf("unexpected tools after disabling cad: %v", tools)
	}

	waitFor(t, 3*time.Second, "cad child and grandchild killed", func() bool {
		return !isProcessAlive(cadPID) && !isProcessAlive(cadGrandPID)
	})

	// 8. ReloadConfig removes cad_pro/slow/crash and keeps jlc alive, plus adds extra.
	jlcPID, _ := readPIDPair(t, jlcPIDFile)
	reloadedCfg := &config.Config{
		Listen:    "127.0.0.1:0",
		AuthToken: "new-token",
		Servers: []config.ServerConfig{
			helperServerCfg("jlc", "jlc", jlcPIDFile, 10),
			helperServerCfg("extra", "cad", "", 10),
		},
	}
	if listenChanged := mgr.ReloadConfig(reloadedCfg); listenChanged {
		t.Fatalf("expected listenChanged=false")
	}
	waitFor(t, 5*time.Second, "extra healthy after reload", func() bool {
		for _, s := range mgr.ServerSnapshots() {
			if s.ID == "extra" && s.State == mcp.StateHealthy {
				return true
			}
		}
		return false
	})
	if !isProcessAlive(jlcPID) {
		t.Fatalf("expected unchanged jlc PID %d to stay alive across reload", jlcPID)
	}
	// Old token rejected, new token accepted.
	oldTokResp := doPOST(t, baseURL, authHeader, sessionID, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	_ = oldTokResp.Body.Close()
	if oldTokResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected old token to return 401 after reload, got %d", oldTokResp.StatusCode)
	}
	tools = listToolNames(t, baseURL, "Bearer new-token", sessionID)
	if !tools["jlc_place"] || !tools["extra_draw"] || tools["cad_pro_draw"] {
		t.Fatalf("unexpected tools after reload: %v", tools)
	}

	// 9. Shutdown terminates remaining jlc child.
	mgr.Shutdown()
	waitFor(t, 3*time.Second, "jlc killed on shutdown", func() bool {
		return !isProcessAlive(jlcPID)
	})
}

func doPOST(t *testing.T, url, auth, sessionID, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s failed: %v", url, err)
	}
	return resp
}

func listToolNames(t *testing.T, url, auth, sessionID string) map[string]bool {
	t.Helper()
	resp := doPOST(t, url, auth, sessionID, `{"jsonrpc":"2.0","id":99,"method":"tools/list"}`)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools/list got %d: %s", resp.StatusCode, string(raw))
	}
	var rpcResp mcp.Response
	if err := json.Unmarshal(raw, &rpcResp); err != nil {
		t.Fatalf("decode tools/list response: %v (%s)", err, string(raw))
	}
	var res mcp.ToolsListResult
	if err := json.Unmarshal(rpcResp.Result, &res); err != nil {
		t.Fatalf("decode ToolsListResult: %v", err)
	}
	out := make(map[string]bool, len(res.Tools))
	for _, tool := range res.Tools {
		out[tool.Name] = true
	}
	return out
}

func callTool(t *testing.T, url, auth, sessionID, name, argsJSON string) mcp.CallToolResult {
	t.Helper()
	payload := fmt.Sprintf(`{"jsonrpc":"2.0","id":100,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, argsJSON)
	resp := doPOST(t, url, auth, sessionID, payload)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools/call %s got %d: %s", name, resp.StatusCode, string(raw))
	}
	var rpcResp mcp.Response
	if err := json.Unmarshal(raw, &rpcResp); err != nil {
		t.Fatalf("decode tools/call response: %v (%s)", err, string(raw))
	}
	if rpcResp.Error != nil {
		t.Fatalf("unexpected RPC error for %s: %+v", name, rpcResp.Error)
	}
	var res mcp.CallToolResult
	if err := json.Unmarshal(rpcResp.Result, &res); err != nil {
		t.Fatalf("decode CallToolResult: %v", err)
	}
	return res
}

func firstText(res mcp.CallToolResult) string {
	if len(res.Content) == 0 {
		return ""
	}
	var item struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(res.Content[0], &item)
	return item.Text
}

func readPIDPair(t *testing.T, path string) (int, int) {
	t.Helper()
	var data []byte
	waitFor(t, 3*time.Second, "pid file written", func() bool {
		b, err := os.ReadFile(path)
		if err == nil && len(bytes.TrimSpace(b)) > 0 {
			data = bytes.TrimSpace(b)
			return true
		}
		return false
	})
	parts := strings.Split(string(data), ",")
	if len(parts) != 2 {
		t.Fatalf("bad pid file %q", string(data))
	}
	p1, _ := strconv.Atoi(parts[0])
	p2, _ := strconv.Atoi(parts[1])
	return p1, p2
}

func isProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	const stillActive = 259
	return code == stillActive
}

func waitFor(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}
