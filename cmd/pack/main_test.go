package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func repoManifestPath(t *testing.T) string {
	t.Helper()
	path := filepath.Join("..", "..", "manifest.json")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("stat repo manifest: %v", err)
	}
	return path
}

func stageFakeTarget(t *testing.T, stagingDir string, target targetPlatform, withLibs bool) {
	t.Helper()
	dir := filepath.Join(stagingDir, target.DirName())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	command := "media-plugin-ffmpeg"
	if target.OS == "windows" {
		command += ".exe"
	}
	if err := os.WriteFile(filepath.Join(dir, command), []byte("fake-binary-"+target.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	if !withLibs {
		return
	}
	for _, lib := range requiredRuntimeLibs[target.OS] {
		if err := os.WriteFile(filepath.Join(dir, lib), []byte("lib-"+lib), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if target.OS == "linux" {
		if err := os.WriteFile(filepath.Join(dir, "libx264.so.163"), []byte("lib-x264"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name := range metadataFiles {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("notice-"+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPackageWindowsAndAssets(t *testing.T) {
	base, _, err := loadBaseManifest(repoManifestPath(t))
	if err != nil {
		t.Fatalf("load base manifest: %v", err)
	}
	tmp := t.TempDir()
	staging := filepath.Join(tmp, "staging")
	dist := filepath.Join(tmp, "dist")
	target := targetPlatform{OS: "windows", Arch: "amd64"}
	stageFakeTarget(t, staging, target, true)

	if err := run("stage", repoManifestPath(t), staging, dist, target.String()); err != nil {
		t.Fatalf("stage: %v", err)
	}
	if err := run("package", repoManifestPath(t), staging, dist, target.String()); err != nil {
		t.Fatalf("package: %v", err)
	}

	zipPath := filepath.Join(dist, target.ZipFileName(base.ID, base.Version))
	firstDigest := sha256File(t, zipPath)

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	entries := map[string]*zip.File{}
	for _, f := range zr.File {
		entries[f.Name] = f
	}
	for _, want := range []string{"manifest.json", "icon.png", "media-plugin-ffmpeg.exe", "avcodec-61.dll", "swscale-8.dll"} {
		if _, ok := entries[want]; !ok {
			t.Fatalf("zip missing entry %q", want)
		}
	}
	if entries["manifest.json"].Mode().Perm()&0o111 != 0 {
		t.Fatalf("manifest.json must not be executable")
	}
	if entries["media-plugin-ffmpeg.exe"].Mode().Perm()&0o111 == 0 {
		t.Fatalf("runtime command must carry executable permission bits")
	}

	manifest := readZipJSON(t, entries["manifest.json"])
	compat := manifest["compatibility"].(map[string]any)
	if got := toStringList(compat["os"]); len(got) != 1 || got[0] != "windows" {
		t.Fatalf("compatibility.os = %v, want [windows]", got)
	}
	runtimeMap := manifest["runtime"].(map[string]any)
	if runtimeMap["command"] != "media-plugin-ffmpeg.exe" {
		t.Fatalf("runtime.command = %v", runtimeMap["command"])
	}
	required := toStringList(runtimeMap["required_files"])
	if len(required) == 0 || required[0] != "media-plugin-ffmpeg.exe" {
		t.Fatalf("required_files = %v", required)
	}
	for _, lib := range requiredRuntimeLibs["windows"] {
		if !contains(required, lib) {
			t.Fatalf("required_files missing %q: %v", lib, required)
		}
	}
	for name := range metadataFiles {
		if _, ok := entries[name]; !ok {
			t.Fatalf("zip missing metadata file %q", name)
		}
		if contains(required, name) {
			t.Fatalf("required_files must not list metadata file %q", name)
		}
	}
	if err := zr.Close(); err != nil {
		t.Fatal(err)
	}

	// Deterministic output: repackaging must produce identical bytes.
	if err := run("package", repoManifestPath(t), staging, dist, target.String()); err != nil {
		t.Fatalf("package again: %v", err)
	}
	if secondDigest := sha256File(t, zipPath); secondDigest != firstDigest {
		t.Fatalf("zip is not deterministic: %s != %s", firstDigest, secondDigest)
	}

	if err := run("assets", repoManifestPath(t), staging, dist, target.String()); err != nil {
		t.Fatalf("assets: %v", err)
	}
	var doc releaseAssetsDoc
	raw, err := os.ReadFile(filepath.Join(dist, "release-assets.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.SchemaVersion != 1 || len(doc.Artifacts) != 1 {
		t.Fatalf("unexpected release-assets.json: %s", raw)
	}
	artifact := doc.Artifacts[0]
	if artifact.File != target.ZipFileName(base.ID, base.Version) || artifact.OS != "windows" || artifact.Arch != "amd64" {
		t.Fatalf("unexpected artifact entry: %+v", artifact)
	}
	if artifact.MinServiceVersion != base.Compatibility.MinServiceVersion || artifact.MaxServiceVersion != "" {
		t.Fatalf("unexpected version range: %+v", artifact)
	}
}

func TestPackageLinuxManifestAndPermissions(t *testing.T) {
	base, _, err := loadBaseManifest(repoManifestPath(t))
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	staging := filepath.Join(tmp, "staging")
	dist := filepath.Join(tmp, "dist")
	target := targetPlatform{OS: "linux", Arch: "amd64"}
	stageFakeTarget(t, staging, target, true)

	if err := run("package", repoManifestPath(t), staging, dist, target.String()); err != nil {
		t.Fatalf("package: %v", err)
	}
	zipPath := filepath.Join(dist, target.ZipFileName(base.ID, base.Version))
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	entries := map[string]*zip.File{}
	for _, f := range zr.File {
		entries[f.Name] = f
	}
	cmd := entries["media-plugin-ffmpeg"]
	if cmd == nil {
		t.Fatalf("zip missing linux command; entries=%v", entryNames(entries))
	}
	if cmd.Mode().Perm()&0o111 == 0 {
		t.Fatalf("linux runtime command must have executable permission bits, got %v", cmd.Mode())
	}
	if _, ok := entries["libx264.so.163"]; !ok {
		t.Fatalf("transitive runtime library missing from zip")
	}
	manifest := readZipJSON(t, entries["manifest.json"])
	compat := manifest["compatibility"].(map[string]any)
	if got := toStringList(compat["os"]); len(got) != 1 || got[0] != "linux" {
		t.Fatalf("compatibility.os = %v, want [linux]", got)
	}
	runtimeMap := manifest["runtime"].(map[string]any)
	if runtimeMap["command"] != "media-plugin-ffmpeg" {
		t.Fatalf("runtime.command = %v", runtimeMap["command"])
	}
	required := toStringList(runtimeMap["required_files"])
	for _, lib := range append(requiredRuntimeLibs["linux"], "libx264.so.163") {
		if !contains(required, lib) {
			t.Fatalf("required_files missing %q", lib)
		}
	}
}

func TestPackageRejectsMissingRuntimeLib(t *testing.T) {
	tmp := t.TempDir()
	staging := filepath.Join(tmp, "staging")
	dist := filepath.Join(tmp, "dist")
	target := targetPlatform{OS: "linux", Arch: "amd64"}
	stageFakeTarget(t, staging, target, false)
	if err := os.WriteFile(filepath.Join(staging, target.DirName(), "libavcodec.so.61"), []byte("lib"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run("package", repoManifestPath(t), staging, dist, target.String()); err == nil {
		t.Fatalf("expected missing FFmpeg runtime library error")
	}
}

func TestAssetsRequiresAllTargets(t *testing.T) {
	tmp := t.TempDir()
	staging := filepath.Join(tmp, "staging")
	dist := filepath.Join(tmp, "dist")
	winTarget := targetPlatform{OS: "windows", Arch: "amd64"}
	stageFakeTarget(t, staging, winTarget, true)
	if err := run("package", repoManifestPath(t), staging, dist, winTarget.String()); err != nil {
		t.Fatalf("package: %v", err)
	}
	if err := run("assets", repoManifestPath(t), staging, dist, "windows/amd64,linux/amd64"); err == nil {
		t.Fatalf("expected assets mode to fail when linux artifact is missing")
	}
}

func TestValidateIconPNG(t *testing.T) {
	valid, err := os.ReadFile(filepath.Join("..", "..", "icon.png"))
	if err != nil {
		t.Fatal(err)
	}
	if err := validateIconPNG(valid); err != nil {
		t.Fatalf("repo icon.png must be valid: %v", err)
	}
	if err := validateIconPNG([]byte("not a png")); err == nil {
		t.Fatalf("expected invalid PNG rejection")
	}
	if err := validateIconPNG(append([]byte(nil), valid[:24]...)); err == nil {
		t.Fatalf("expected truncated PNG rejection")
	}
}

func TestManifestRejectsForbiddenFields(t *testing.T) {
	raw, err := os.ReadFile(repoManifestPath(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"storage_type", func(m map[string]any) { m["storage_type"] = "s3" }},
		{"external mode", func(m map[string]any) { m["mode"] = "external" }},
		{"build metadata", func(m map[string]any) { m["version"] = "1.0.0+build.1" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			tc.mutate(m)
			data, err := json.MarshalIndent(m, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "manifest.json")
			if err := os.WriteFile(path, data, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, _, err := loadBaseManifest(path); err == nil {
				t.Fatalf("expected manifest rejection for %s", tc.name)
			}
		})
	}
}

func TestManifestRejectsConfigSchema(t *testing.T) {
	raw, err := os.ReadFile(repoManifestPath(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		value any
	}{
		{"path", "config.schema.json"},
		{"empty string", ""},
		{"null", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			m["config_schema"] = tc.value
			if required, ok := m["runtime"].(map[string]any)["required_files"].([]any); ok && tc.value == "config.schema.json" {
				m["runtime"].(map[string]any)["required_files"] = append(required, "config.schema.json")
			}
			data, err := json.MarshalIndent(m, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			data = append(data, '\n')
			path := filepath.Join(t.TempDir(), "manifest.json")
			if err := os.WriteFile(path, data, 0o644); err != nil {
				t.Fatal(err)
			}
			_, _, err = loadBaseManifest(path)
			if err == nil {
				t.Fatalf("expected manifest rejection for config_schema")
			}
			if !strings.Contains(err.Error(), "config_schema") || !strings.Contains(err.Error(), "MediaProcessing") {
				t.Fatalf("error must explain MediaProcessing does not support config_schema, got %q", err)
			}
		})
	}
}

func entryNames(entries map[string]*zip.File) []string {
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	return names
}

func readZipJSON(t *testing.T, f *zip.File) map[string]any {
	t.Helper()
	rc, err := f.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.NewDecoder(bytes.NewReader(data)).Decode(&m); err != nil {
		t.Fatalf("decode %s: %v", f.Name, err)
	}
	return m
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
