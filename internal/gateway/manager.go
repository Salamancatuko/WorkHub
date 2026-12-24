package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"workhub/internal/config"
	"workhub/internal/logger"
	"workhub/internal/mcp"
)

type GatewayStatus int

const (
	StatusRunning  GatewayStatus = iota // Green
	StatusDegraded                      // Yellow
	StatusStopped                       // Red
)

type ServerSnapshot struct {
	ID        string
	Name      string
	Enabled   bool
	State     mcp.ServerState
	LastError string
	ToolCount int
}

type managedEntry struct {
	cfg    config.ServerConfig
	client *mcp.StdioClient
}

type Manager struct {
	log *logger.Logger

	mu             sync.RWMutex
	listen         string
	authToken      string
	httpRunning    bool
	order          []string
	entries        map[string]*managedEntry
	onStateChange  func()
	onToolsChanged func()
	onMenuChanged  func()
}

func NewManager(cfg *config.Config, log *logger.Logger) *Manager {
	m := &Manager{
		log:       log,
		listen:    cfg.Listen,
		authToken: cfg.AuthToken,
		entries:   make(map[string]*managedEntry, len(cfg.Servers)),
	}
	for _, srv := range cfg.Servers {
		c := m.newClient(srv)
		m.order = append(m.order, srv.ID)
		m.entries[srv.ID] = &managedEntry{
			cfg:    srv.Clone(),
			client: c,
		}
	}
	return m
}

func (m *Manager) newClient(srv config.ServerConfig) *mcp.StdioClient {
	return mcp.NewStdioClient(srv, m.log, mcp.Callbacks{
		OnStateChange: func() {
			m.emitStateChange()
		},
		OnToolsChanged: func() {
			m.emitToolsChanged()
		},
	})
}

func (m *Manager) SetCallbacks(onStateChange, onToolsChanged, onMenuChanged func()) {
	m.mu.Lock()
	m.onStateChange = onStateChange
	m.onToolsChanged = onToolsChanged
	m.onMenuChanged = onMenuChanged
	m.mu.Unlock()
}

func (m *Manager) SetHTTPRunning(running bool) {
	m.mu.Lock()
	m.httpRunning = running
	m.mu.Unlock()
	m.emitStateChange()
}

func (m *Manager) ListenAddr() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.listen
}

func (m *Manager) AuthToken() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.authToken
}

// StartAll launches all enabled backend servers concurrently so a slow or
// broken backend never blocks startup or other backends.
func (m *Manager) StartAll() {
	m.mu.RLock()
	var toStart []*mcp.StdioClient
	for _, id := range m.order {
		e := m.entries[id]
		if e.cfg.Enabled {
			toStart = append(toStart, e.client)
		}
	}
	m.mu.RUnlock()

	for _, c := range toStart {
		client := c
		go func() {
			_ = client.Start(context.Background())
		}()
	}
}

// SetServerEnabled toggles a backend server on or off at runtime.
// Disabling stops the process tree synchronously and emits tools/list_changed.
// Enabling starts the process asynchronously.
func (m *Manager) SetServerEnabled(id string, enabled bool) error {
	m.mu.Lock()
	e, ok := m.entries[id]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("unknown server %q", id)
	}
	if e.cfg.Enabled == enabled {
		m.mu.Unlock()
		return nil
	}
	e.cfg.Enabled = enabled
	client := e.client
	m.mu.Unlock()

	if !enabled {
		m.log.Infof("[%s] disabling server by user request", id)
		client.Stop()
		m.emitStateChange()
		m.emitToolsChanged()
		return nil
	}

	m.log.Infof("[%s] enabling server by user request", id)
	go func() {
		_ = client.Start(context.Background())
	}()
	m.emitStateChange()
	return nil
}

// ListTools aggregates tools from all enabled and healthy backends, prefixing
// each tool name with "<server_id>_".
func (m *Manager) ListTools() []mcp.Tool {
	m.mu.RLock()
	type item struct {
		id     string
		client *mcp.StdioClient
	}
	items := make([]item, 0, len(m.order))
	for _, id := range m.order {
		e := m.entries[id]
		if e.cfg.Enabled {
			items = append(items, item{id: id, client: e.client})
		}
	}
	m.mu.RUnlock()

	result := make([]mcp.Tool, 0)
	for _, it := range items {
		prefix := it.id + "_"
		for _, tool := range it.client.Tools() {
			t := tool
			t.Name = prefix + tool.Name
			result = append(result, t)
		}
	}
	return result
}

// CallTool routes a prefixed tool call to its owning backend server using
// longest-ID prefix matching, strips "<server_id>_", and isolates failures.
func (m *Manager) CallTool(ctx context.Context, prefixedName string, args json.RawMessage) (*mcp.CallToolResult, *mcp.RPCError) {
	m.mu.RLock()
	ids := make([]string, len(m.order))
	copy(ids, m.order)
	// Sort longest ID first so "cad_pro" matches before "cad".
	sort.Slice(ids, func(i, j int) bool {
		return len(ids[i]) > len(ids[j])
	})

	var targetID string
	var targetCfg config.ServerConfig
	var targetClient *mcp.StdioClient
	for _, id := range ids {
		prefix := id + "_"
		if strings.HasPrefix(prefixedName, prefix) {
			e := m.entries[id]
			targetID = id
			targetCfg = e.cfg
			targetClient = e.client
			break
		}
	}
	m.mu.RUnlock()

	if targetClient == nil {
		return nil, &mcp.RPCError{
			Code:    -32602,
			Message: fmt.Sprintf("unknown tool: %s", prefixedName),
		}
	}

	if !targetCfg.Enabled {
		return mcp.NewTextToolError(fmt.Sprintf("Server %q (%s) is currently disabled", targetCfg.Name, targetID)), nil
	}

	strippedName := strings.TrimPrefix(prefixedName, targetID+"_")
	res, err := targetClient.CallTool(ctx, strippedName, args)
	if err != nil {
		m.log.Warnf("[%s] tool call %q failed: %v", targetID, strippedName, err)
		return mcp.NewTextToolError(fmt.Sprintf("[%s] %s failed: %v", targetID, strippedName, err)), nil
	}
	return res, nil
}

