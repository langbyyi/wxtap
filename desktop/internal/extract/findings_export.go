package extract

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// FindingsExportOptions is one export request. Findings are exported as the
// scanner produced them; Redact clears the raw evidence and snippet so the
// document can leave the machine, while Masked stays for reference.
type FindingsExportOptions struct {
	AppID       string
	Name        string
	ToolVersion string
	Coverage    ScanCoverage
	Findings    []Finding
	// TotalFindings is the number of findings the scan actually produced. When
	// it is larger than len(Findings) (an agent exporting the capped MCP view),
	// the document is marked incomplete instead of passing a partial report off
	// as the whole scan.
	TotalFindings int
	Redact        bool
	GeneratedAt   time.Time
}

const findingsExportFormatVersion = 1

// exportedFinding is the JSON shape of one finding. Value and snippet are
// omitted when redacted; the stable Fingerprint always survives so baseline
// comparison still works on a redacted document.
type exportedFinding struct {
	ID          string   `json:"id"`
	Fingerprint string   `json:"fingerprint"`
	RuleID      string   `json:"rule_id"`
	Category    string   `json:"category"`
	Title       string   `json:"title"`
	Severity    string   `json:"severity"`
	Confidence  string   `json:"confidence"`
	Value       string   `json:"value,omitempty"`
	Masked      string   `json:"masked"`
	File        string   `json:"file"`
	Line        int      `json:"line"`
	Column      int      `json:"column"`
	Snippet     string   `json:"snippet,omitempty"`
	Privilege   string   `json:"privilege,omitempty"`
	Note        string   `json:"note,omitempty"`
	Tags        []string `json:"tags,omitempty"`
}

type findingsExportDocument struct {
	Tool          string            `json:"tool"`
	Format        string            `json:"format"`
	Version       int               `json:"version"`
	ToolVersion   string            `json:"tool_version,omitempty"`
	GeneratedAt   string            `json:"generated_at"`
	AppID         string            `json:"appid,omitempty"`
	Name          string            `json:"name,omitempty"`
	Redacted      bool              `json:"redacted"`
	TotalFindings int               `json:"total_findings"`
	Incomplete    bool              `json:"incomplete,omitempty"`
	Coverage      ScanCoverage      `json:"coverage"`
	Findings      []exportedFinding `json:"findings"`
}

// BuildFindingsExport renders one scan result as a JSON or SARIF document.
// Unknown formats are rejected instead of silently falling back to JSON: a file
// named .sarif must contain SARIF.
func BuildFindingsExport(format string, opts FindingsExportOptions) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "json":
		return BuildFindingsJSON(opts)
	case "sarif":
		return BuildFindingsSARIF(opts)
	default:
		return nil, fmt.Errorf("不支持的导出格式 %q（可选 json / sarif）", format)
	}
}

