package ipc

// Request interception service: the page-side hook holds wx.request calls and
// this service moves decisions between the GUI/MCP and the page. The page stays
// authoritative for pending calls; the service only caches the last snapshot
// for display and re-arms the hook after a page-realm rebuild.

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
)

// InterceptCore evaluates JS in the current miniapp page. *engine.Client
// satisfies it; tests substitute a fake.
type InterceptCore interface {
	Evaluate(ctx context.Context, expression string, timeoutMs int) (any, error)
}

// InterceptPending is one held wx.request as shown to the user/agent.
type InterceptPending struct {
	ID       string         `json:"id"`
	Seq      int64          `json:"seq"`
	AppID    string         `json:"appId"`
	API      string         `json:"api"`
	Phase    string         `json:"phase"` // request | response
	IsFail   bool           `json:"isFail"`
	URL      string         `json:"url"`
	Method   string         `json:"method"`
	Header   map[string]any `json:"header"`
	Data     any            `json:"data"`
	Response any            `json:"response,omitempty"`
	TS       int64          `json:"ts"`
	AgeMs    int64          `json:"ageMs"`
}

// InterceptDecision is a finalized hold (allow / modify / block / timeout).
type InterceptDecision struct {
	ID     string `json:"id"`
	Seq    int64  `json:"seq"`
	Phase  string `json:"phase,omitempty"`
	Action string `json:"action"`
	Note   string `json:"note,omitempty"`
	URL    string `json:"url,omitempty"`
	Method string `json:"method,omitempty"`
	At     int64  `json:"at"`
}

// InterceptState is the full snapshot returned by wxapi.interceptState.
type InterceptState struct {
	Enabled   bool                `json:"enabled"`
	Requests  bool                `json:"requests"`
	Responses bool                `json:"responses"`
	TimeoutMs int                 `json:"timeoutMs"`
	Polling   bool                `json:"polling"`
	Pending   []InterceptPending  `json:"pending"`
	History   []InterceptDecision `json:"history"`
	LastError string              `json:"lastError,omitempty"`
}

// InterceptStartParams are wxapi.interceptStart arguments. Requests defaults to
// true; enable Responses to also hold success/fail callbacks for review.
type InterceptStartParams struct {
	TimeoutMs int   `json:"timeoutMs"`
	Requests  *bool `json:"requests"`
	Responses bool  `json:"responses"`
}

// InterceptResolveParams are wxapi.interceptResolve arguments. Request phases
// use URL/Method/Header/Data overrides; response phases use Status/Header/Data
// (success) or ErrMsg (failure).
type InterceptResolveParams struct {
	ID     string          `json:"id"`
	Action string          `json:"action"`
	URL    *string         `json:"url"`
	Method *string         `json:"method"`
	Header json.RawMessage `json:"header"`
	Data   json.RawMessage `json:"data"`
	Status *int            `json:"status"`
	ErrMsg *string         `json:"errMsg"`
}

const (
	defaultInterceptTimeoutMs = 8000
	minInterceptTimeoutMs     = 500
	maxInterceptTimeoutMs     = 60000
	interceptHistoryCap       = 100
	interceptPollInterval     = 300 * time.Millisecond
)

var interceptIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
var interceptMethodPattern = regexp.MustCompile(`^[A-Za-z]{1,16}$`)

// InterceptService owns the interception session state.
type InterceptService struct {
	core InterceptCore
	emit func(string, any)

	mu        sync.Mutex
	enabled   bool
	requests  bool
	responses bool
	timeoutMs int
	polling   bool
	cancel    context.CancelFunc
	pending   []InterceptPending
	history   []InterceptDecision
	lastError string
	// lastFingerprint avoids emitting the same snapshot every poll tick.
	lastFingerprint string
}

// NewInterceptService wires the service. emit may be nil in tests.
func NewInterceptService(core InterceptCore, emit func(string, any)) *InterceptService {
	return &InterceptService{core: core, emit: emit, timeoutMs: defaultInterceptTimeoutMs, requests: true}
}

