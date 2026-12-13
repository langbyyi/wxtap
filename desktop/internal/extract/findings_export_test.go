package extract

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func exportFinding(value string) Finding {
	return Finding{
		ID: "id-1", Fingerprint: findingFingerprint("builtin:secret", "secret", "pages/a.js", value),
		RuleID: "builtin:secret", Category: "secret", Title: "疑似硬编码凭据",
		Severity: "high", Confidence: "high", Value: value, Masked: maskValue(value),
		File: `pages\a.js`, Line: 12, Column: 3, Snippet: `const key = "` + value + `"`,
		Privilege: "可能访问关联接口或资源", Tags: []string{"credential"},
	}
}

func TestFindingFingerprintIgnoresLocationAndNormalizesPath(t *testing.T) {
	value := "AKIAIOSFODNN7EXAMPLE"
	same := findingFingerprint("builtin:secret", "secret", "pages/a.js", value)
	// Windows separators and case differences must not rename the finding.
	if got := findingFingerprint("builtin:secret", "secret", `PAGES\A.JS`, value); got != same {
		t.Fatalf("path normalization changed fingerprint: %s != %s", got, same)
	}
	if got := findingFingerprint("builtin:secret", "secret", "pages/a.js", value+"x"); got == same {
		t.Fatal("different evidence must not share a fingerprint")
	}
	if got := findingFingerprint("builtin:jwt", "jwt", "pages/a.js", value); got == same {
		t.Fatal("different rule must not share a fingerprint")
	}
	// The finding id still encodes the occurrence, so two occurrences of one
	// value share a fingerprint but keep separate rows.
	a := FindingsFromAnalysis(Analysis{"mobile": {"13800138000"}}, "x\n13800138000\n13800138000\n", "app.js")
	if len(a) != 2 {
		t.Fatalf("findings = %d, want 2", len(a))
	}
	if a[0].ID == a[1].ID {
		t.Fatal("occurrences must keep distinct ids")
	}
	if a[0].Fingerprint == "" || a[0].Fingerprint != a[1].Fingerprint {
		t.Fatalf("occurrences of one value must share a fingerprint: %+v", a)
	}
}

func TestBuildFindingsJSONIncludesEvidenceUnlessRedacted(t *testing.T) {
	finding := exportFinding("sk_live_abcdef0123456789")
	opts := FindingsExportOptions{
		AppID: "wx123", Name: "demo", ToolVersion: "v1.0.5",
		Coverage:    ScanCoverage{CandidateFiles: 2, AnalyzedFiles: 2, FileLimit: maxFileRead, AnalyzedBytes: 100, TotalBytes: 120},
		Findings:    []Finding{finding},
		GeneratedAt: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC),
	}

	data, err := BuildFindingsJSON(opts)
	if err != nil {
		t.Fatalf("json: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("decode json: %v", err)
	}
	if raw["tool"] != "WxTap" || raw["format"] != "wxtap-findings" || raw["appid"] != "wx123" {
		t.Fatalf("envelope = %#v", raw)
	}
	if raw["generated_at"] != "2026-12-13T10:00:00Z" || raw["redacted"] != false {
		t.Fatalf("metadata = %#v", raw)
	}
	if raw["total_findings"] != float64(1) {
		t.Fatalf("total_findings = %#v", raw["total_findings"])
	}
	if _, incomplete := raw["incomplete"]; incomplete {
		t.Fatalf("complete export marked incomplete: %#v", raw)
	}
	findings := raw["findings"].([]any)
	item := findings[0].(map[string]any)
	if item["value"] != finding.Value || item["snippet"] == nil {
		t.Fatalf("raw export must keep evidence: %#v", item)
	}
	if item["fingerprint"] == "" || item["masked"] == "" {
		t.Fatalf("fingerprint/masked missing: %#v", item)
	}

	opts.Redact = true
	redacted, err := BuildFindingsJSON(opts)
	if err != nil {
		t.Fatalf("redacted json: %v", err)
	}
	var redactedRaw map[string]any
	if err := json.Unmarshal(redacted, &redactedRaw); err != nil {
		t.Fatalf("decode redacted json: %v", err)
	}
	if redactedRaw["redacted"] != true {
		t.Fatalf("redacted flag = %#v", redactedRaw["redacted"])
	}
	redactedItem := redactedRaw["findings"].([]any)[0].(map[string]any)
	if _, exists := redactedItem["value"]; exists {
		t.Fatalf("redacted export leaked raw value: %#v", redactedItem)
	}
	if _, exists := redactedItem["snippet"]; exists {
		t.Fatalf("redacted export leaked snippet: %#v", redactedItem)
	}
	if redactedItem["fingerprint"] != finding.Fingerprint {
		t.Fatalf("fingerprint must survive redaction: %#v", redactedItem)
	}

	// 扫描工具最多回 60 条；agent 用这 60 条导出时必须把「总数更多」写进文档。
	opts.Redact = false
	opts.TotalFindings = 5
	partial, err := BuildFindingsJSON(opts)
	if err != nil {
		t.Fatalf("partial json: %v", err)
	}
	var partialRaw map[string]any
	if err := json.Unmarshal(partial, &partialRaw); err != nil {
		t.Fatalf("decode partial json: %v", err)
	}
	if partialRaw["incomplete"] != true || partialRaw["total_findings"] != float64(5) {
		t.Fatalf("partial export must be marked: %#v", partialRaw)
	}
}

