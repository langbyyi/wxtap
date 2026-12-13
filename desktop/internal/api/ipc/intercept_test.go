package ipc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeInterceptCore serves the page-side expressions the service evaluates.
type fakeInterceptCore struct {
	mu           sync.Mutex
	pending      bool
	response     bool
	responseFail bool
	arm          bool
	calls        []string
	fail         error
}

func (f *fakeInterceptCore) Evaluate(_ context.Context, expression string, _ int) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, expression)
	if f.fail != nil {
		return nil, f.fail
	}
	switch {
	case strings.Contains(expression, "!!(window.wxApiAudit"):
		return "true", nil
	case strings.Contains(expression, "setIntercept"):
		if strings.Contains(expression, "enabled:false") {
			f.arm = false
			f.pending = false
		} else {
			f.arm = true
		}
		return `{"ok":true,"enabled":true,"timeoutMs":5000,"pending":0}`, nil
	case strings.Contains(expression, "interceptDrain"):
		if f.response {
			isFail := "false"
			response := `{"statusCode":200,"header":{"Server":"test"},"data":{"ok":true}}`
			if f.responseFail {
				isFail = "true"
				response = `{"errMsg":"request:fail timeout"}`
			}
			return fmt.Sprintf(`{"available":true,"enabled":true,"requests":false,"responses":true,"timeoutMs":5000,"pending":[{"id":"r1","seq":9,"appId":"wx1","api":"request","phase":"response","isFail":%s,"url":"https://api.test/response","method":"GET","header":{},"data":{},"response":%s,"ts":1,"ageMs":5}],"decisions":[]}`, isFail, response), nil
		}
		if f.pending {
			return `{"available":true,"enabled":true,"timeoutMs":5000,"pending":[{"id":"i1","seq":7,"appId":"wx1","api":"request","url":"https://api.test/x","method":"POST","header":{"A":"1"},"data":{"u":1},"ts":1,"ageMs":5}],"decisions":[{"id":"i0","seq":6,"action":"allow","note":"等待超时，自动放行","at":2}]}`, nil
		}
		return `{"available":true,"enabled":true,"timeoutMs":5000,"pending":[],"decisions":[]}`, nil
	case strings.Contains(expression, "interceptResolve"):
		f.pending = false
		return `{"ok":true,"id":"i1","action":"allow"}`, nil
	default:
		return "true", nil
	}
}

func waitIntercept(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("condition not met before deadline")
}

func TestInterceptStartPollResolveAndStop(t *testing.T) {
	core := &fakeInterceptCore{pending: true}
	service := NewInterceptService(core, nil)

	state, err := service.Start(InterceptStartParams{TimeoutMs: 5000})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if !state.Enabled || state.TimeoutMs != 5000 {
		t.Fatalf("state = %+v", state)
	}
	waitIntercept(t, func() bool { return len(service.State().Pending) == 1 })
	pending := service.State().Pending[0]
	if pending.ID != "i1" || pending.URL != "https://api.test/x" || pending.Method != "POST" || pending.Header["A"] != "1" {
		t.Fatalf("pending = %+v", pending)
	}
	waitIntercept(t, func() bool { return len(service.State().History) == 1 })
	if got := service.State().History[0]; got.Action != "allow" || got.Note == "" {
		t.Fatalf("history = %+v", got)
	}

	result, err := service.Resolve(InterceptResolveParams{ID: "i1", Action: "allow"})
	if err != nil || result["ok"] != true {
		t.Fatalf("resolve = %#v err=%v", result, err)
	}
	if len(service.State().Pending) != 0 {
		t.Fatalf("pending not cleared: %+v", service.State().Pending)
	}

	stopped, err := service.Stop()
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if stopped.Enabled || stopped.Polling || len(stopped.Pending) != 0 {
		t.Fatalf("stopped state = %+v", stopped)
	}
	core.mu.Lock()
	defer core.mu.Unlock()
	if core.arm {
		t.Fatal("stop must disable interception on the page")
	}
}