// Close stops polling and best-effort disables interception on the page.
func (s *InterceptService) Close() {
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	enabled := s.enabled
	s.enabled = false
	s.requests = false
	s.responses = false
	s.polling = false
	s.pending = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if enabled {
		ctx, done := context.WithTimeout(context.Background(), 2*time.Second)
		defer done()
		_, _ = s.evaluate(ctx, `JSON.stringify(window.wxApiAudit && window.wxApiAudit.setIntercept ? window.wxApiAudit.setIntercept({enabled:false}) : {ok:false})`)
	}
}

func (s *InterceptService) evaluate(ctx context.Context, expression string) (any, error) {
	if s.core == nil {
		return nil, fmt.Errorf("调试引擎不可用")
	}
	return s.core.Evaluate(ctx, expression, 3000)
}

func parseInterceptResult(value any) (map[string]any, error) {
	switch typed := value.(type) {
	case string:
		var parsed map[string]any
		if err := json.Unmarshal([]byte(typed), &parsed); err != nil {
			return nil, fmt.Errorf("页面拦截结果不是合法 JSON: %w", err)
		}
		return parsed, nil
	case map[string]any:
		return typed, nil
	default:
		encoded, err := json.Marshal(typed)
		if err != nil {
			return nil, err
		}
		var parsed map[string]any
		if err := json.Unmarshal(encoded, &parsed); err != nil {
			return nil, fmt.Errorf("页面拦截结果无法解析: %w", err)
		}
		return parsed, nil
	}
}

// Start enables interception on the page and begins polling. The wxapi hook
// must already be installed (capture started); a missing hook is an explicit
// error, not a silent no-op.
func (s *InterceptService) Start(params InterceptStartParams) (InterceptState, error) {
	timeoutMs := params.TimeoutMs
	if timeoutMs == 0 {
		timeoutMs = defaultInterceptTimeoutMs
	}
	if timeoutMs < minInterceptTimeoutMs || timeoutMs > maxInterceptTimeoutMs {
		return InterceptState{}, fmt.Errorf("timeoutMs 必须在 %d..%d 之间", minInterceptTimeoutMs, maxInterceptTimeoutMs)
	}
	requests := true
	if params.Requests != nil {
		requests = *params.Requests
	}
	if !requests && !params.Responses {
		return InterceptState{}, fmt.Errorf("至少要拦截请求或响应之一")
	}

	s.mu.Lock()
	if s.polling {
		same := s.timeoutMs == timeoutMs && s.requests == requests && s.responses == params.Responses
		s.mu.Unlock()
		if same {
			return s.State(), nil
		}
		return s.State(), fmt.Errorf("拦截已开启（timeoutMs/requests/responses 不同）；请先停止再以新配置开启")
	}
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	available, err := s.evaluate(ctx, `JSON.stringify(!!(window.wxApiAudit && window.wxApiAudit.setIntercept))`)
	cancel()
	if err != nil {
		return InterceptState{}, err
	}
	if text, _ := available.(string); strings.TrimSpace(text) != "true" {
		return InterceptState{}, fmt.Errorf("wxapi 钩子未安装：请先开启捕获，再开启请求拦截")
	}

	expression := fmt.Sprintf(`JSON.stringify(window.wxApiAudit.setIntercept({enabled:true,timeoutMs:%d,requests:%t,responses:%t}))`, timeoutMs, requests, params.Responses)
	ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
	value, err := s.evaluate(ctx, expression)
	cancel()
	if err != nil {
		return InterceptState{}, err
	}
	result, err := parseInterceptResult(value)
	if err != nil {
		return InterceptState{}, err
	}
	if ok, _ := result["ok"].(bool); !ok {
		return InterceptState{}, fmt.Errorf("页面拒绝开启拦截: %v", result)
	}

	runCtx, runCancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.enabled = true
	s.requests = requests
	s.responses = params.Responses
	s.timeoutMs = timeoutMs
	s.polling = true
	s.cancel = runCancel
	s.pending = nil
	s.lastError = ""
	s.lastFingerprint = ""
	s.mu.Unlock()

	go s.poll(runCtx, runCancel)
	return s.State(), nil
}

