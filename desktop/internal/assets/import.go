package assets

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

// ImportSummary reports what an external result file actually contributed.
// Matched counts records, not assets: one scanner hit can attach to the GET
// and POST variants of the same endpoint. Nothing is silently dropped — every
// record lands in exactly one of Imported / Duplicates / Unmatched / Invalid /
// Truncated.
type ImportSummary struct {
	Tool          string         `json:"tool"`
	Records       int            `json:"records"`
	Imported      int            `json:"imported"`
	Matched       int            `json:"matched"`
	Unmatched     int            `json:"unmatched"`
	Invalid       int            `json:"invalid"`
	Duplicates    int            `json:"duplicates"`
	Truncated     int            `json:"truncated"`
	ByTool        map[string]int `json:"byTool,omitempty"`
	UnmatchedURLs []string       `json:"unmatchedUrls,omitempty"`
}

// maxExternalPerAsset bounds imported evidence per asset. A burst of nuclei
// matches on one URL must not turn the inventory (and its JSON export) into an
// unbounded document.
const maxExternalPerAsset = 20

// maxUnmatchedSamples bounds the URLs echoed back for triage.
const maxUnmatchedSamples = 20

// ImportResults attaches httpx / nuclei records to inventory assets by
// method-agnostic URL identity. Input may be JSONL (one object per line), a
// JSON array, or concatenated JSON objects. Unknown record shapes are counted
// as invalid instead of aborting the file.
func ImportResults(inv *Inventory, data []byte) (ImportSummary, error) {
	summary := ImportSummary{Tool: "unknown", ByTool: map[string]int{}}
	if inv == nil {
		return summary, fmt.Errorf("没有可导入的资产清单，请先构建")
	}
	records, invalidLines, err := decodeImportRecords(data)
	summary.Invalid += invalidLines
	if err != nil {
		return summary, err
	}
	if len(records) == 0 {
		return summary, fmt.Errorf("未识别到 JSON 记录（支持 httpx / nuclei 的 JSON 或 JSONL）")
	}

	index := make(map[string][]*Asset, len(inv.Items))
	for i := range inv.Items {
		asset := &inv.Items[i]
		key, ok := MatchKey(asset.URL)
		if !ok {
			continue
		}
		index[key] = append(index[key], asset)
	}

	now := time.Now().UTC()
	seen := map[string]bool{}
	for _, raw := range records {
		summary.Records++
		result, tool, rawURL, ok := interpretImportRecord(raw, now)
		if !ok {
			summary.Invalid++
			continue
		}
		summary.ByTool[tool]++
		if len(summary.ByTool) == 1 {
			summary.Tool = tool
		} else {
			summary.Tool = "mixed"
		}
		key, keyOK := MatchKey(rawURL)
		if !keyOK {
			summary.Invalid++
			continue
		}
		targets := index[key]
		if len(targets) == 0 {
			summary.Unmatched++
			if len(summary.UnmatchedURLs) < maxUnmatchedSamples {
				// 回给 agent 的是去查询值的展示形；原始 URL 只留在已匹配的
				// matchedAt 里（本地清单，不出 MCP 回包）。
				summary.UnmatchedURLs = append(summary.UnmatchedURLs, DisplayURL(rawURL))
			}
			continue
		}
		summary.Matched++
		dedupeKey := tool + "\x00" + key + "\x00" + result.TemplateID + "\x00" + result.MatchedAt + "\x00" + fmt.Sprint(result.Status) + "\x00" + result.Title
		if seen[dedupeKey] {
			summary.Duplicates++
			continue
		}
		seen[dedupeKey] = true
		stored := false
		duplicate := false
		for _, asset := range targets {
			if hasExternal(*asset, result) {
				duplicate = true
				continue
			}
			if len(asset.External) >= maxExternalPerAsset {
				continue
			}
			asset.External = append(asset.External, result)
			stored = true
		}
		switch {
		case stored:
			summary.Imported++
		case duplicate:
			summary.Duplicates++
		default:
			summary.Truncated++
		}
	}
	return summary, nil
}

// hasExternal reports whether the same evidence is already attached, so a
// repeated import does not duplicate rows.
func hasExternal(asset Asset, result ExternalResult) bool {
	for _, existing := range asset.External {
		if existing.Tool == result.Tool &&
			existing.Status == result.Status &&
			existing.Title == result.Title &&
			existing.TemplateID == result.TemplateID &&
			existing.MatchedAt == result.MatchedAt {
			return true
		}
	}
	return false
}

