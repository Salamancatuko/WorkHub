package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"workhub/internal/config"
	"workhub/internal/logger"
	"workhub/internal/proc"
)

const (
	DefaultProtocolVersion = "2025-03-26"
	WorkHubClientName      = "WorkHub"
	WorkHubVersion         = "1.0.0"
)

type ServerState int

const (
	StateDisabled ServerState = iota
	StateStarting
	StateHealthy
	StateError
)

func (s ServerState) String() string {
	switch s {
	case StateDisabled:
		return "disabled"
	case StateStarting:
		return "starting"
	case StateHealthy:
		return "healthy"
	case StateError:
		return "error"
	default:
		return "unknown"
	}
}

type Callbacks struct {
	OnStateChange  func()
	OnToolsChanged func()
}

type StdioClient struct {
	cfg config.ServerConfig
	log *logger.Logger
	cb  Callbacks

	mu        sync.RWMutex
	state     ServerState
	lastErr   string
	tools     []Tool
	proc      *proc.ManagedProcess
	stopping  bool
	gen       uint64
	doneCh    chan struct{}
	pending   map[string]chan *Response
	writeMu   sync.Mutex
	nextID    atomic.Int64
	startLock sync.Mutex // serializes Start/Stop transitions
}

func NewStdioClient(cfg config.ServerConfig, log *logger.Logger, cb Callbacks) *StdioClient {
	return &StdioClient{
		cfg:     cfg.Clone(),
		log:     log,
		cb:      cb,
		state:   StateDisabled,
		pending: make(map[string]chan *Response),
	}
}

func (c *StdioClient) Config() config.ServerConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.Clone()
}

func (c *StdioClient) Status() (state ServerState, lastErr string, toolCount int) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.state, c.lastErr, len(c.tools)
}

func (c *StdioClient) Tools() []Tool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.state != StateHealthy || len(c.tools) == 0 {
		return nil
	}
	out := make([]Tool, len(c.tools))
	copy(out, c.tools)
	return out
}

func (c *StdioClient) Start(ctx context.Context) error {
	c.startLock.Lock()
	defer c.startLock.Unlock()

	// Ensure any previous instance is fully cleaned up.
	c.stopLocked(false)

	c.mu.Lock()
	c.state = StateStarting
	c.lastErr = ""
	c.stopping = false
	c.tools = nil
	c.pending = make(map[string]chan *Response)
	c.gen++
	gen := c.gen
	doneCh := make(chan struct{})
	c.doneCh = doneCh
	cfg := c.cfg.Clone()
	c.mu.Unlock()
	c.emitStateChange()

	env := proc.MergeEnv(os.Environ(), cfg.Env)
	c.log.Infof("[%s] starting process: %s %v", cfg.ID, cfg.Command, cfg.Args)
	p, err := proc.Start(cfg.Command, cfg.Args, env)
	if err != nil {
		c.setError(gen, fmt.Sprintf("start failed: %v", err))
		c.log.Errorf("[%s] start failed: %v", cfg.ID, err)
		return err
	}

	c.mu.Lock()
	c.proc = p
	c.mu.Unlock()

	// Start I/O pumps and exit watcher.
	go c.drainStderr(cfg.ID, p.Stderr())
	go c.readStdout(cfg.ID, gen, p.Stdout())
	go c.waitExit(cfg.ID, gen, p, doneCh)

	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = time.Duration(config.DefaultTimeoutSeconds) * time.Second
	}
	initCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := c.handshake(initCtx, cfg.ID, gen); err != nil {
		c.log.Errorf("[%s] handshake failed: %v", cfg.ID, err)
		c.stopLocked(true)
		c.setError(gen, err.Error())
		return err
	}

	c.log.Infof("[%s] ready (pid=%d, tools=%d)", cfg.ID, p.Pid(), c.toolCount())
	c.emitToolsChanged()
	return nil
}

func (c *StdioClient) handshake(ctx context.Context, id string, gen uint64) error {
	initParams := InitializeParams{
		ProtocolVersion: DefaultProtocolVersion,
		Capabilities:    map[string]any{},
		ClientInfo: Implementation{
			Name:    WorkHubClientName,
			Version: WorkHubVersion,
		},
	}
	resp, err := c.sendRequest(ctx, "initialize", initParams)
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	if resp.Error != nil {
		return fmt.Errorf("initialize error (%d): %s", resp.Error.Code, resp.Error.Message)
	}

	if err := c.sendNotification("notifications/initialized", nil); err != nil {
		return fmt.Errorf("notifications/initialized: %w", err)
	}

	tools, err := c.fetchAllTools(ctx)
	if err != nil {
		return fmt.Errorf("tools/list: %w", err)
	}

	c.mu.Lock()
	if c.gen != gen || c.stopping {
		c.mu.Unlock()
		return errors.New("client stopped during handshake")
	}
	c.tools = tools
	c.state = StateHealthy
	c.lastErr = ""
	c.mu.Unlock()
	c.emitStateChange()
	return nil
}

