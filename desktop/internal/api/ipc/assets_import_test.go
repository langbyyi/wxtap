package ipc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/langbyyi/wxtap/desktop/internal/assets"
)

// assets.import 的服务级回归：匹配、归档落盘与「清单属于别的 appid」拒绝。
func TestAssetsImportAttachesResultsAndPersistsArchive(t *testing.T) {
	codeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(codeDir, "app.js"), []byte(`var u = "https://api.example.com/v1/user";`), 0o644); err != nil {
		t.Fatal(err)
	}
	inventory, err := assets.Build(codeDir, nil, nil)
	if err != nil {
		t.Fatalf("build inventory: %v", err)
	}
	if inventory.Total == 0 {
		t.Fatal("fixture inventory is empty")
	}

	base := t.TempDir()
	store := NewConfigStore(base)
	service := NewAuditService(openAuditFixture(t), nil, store, nil, nil, nil)
	service.inventory = inventory
	service.builtAppID = "wx123"
	service.builtAt = time.Now().UTC()

	resultFile := filepath.Join(t.TempDir(), "httpx.jsonl")
	lines := `{"url":"https://api.example.com/v1/user?uid=1","status_code":200,"title":"用户中心","tech":["nginx"]}` + "\n" +
		`{"url":"https://api.example.com/other","status_code":404}` + "\n"
	if err := os.WriteFile(resultFile, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	payload, err := service.AssetsImport(AssetsImportParams{Path: resultFile, AppID: "wx123"})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if payload["ok"] != true {
		t.Fatalf("payload = %#v", payload)
	}
	summary, ok := payload["summary"].(assets.ImportSummary)
	if !ok {
		t.Fatalf("summary type = %T", payload["summary"])
	}
	if summary.Imported != 1 || summary.Matched != 1 || summary.Unmatched != 1 {
		t.Fatalf("summary = %+v", summary)
	}

	// 归档必须带上外部证据，重启恢复后才能继续用。
	raw, err := os.ReadFile(filepath.Join(base, "assets", "wx123.json"))
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	var archive struct {
		Inventory *assets.Inventory `json:"inventory"`
	}
	if err := json.Unmarshal(raw, &archive); err != nil || archive.Inventory == nil {
		t.Fatalf("decode archive: %v", err)
	}
	found := false
	for _, asset := range archive.Inventory.Items {
		if len(asset.External) > 0 {
			found = true
		}
	}
	if !found {
		t.Fatal("archive lost the imported external results")
	}

	// 清单属于 wx123 时，往别的 appid 导入必须被拒绝而不是串档。
	refused, err := service.AssetsImport(AssetsImportParams{Path: resultFile, AppID: "wx-other"})
	if err != nil {
		t.Fatalf("wrong appid: %v", err)
	}
	if refused["ok"] != false || refused["error"] == nil {
		t.Fatalf("wrong appid payload = %#v", refused)
	}
}

func TestAssetsImportRejectsMissingFileAndEmptyInventory(t *testing.T) {
	service := NewAuditService(openAuditFixture(t), nil, NewConfigStore(t.TempDir()), nil, nil, nil)
	payload, err := service.AssetsImport(AssetsImportParams{Path: filepath.Join(t.TempDir(), "missing.jsonl")})
	if err == nil {
		t.Fatalf("missing file must fail: %#v", payload)
	}
	payload, err = service.AssetsImport(AssetsImportParams{})
	if err != nil || payload["ok"] != false {
		t.Fatalf("empty path = %#v err=%v", payload, err)
	}
	payload, err = service.AssetsImport(AssetsImportParams{Path: writeTempResult(t)})
	if err != nil || payload["ok"] != false || payload["error"] != "请先构建资产清单" {
		t.Fatalf("no inventory = %#v err=%v", payload, err)
	}
}

func writeTempResult(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "results.jsonl")
	if err := os.WriteFile(path, []byte(`{"url":"https://api.example.com/v1/user","status_code":200}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}