// decodeImportRecords accepts JSONL, arrays and concatenated objects. A
// malformed line never discards the rest of the file: the stream decoder is
// tried first, then lines are parsed independently.
func decodeImportRecords(data []byte) ([]json.RawMessage, int, error) {
	records := make([]json.RawMessage, 0, 32)
	invalid := 0
	dec := json.NewDecoder(bytes.NewReader(data))
	streamOK := true
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			if err != io.EOF {
				streamOK = false
			}
			break
		}
		expanded, bad := expandImportValue(raw)
		records = append(records, expanded...)
		invalid += bad
	}
	if streamOK {
		return records, invalid, nil
	}

	records = records[:0]
	invalid = 0
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		var raw json.RawMessage
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			invalid++
			continue
		}
		expanded, bad := expandImportValue(raw)
		records = append(records, expanded...)
		invalid += bad
	}
	return records, invalid, nil
}

func expandImportValue(raw json.RawMessage) ([]json.RawMessage, int) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, 1
	}
	if trimmed[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, 1
		}
		return items, 0
	}
	if trimmed[0] != '{' {
		return nil, 1
	}
	return []json.RawMessage{raw}, 0
}

// interpretImportRecord maps one httpx or nuclei object onto ExternalResult.
// The returned rawURL is the scanner's own URL (query values preserved) used
// for matching and for the unmatched list.
func interpretImportRecord(raw json.RawMessage, now time.Time) (ExternalResult, string, string, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return ExternalResult{}, "", "", false
	}
	templateID := firstString(fields, "template-id", "templateID", "template_id")
	matchedAt := firstString(fields, "matched-at", "matched_at", "matched")
	httpURL := firstString(fields, "url", "input")
	tool := ""
	switch {
	case templateID != "" || matchedAt != "":
		tool = "nuclei"
	case httpURL != "":
		tool = "httpx"
	default:
		return ExternalResult{}, "", "", false
	}
	if tool == "nuclei" && matchedAt == "" {
		matchedAt = firstString(fields, "host")
	}
	rawURL := matchedAt
	if rawURL == "" {
		rawURL = httpURL
	}
	if rawURL == "" {
		return ExternalResult{}, "", "", false
	}
	result := ExternalResult{
		Tool:       tool,
		MatchedAt:  rawURL,
		ImportedAt: now,
	}
	switch tool {
	case "nuclei":
		result.TemplateID = templateID
		if infoRaw, ok := fields["info"]; ok {
			var info struct {
				Name     string `json:"name"`
				Severity string `json:"severity"`
			}
			_ = json.Unmarshal(infoRaw, &info)
			result.Name = info.Name
			result.Severity = strings.ToLower(info.Severity)
		}
	case "httpx":
		result.Status = firstInt(fields, "status_code", "status-code", "status")
		result.Title = firstString(fields, "title", "page_title")
		result.Tech = firstStrings(fields, "tech", "technologies")
	}
	return result, tool, rawURL, true
}

func firstString(fields map[string]json.RawMessage, keys ...string) string {
	for _, key := range keys {
		raw, ok := fields[key]
		if !ok {
			continue
		}
		var value string
		if err := json.Unmarshal(raw, &value); err == nil && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func firstInt(fields map[string]json.RawMessage, keys ...string) int {
	for _, key := range keys {
		raw, ok := fields[key]
		if !ok {
			continue
		}
		var value int
		if err := json.Unmarshal(raw, &value); err == nil {
			return value
		}
	}
	return 0
}

func firstStrings(fields map[string]json.RawMessage, keys ...string) []string {
	for _, key := range keys {
		raw, ok := fields[key]
		if !ok {
			continue
		}
		var values []string
		if err := json.Unmarshal(raw, &values); err == nil {
			return values
		}
	}
	return nil
}

// MergeExternal carries imported evidence from a previous inventory into a
// freshly rebuilt one. Assets keep their stable ID across builds, so matching
// by ID preserves results without re-importing the scanner output.
func MergeExternal(dst, src *Inventory) int {
	if dst == nil || src == nil {
		return 0
	}
	byID := make(map[string][]ExternalResult, len(src.Items))
	for _, asset := range src.Items {
		if len(asset.External) > 0 {
			byID[asset.ID] = asset.External
		}
	}
	copied := 0
	for i := range dst.Items {
		external, ok := byID[dst.Items[i].ID]
		if !ok {
			continue
		}
		dst.Items[i].External = append([]ExternalResult(nil), external...)
		copied += len(external)
	}
	return copied
}
