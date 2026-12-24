package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"workhub/internal/logger"
	"workhub/internal/mcp"
)

var supportedProtocolVersions = map[string]struct{}{
	"2025-06-18": {},
	"2025-03-26": {},
	"2024-11-05": {},
}

type sseClient struct {
	ch        chan []byte
	sessionID string
	once      sync.Once
}

func (c *sseClient) close() {
	c.once.Do(func() {
		close(c.ch)
	})
}

type HTTPServer struct {
	manager *Manager
	log     *logger.Logger

	mu         sync.Mutex
	server     *http.Server
	listener   net.Listener
	listenAddr string
	sessions   map[string]map[*sseClient]struct{}
	sseClients map[*sseClient]struct{}
}

func NewHTTPServer(manager *Manager, log *logger.Logger) *HTTPServer {
	return &HTTPServer{
		manager:    manager,
		log:        log,
		sessions:   make(map[string]map[*sseClient]struct{}),
		sseClients: make(map[*sseClient]struct{}),
	}
}

func (s *HTTPServer) Start(listenAddr string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.server != nil {
		return errors.New("http server already running")
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", listenAddr, err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", s.handleMCP)

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		WriteTimeout:      0, // required for long SSE streams and slow CAD tool calls
	}

	s.listener = ln
	s.server = srv
	s.listenAddr = ln.Addr().String()
	s.manager.SetHTTPRunning(true)
	s.log.Infof("HTTP MCP gateway listening on http://%s/mcp", s.listenAddr)

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Errorf("HTTP server error: %v", err)
			s.manager.SetHTTPRunning(false)
		}
	}()
	return nil
}

func (s *HTTPServer) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listenAddr
}

func (s *HTTPServer) Stop(ctx context.Context) error {
	s.mu.Lock()
	srv := s.server
	s.server = nil
	s.listener = nil
	// Close all SSE streams first so Shutdown returns promptly.
	for c := range s.sseClients {
		c.close()
	}
	s.sseClients = make(map[*sseClient]struct{})
	s.sessions = make(map[string]map[*sseClient]struct{})
	s.mu.Unlock()

	s.manager.SetHTTPRunning(false)
	if srv == nil {
		return nil
	}
	err := srv.Shutdown(ctx)
	s.log.Infof("HTTP MCP gateway stopped")
	return err
}

func (s *HTTPServer) BroadcastToolsListChanged() {
	payload, err := json.Marshal(mcp.Notification{
		JSONRPC: mcp.JSONRPCVersion,
		Method:  "notifications/tools/list_changed",
	})
	if err != nil {
		return
	}

	s.mu.Lock()
	clients := make([]*sseClient, 0, len(s.sseClients))
	for c := range s.sseClients {
		clients = append(clients, c)
	}
	s.mu.Unlock()

	for _, c := range clients {
		select {
		case c.ch <- payload:
		default:
		}
	}
}

func (s *HTTPServer) handleMCP(w http.ResponseWriter, r *http.Request) {
	if !s.authorize(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
		return
	}

	switch r.Method {
	case http.MethodPost:
		s.handlePost(w, r)
	case http.MethodGet:
		s.handleGetSSE(w, r)
	case http.MethodDelete:
		s.handleDeleteSession(w, r)
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *HTTPServer) authorize(r *http.Request) bool {
	expected := s.manager.AuthToken()
	if expected == "" {
		return false
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	scheme, token, ok := strings.Cut(auth, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	token = strings.TrimSpace(token)
	return subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1
}

func (s *HTTPServer) handlePost(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 16*1024*1024))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, nil, -32700, "failed to read request body")
		return
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		writeJSONError(w, http.StatusBadRequest, nil, -32700, "empty request body")
		return
	}

	sessionID := strings.TrimSpace(r.Header.Get("Mcp-Session-Id"))
	preferSSE := prefersSSE(r.Header.Get("Accept"))

	// Handle JSON-RPC batch array.
	if trimmed[0] == '[' {
		var reqs []mcp.Request
		if err := json.Unmarshal(trimmed, &reqs); err != nil {
			writeJSONError(w, http.StatusBadRequest, nil, -32700, "invalid JSON-RPC batch")
			return
		}
		if len(reqs) == 0 {
			writeJSONError(w, http.StatusBadRequest, nil, -32600, "empty JSON-RPC batch")
			return
		}

		// Validate session for non-initialize batches.
		if sessionID != "" && !batchHasInitialize(reqs) && !s.hasSession(sessionID) {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}

		var responses []*mcp.Response
		var newSessionID string
		for _, req := range reqs {
			resp, sid := s.dispatch(r.Context(), req)
			if sid != "" {
				newSessionID = sid
			}
			if resp != nil {
				responses = append(responses, resp)
			}
		}
		if newSessionID != "" {
			w.Header().Set("Mcp-Session-Id", newSessionID)
		}
		if len(responses) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		payload, err := json.Marshal(responses)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, nil, -32603, "failed to encode response")
			return
		}
		writeMCPPayload(w, preferSSE, payload)
		return
	}

	// Handle single JSON-RPC message.
	var req mcp.Request
	if err := json.Unmarshal(trimmed, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, nil, -32700, "invalid JSON-RPC message")
		return
	}

	if req.Method != "initialize" && sessionID != "" && !s.hasSession(sessionID) {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	resp, newSessionID := s.dispatch(r.Context(), req)
	if newSessionID != "" {
		w.Header().Set("Mcp-Session-Id", newSessionID)
	}
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	payload, err := json.Marshal(resp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, req.ID, -32603, "failed to encode response")
		return
	}
	writeMCPPayload(w, preferSSE, payload)
}