func TestBuildFindingsSARIFCarriesRulesLevelsAndFingerprints(t *testing.T) {
	high := exportFinding("sk_live_abcdef0123456789")
	high2 := exportFinding("sk_live_other_0123456789")
	low := exportFinding("13900000000")
	low.RuleID = "builtin:mobile"
	low.Category = "mobile"
	low.Title = "手机号码"
	low.Severity = "low"
	low.Fingerprint = findingFingerprint("builtin:mobile", "mobile", "pages/a.js", low.Value)

	data, err := BuildFindingsSARIF(FindingsExportOptions{
		AppID: "wx123", Findings: []Finding{high, high2, low}, Redact: true,
	})
	if err != nil {
		t.Fatalf("sarif: %v", err)
	}
	var document struct {
		Schema  string `json:"$schema"`
		Version string `json:"version"`
		Runs    []struct {
			Tool struct {
				Driver struct {
					Name  string `json:"name"`
					Rules []struct {
						ID                   string                `json:"id"`
						ShortDescription     struct{ Text string } `json:"shortDescription"`
						DefaultConfiguration map[string]string     `json:"defaultConfiguration"`
					} `json:"rules"`
				} `json:"driver"`
			} `json:"tool"`
			Results []struct {
				RuleID    string                `json:"ruleId"`
				Level     string                `json:"level"`
				Message   struct{ Text string } `json:"message"`
				Locations []struct {
					PhysicalLocation struct {
						ArtifactLocation struct {
							URI string `json:"uri"`
						} `json:"artifactLocation"`
						Region struct {
							StartLine   int `json:"startLine"`
							StartColumn int `json:"startColumn"`
						} `json:"region"`
					} `json:"physicalLocation"`
				} `json:"locations"`
				PartialFingerprints map[string]string `json:"partialFingerprints"`
				Properties          map[string]any    `json:"properties"`
			} `json:"results"`
			Properties map[string]any `json:"properties"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatalf("decode sarif: %v", err)
	}
	if document.Version != "2.1.0" || document.Schema != sarifSchema {
		t.Fatalf("sarif header = %q %q", document.Version, document.Schema)
	}
	if len(document.Runs) != 1 {
		t.Fatalf("runs = %d", len(document.Runs))
	}
	run := document.Runs[0]
	if run.Tool.Driver.Name != "WxTap" || len(run.Tool.Driver.Rules) != 2 {
		t.Fatalf("driver = %+v", run.Tool.Driver)
	}
	if run.Tool.Driver.Rules[0].ID != "builtin:mobile" || run.Tool.Driver.Rules[1].ID != "builtin:secret" {
		t.Fatalf("rules = %+v", run.Tool.Driver.Rules)
	}
	if run.Tool.Driver.Rules[1].DefaultConfiguration["level"] != "error" {
		t.Fatalf("rule level = %+v", run.Tool.Driver.Rules[1])
	}
	if len(run.Results) != 3 {
		t.Fatalf("results = %d", len(run.Results))
	}
	if run.Results[0].Level != "error" || run.Results[2].Level != "note" {
		t.Fatalf("levels = %q %q", run.Results[0].Level, run.Results[2].Level)
	}
	location := run.Results[0].Locations[0].PhysicalLocation
	if location.ArtifactLocation.URI != "pages/a.js" || location.Region.StartLine != 12 || location.Region.StartColumn != 3 {
		t.Fatalf("location = %+v", location)
	}
	if run.Results[0].PartialFingerprints["wxtapFingerprint/v1"] != high.Fingerprint {
		t.Fatalf("fingerprint = %+v", run.Results[0].PartialFingerprints)
	}
	if _, leaked := run.Results[0].Properties["evidence"]; leaked {
		t.Fatalf("redacted SARIF leaked evidence: %+v", run.Results[0].Properties)
	}
	if run.Results[0].Properties["masked"] == "" || run.Results[0].Properties["severity"] != "high" {
		t.Fatalf("properties = %+v", run.Results[0].Properties)
	}
}

func TestBuildFindingsExportRejectsUnknownFormatAndNamesFiles(t *testing.T) {
	if _, err := BuildFindingsExport("xml", FindingsExportOptions{}); err == nil {
		t.Fatal("unknown format must be rejected")
	}
	if got := FindingsExportFilename("wxabc", "SARIF"); got != "wxabc_findings.sarif" {
		t.Fatalf("filename = %q", got)
	}
	if got := FindingsExportFilename("", "json"); got != "wxtap_findings.json" {
		t.Fatalf("empty appid filename = %q", got)
	}
	if got := FindingsExportFilename(`a\b`, "json"); strings.ContainsAny(got, `\/`) {
		t.Fatalf("separator survived filename: %q", got)
	}
}
