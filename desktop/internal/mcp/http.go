package mcp

// Streamable HTTP 传输（MCP 2025-03-26 起，/mcp 单端点）。与 legacy 的
// /sse + /messages 双端点并存于同一端口：现代客户端（Claude、Cursor、Codex
// 等）走 POST /mcp，旧客户端继续走 /sse。本服务器不推送服务器-initiated 流，
// 所以请求一律以单条 application/json 应答——这是规范允许的最小实现，也正是
// stdio 路径 dispatch 的同一份语义。

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
)

func (s *SSEServer) handleStreamable(w http.ResponseWriter, r *http.Request) {
	// 绑定在 127.0.0.1 上，但 DNS rebinding 与跨站请求防护仍要校验 Host 与 Origin：
	// 浏览器页面可以对 loopback 发跨站 POST。
	if !isLoopbackHost(r.Host) || !isAllowedOrigin(r.Header.Get("Origin")) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	switch r.Method {
	case http.MethodPost:
		s.handleStreamablePost(w, r)
	case http.MethodGet, http.MethodDelete:
		// GET 是服务器-initiated SSE 流（本服务器不提供），DELETE 是会话
		// 释放（本服务器无状态）。都按规范回 405 并带 Allow。
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	default:
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *SSEServer) handleStreamablePost(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		http.Error(w, "content-type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	reqCtx, endPost, ok := s.beginPost(r)
	if !ok {
		http.Error(w, "server stopping", http.StatusServiceUnavailable)
		return
	}
	defer endPost()

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSSEBodyBytes))
	if err != nil {
		if errors.As(err, new(*http.MaxBytesError)) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	if len(body) == 0 {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	var req request
	if json.Unmarshal(body, &req) != nil || req.Method == "" {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	// 断连或服务关闭即取消：客户端放弃的请求不再继续服务端长轮询（hook_drain waitMs、
	// hook_wait、暂停等待都监视这个 ctx）。
	req.ctx = reqCtx
	// 通知（无 id 或 notifications/*）不产生应答；202 Accepted 即规范要求的确认。
	if isNotification(&req) {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	response := s.server.dispatchSafely(&req)
	if response == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	data, err := json.Marshal(response)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func isLoopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	} else {
		host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	}
	return strings.EqualFold(host, "localhost") || host == "127.0.0.1" || host == "::1"
}

// isAllowedOrigin accepts CLI/native MCP clients (empty Origin) and loopback /
// local DevTools origins while rejecting browser cross-site requests.
func isAllowedOrigin(origin string) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	switch strings.ToLower(parsed.Scheme) {
	case "devtools":
		return true
	case "http", "https":
		return isLoopbackHost(parsed.Host)
	default:
		return false
	}
}