func (s *HTTPServer) dispatch(ctx context.Context, req mcp.Request) (*mcp.Response, string) {
	// Notifications have no ID and receive no JSON-RPC response.
	if !mcp.HasID(req.ID) {
		return nil, ""
	}

	switch req.Method {
	case "initialize":
		var params mcp.InitializeParams
		_ = json.Unmarshal(req.Params, &params)
		version := negotiateProtocolVersion(params.ProtocolVersion)
		sid := s.createSession()
		res := mcp.InitializeResult{
			ProtocolVersion: version,
			Capabilities: mcp.ServerCapabilities{
				Tools: &mcp.ToolsCapability{ListChanged: true},
			},
			ServerInfo: mcp.Implementation{
				Name:    mcp.WorkHubClientName,
				Version: mcp.WorkHubVersion,
			},
		}
		return okResponse(req.ID, res), sid

	case "ping":
		return okResponse(req.ID, map[string]any{}), ""

	case "tools/list":
		tools := s.manager.ListTools()
		return okResponse(req.ID, mcp.ToolsListResult{Tools: tools}), ""

	case "tools/call":
		var params mcp.CallToolParams
		if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.Name) == "" {
			return errResponse(req.ID, -32602, "invalid tools/call params"), ""
		}
		res, rpcErr := s.manager.CallTool(ctx, params.Name, params.Arguments)
		if rpcErr != nil {
			return errResponse(req.ID, rpcErr.Code, rpcErr.Message), ""
		}
		return okResponse(req.ID, res), ""

	case "resources/list":
		return okResponse(req.ID, map[string]any{"resources": []any{}}), ""

	case "prompts/list":
		return okResponse(req.ID, map[string]any{"prompts": []any{}}), ""

	default:
		return errResponse(req.ID, -32601, fmt.Sprintf("method not found: %s", req.Method)), ""
	}
}

func (s *HTTPServer) handleGetSSE(w http.ResponseWriter, r *http.Request) {
	if !strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream") {
		http.Error(w, "Accept header must include text/event-stream", http.StatusNotAcceptable)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	sessionID := strings.TrimSpace(r.Header.Get("Mcp-Session-Id"))
	if sessionID != "" && !s.hasSession(sessionID) {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	client := &sseClient{
		ch:        make(chan []byte, 16),
		sessionID: sessionID,
	}
	s.registerSSE(client)
	defer s.unregisterSSE(client)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	_, _ = io.WriteString(w, ": connected\n\n")
	flusher.Flush()

	heartbeat := time.NewTicker(25 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case data, open := <-client.ch:
			if !open {
				return
			}
			if _, err := fmt.Fprintf(w, "event: message\ndata: %s\n\n", data); err != nil {
				return
			}
			flusher.Flush()
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *HTTPServer) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(r.Header.Get("Mcp-Session-Id"))
	if sessionID == "" {
		http.Error(w, "missing Mcp-Session-Id header", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	clients, exists := s.sessions[sessionID]
	if exists {
		delete(s.sessions, sessionID)
		for c := range clients {
			delete(s.sseClients, c)
			c.close()
		}
	}
	s.mu.Unlock()

	if !exists {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *HTTPServer) createSession() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	sid := hex.EncodeToString(b)

	s.mu.Lock()
	s.sessions[sid] = make(map[*sseClient]struct{})
	s.mu.Unlock()
	return sid
}

func (s *HTTPServer) hasSession(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.sessions[id]
	return ok
}

func (s *HTTPServer) registerSSE(c *sseClient) {
	s.mu.Lock()
	s.sseClients[c] = struct{}{}
	if c.sessionID != "" {
		if set, ok := s.sessions[c.sessionID]; ok {
			set[c] = struct{}{}
		}
	}
	s.mu.Unlock()
}

func (s *HTTPServer) unregisterSSE(c *sseClient) {
	s.mu.Lock()
	delete(s.sseClients, c)
	if c.sessionID != "" {
		if set, ok := s.sessions[c.sessionID]; ok {
			delete(set, c)
		}
	}
	s.mu.Unlock()
	c.close()
}

func negotiateProtocolVersion(requested string) string {
	if _, ok := supportedProtocolVersions[requested]; ok {
		return requested
	}
	return mcp.DefaultProtocolVersion
}

func batchHasInitialize(reqs []mcp.Request) bool {
	for _, r := range reqs {
		if r.Method == "initialize" {
			return true
		}
	}
	return false
}

func prefersSSE(accept string) bool {
	a := strings.ToLower(accept)
	return strings.Contains(a, "text/event-stream") &&
		!strings.Contains(a, "application/json") &&
		!strings.Contains(a, "*/*")
}

func writeMCPPayload(w http.ResponseWriter, asSSE bool, payload []byte) {
	if asSSE {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}

func okResponse(id json.RawMessage, result any) *mcp.Response {
	resBytes, err := json.Marshal(result)
	if err != nil {
		return errResponse(id, -32603, "failed to marshal result")
	}
	return &mcp.Response{
		JSONRPC: mcp.JSONRPCVersion,
		ID:      id,
		Result:  resBytes,
	}
}

func errResponse(id json.RawMessage, code int, msg string) *mcp.Response {
	return &mcp.Response{
		JSONRPC: mcp.JSONRPCVersion,
		ID:      id,
		Error: &mcp.RPCError{
			Code:    code,
			Message: msg,
		},
	}
}

func writeJSONError(w http.ResponseWriter, status int, id json.RawMessage, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errResponse(id, code, msg))
}
