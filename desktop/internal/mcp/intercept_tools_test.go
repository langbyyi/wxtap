package mcp

import (
	"strings"
	"testing"
)

// 拦截工具经 PassThrough 直通 GUI IPC：方法名、参数白名单与来源一致。
func TestInterceptToolsForwardToIPCSurface(t *testing.T) {
	bridge := &auditBridge{}
	messages := exchange(t, Deps{AppBridge: bridge}, strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"intercept_start","arguments":{"timeoutMs":5000,"requests":false,"responses":true,"extra":"dropped"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"intercept_pending","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"intercept_resolve","arguments":{"id":"i1","action":"modify","status":201,"header":{"A":"1"},"data":{"u":1},"extra":"dropped"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"intercept_resolve","arguments":{"id":"i2","action":"modify","errMsg":"request:fail custom"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"intercept_stop","arguments":{}}}`,
	}, "\n")+"\n")
	for _, id := range []float64{1, 2, 3, 4, 5} {
		if result := byID(messages, id); result["error"] != nil {
			t.Fatalf("call %v failed: %#v", id, result["error"])
		}
	}
	if len(bridge.calls) != 5 {
		t.Fatalf("calls = %+v", bridge.calls)
	}
	wantMethods := []string{"wxapi.interceptStart", "wxapi.interceptState", "wxapi.interceptResolve", "wxapi.interceptResolve", "wxapi.interceptStop"}
	for i, want := range wantMethods {
		if bridge.calls[i].method != want {
			t.Fatalf("call %d = %s, want %s", i, bridge.calls[i].method, want)
		}
	}
	if _, leaked := bridge.calls[0].args["extra"]; leaked {
		t.Fatalf("undeclared argument reached IPC: %#v", bridge.calls[0].args)
	}
	if bridge.calls[0].args["requests"] != false || bridge.calls[0].args["responses"] != true {
		t.Fatalf("phase arguments = %#v", bridge.calls[0].args)
	}
	resolve := bridge.calls[2].args
	if resolve["id"] != "i1" || resolve["action"] != "modify" || resolve["status"] != float64(201) {
		t.Fatalf("resolve args = %#v", resolve)
	}
	if _, leaked := resolve["extra"]; leaked {
		t.Fatalf("resolve leaked undeclared argument: %#v", resolve)
	}
	if bridge.calls[3].args["errMsg"] != "request:fail custom" {
		t.Fatalf("fail response args = %#v", bridge.calls[3].args)
	}
}

// 缺 id/action 在 MCP 边界拒绝，且不触达 IPC。
func TestInterceptResolveRequiresIDAndAction(t *testing.T) {
	bridge := &auditBridge{}
	messages := exchange(t, Deps{AppBridge: bridge},
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"intercept_resolve","arguments":{"id":"i1"}}}`+"\n")
	if !toolFailed(t, messages, 1.0) {
		t.Fatalf("missing action must fail")
	}
	if len(bridge.calls) != 0 {
		t.Fatalf("invalid call reached IPC: %+v", bridge.calls)
	}
}