func TestInterceptResolveModifySendsOverrides(t *testing.T) {
	core := &fakeInterceptCore{pending: true}
	service := NewInterceptService(core, nil)
	if _, err := service.Start(InterceptStartParams{}); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer service.Stop()
	waitIntercept(t, func() bool { return len(service.State().Pending) == 1 })

	url := "https://api.test/changed"
	method := "put"
	header := []byte(`{"X-Intercepted":"yes"}`)
	data := []byte(`{"b":2}`)
	if _, err := service.Resolve(InterceptResolveParams{ID: "i1", Action: "modify", URL: &url, Method: &method, Header: header, Data: data}); err != nil {
		t.Fatalf("resolve modify: %v", err)
	}

	core.mu.Lock()
	defer core.mu.Unlock()
	found := false
	for _, expression := range core.calls {
		if strings.Contains(expression, "interceptResolve") && strings.Contains(expression, `"url":"https://api.test/changed"`) && strings.Contains(expression, `"method":"PUT"`) && strings.Contains(expression, `"X-Intercepted":"yes"`) && strings.Contains(expression, `"b":2`) {
			found = true
		}
	}
	if !found {
		t.Fatalf("modify overrides missing from expressions: %v", core.calls)
	}
}

func TestInterceptStartRejectsMissingHookAndBadTimeout(t *testing.T) {
	service := NewInterceptService(&fakeNoHook{}, nil)
	if _, err := service.Start(InterceptStartParams{}); err == nil {
		t.Fatal("missing hook must fail")
	}
	if _, err := NewInterceptService(&fakeInterceptCore{}, nil).Start(InterceptStartParams{TimeoutMs: 10}); err == nil {
		t.Fatal("short timeout must fail")
	}
	if _, err := NewInterceptService(&fakeInterceptCore{}, nil).Start(InterceptStartParams{TimeoutMs: 999999}); err == nil {
		t.Fatal("long timeout must fail")
	}
}

func TestInterceptResolveValidation(t *testing.T) {
	service := NewInterceptService(&fakeInterceptCore{}, nil)
	if _, err := service.Resolve(InterceptResolveParams{ID: "i1", Action: "nope"}); err == nil {
		t.Fatal("unknown action must fail")
	}
	if _, err := service.Resolve(InterceptResolveParams{ID: "bad id", Action: "allow"}); err == nil {
		t.Fatal("bad id must fail")
	}
	if _, err := service.Resolve(InterceptResolveParams{ID: "i1", Action: "modify"}); err == nil {
		t.Fatal("empty modify must fail")
	}
	method := "gEt /"
	if _, err := service.Resolve(InterceptResolveParams{ID: "i1", Action: "modify", Method: &method}); err == nil {
		t.Fatal("bad method must fail")
	}
}

// fakeNoHook answers the availability probe with false.
type fakeNoHook struct{}

func (fakeNoHook) Evaluate(_ context.Context, _ string, _ int) (any, error) {
	return "false", nil
}

func TestInterceptResponseModifyAndValidation(t *testing.T) {
	core := &fakeInterceptCore{response: true}
	service := NewInterceptService(core, nil)
	requests := false
	state, err := service.Start(InterceptStartParams{Requests: &requests, Responses: true})
	if err != nil {
		t.Fatalf("start responses: %v", err)
	}
	if !state.Responses || state.Requests {
		t.Fatalf("state = %+v", state)
	}
	waitIntercept(t, func() bool { return len(service.State().Pending) == 1 })
	if got := service.State().Pending[0]; got.Phase != "response" || got.IsFail {
		t.Fatalf("pending = %+v", got)
	}
	defer service.Stop()

	bad := 700
	if _, err := service.Resolve(InterceptResolveParams{ID: "r1", Action: "modify", Status: &bad}); err == nil {
		t.Fatal("out-of-range status must fail")
	}
	status := 201
	header := []byte(`{"X-Rewritten":"1"}`)
	data := []byte(`{"changed":true}`)
	if _, err := service.Resolve(InterceptResolveParams{ID: "r1", Action: "modify", Status: &status, Header: header, Data: data}); err != nil {
		t.Fatalf("resolve response modify: %v", err)
	}

	core.mu.Lock()
	defer core.mu.Unlock()
	found := false
	for _, expression := range core.calls {
		if strings.Contains(expression, "interceptResolve") && strings.Contains(expression, `"status":201`) && strings.Contains(expression, `"X-Rewritten":"1"`) && strings.Contains(expression, `"changed":true`) {
			found = true
		}
	}
	if !found {
		t.Fatalf("response overrides missing: %v", core.calls)
	}
}

