package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func findingsExportCall(t *testing.T, args map[string]any) (string, bool) {
	t.Helper()
	server := New(Deps{Version: "v1.2.3"})
	params, err := json.Marshal(map[string]any{"name": "findings_export", "arguments": args})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	resp := server.callTool(&request{ctx: context.Background(), Params: params})
	if resp.Error != nil {
		t.Fatalf("findings_export error: %s", resp.Error.Message)
	}
	envelope, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("result envelope type = %T", resp.Result)
	}
	if isError, _ := envelope["isError"].(bool); isError {
		content := envelope["content"].([]map[string]any)
		return content[0]["text"].(string), true
	}
	content, ok := envelope["content"].([]map[string]any)
	if !ok || len(content) == 0 {
		t.Fatalf("missing MCP content: %#v", envelope)
	}
	return content[0]["text"].(string), false
}

func TestFindingsExportRendersSARIFAndRedactsByDefault(t *testing.T) {
	finding := map[string]any{
		"id": "id-1", "fingerprint": "fp-1", "rule_id": "builtin:secret",
		"category": "secret", "title": "疑似硬编码凭据", "severity": "high",
		"confidence": "high", "value": "sk_live_secret_value", "masked": "sk_l...alue",
		"file": "app.js", "line": 3, "column": 7,
	}
	text, isError := findingsExportCall(t, map[string]any{
		"format":         "sarif",
		"findings":       []any{finding},
		"total_findings": 3,
		"appid":          "wx123",
	})
	if isError {
		t.Fatalf("export failed: %s", text)
	}
	if strings.Contains(text, "sk_live_secret_value") {
		t.Fatal("default export leaked raw evidence")
	}
	var doc struct {
		Version string `json:"version"`
		Runs    []struct {
			Tool struct {
				Driver struct {
					Name    string `json:"name"`
					Version string `json:"version"`
				} `json:"driver"`
			} `json:"tool"`
			Results []struct {
				RuleID              string            `json:"ruleId"`
				Level               string            `json:"level"`
				PartialFingerprints map[string]string `json:"partialFingerprints"`
				Properties          map[string]any    `json:"properties"`
			} `json:"results"`
			Properties map[string]any `json:"properties"`
		} `json:"runs"`
	}
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("decode sarif: %v", err)
	}
	if doc.Version != "2.1.0" || len(doc.Runs) != 1 || doc.Runs[0].Tool.Driver.Version != "v1.2.3" {
		t.Fatalf("document header = %#v", doc)
	}
	run := doc.Runs[0]
	if run.Properties["incomplete"] != true || run.Properties["total_findings"] != float64(3) {
		t.Fatalf("partial export must be marked: %#v", run.Properties)
	}
	if run.Results[0].RuleID != "builtin:secret" || run.Results[0].Level != "error" {
		t.Fatalf("result = %+v", run.Results[0])
	}
	if run.Results[0].PartialFingerprints["wxtapFingerprint/v1"] != "fp-1" {
		t.Fatalf("fingerprint = %#v", run.Results[0].PartialFingerprints)
	}
	if _, leaked := run.Results[0].Properties["evidence"]; leaked {
		t.Fatalf("redacted export leaked evidence: %#v", run.Results[0].Properties)
	}
}

func TestFindingsExportReturnsRawEvidenceWhenAsked(t *testing.T) {
	text, isError := findingsExportCall(t, map[string]any{
		"format": "json",
		"redact": false,
		"findings": []any{map[string]any{
			"id": "id-1", "fingerprint": "fp-1", "rule_id": "builtin:secret",
			"category": "secret", "title": "疑似硬编码凭据", "severity": "high",
			"confidence": "high", "value": "sk_live_secret_value", "masked": "sk_l...alue",
			"file": "app.js", "line": 3, "column": 7,
		}},
	})
	if isError {
		t.Fatalf("export failed: %s", text)
	}
	if !strings.Contains(text, "sk_live_secret_value") {
		t.Fatal("redact:false must keep the evidence")
	}
	if !strings.Contains(text, `"format": "wxtap-findings"`) {
		t.Fatalf("json envelope missing: %s", text)
	}
}

func TestFindingsExportRejectsBadInput(t *testing.T) {
	if text, isError := findingsExportCall(t, map[string]any{"format": "xml", "findings": []any{}}); !isError {
		t.Fatalf("unknown format must fail, got %q", text)
	}
	if text, isError := findingsExportCall(t, map[string]any{"format": "json", "findings": []any{}, "total_findings": 4}); !isError {
		t.Fatalf("empty findings with a nonzero total must fail, got %q", text)
	}
}
