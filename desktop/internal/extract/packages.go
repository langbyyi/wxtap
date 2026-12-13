package extract

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type unpackedPackage struct {
	sourcePath string
	root       string
	priority   int
}

func packagePriority(root string) int {
	if fileExists(filepath.Join(root, "app-config.json")) || fileExists(filepath.Join(root, "app.json")) {
		return 2
	}
	if fileExists(filepath.Join(root, "app-wxss.js")) || fileExists(filepath.Join(root, "page-frame.html")) {
		return 1
	}
	return 0
}

// DecompilePackages restores every package for one app into a staging tree and
// only replaces outDir after all packages have succeeded.
func DecompilePackages(packagePaths []string, outDir, appID string) ([]string, error) {
	if len(packagePaths) == 0 {
		return nil, fmt.Errorf("no wxapkg packages supplied")
	}
	if outDir == "" {
		return nil, fmt.Errorf("output directory is required")
	}
	parent := filepath.Dir(outDir)
	if err := os.MkdirAll(parent, 0o750); err != nil {
		return nil, err
	}
	workDir, err := os.MkdirTemp(parent, ".wxtap-decompile-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	stagedRoot := filepath.Join(workDir, "staged")
	if err := os.MkdirAll(stagedRoot, 0o750); err != nil {
		return nil, err
	}

	packages := make([]unpackedPackage, 0, len(packagePaths))
	for i, packagePath := range packagePaths {
		packageRoot := filepath.Join(workDir, fmt.Sprintf("package-%04d", i))
		if _, err := extractWxapkgRaw(packagePath, packageRoot, appID); err != nil {
			return nil, fmt.Errorf("decompile %s: %w", filepath.Base(packagePath), err)
		}
		packages = append(packages, unpackedPackage{
			sourcePath: packagePath,
			root:       packageRoot,
			priority:   packagePriority(packageRoot),
		})
	}
	// Process the main package before subpackages so root app-config.json,
	// app-service.js, app-wxss.js, and shared $gwx helpers land first regardless
	// of filesystem scan order.
	sort.SliceStable(packages, func(i, j int) bool {
		return packages[i].priority > packages[j].priority
	})

	for _, pkg := range packages {
		if len(packages) > 1 {
			// Best-effort per-package split before merging; cross-package WXML/WXSS
			// dependencies that fail in isolation are resolved on the merged pass below.
			_, _ = RestoreSourceTree(pkg.root)
		}
		if err := mergeTree(pkg.root, stagedRoot); err != nil {
			return nil, fmt.Errorf("merge %s: %w", filepath.Base(pkg.sourcePath), err)
		}
	}
	// Run the authoritative pass on the merged tree so subpackage webview chunks
	// that reference main-package $gwx / common stylesheets resolve cleanly.
	if _, err := RestoreSourceTree(stagedRoot); err != nil {
		return nil, err
	}
	// 页面→文件索引随树一起换入 outDir；生成失败不拦反编译——索引是增益，
	// 不是产物本身。
	_ = writePageIndex(stagedRoot)
	files, err := treeFiles(stagedRoot, outDir)
	if err != nil {
		return nil, err
	}
	if err := replaceDirectory(stagedRoot, outDir); err != nil {
		return nil, err
	}
	return files, nil
}

func isCollidingBundleBase(lowerBase string) bool {
	if strings.HasSuffix(lowerBase, ".webview.js") {
		return true
	}
	switch lowerBase {
	case "app-service.js", "app-wxss.js", "page-frame.html", "page-frame.js", "pageframe.js":
		return true
	default:
		return false
	}
}

func uniqueBundleTarget(target string) string {
	dir := filepath.Dir(target)
	base := filepath.Base(target)
	lower := strings.ToLower(base)
	prefix, suffix := base, ""
	if strings.HasSuffix(lower, ".webview.js") {
		prefix = base[:len(base)-len(".webview.js")]
		suffix = ".webview.js"
	} else if ext := filepath.Ext(base); ext != "" {
		prefix = base[:len(base)-len(ext)]
		suffix = ext
	}
	for index := 1; ; index++ {
		candidate := filepath.Join(dir, fmt.Sprintf("%s.sub%d%s", prefix, index, suffix))
		if _, err := os.Stat(candidate); os.IsNotExist(err) {
			return candidate
		}
	}
}

func mergeTree(sourceRoot, targetRoot string) error {
	return filepath.WalkDir(sourceRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(sourceRoot, path)
		if err != nil {
			return err
		}
		target, err := safeChildPath(targetRoot, rel)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		// Preserve the richer main-package app-config.json / app.json if a later
		// subpackage carries a smaller stub.
		if relSlash == "app-config.json" || relSlash == "app.json" {
			if existing, statErr := os.Stat(target); statErr == nil && existing.Size() > int64(len(data)) {
				return nil
			}
		} else if isCollidingBundleBase(strings.ToLower(filepath.Base(relSlash))) {
			if _, statErr := os.Stat(target); statErr == nil {
				target = uniqueBundleTarget(target)
			}
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
}

func treeFiles(root, finalRoot string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files = append(files, filepath.Join(finalRoot, rel))
		return nil
	})
	return files, err
}

func replaceDirectory(staged, target string) error {
	info, err := os.Stat(target)
	if os.IsNotExist(err) {
		return os.Rename(staged, target)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("output path is not a directory: %s", target)
	}

	backup, err := os.MkdirTemp(filepath.Dir(target), ".wxtap-backup-*")
	if err != nil {
		return err
	}
	if err := os.Remove(backup); err != nil {
		return err
	}
	if err := os.Rename(target, backup); err != nil {
		return err
	}
	if err := os.Rename(staged, target); err != nil {
		_ = os.Rename(backup, target)
		return err
	}
	_ = os.RemoveAll(backup)
	return nil
}