// FindingsExportFilename is the default save name for one export.
func FindingsExportFilename(appid, format string) string {
	base := strings.TrimSpace(appid)
	if base == "" {
		base = "wxtap"
	}
	base = strings.NewReplacer(`\`, "_", "/", "_").Replace(base)
	return base + "_findings." + strings.ToLower(strings.TrimSpace(format))
}

func exportGeneratedAt(at time.Time) string {
	if at.IsZero() {
		at = time.Now()
	}
	return at.UTC().Format(time.RFC3339)
}

func exportTotals(opts FindingsExportOptions) (int, bool) {
	total := opts.TotalFindings
	if total < len(opts.Findings) {
		total = len(opts.Findings)
	}
	return total, total > len(opts.Findings)
}

func exportedFindings(findings []Finding, redact bool) []exportedFinding {
	out := make([]exportedFinding, 0, len(findings))
	for _, finding := range findings {
		item := exportedFinding{
			ID:          finding.ID,
			Fingerprint: finding.Fingerprint,
			RuleID:      finding.RuleID,
			Category:    finding.Category,
			Title:       finding.Title,
			Severity:    finding.Severity,
			Confidence:  finding.Confidence,
			Masked:      finding.Masked,
			File:        finding.File,
			Line:        finding.Line,
			Column:      finding.Column,
			Privilege:   finding.Privilege,
			Note:        finding.Note,
			Tags:        finding.Tags,
		}
		if !redact {
			item.Value = finding.Value
			item.Snippet = finding.Snippet
		}
		out = append(out, item)
	}
	return out
}

// BuildFindingsJSON renders the scan result as a self-describing document. The
// envelope keeps appid/coverage/fingerprints together so a report can be
// compared across versions without extra context.
func BuildFindingsJSON(opts FindingsExportOptions) ([]byte, error) {
	total, incomplete := exportTotals(opts)
	document := findingsExportDocument{
		Tool:          "WxTap",
		Format:        "wxtap-findings",
		Version:       findingsExportFormatVersion,
		ToolVersion:   opts.ToolVersion,
		GeneratedAt:   exportGeneratedAt(opts.GeneratedAt),
		AppID:         opts.AppID,
		Name:          opts.Name,
		Redacted:      opts.Redact,
		TotalFindings: total,
		Incomplete:    incomplete,
		Coverage:      opts.Coverage,
		Findings:      exportedFindings(opts.Findings, opts.Redact),
	}
	data, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("生成 findings JSON 失败: %w", err)
	}
	return append(data, '\n'), nil
}

const sarifSchema = "https://json.schemastore.org/sarif-2.1.0.json"

type sarifLog struct {
	Schema  string     `json:"$schema"`
	Version string     `json:"version"`
	Runs    []sarifRun `json:"runs"`
}

type sarifRun struct {
	Tool       sarifTool      `json:"tool"`
	Results    []sarifResult  `json:"results"`
	Properties map[string]any `json:"properties,omitempty"`
}

type sarifTool struct {
	Driver sarifDriver `json:"driver"`
}

type sarifDriver struct {
	Name           string      `json:"name"`
	Version        string      `json:"version,omitempty"`
	InformationURI string      `json:"informationUri,omitempty"`
	Rules          []sarifRule `json:"rules"`
}

type sarifRule struct {
	ID                   string            `json:"id"`
	Name                 string            `json:"name,omitempty"`
	ShortDescription     sarifMessage      `json:"shortDescription"`
	DefaultConfiguration map[string]string `json:"defaultConfiguration"`
	Properties           map[string]any    `json:"properties,omitempty"`
}

type sarifMessage struct {
	Text string `json:"text"`
}

type sarifResult struct {
	RuleID              string            `json:"ruleId"`
	Level               string            `json:"level"`
	Message             sarifMessage      `json:"message"`
	Locations           []sarifLocation   `json:"locations"`
	PartialFingerprints map[string]string `json:"partialFingerprints"`
	Properties          map[string]any    `json:"properties,omitempty"`
}

type sarifLocation struct {
	PhysicalLocation sarifPhysicalLocation `json:"physicalLocation"`
}

type sarifPhysicalLocation struct {
	ArtifactLocation sarifArtifactLocation `json:"artifactLocation"`
	Region           sarifRegion           `json:"region"`
}

type sarifArtifactLocation struct {
	URI string `json:"uri"`
}

type sarifRegion struct {
	StartLine   int `json:"startLine"`
	StartColumn int `json:"startColumn"`
}

// sarifLevel maps the scanner's impact/confidence vocabulary onto SARIF's
// three levels. Severity is "if true, how bad", which is exactly what SARIF's
// error/warning/note is for.
func sarifLevel(severity string) string {
	switch strings.ToLower(severity) {
	case "critical", "high":
		return "error"
	case "medium":
		return "warning"
	default:
		return "note"
	}
}

func sarifRuleIDOf(finding Finding) string {
	if finding.RuleID != "" {
		return finding.RuleID
	}
	return "custom:" + finding.Category
}

// BuildFindingsSARIF renders SARIF 2.1.0 with one rule per distinct rule id and
// one result per occurrence. partialFingerprints carries the stable fingerprint
// so a consumer can diff two versions without matching line numbers.
func BuildFindingsSARIF(opts FindingsExportOptions) ([]byte, error) {
	rulesByID := make(map[string]sarifRule)
	ruleIDs := make([]string, 0)
	results := make([]sarifResult, 0, len(opts.Findings))

	for _, finding := range opts.Findings {
		ruleID := sarifRuleIDOf(finding)
		if _, ok := rulesByID[ruleID]; !ok {
			rulesByID[ruleID] = sarifRule{
				ID:               ruleID,
				Name:             finding.Category,
				ShortDescription: sarifMessage{Text: finding.Title},
				DefaultConfiguration: map[string]string{
					"level": sarifLevel(finding.Severity),
				},
				Properties: map[string]any{
					"category": finding.Category,
					"severity": finding.Severity,
					"tags":     finding.Tags,
				},
			}
			ruleIDs = append(ruleIDs, ruleID)
		}

		message := finding.Title
		if finding.Category != "" {
			message += "（" + finding.Category
			if finding.Confidence != "" {
				message += "，置信度 " + finding.Confidence
			}
			message += "）"
		}
		properties := map[string]any{
			"category":   finding.Category,
			"severity":   finding.Severity,
			"confidence": finding.Confidence,
			"masked":     finding.Masked,
		}
		if finding.Privilege != "" {
			properties["privilege"] = finding.Privilege
		}
		if finding.Note != "" {
			properties["note"] = finding.Note
		}
		if len(finding.Tags) > 0 {
			properties["tags"] = finding.Tags
		}
		if !opts.Redact {
			if finding.Value != "" {
				properties["evidence"] = finding.Value
			}
			if finding.Snippet != "" {
				properties["snippet"] = finding.Snippet
			}
		}

		line := finding.Line
		if line < 1 {
			line = 1
		}
		column := finding.Column
		if column < 1 {
			column = 1
		}
		results = append(results, sarifResult{
			RuleID:  ruleID,
			Level:   sarifLevel(finding.Severity),
			Message: sarifMessage{Text: message},
			Locations: []sarifLocation{{
				PhysicalLocation: sarifPhysicalLocation{
					ArtifactLocation: sarifArtifactLocation{URI: strings.ReplaceAll(finding.File, `\`, "/")},
					Region:           sarifRegion{StartLine: line, StartColumn: column},
				},
			}},
			PartialFingerprints: map[string]string{"wxtapFingerprint/v1": finding.Fingerprint},
			Properties:          properties,
		})
	}

	sort.Strings(ruleIDs)
	rules := make([]sarifRule, 0, len(ruleIDs))
	for _, id := range ruleIDs {
		rules = append(rules, rulesByID[id])
	}

	runProperties := map[string]any{
		"redacted": opts.Redact,
		"coverage": opts.Coverage,
	}
	total, incomplete := exportTotals(opts)
	runProperties["total_findings"] = total
	if incomplete {
		runProperties["incomplete"] = true
	}
	if opts.AppID != "" {
		runProperties["appid"] = opts.AppID
	}
	if opts.Name != "" {
		runProperties["name"] = opts.Name
	}

	document := sarifLog{
		Schema:  sarifSchema,
		Version: "2.1.0",
		Runs: []sarifRun{{
			Tool: sarifTool{Driver: sarifDriver{
				Name:           "WxTap",
				Version:        opts.ToolVersion,
				InformationURI: "https://github.com/langbyyi/wxtap",
				Rules:          rules,
			}},
			Results:    results,
			Properties: runProperties,
		}},
	}
	data, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("生成 findings SARIF 失败: %w", err)
	}
	return append(data, '\n'), nil
}
