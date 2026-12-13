package assets

import (
	"strings"
	"testing"
)

func importFixture() *Inventory {
	return newInventory([]Asset{
		{ID: "a1", Kind: KindAPI, URL: "https://api.example.com/v1/user?uid", Host: "api.example.com", Path: "/v1/user", Method: "GET"},
		{ID: "a2", Kind: KindAPI, URL: "https://api.example.com/v1/user?uid", Host: "api.example.com", Path: "/v1/user", Method: "POST"},
		{ID: "a3", Kind: KindWS, URL: "wss://ws.example.com/conn", Host: "ws.example.com", Path: "/conn", Method: "GET"},
	})
}

func TestImportHTTPXAttachesStatusTitleAndTech(t *testing.T) {
	inventory := importFixture()
	data := strings.Join([]string{
		`{"url":"https://api.example.com/v1/user?uid=1001","status_code":200,"title":"用户中心","tech":["nginx","vue"]}`,
		`{"url":"https://api.example.com/v1/missing?token=secret","status_code":404}`,
		`this is not json`,
	}, "\n")

	summary, err := ImportResults(inventory, []byte(data))
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if summary.Tool != "httpx" || summary.Records != 2 || summary.Imported != 1 || summary.Matched != 1 {
		t.Fatalf("summary = %+v", summary)
	}
	if summary.Unmatched != 1 || summary.Invalid != 1 || summary.Duplicates != 0 {
		t.Fatalf("summary = %+v", summary)
	}
	// One scanner hit attaches to both method variants of the same endpoint.
	for _, id := range []string{"a1", "a2"} {
		asset := findImportAsset(t, inventory, id)
		if len(asset.External) != 1 {
			t.Fatalf("%s external = %+v", id, asset.External)
		}
		external := asset.External[0]
		if external.Tool != "httpx" || external.Status != 200 || external.Title != "用户中心" || len(external.Tech) != 2 {
			t.Fatalf("%s external = %+v", id, external)
		}
	}
	if len(summary.UnmatchedURLs) != 1 || summary.UnmatchedURLs[0] != "https://api.example.com/v1/missing?token" {
		t.Fatalf("unmatched samples = %+v", summary.UnmatchedURLs)
	}

	// 重复导入幂等：同一条证据不再追加。
	again, err := ImportResults(inventory, []byte(`{"url":"https://api.example.com/v1/user?uid=1001","status_code":200,"title":"用户中心","tech":["nginx","vue"]}`))
	if err != nil {
		t.Fatalf("re-import: %v", err)
	}
	if again.Imported != 0 || again.Duplicates != 1 {
		t.Fatalf("repeat import = %+v", again)
	}
}

func TestImportNucleiCarriesTemplateAndSeverity(t *testing.T) {
	inventory := importFixture()
	line := `{"template-id":"exposed-panel","info":{"name":"Exposed admin panel","severity":"high"},"matched-at":"https://api.example.com/v1/user?id=1","host":"api.example.com"}`
	summary, err := ImportResults(inventory, []byte(line))
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if summary.Tool != "nuclei" || summary.Imported != 1 {
		t.Fatalf("summary = %+v", summary)
	}
	external := findImportAsset(t, inventory, "a1").External[0]
	if external.Tool != "nuclei" || external.TemplateID != "exposed-panel" || external.Severity != "high" || external.Name != "Exposed admin panel" {
		t.Fatalf("external = %+v", external)
	}
}

func TestImportAcceptsJSONArrayAndCapsPerAsset(t *testing.T) {
	inventory := importFixture()
	var lines []string
	for i := 0; i < maxExternalPerAsset+3; i++ {
		lines = append(lines, `{"template-id":"t`+string(rune('a'+i))+`","info":{"severity":"low"},"matched-at":"https://api.example.com/v1/user"}`)
	}
	summary, err := ImportResults(inventory, []byte("["+strings.Join(lines, ",")+"]"))
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if summary.Imported != maxExternalPerAsset || summary.Truncated != 3 {
		t.Fatalf("summary = %+v", summary)
	}
	if got := len(findImportAsset(t, inventory, "a1").External); got != maxExternalPerAsset {
		t.Fatalf("external entries = %d, want %d", got, maxExternalPerAsset)
	}
}

func TestImportRejectsEmptyAndInvalidFiles(t *testing.T) {
	inventory := importFixture()
	if _, err := ImportResults(inventory, []byte("not json\n")); err == nil {
		t.Fatal("a file with no decodable record must fail")
	}
	if _, err := ImportResults(nil, []byte(`{"url":"https://x/y"}`)); err == nil {
		t.Fatal("a missing inventory must fail")
	}
}

func TestMergeExternalSurvivesRebuild(t *testing.T) {
	previous := importFixture()
	if _, err := ImportResults(previous, []byte(`{"url":"https://api.example.com/v1/user","status_code":200}`)); err != nil {
		t.Fatalf("import: %v", err)
	}
	rebuilt := importFixture()
	if copied := MergeExternal(rebuilt, previous); copied == 0 {
		t.Fatal("merge copied nothing")
	}
	if got := len(findImportAsset(t, rebuilt, "a1").External); got != 1 {
		t.Fatalf("rebuilt external = %d, want 1", got)
	}
}

func findImportAsset(t *testing.T, inventory *Inventory, id string) Asset {
	t.Helper()
	for _, asset := range inventory.Items {
		if asset.ID == id {
			return asset
		}
	}
	t.Fatalf("asset %s not found", id)
	return Asset{}
}