// Stop disables interception; pending calls are auto-allowed by the page. The
// stop is only reported as successful after the page acknowledges the disable:
// if that evaluation fails, the service keeps its enabled state and polling so
// the UI does not claim a stop that never happened.
func (s *InterceptService) Stop() (InterceptState, error) {
	s.mu.Lock()
	if !s.enabled {
		s.mu.Unlock()
		return s.State(), nil
	}
	cancel := s.cancel
	s.cancel = nil
	s.polling = false
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}

	ctx, done := context.WithTimeout(context.Background(), 2*time.Second)
	_, err := s.evaluate(ctx, `JSON.stringify(window.wxApiAudit && window.wxApiAudit.setIntercept ? window.wxApiAudit.setIntercept({enabled:false}) : {ok:false})`)
	done()
	if err != nil {
		// The page may still hold requests: keep the session alive and resume
		// polling so a later stop/resolve can still reach it.
		runCtx, runCancel := context.WithCancel(context.Background())
		s.mu.Lock()
		s.polling = true
		s.cancel = runCancel
		s.lastError = "停止拦截失败: " + err.Error()
		s.mu.Unlock()
		go s.poll(runCtx, runCancel)
		return s.State(), fmt.Errorf("停止拦截失败: %w", err)
	}

	// Disabling auto-allows pending calls in the page; drain the resulting
	// decisions so "stop" is visible in the history instead of silently
	// releasing requests.
	drainCtx, drainDone := context.WithTimeout(context.Background(), 2*time.Second)
	if value, drainErr := s.evaluate(drainCtx, `JSON.stringify(window.wxApiAudit && window.wxApiAudit.interceptDrain ? window.wxApiAudit.interceptDrain() : {available:false})`); drainErr == nil {
		if result, parseErr := parseInterceptResult(value); parseErr == nil {
			s.mu.Lock()
			s.appendHistoryLocked(decodeDecisions(result["decisions"]))
			s.mu.Unlock()
		}
	}
	drainDone()

	s.mu.Lock()
	s.enabled = false
	s.requests = false
	s.responses = false
	s.pending = nil
	s.lastError = ""
	s.mu.Unlock()
	s.publish()
	return s.State(), nil
}

// State returns a copy of the current snapshot.
func (s *InterceptService) State() InterceptState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return InterceptState{
		Enabled:   s.enabled,
		Requests:  s.requests,
		Responses: s.responses,
		TimeoutMs: s.timeoutMs,
		Polling:   s.polling,
		Pending:   append([]InterceptPending{}, s.pending...),
		History:   append([]InterceptDecision{}, s.history...),
		LastError: s.lastError,
	}
}