func (c *StdioClient) fetchAllTools(ctx context.Context) ([]Tool, error) {
	var all []Tool
	cursor := ""
	for range 100 {
		var params any
		if cursor != "" {
			params = ToolsListParams{Cursor: cursor}
		} else {
			params = map[string]any{}
		}
		resp, err := c.sendRequest(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("rpc error (%d): %s", resp.Error.Code, resp.Error.Message)
		}
		var result ToolsListResult
		if err := json.Unmarshal(resp.Result, &result); err != nil {
			return nil, fmt.Errorf("decode tools/list: %w", err)
		}
		all = append(all, result.Tools...)
		if result.NextCursor == "" {
			break
		}
		cursor = result.NextCursor
	}
	return all, nil
}

// Stop terminates the backend process tree and marks the client disabled.
func (c *StdioClient) Stop() {
	c.startLock.Lock()
	defer c.startLock.Unlock()
	c.stopLocked(false)
}

func (c *StdioClient) stopLocked(keepState bool) {
	c.mu.Lock()
	p := c.proc
	doneCh := c.doneCh
	c.proc = nil
	c.stopping = true
	c.tools = nil
	if !keepState {
		c.state = StateDisabled
		c.lastErr = ""
	}
	pending := c.drainPendingLocked(errors.New("server stopped"))
	c.mu.Unlock()

	closePending(pending)

	if p != nil {
		if stdin := p.Stdin(); stdin != nil {
			_ = stdin.Close()
		}
		if err := p.Kill(); err != nil {
			c.log.Warnf("[%s] kill error: %v", c.cfg.ID, err)
		}
		if doneCh != nil {
			select {
			case <-doneCh:
			case <-time.After(3 * time.Second):
			}
		}
		c.log.Infof("[%s] stopped", c.cfg.ID)
	}

	if !keepState {
		c.emitStateChange()
	}
}

func (c *StdioClient) CallTool(ctx context.Context, toolName string, arguments json.RawMessage) (*CallToolResult, error) {
	c.mu.RLock()
	state := c.state
	lastErr := c.lastErr
	timeoutSec := c.cfg.TimeoutSeconds
	id := c.cfg.ID
	c.mu.RUnlock()

	if state != StateHealthy {
		if lastErr != "" {
			return nil, fmt.Errorf("server %q is %s: %s", id, state, lastErr)
		}
		return nil, fmt.Errorf("server %q is %s", id, state)
	}

	if timeoutSec <= 0 {
		timeoutSec = config.DefaultTimeoutSeconds
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	var argsRaw json.RawMessage
	if len(bytes.TrimSpace(arguments)) == 0 {
		argsRaw = json.RawMessage(`{}`)
	} else {
		argsRaw = arguments
	}

	resp, err := c.sendRequest(callCtx, "tools/call", CallToolParams{
		Name:      toolName,
		Arguments: argsRaw,
	})
	if err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("rpc error (%d): %s", resp.Error.Code, resp.Error.Message)
	}

	var result CallToolResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		return nil, fmt.Errorf("decode tools/call result: %w", err)
	}
	return &result, nil
}

func (c *StdioClient) sendRequest(ctx context.Context, method string, params any) (*Response, error) {
	idNum := c.nextID.Add(1)
	idRaw := json.RawMessage(fmt.Sprintf("%d", idNum))
	idKey := NormalizeID(idRaw)

	var paramsRaw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		paramsRaw = b
	}

	req := Request{
		JSONRPC: JSONRPCVersion,
		ID:      idRaw,
		Method:  method,
		Params:  paramsRaw,
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	payload = append(payload, '\n')

	respCh := make(chan *Response, 1)
	c.mu.Lock()
	p := c.proc
	if p == nil || c.stopping {
		c.mu.Unlock()
		return nil, errors.New("server process is not running")
	}
	c.pending[idKey] = respCh
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.pending, idKey)
		c.mu.Unlock()
	}()

	if err := c.writeLine(p.Stdin(), payload); err != nil {
		return nil, fmt.Errorf("write request %s: %w", method, err)
	}

	select {
	case resp := <-respCh:
		if resp == nil {
			return nil, errors.New("server exited while awaiting response")
		}
		return resp, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("%s timed out or canceled: %w", method, ctx.Err())
	}
}

func (c *StdioClient) sendNotification(method string, params any) error {
	var paramsRaw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		paramsRaw = b
	}
	notif := Notification{
		JSONRPC: JSONRPCVersion,
		Method:  method,
		Params:  paramsRaw,
	}
	payload, err := json.Marshal(notif)
	if err != nil {
		return err
	}
	payload = append(payload, '\n')

	c.mu.RLock()
	p := c.proc
	stopping := c.stopping
	c.mu.RUnlock()
	if p == nil || stopping {
		return errors.New("server process is not running")
	}
	return c.writeLine(p.Stdin(), payload)
}

func (c *StdioClient) sendRawResponse(id json.RawMessage, result any) {
	resBytes, err := json.Marshal(result)
	if err != nil {
		return
	}
	resp := Response{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Result:  resBytes,
	}
	payload, err := json.Marshal(resp)
	if err != nil {
		return
	}
	payload = append(payload, '\n')

	c.mu.RLock()
	p := c.proc
	stopping := c.stopping
	c.mu.RUnlock()
	if p == nil || stopping {
		return
	}
	_ = c.writeLine(p.Stdin(), payload)
}