func TestInterceptFailedResponseModifyRequiresErrMsg(t *testing.T) {
	core := &fakeInterceptCore{response: true, responseFail: true}
	service := NewInterceptService(core, nil)
	requests := false
	if _, err := service.Start(InterceptStartParams{Requests: &requests, Responses: true}); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer service.Stop()
	waitIntercept(t, func() bool { return len(service.State().Pending) == 1 })
	empty := "  "
	if _, err := service.Resolve(InterceptResolveParams{ID: "r1", Action: "modify", ErrMsg: &empty}); err == nil {
		t.Fatal("empty errMsg must fail")
	}
	message := "request:fail custom"
	if _, err := service.Resolve(InterceptResolveParams{ID: "r1", Action: "modify", ErrMsg: &message}); err != nil {
		t.Fatalf("resolve failed response: %v", err)
	}
	core.mu.Lock()
	defer core.mu.Unlock()
	found := false
	for _, expression := range core.calls {
		if strings.Contains(expression, "interceptResolve") && strings.Contains(expression, `"errMsg":"request:fail custom"`) {
			found = true
		}
	}
	if !found {
		t.Fatalf("errMsg override missing: %v", core.calls)
	}
}

func TestInterceptStartRequiresAPhase(t *testing.T) {
	service := NewInterceptService(&fakeInterceptCore{}, nil)
	requests := false
	if _, err := service.Start(InterceptStartParams{Requests: &requests, Responses: false}); err == nil {
		t.Fatal("starting with neither phase must fail")
	}
}

func TestInterceptStopKeepsStateWhenPageDisableFails(t *testing.T) {
	core := &fakeInterceptCore{pending: true}
	service := NewInterceptService(core, nil)
	if _, err := service.Start(InterceptStartParams{}); err != nil {
		t.Fatalf("start: %v", err)
	}
	core.mu.Lock()
	core.fail = errors.New("page gone")
	core.mu.Unlock()

	state, err := service.Stop()
	if err == nil {
		t.Fatal("failed disable must surface an error")
	}
	if !state.Enabled || !state.Polling {
		t.Fatalf("state must stay enabled after failed stop: %+v", state)
	}

	core.mu.Lock()
	core.fail = nil
	core.mu.Unlock()
	state, err = service.Stop()
	if err != nil {
		t.Fatalf("retry stop: %v", err)
	}
	if state.Enabled || state.Polling {
		t.Fatalf("stopped state = %+v", state)
	}
}

func TestInterceptStartRejectsChangedConfigWhileRunning(t *testing.T) {
	service := NewInterceptService(&fakeInterceptCore{}, nil)
	if _, err := service.Start(InterceptStartParams{TimeoutMs: 5000}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if _, err := service.Start(InterceptStartParams{TimeoutMs: 5000}); err != nil {
		t.Fatalf("same config must be idempotent: %v", err)
	}
	responses := true
	if _, err := service.Start(InterceptStartParams{TimeoutMs: 5000, Responses: responses}); err == nil {
		t.Fatal("changed config must be refused")
	}
	_, _ = service.Stop()
}

func TestInterceptModifyAcceptsNullData(t *testing.T) {
	core := &fakeInterceptCore{pending: true}
	service := NewInterceptService(core, nil)
	if _, err := service.Start(InterceptStartParams{}); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer service.Stop()
	waitIntercept(t, func() bool { return len(service.State().Pending) == 1 })
	url := "https://api.test/null-body"
	data := []byte("null")
	if _, err := service.Resolve(InterceptResolveParams{ID: "i1", Action: "modify", URL: &url, Data: data}); err != nil {
		t.Fatalf("null data must be a valid override: %v", err)
	}
	core.mu.Lock()
	defer core.mu.Unlock()
	found := false
	for _, expression := range core.calls {
		if strings.Contains(expression, "interceptResolve") && strings.Contains(expression, `"data":null`) {
			found = true
		}
	}
	if !found {
		t.Fatalf("null data missing from expressions: %v", core.calls)
	}
}