// Resolve applies one decision. Overrides are only sent for "modify".
func (s *InterceptService) Resolve(params InterceptResolveParams) (map[string]any, error) {
	action := strings.ToLower(strings.TrimSpace(params.Action))
	if action != "allow" && action != "modify" && action != "block" {
		return nil, fmt.Errorf("action 必须是 allow / modify / block")
	}
	if !interceptIDPattern.MatchString(strings.TrimSpace(params.ID)) {
		return nil, fmt.Errorf("id 非法")
	}
	patch := map[string]any{}
	phase, pendingFail, found := s.pendingPhase(params.ID)
	if !found {
		return nil, fmt.Errorf("拦截请求不存在或已处理")
	}
	if action == "modify" {
		if phase == "response" {
			if pendingFail {
				if params.ErrMsg == nil || strings.TrimSpace(*params.ErrMsg) == "" {
					return nil, fmt.Errorf("失败响应改写需要 errMsg")
				}
				patch["errMsg"] = strings.TrimSpace(*params.ErrMsg)
			} else {
				if params.Status != nil {
					if *params.Status < 100 || *params.Status > 599 {
						return nil, fmt.Errorf("status 必须在 100..599 之间")
					}
					patch["status"] = *params.Status
				}
				if len(params.Header) > 0 {
					var header map[string]any
					if err := json.Unmarshal(params.Header, &header); err != nil || header == nil {
						return nil, fmt.Errorf("header 必须是对象")
					}
					patch["header"] = header
				}
				if len(params.Data) > 0 {
					var data any
					if err := json.Unmarshal(params.Data, &data); err != nil {
						return nil, fmt.Errorf("data 不是合法 JSON")
					}
					patch["data"] = data
				}
				if len(patch) == 0 {
					return nil, fmt.Errorf("modify 至少需要 status / header / data 之一")
				}
			}
		} else {
			if params.URL != nil {
				url := strings.TrimSpace(*params.URL)
				if url == "" || len(url) > 8192 {
					return nil, fmt.Errorf("url 为空或过长")
				}
				patch["url"] = url
			}
			if params.Method != nil {
				method := strings.ToUpper(strings.TrimSpace(*params.Method))
				if !interceptMethodPattern.MatchString(method) {
					return nil, fmt.Errorf("method 非法")
				}
				patch["method"] = method
			}
			if len(params.Header) > 0 {
				var header map[string]any
				if err := json.Unmarshal(params.Header, &header); err != nil || header == nil {
					return nil, fmt.Errorf("header 必须是对象")
				}
				patch["header"] = header
			}
			if len(params.Data) > 0 {
				var data any
				if err := json.Unmarshal(params.Data, &data); err != nil {
					return nil, fmt.Errorf("data 不是合法 JSON")
				}
				patch["data"] = data
			}
			if len(patch) == 0 {
				return nil, fmt.Errorf("modify 至少需要 url / method / header / data 之一")
			}
		}
	}
	idJSON, _ := json.Marshal(strings.TrimSpace(params.ID))
	actionJSON, _ := json.Marshal(action)
	patchJSON, err := json.Marshal(patch)
	if err != nil {
		return nil, err
	}
	expression := fmt.Sprintf(`JSON.stringify(window.wxApiAudit.interceptResolve(%s, %s, %s))`, idJSON, actionJSON, patchJSON)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	value, err := s.evaluate(ctx, expression)
	if err != nil {
		return nil, err
	}
	result, err := parseInterceptResult(value)
	if err != nil {
		return nil, err
	}
	if ok, _ := result["ok"].(bool); !ok {
		message, _ := result["error"].(string)
		if message == "" {
			message = "页面拒绝处理该拦截请求"
		}
		return nil, fmt.Errorf("%s", message)
	}
	s.mu.Lock()
	s.removePendingLocked(params.ID)
	s.mu.Unlock()
	s.publish()
	return map[string]any{"ok": true, "id": params.ID, "action": action}, nil
}

func (s *InterceptService) removePendingLocked(id string) {
	kept := s.pending[:0]
	for _, item := range s.pending {
		if item.ID != id {
			kept = append(kept, item)
		}
	}
	s.pending = kept
}

func (s *InterceptService) pendingPhase(id string) (string, bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range s.pending {
		if item.ID == id {
			phase := item.Phase
			if phase == "" {
				phase = "request"
			}
			return phase, item.IsFail, true
		}
	}
	return "", false, false
}

// poll keeps the snapshot fresh, records timeout/disable decisions and re-arms
// interception after a page-realm rebuild (install flag lost with the realm).
func (s *InterceptService) poll(ctx context.Context, cancel context.CancelFunc) {
	defer cancel()
	ticker := time.NewTicker(interceptPollInterval)
	defer ticker.Stop()
	lastArm := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			value, err := s.evaluate(ctx, `JSON.stringify(window.wxApiAudit && window.wxApiAudit.interceptDrain ? window.wxApiAudit.interceptDrain() : {available:false})`)
			if err != nil {
				s.setLastError(err.Error())
				continue
			}
			result, err := parseInterceptResult(value)
			if err != nil {
				s.setLastError(err.Error())
				continue
			}
			if available, _ := result["available"].(bool); !available {
				// The hook died with a page realm: pending entries belong to
				// that realm and can never be resolved. Keep polling so a
				// re-installed hook is picked up, but do not show dead ids.
				s.mu.Lock()
				s.pending = nil
				s.mu.Unlock()
				s.setLastError("wxapi 钩子随页面重建消失，等待重新安装")
				continue
			}
			s.setLastError("")
			pageEnabled, _ := result["enabled"].(bool)
			if !pageEnabled {
				if time.Since(lastArm) >= 2*time.Second {
					lastArm = time.Now()
					s.mu.Lock()
					timeoutMs, requests, responses := s.timeoutMs, s.requests, s.responses
					s.mu.Unlock()
					arm := fmt.Sprintf(`JSON.stringify(window.wxApiAudit.setIntercept({enabled:true,timeoutMs:%d,requests:%t,responses:%t}))`, timeoutMs, requests, responses)
					if _, armErr := s.evaluate(ctx, arm); armErr != nil {
						s.setLastError(armErr.Error())
					}
				}
				continue
			}
			s.applyPoll(result)
		}
	}
}