// ReloadConfig diffs the new configuration against running servers: keeps
// unchanged running servers alive, stops removed/changed ones, and starts
// newly added/changed/enabled ones. Returns listenChanged if Listen changed.
func (m *Manager) ReloadConfig(newCfg *config.Config) (listenChanged bool) {
	m.mu.Lock()
	listenChanged = m.listen != newCfg.Listen
	m.listen = newCfg.Listen
	m.authToken = newCfg.AuthToken

	newByID := make(map[string]config.ServerConfig, len(newCfg.Servers))
	newOrder := make([]string, 0, len(newCfg.Servers))
	for _, srv := range newCfg.Servers {
		newOrder = append(newOrder, srv.ID)
		newByID[srv.ID] = srv.Clone()
	}

	var toStop []*mcp.StdioClient
	var toStart []*mcp.StdioClient
	nextEntries := make(map[string]*managedEntry, len(newCfg.Servers))

	// Removed servers.
	for id, oldEntry := range m.entries {
		if _, exists := newByID[id]; !exists {
			toStop = append(toStop, oldEntry.client)
		}
	}

	// Added or updated servers.
	for _, id := range newOrder {
		newSrv := newByID[id]
		oldEntry, exists := m.entries[id]
		if !exists {
			c := m.newClient(newSrv)
			nextEntries[id] = &managedEntry{cfg: newSrv, client: c}
			if newSrv.Enabled {
				toStart = append(toStart, c)
			}
			continue
		}

		if oldEntry.cfg.Equal(newSrv) {
			wasEnabled := oldEntry.cfg.Enabled
			oldEntry.cfg = newSrv
			nextEntries[id] = oldEntry
			if wasEnabled && !newSrv.Enabled {
				toStop = append(toStop, oldEntry.client)
			} else if !wasEnabled && newSrv.Enabled {
				toStart = append(toStart, oldEntry.client)
			}
			continue
		}

		// Runtime config changed: stop old client and replace with fresh one.
		toStop = append(toStop, oldEntry.client)
		c := m.newClient(newSrv)
		nextEntries[id] = &managedEntry{cfg: newSrv, client: c}
		if newSrv.Enabled {
			toStart = append(toStart, c)
		}
	}

	m.order = newOrder
	m.entries = nextEntries
	m.mu.Unlock()

	if len(toStop) > 0 {
		var wg sync.WaitGroup
		for _, c := range toStop {
			wg.Add(1)
			go func(client *mcp.StdioClient) {
				defer wg.Done()
				client.Stop()
			}(c)
		}
		wg.Wait()
	}

	for _, c := range toStart {
		client := c
		go func() {
			_ = client.Start(context.Background())
		}()
	}

	m.emitMenuChanged()
	m.emitStateChange()
	m.emitToolsChanged()
	return listenChanged
}

func (m *Manager) HealthStatus() GatewayStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.httpRunning {
		return StatusStopped
	}
	for _, id := range m.order {
		e := m.entries[id]
		if !e.cfg.Enabled {
			continue
		}
		st, _, _ := e.client.Status()
		if st == mcp.StateError || st == mcp.StateStarting {
			return StatusDegraded
		}
	}
	return StatusRunning
}

func (m *Manager) ServerSnapshots() []ServerSnapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ServerSnapshot, 0, len(m.order))
	for _, id := range m.order {
		e := m.entries[id]
		st, lastErr, count := e.client.Status()
		out = append(out, ServerSnapshot{
			ID:        e.cfg.ID,
			Name:      e.cfg.Name,
			Enabled:   e.cfg.Enabled,
			State:     st,
			LastError: lastErr,
			ToolCount: count,
		})
	}
	return out
}

// Shutdown stops all backend servers concurrently and terminates every Job Object.
func (m *Manager) Shutdown() {
	m.mu.RLock()
	clients := make([]*mcp.StdioClient, 0, len(m.entries))
	for _, e := range m.entries {
		clients = append(clients, e.client)
	}
	m.mu.RUnlock()

	var wg sync.WaitGroup
	for _, c := range clients {
		wg.Add(1)
		go func(client *mcp.StdioClient) {
			defer wg.Done()
			client.Stop()
		}(c)
	}
	wg.Wait()
}

func (m *Manager) emitStateChange() {
	m.mu.RLock()
	fn := m.onStateChange
	m.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (m *Manager) emitToolsChanged() {
	m.mu.RLock()
	fn := m.onToolsChanged
	m.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (m *Manager) emitMenuChanged() {
	m.mu.RLock()
	fn := m.onMenuChanged
	m.mu.RUnlock()
	if fn != nil {
		fn()
	}
}
