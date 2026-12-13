package mcp

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/langbyyi/wxtap/desktop/internal/extract"
)

// findingsExportMaxBytes bounds one tool result. Reports are meant to be saved;
// a multi-megabyte document would crowd out the context the export serves, so
// oversized requests are refused with the GUI path as the alternative.
const findingsExportMaxBytes = 4 << 20

// findingsExportTool renders findings the agent already received from
// scan_dir / miniapp_scan_sensitive as JSON or SARIF. It deliberately does not
// re-scan: the scan tools are async and capped, and re-running a large scan
// inside one tool call would block the session.
func (s *Server) findingsExportTool(req *request, raw json.RawMessage) *response {
	var input struct {
		Format        string               `json:"format"`
		Redact        *bool                `json:"redact"`
		AppID         string               `json:"appid"`
		Name          string               `json:"name"`
		Findings      []extract.Finding    `json:"findings"`
		Coverage      extract.ScanCoverage `json:"coverage"`
		TotalFindings int                  `json:"total_findings"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &input); err != nil {
			return ok(req, toolError("invalid findings_export arguments: "+err.Error()))
		}
	}
	format := strings.ToLower(strings.TrimSpace(input.Format))
	if format == "" {
		format = "json"
	}
	if len(input.Findings) == 0 && input.TotalFindings > 0 {
		return ok(req, toolError("findings array is empty; pass the findings returned by scan_dir or miniapp_scan_sensitive"))
	}
	redact := true
	if input.Redact != nil {
		redact = *input.Redact
	}
	data, err := extract.BuildFindingsExport(format, extract.FindingsExportOptions{
		AppID:         input.AppID,
		Name:          input.Name,
		ToolVersion:   s.deps.Version,
		Coverage:      input.Coverage,
		Findings:      input.Findings,
		TotalFindings: input.TotalFindings,
		Redact:        redact,
	})
	if err != nil {
		return ok(req, toolError(err.Error()))
	}
	if len(data) > findingsExportMaxBytes {
		return ok(req, toolError(fmt.Sprintf(
			"document is %d bytes, over the %d-byte tool limit; export large reports from the GUI",
			len(data), findingsExportMaxBytes)))
	}
	return ok(req, map[string]any{"content": []map[string]any{{"type": "text", "text": string(data)}}})
}