func (s *InterceptService) setLastError(message string) {
	s.mu.Lock()
	changed := s.lastError != message
	s.lastError = message
	s.mu.Unlock()
	if changed {
		s.publish()
	}
}

func (s *InterceptService) applyPoll(result map[string]any) {
	pending := decodePending(result["pending"])
	decisions := decodeDecisions(result["decisions"])

	s.mu.Lock()
	s.pending = pending
	s.appendHistoryLocked(decisions)
	s.mu.Unlock()
	s.publish()
}

func (s *InterceptService) appendHistoryLocked(decisions []InterceptDecision) {
	if len(decisions) == 0 {
		return
	}
	s.history = append(s.history, decisions...)
	if len(s.history) > interceptHistoryCap {
		s.history = s.history[len(s.history)-interceptHistoryCap:]
	}
}

func decodePending(raw any) []InterceptPending {
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]InterceptPending, 0, len(items))
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		phase := stringValue(entry["phase"])
		if phase == "" {
			phase = "request"
		}
		out = append(out, InterceptPending{
			ID:       stringValue(entry["id"]),
			Seq:      int64Value(entry["seq"]),
			AppID:    stringValue(entry["appId"]),
			API:      stringValue(entry["api"]),
			Phase:    phase,
			IsFail:   boolValue(entry["isFail"]),
			URL:      stringValue(entry["url"]),
			Method:   stringValue(entry["method"]),
			Header:   objectValue(entry["header"]),
			Data:     entry["data"],
			Response: entry["response"],
			TS:       int64Value(entry["ts"]),
			AgeMs:    int64Value(entry["ageMs"]),
		})
	}
	return out
}

func decodeDecisions(raw any) []InterceptDecision {
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]InterceptDecision, 0, len(items))
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		out = append(out, InterceptDecision{
			ID:     stringValue(entry["id"]),
			Seq:    int64Value(entry["seq"]),
			Phase:  stringValue(entry["phase"]),
			Action: stringValue(entry["action"]),
			Note:   stringValue(entry["note"]),
			URL:    stringValue(entry["url"]),
			Method: stringValue(entry["method"]),
			At:     int64Value(entry["at"]),
		})
	}
	return out
}

func stringValue(value any) string {
	text, _ := value.(string)
	return text
}

func boolValue(value any) bool {
	flag, _ := value.(bool)
	return flag
}

func int64Value(value any) int64 {
	switch typed := value.(type) {
	case float64:
		return int64(typed)
	case int64:
		return typed
	case int:
		return int64(typed)
	case json.Number:
		parsed, _ := typed.Int64()
		return parsed
	default:
		return 0
	}
}

func objectValue(value any) map[string]any {
	object, _ := value.(map[string]any)
	if object == nil {
		return map[string]any{}
	}
	return object
}

// publish emits the snapshot only when something visible changed.
func (s *InterceptService) publish() {
	if s.emit == nil {
		return
	}
	state := s.State()
	fingerprint := fmt.Sprintf("%t|%d|%d|%s", state.Enabled, len(state.Pending), len(state.History), state.LastError)
	for _, item := range state.Pending {
		fingerprint += "|" + item.ID
	}
	for _, item := range state.History {
		fingerprint += "|" + item.ID + item.Action
	}
	s.mu.Lock()
	changed := fingerprint != s.lastFingerprint
	s.lastFingerprint = fingerprint
	s.mu.Unlock()
	if changed {
		s.emit("wxapi_intercept", state)
	}
}