func (c *StdioClient) writeLine(w io.WriteCloser, data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err := w.Write(data)
	return err
}

func (c *StdioClient) readStdout(id string, gen uint64, r io.ReadCloser) {
	defer r.Close()
	reader := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				c.handleStdoutLine(id, gen, trimmed)
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				c.mu.RLock()
				stopping := c.stopping || c.gen != gen
				c.mu.RUnlock()
				if !stopping {
					c.log.Warnf("[%s] stdout read error: %v", id, err)
				}
			}
			return
		}
	}
}

func (c *StdioClient) handleStdoutLine(id string, gen uint64, line []byte) {
	var envelope struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Result json.RawMessage `json:"result"`
		Error  *RPCError       `json:"error"`
	}
	if err := json.Unmarshal(line, &envelope); err != nil {
		preview := string(line)
		if len(preview) > 200 {
			preview = preview[:200] + "..."
		}
		c.log.Warnf("[%s] ignoring non-JSON stdout line: %s", id, preview)
		return
	}

	// Response to a request we sent (has id and no method).
	if HasID(envelope.ID) && envelope.Method == "" {
		key := NormalizeID(envelope.ID)
		c.mu.RLock()
		ch, ok := c.pending[key]
		c.mu.RUnlock()
		if ok {
			select {
			case ch <- &Response{
				JSONRPC: JSONRPCVersion,
				ID:      envelope.ID,
				Result:  envelope.Result,
				Error:   envelope.Error,
			}:
			default:
			}
		}
		return
	}

	// Incoming request from server (e.g. ping).
	if HasID(envelope.ID) && envelope.Method != "" {
		if envelope.Method == "ping" {
			c.sendRawResponse(envelope.ID, map[string]any{})
		}
		return
	}

	// Incoming notification from server.
	if envelope.Method == "notifications/tools/list_changed" {
		go c.refreshTools(id, gen)
	}
}

func (c *StdioClient) refreshTools(id string, gen uint64) {
	c.mu.RLock()
	if c.gen != gen || c.state != StateHealthy || c.stopping {
		c.mu.RUnlock()
		return
	}
	timeoutSec := c.cfg.TimeoutSeconds
	c.mu.RUnlock()

	if timeoutSec <= 0 {
		timeoutSec = config.DefaultTimeoutSeconds
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutSec)*time.Second)
	defer cancel()

	tools, err := c.fetchAllTools(ctx)
	if err != nil {
		c.log.Warnf("[%s] tools refresh failed: %v", id, err)
		return
	}

	c.mu.Lock()
	if c.gen != gen || c.stopping || c.state != StateHealthy {
		c.mu.Unlock()
		return
	}
	c.tools = tools
	c.mu.Unlock()

	c.log.Infof("[%s] refreshed tools (%d)", id, len(tools))
	c.emitToolsChanged()
}

func (c *StdioClient) drainStderr(id string, r io.ReadCloser) {
	defer r.Close()
	reader := bufio.NewReaderSize(r, 16*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				c.log.Warnf("[stderr:%s] %s", id, string(trimmed))
			}
		}
		if err != nil {
			return
		}
	}
}

func (c *StdioClient) waitExit(id string, gen uint64, p *proc.ManagedProcess, doneCh chan struct{}) {
	defer close(doneCh)
	err := p.Wait()

	c.mu.Lock()
	if c.gen != gen {
		c.mu.Unlock()
		return
	}
	wasStopping := c.stopping
	c.proc = nil
	pending := c.drainPendingLocked(errors.New("process exited"))
	var changed bool
	if !wasStopping {
		c.tools = nil
		c.state = StateError
		if err != nil {
			c.lastErr = fmt.Sprintf("process exited: %v", err)
		} else {
			c.lastErr = "process exited unexpectedly"
		}
		changed = true
	}
	c.mu.Unlock()

	closePending(pending)

	if changed {
		c.log.Errorf("[%s] %s", id, c.lastErr)
		c.emitStateChange()
		c.emitToolsChanged()
	}
}

func (c *StdioClient) setError(gen uint64, msg string) {
	c.mu.Lock()
	if c.gen != gen {
		c.mu.Unlock()
		return
	}
	c.state = StateError
	c.lastErr = msg
	c.tools = nil
	c.mu.Unlock()
	c.emitStateChange()
}

func (c *StdioClient) toolCount() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.tools)
}

func (c *StdioClient) drainPendingLocked(_ error) map[string]chan *Response {
	if len(c.pending) == 0 {
		return nil
	}
	old := c.pending
	c.pending = make(map[string]chan *Response)
	return old
}

func closePending(pending map[string]chan *Response) {
	for _, ch := range pending {
		close(ch)
	}
}

func (c *StdioClient) emitStateChange() {
	if c.cb.OnStateChange != nil {
		c.cb.OnStateChange()
	}
}

func (c *StdioClient) emitToolsChanged() {
	if c.cb.OnToolsChanged != nil {
		c.cb.OnToolsChanged()
	}
}
