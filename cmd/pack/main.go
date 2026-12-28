// Command pack stages, packages and generates release metadata for
// lumichera_media_ffmpeg distribution artifacts.
package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	maxZipBytes         = 512 * 1024 * 1024
	maxZipEntries       = 10000
	maxManifestBytes    = 256 * 1024
	maxIconBytes        = 1024 * 1024
	maxIconDimension    = 1024
	minServiceVersion   = "1.5.0"
	defaultTargetList   = "windows/amd64,linux/amd64"
	defaultStagingDir   = "dist/staging"
	defaultDistDir      = "dist"
	defaultManifestPath = "manifest.json"
)

var (
	pluginIDRe   = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
	strictSemVer = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*)?$`)
	targetToken  = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)
)

var fixedZipTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// metadataFiles are packaged next to the runtime files but are not part of
// runtime.required_files.
var metadataFiles = map[string]bool{
	"FFMPEG-LICENSE.txt":      true,
	"THIRD-PARTY-NOTICES.txt": true,
}

var requiredRuntimeLibs = map[string][]string{
	"windows": {
		"avcodec-61.dll",
		"avdevice-61.dll",
		"avfilter-10.dll",
		"avformat-61.dll",
		"avutil-59.dll",
		"swresample-5.dll",
		"swscale-8.dll",
	},
	"linux": {
		"libavcodec.so.61",
		"libavdevice.so.61",
		"libavfilter.so.10",
		"libavformat.so.61",
		"libavutil.so.59",
		"libswresample.so.5",
		"libswscale.so.8",
	},
}

type targetPlatform struct {
	OS   string
	Arch string
}

func (t targetPlatform) String() string { return t.OS + "/" + t.Arch }

func (t targetPlatform) DirName() string { return t.OS + "-" + t.Arch }

func (t targetPlatform) ZipFileName(id, version string) string {
	return fmt.Sprintf("%s-%s-%s-%s.zip", id, version, t.OS, t.Arch)
}

type packagedArtifact struct {
	Target            string   `json:"target"`
	ZipFile           string   `json:"zip_file"`
	ZipSize           int64    `json:"zip_size"`
	ZipSHA256         string   `json:"zip_sha256"`
	UncompressedBytes int64    `json:"uncompressed_bytes"`
	Entries           int      `json:"entries"`
	Files             []string `json:"files"`
}

type packageSummary struct {
	PluginID  string             `json:"plugin_id"`
	Version   string             `json:"version"`
	Targets   []string           `json:"targets"`
	Artifacts []packagedArtifact `json:"artifacts"`
}

type releaseAssetsDoc struct {
	SchemaVersion int                    `json:"schema_version"`
	Artifacts     []releaseAssetArtifact `json:"artifacts"`
}

type releaseAssetArtifact struct {
	File              string `json:"file"`
	OS                string `json:"os"`
	Arch              string `json:"arch"`
	MinServiceVersion string `json:"min_service_version"`
	MaxServiceVersion string `json:"max_service_version"`
}

type zipEntry struct {
	name string
	data []byte
	mode os.FileMode
}

func main() {
	mode := flag.String("mode", "package", "operation mode: stage, package, or assets")
	manifestPath := flag.String("manifest", defaultManifestPath, "path to base manifest.json")
	stagingDir := flag.String("staging", defaultStagingDir, "staging directory for per-target binaries and runtime libraries")
	distDir := flag.String("dist", defaultDistDir, "output directory for ZIP packages and release-assets.json")
	targetsRaw := flag.String("targets", defaultTargetList, "comma-separated list of os/arch targets")
	flag.Parse()

	if err := run(*mode, *manifestPath, *stagingDir, *distDir, *targetsRaw); err != nil {
		fmt.Fprintf(os.Stderr, "pack: %v\n", err)
		os.Exit(1)
	}
}

func run(mode, manifestPath, stagingDir, distDir, targetsRaw string) error {
	base, raw, err := loadBaseManifest(manifestPath)
	if err != nil {
		return err
	}
	iconBytes, iconName, err := loadIcon(filepath.Dir(manifestPath), base)
	if err != nil {
		return err
	}
	targets, err := parseTargets(targetsRaw, base)
	if err != nil {
		return err
	}

	switch mode {
	case "stage":
		for _, target := range targets {
			dir := filepath.Join(stagingDir, target.DirName())
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("create staging dir %q: %w", dir, err)
			}
			command := commandForTarget(base, target)
			manifestBytes, err := buildTargetManifest(raw, target, command, requiredRuntimeLibs[target.OS])
			if err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, "manifest.json"), manifestBytes, 0o644); err != nil {
				return fmt.Errorf("write staged manifest: %w", err)
			}
			fmt.Printf("staged %s -> %s (command=%s)\n", target, dir, command)
		}
		return nil
	case "package":
		summary, err := packageTargets(base, raw, targets, stagingDir, distDir, iconName, iconBytes)
		if err != nil {
			return err
		}
		return printJSON(summary)
	case "assets":
		doc, err := buildReleaseAssets(base, targets, distDir)
		if err != nil {
			return err
		}
		out, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return err
		}
		out = append(out, '\n')
		if err := os.MkdirAll(distDir, 0o755); err != nil {
			return err
		}
		path := filepath.Join(distDir, "release-assets.json")
		if err := os.WriteFile(path, out, 0o644); err != nil {
			return fmt.Errorf("write %q: %w", path, err)
		}
		sum := sha256.Sum256(out)
		fmt.Printf("wrote %s (sha256=%s size=%d)\n", path, hex.EncodeToString(sum[:]), len(out))
		return nil
	default:
		return fmt.Errorf("unsupported mode %q (expected stage, package, or assets)", mode)
	}
}

func printJSON(v any) error {
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(out))
	return nil
}

func parseTargets(raw string, base *baseManifest) ([]targetPlatform, error) {
	var targets []targetPlatform
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		pieces := strings.Split(entry, "/")
		if len(pieces) != 2 {
			return nil, fmt.Errorf("invalid target %q: expected <os>/<arch>", entry)
		}
		osName := strings.ToLower(strings.TrimSpace(pieces[0]))
		arch := strings.ToLower(strings.TrimSpace(pieces[1]))
		if !targetToken.MatchString(osName) || !targetToken.MatchString(arch) {
			return nil, fmt.Errorf("invalid target %q", entry)
		}
		if _, ok := requiredRuntimeLibs[osName]; !ok {
			return nil, fmt.Errorf("target os %q has no known FFmpeg 7.0 runtime library set", osName)
		}
		if !contains(base.Compatibility.Arch, arch) {
			return nil, fmt.Errorf("target %s: arch %q is not declared in manifest compatibility.arch %v", entry, arch, base.Compatibility.Arch)
		}
		normalized := targetPlatform{OS: osName, Arch: arch}.String()
		if seen[normalized] {
			return nil, fmt.Errorf("duplicate target %q", entry)
		}
		seen[normalized] = true
		targets = append(targets, targetPlatform{OS: osName, Arch: arch})
	}
	if len(targets) == 0 {
		return nil, errors.New("at least one target is required")
	}
	return targets, nil
}

type baseManifest struct {
	SchemaVersion        int
	ID                   string
	Kind                 string
	Type                 string
	Name                 string
	Version              string
	Author               string
	Homepage             string
	Description          string
	Icon                 string
	ProtocolVersion      string
	MediaProtocolVersion string
	Mode                 string
	Compatibility        struct {
		OS                []string
		Arch              []string
		MinServiceVersion string
		MaxServiceVersion string
	}
	Runtime struct {
		EnvType       string
		Command       string
		Args          []string
		CheckArgs     []string
		RequiredFiles []string
	}
	Transport struct {
		Protocol string
		Version  string
		Security string
	}
}

func loadBaseManifest(path string) (*baseManifest, map[string]any, error) {
	rawBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("read manifest %q: %w", path, err)
	}
	if len(rawBytes) == 0 || len(rawBytes) > maxManifestBytes {
		return nil, nil, fmt.Errorf("manifest size %d is out of range (1..%d)", len(rawBytes), maxManifestBytes)
	}
	if bytes.HasPrefix(rawBytes, []byte{0xEF, 0xBB, 0xBF}) {
		return nil, nil, errors.New("manifest.json must be UTF-8 without BOM")
	}
	if bytes.IndexByte(rawBytes, '\r') >= 0 {
		return nil, nil, errors.New("manifest.json must use LF line endings")
	}
	dec := json.NewDecoder(bytes.NewReader(rawBytes))
	dec.UseNumber()
	var raw map[string]any
	if err := dec.Decode(&raw); err != nil {
		return nil, nil, fmt.Errorf("parse manifest JSON: %w", err)
	}

	m := &baseManifest{}
	if err := requireStrictUint(raw, "schema_version", 1); err != nil {
		return nil, nil, err
	}
	m.SchemaVersion = 1
	if m.ID, err = requireString(raw, "id"); err != nil {
		return nil, nil, err
	}
	if !pluginIDRe.MatchString(m.ID) || m.ID == "." || m.ID == ".." || strings.Contains(m.ID, "..") {
		return nil, nil, fmt.Errorf("manifest id %q is invalid", m.ID)
	}
	if m.Kind, err = requireString(raw, "kind"); err != nil {
		return nil, nil, err
	}
	if m.Kind != "expand" {
		return nil, nil, fmt.Errorf("manifest kind must be expand, got %q", m.Kind)
	}
	if m.Type, err = requireString(raw, "type"); err != nil {
		return nil, nil, err
	}
	if m.Type != "MediaProcessing" {
		return nil, nil, fmt.Errorf("manifest type must be MediaProcessing, got %q", m.Type)
	}
	if m.Name, err = requireString(raw, "name"); err != nil {
		return nil, nil, err
	}
	if m.Name == "" || len(m.Name) > 32 {
		return nil, nil, fmt.Errorf("manifest name must be non-empty and <= 32 UTF-8 bytes, got %d", len(m.Name))
	}
	if m.Version, err = requireString(raw, "version"); err != nil {
		return nil, nil, err
	}
	if !strictSemVer.MatchString(m.Version) {
		return nil, nil, fmt.Errorf("manifest version %q must be strict SemVer without v prefix or +build", m.Version)
	}
	m.Author, _ = optionalString(raw, "author")
	m.Homepage, _ = optionalString(raw, "homepage")
	m.Description, _ = optionalString(raw, "description")
	m.Icon, _ = optionalString(raw, "icon")

	if m.ProtocolVersion, err = requireString(raw, "protocol_version"); err != nil {
		return nil, nil, err
	}
	if m.ProtocolVersion != "1" {
		return nil, nil, fmt.Errorf("manifest protocol_version must be \"1\", got %q", m.ProtocolVersion)
	}
	if m.MediaProtocolVersion, err = requireString(raw, "media_protocol_version"); err != nil {
		return nil, nil, err
	}
	if m.MediaProtocolVersion != "1" {
		return nil, nil, fmt.Errorf("manifest media_protocol_version must be \"1\", got %q", m.MediaProtocolVersion)
	}
	if m.Mode, err = requireString(raw, "mode"); err != nil {
		return nil, nil, err
	}
	if m.Mode != "managed" {
		return nil, nil, fmt.Errorf("manifest mode must be managed, got %q", m.Mode)
	}
	for _, forbidden := range []string{"storage_type", "storage_protocol_version"} {
		if _, ok := raw[forbidden]; ok {
			return nil, nil, fmt.Errorf("non-storage manifest must not declare %s", forbidden)
		}
	}

	compat, ok := raw["compatibility"].(map[string]any)
	if !ok {
		return nil, nil, errors.New("manifest compatibility must be an object")
	}
	if m.Compatibility.OS, err = requireStringList(compat, "os"); err != nil {
		return nil, nil, fmt.Errorf("compatibility.%w", err)
	}
	if m.Compatibility.Arch, err = requireStringList(compat, "arch"); err != nil {
		return nil, nil, fmt.Errorf("compatibility.%w", err)
	}
	if m.Compatibility.MinServiceVersion, err = requireString(compat, "min_service_version"); err != nil {
		return nil, nil, fmt.Errorf("compatibility.%w", err)
	}
	if !strictSemVer.MatchString(m.Compatibility.MinServiceVersion) {
		return nil, nil, fmt.Errorf("compatibility.min_service_version %q must be strict SemVer", m.Compatibility.MinServiceVersion)
	}
	if compareSemVer(m.Compatibility.MinServiceVersion, minServiceVersion) < 0 {
		return nil, nil, fmt.Errorf("compatibility.min_service_version must be >= %s, got %q", minServiceVersion, m.Compatibility.MinServiceVersion)
	}
	m.Compatibility.MaxServiceVersion, _ = optionalString(compat, "max_service_version")
	if m.Compatibility.MaxServiceVersion != "" {
		if !strictSemVer.MatchString(m.Compatibility.MaxServiceVersion) {
			return nil, nil, fmt.Errorf("compatibility.max_service_version %q must be strict SemVer", m.Compatibility.MaxServiceVersion)
		}
		if compareSemVer(m.Compatibility.MinServiceVersion, m.Compatibility.MaxServiceVersion) > 0 {
			return nil, nil, errors.New("compatibility.min_service_version must not exceed max_service_version")
		}
	}

	if healthRaw, ok := raw["health"]; ok {
		healthMap, ok := healthRaw.(map[string]any)
		if !ok {
			return nil, nil, errors.New("manifest health must be an object")
		}
		if _, hasPath := healthMap["path"]; hasPath {
			return nil, nil, errors.New("managed MediaProcessing manifest must omit health.path")
		}
		if err := validateHealth(healthMap); err != nil {
			return nil, nil, err
		}
	}

	runtimeMap, ok := raw["runtime"].(map[string]any)
	if !ok {
		return nil, nil, errors.New("manifest runtime must be an object")
	}
	if m.Runtime.EnvType, err = requireString(runtimeMap, "env_type"); err != nil {
		return nil, nil, fmt.Errorf("runtime.%w", err)
	}
	if m.Runtime.EnvType != "binary" {
		return nil, nil, fmt.Errorf("runtime.env_type must be binary, got %q", m.Runtime.EnvType)
	}
	if m.Runtime.Command, err = requireString(runtimeMap, "command"); err != nil {
		return nil, nil, fmt.Errorf("runtime.%w", err)
	}
	if err := validatePackageFileName(m.Runtime.Command); err != nil {
		return nil, nil, err
	}
	if m.Runtime.Args, err = requireStringList(runtimeMap, "args"); err != nil {
		return nil, nil, fmt.Errorf("runtime.%w", err)
	}
	if err := validateRuntimeArgs(m.Runtime.Args); err != nil {
		return nil, nil, err
	}
	if _, ok := runtimeMap["check_args"]; ok {
		if m.Runtime.CheckArgs, err = requireStringList(runtimeMap, "check_args"); err != nil {
			return nil, nil, fmt.Errorf("runtime.%w", err)
		}
		for _, arg := range m.Runtime.CheckArgs {
			if strings.Contains(arg, "${PORT}") || strings.Contains(arg, "${TOKEN}") || strings.Contains(arg, "${SERVICE_URL}") {
				return nil, nil, fmt.Errorf("runtime.check_args contains forbidden placeholder %q", arg)
			}
		}
	}
	if m.Runtime.RequiredFiles, err = requireStringList(runtimeMap, "required_files"); err != nil {
		return nil, nil, fmt.Errorf("runtime.%w", err)
	}
	for _, rf := range m.Runtime.RequiredFiles {
		if err := validatePackageFileName(rf); err != nil {
			return nil, nil, fmt.Errorf("runtime.required_files: %w", err)
		}
	}
	if !contains(m.Runtime.RequiredFiles, m.Runtime.Command) {
		return nil, nil, errors.New("runtime.required_files must include runtime.command")
	}

	transportMap, ok := raw["transport"].(map[string]any)
	if !ok {
		return nil, nil, errors.New("manifest transport must be an object")
	}
	if m.Transport.Protocol, err = requireString(transportMap, "protocol"); err != nil {
		return nil, nil, fmt.Errorf("transport.%w", err)
	}
	if m.Transport.Version, err = requireString(transportMap, "version"); err != nil {
		return nil, nil, fmt.Errorf("transport.%w", err)
	}
	if m.Transport.Security, err = requireString(transportMap, "security"); err != nil {
		return nil, nil, fmt.Errorf("transport.%w", err)
	}
	if m.Transport.Protocol != "grpc" || m.Transport.Version != "1" || m.Transport.Security != "mtls" {
		return nil, nil, fmt.Errorf("transport must be grpc/1/mtls, got %s/%s/%s", m.Transport.Protocol, m.Transport.Version, m.Transport.Security)
	}

	if schemaPath, ok := raw["config_schema"].(string); ok && schemaPath != "" {
		if err := validateRelativePackagePath("config_schema", schemaPath); err != nil {
			return nil, nil, err
		}
		if !contains(m.Runtime.RequiredFiles, schemaPath) {
			return nil, nil, errors.New("runtime.required_files must include config_schema when declared")
		}
	}

	return m, raw, nil
}

func validateHealth(health map[string]any) error {
	checks := []struct {
		key string
		max int
	}{
		{"interval_sec", 3600},
		{"timeout_sec", 300},
		{"ready_timeout_sec", 3600},
	}
	for _, c := range checks {
		v, ok := health[c.key]
		if !ok {
			continue
		}
		num, ok := v.(json.Number)
		if !ok {
			return fmt.Errorf("health.%s must be an integer", c.key)
		}
		n, err := strconv.Atoi(num.String())
		if err != nil || n < 1 || n > c.max {
			return fmt.Errorf("health.%s must be between 1 and %d", c.key, c.max)
		}
	}
	return nil
}

func validateRuntimeArgs(args []string) error {
	var hasPort, hasBootstrap bool
	for _, arg := range args {
		low := strings.ToLower(strings.TrimSpace(arg))
		if strings.Contains(arg, "${PORT}") {
			hasPort = true
		}
		if low == "--bootstrap-stdin" {
			hasBootstrap = true
		}
		switch {
		case low == "--token", low == "-token", strings.HasPrefix(low, "--token="), strings.HasPrefix(low, "-token="),
			strings.Contains(arg, "${TOKEN}"), low == "--service-url", strings.HasPrefix(low, "--service-url="),
			strings.Contains(arg, "${SERVICE_URL}"), low == "--register":
			return fmt.Errorf("runtime.args contains forbidden legacy arg %q", arg)
		}
	}
	if !hasPort || !hasBootstrap {
		return errors.New("runtime.args must include ${PORT} and --bootstrap-stdin")
	}
	return nil
}

func validatePackageFileName(name string) error {
	if name == "" || strings.ContainsAny(name, "/\\:") || strings.Contains(name, "..") {
		return fmt.Errorf("package file name %q must be a plain file name", name)
	}
	return nil
}

func validateRelativePackagePath(field, value string) error {
	if value == "" || strings.HasPrefix(value, "/") || strings.HasPrefix(value, "\\") ||
		strings.Contains(value, "\\") || strings.Contains(value, ":") || strings.Contains(value, "..") {
		return fmt.Errorf("manifest %s %q must be a safe POSIX relative path", field, value)
	}
	return nil
}

func loadIcon(baseDir string, m *baseManifest) ([]byte, string, error) {
	if m.Icon == "" {
		return nil, "", nil
	}
	if err := validateRelativePackagePath("icon", m.Icon); err != nil {
		return nil, "", err
	}
	if !strings.HasSuffix(strings.ToLower(m.Icon), ".png") {
		return nil, "", fmt.Errorf("manifest icon %q must be a PNG file", m.Icon)
	}
	iconPath := filepath.Join(baseDir, filepath.FromSlash(m.Icon))
	info, err := os.Lstat(iconPath)
	if err != nil {
		return nil, "", fmt.Errorf("stat icon %q: %w", iconPath, err)
	}
	if !info.Mode().IsRegular() {
		return nil, "", fmt.Errorf("icon %q must be a regular file", iconPath)
	}
	raw, err := os.ReadFile(iconPath)
	if err != nil {
		return nil, "", fmt.Errorf("read icon %q: %w", iconPath, err)
	}
	if err := validateIconPNG(raw); err != nil {
		return nil, "", fmt.Errorf("icon %q: %w", iconPath, err)
	}
	return raw, m.Icon, nil
}

func validateIconPNG(raw []byte) error {
	if len(raw) == 0 || len(raw) > maxIconBytes {
		return fmt.Errorf("size %d must be between 1 byte and %d bytes", len(raw), maxIconBytes)
	}
	pngSig := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}
	if len(raw) < 33 || !bytes.Equal(raw[:8], pngSig) {
		return errors.New("not a valid PNG file")
	}
	if binary.BigEndian.Uint32(raw[8:12]) != 13 || string(raw[12:16]) != "IHDR" {
		return errors.New("missing valid PNG IHDR chunk")
	}
	width := binary.BigEndian.Uint32(raw[16:20])
	height := binary.BigEndian.Uint32(raw[20:24])
	if width < 1 || width > maxIconDimension || height < 1 || height > maxIconDimension {
		return fmt.Errorf("dimensions %dx%d must be within 1..%d", width, height, maxIconDimension)
	}
	switch raw[24] {
	case 1, 2, 4, 8, 16:
	default:
		return fmt.Errorf("unsupported PNG bit depth %d", raw[24])
	}
	switch raw[25] {
	case 0, 2, 3, 4, 6:
	default:
		return fmt.Errorf("unsupported PNG color type %d", raw[25])
	}
	return nil
}

func commandForTarget(m *baseManifest, target targetPlatform) string {
	base := stripExeSuffix(m.Runtime.Command)
	if target.OS == "windows" {
		return base + ".exe"
	}
	return base
}

func buildTargetManifest(raw map[string]any, target targetPlatform, command string, required []string) ([]byte, error) {
	cloned, err := cloneMap(raw)
	if err != nil {
		return nil, err
	}
	compat, ok := cloned["compatibility"].(map[string]any)
	if !ok {
		return nil, errors.New("manifest compatibility must be an object")
	}
	compat["os"] = []string{target.OS}
	compat["arch"] = []string{target.Arch}

	runtimeMap, ok := cloned["runtime"].(map[string]any)
	if !ok {
		return nil, errors.New("manifest runtime must be an object")
	}
	runtimeMap["command"] = command
	requiredCopy := make([]string, len(required))
	copy(requiredCopy, required)
	runtimeMap["required_files"] = requiredCopy

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(cloned); err != nil {
		return nil, fmt.Errorf("encode manifest: %w", err)
	}
	if buf.Len() > maxManifestBytes {
		return nil, fmt.Errorf("manifest size %d exceeds %d bytes", buf.Len(), maxManifestBytes)
	}
	return buf.Bytes(), nil
}

func cloneMap(raw map[string]any) (map[string]any, error) {
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func packageTargets(base *baseManifest, raw map[string]any, targets []targetPlatform, stagingDir, distDir, iconName string, iconBytes []byte) (*packageSummary, error) {
	if err := os.MkdirAll(distDir, 0o755); err != nil {
		return nil, err
	}
	summary := &packageSummary{PluginID: base.ID, Version: base.Version}
	for _, target := range targets {
		summary.Targets = append(summary.Targets, target.String())
		artifact, err := packageTarget(base, raw, target, stagingDir, distDir, iconName, iconBytes)
		if err != nil {
			return nil, err
		}
		summary.Artifacts = append(summary.Artifacts, *artifact)
	}
	return summary, nil
}

func packageTarget(base *baseManifest, raw map[string]any, target targetPlatform, stagingDir, distDir, iconName string, iconBytes []byte) (*packagedArtifact, error) {
	stageDir := filepath.Join(stagingDir, target.DirName())
	entries, err := os.ReadDir(stageDir)
	if err != nil {
		return nil, fmt.Errorf("read staging dir %q: %w", stageDir, err)
	}
	files := map[string][]byte{}
	for _, entry := range entries {
		name := entry.Name()
		if name == "manifest.json" || (iconName != "" && name == iconName) {
			continue
		}
		info, err := os.Lstat(filepath.Join(stageDir, name))
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("staging entry %q must be a regular file", name)
		}
		if err := validatePackageFileName(name); err != nil {
			return nil, err
		}
		data, err := os.ReadFile(filepath.Join(stageDir, name))
		if err != nil {
			return nil, err
		}
		files[name] = data
	}

	command := commandForTarget(base, target)
	if _, ok := files[command]; !ok {
		return nil, fmt.Errorf("%s: staging dir %q is missing runtime command %q", target, stageDir, command)
	}
	for _, lib := range requiredRuntimeLibs[target.OS] {
		if _, ok := files[lib]; !ok {
			return nil, fmt.Errorf("%s: staging dir %q is missing FFmpeg runtime library %q", target, stageDir, lib)
		}
	}
	if target.OS == "windows" {
		for _, rf := range base.Runtime.RequiredFiles {
			if _, ok := files[rf]; !ok {
				return nil, fmt.Errorf("%s: runtime.required_files entry %q is not present in staging dir", target, rf)
			}
		}
	}

	libNames := make([]string, 0, len(files))
	metadataNames := make([]string, 0, len(metadataFiles))
	for name := range files {
		if name == command {
			continue
		}
		if metadataFiles[name] {
			metadataNames = append(metadataNames, name)
			continue
		}
		libNames = append(libNames, name)
	}
	sort.Strings(libNames)
	sort.Strings(metadataNames)
	required := append([]string{command}, libNames...)

	manifestBytes, err := buildTargetManifest(raw, target, command, required)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", target, err)
	}

	ordered := make([]zipEntry, 0, len(files)+2)
	ordered = append(ordered, zipEntry{name: "manifest.json", data: manifestBytes, mode: 0o644})
	if iconName != "" {
		ordered = append(ordered, zipEntry{name: iconName, data: iconBytes, mode: 0o644})
	}
	ordered = append(ordered, zipEntry{name: command, data: files[command], mode: 0o755})
	for _, name := range libNames {
		ordered = append(ordered, zipEntry{name: name, data: files[name], mode: 0o644})
	}
	for _, name := range metadataNames {
		ordered = append(ordered, zipEntry{name: name, data: files[name], mode: 0o644})
	}
	if len(ordered) > maxZipEntries {
		return nil, fmt.Errorf("%s: zip entry count %d exceeds %d", target, len(ordered), maxZipEntries)
	}
	var totalUncompressed int64
	seenNames := map[string]bool{}
	for _, e := range ordered {
		if seenNames[e.name] {
			return nil, fmt.Errorf("%s: duplicate zip entry %q", target, e.name)
		}
		seenNames[e.name] = true
		totalUncompressed += int64(len(e.data))
	}
	if totalUncompressed > maxZipBytes {
		return nil, fmt.Errorf("%s: uncompressed size %d exceeds %d bytes", target, totalUncompressed, maxZipBytes)
	}

	zipName := target.ZipFileName(base.ID, base.Version)
	zipPath := filepath.Join(distDir, zipName)
	tmpPath := zipPath + ".tmp"
	if err := writeZip(tmpPath, ordered); err != nil {
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("%s: %w", target, err)
	}
	info, err := os.Stat(tmpPath)
	if err != nil {
		_ = os.Remove(tmpPath)
		return nil, err
	}
	if info.Size() > maxZipBytes {
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("%s: compressed size %d exceeds %d bytes", target, info.Size(), maxZipBytes)
	}
	if err := os.Rename(tmpPath, zipPath); err != nil {
		_ = os.Remove(tmpPath)
		return nil, err
	}

	digest, err := fileSHA256(zipPath)
	if err != nil {
		return nil, err
	}
	fileList := make([]string, 0, len(ordered))
	for _, e := range ordered {
		fileList = append(fileList, e.name)
	}
	return &packagedArtifact{
		Target:            target.String(),
		ZipFile:           zipName,
		ZipSize:           info.Size(),
		ZipSHA256:         digest,
		UncompressedBytes: totalUncompressed,
		Entries:           len(ordered),
		Files:             fileList,
	}, nil
}

func writeZip(path string, entries []zipEntry) error {
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(file)
	closeAll := func() {
		_ = zw.Close()
		_ = file.Close()
	}
	for _, e := range entries {
		header := &zip.FileHeader{
			Name:     e.name,
			Method:   zip.Deflate,
			Modified: fixedZipTime,
		}
		header.SetMode(e.mode)
		w, err := zw.CreateHeader(header)
		if err != nil {
			closeAll()
			return err
		}
		if _, err := w.Write(e.data); err != nil {
			closeAll()
			return err
		}
	}
	if err := zw.Close(); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

func buildReleaseAssets(base *baseManifest, targets []targetPlatform, distDir string) (*releaseAssetsDoc, error) {
	doc := &releaseAssetsDoc{SchemaVersion: 1}
	var identity string
	for _, target := range targets {
		zipPath := filepath.Join(distDir, target.ZipFileName(base.ID, base.Version))
		info, err := os.Stat(zipPath)
		if err != nil {
			return nil, fmt.Errorf("missing release artifact %q: %w", zipPath, err)
		}
		if info.Size() <= 0 || info.Size() > maxZipBytes {
			return nil, fmt.Errorf("release artifact %q has invalid size %d", zipPath, info.Size())
		}
		zipIdentity, err := inspectArtifact(zipPath, target)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", target, err)
		}
		if identity == "" {
			identity = zipIdentity
		} else if identity != zipIdentity {
			return nil, fmt.Errorf("%s: package identity %s differs from other artifacts (%s)", target, zipIdentity, identity)
		}
		doc.Artifacts = append(doc.Artifacts, releaseAssetArtifact{
			File:              filepath.Base(zipPath),
			OS:                target.OS,
			Arch:              target.Arch,
			MinServiceVersion: base.Compatibility.MinServiceVersion,
			MaxServiceVersion: base.Compatibility.MaxServiceVersion,
		})
	}
	return doc, nil
}

func inspectArtifact(zipPath string, target targetPlatform) (string, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return "", fmt.Errorf("open zip: %w", err)
	}
	defer zr.Close()
	if len(zr.File) > maxZipEntries {
		return "", fmt.Errorf("zip entry count %d exceeds %d", len(zr.File), maxZipEntries)
	}
	var manifestRaw []byte
	names := map[string]bool{}
	var totalUncompressed int64
	for _, f := range zr.File {
		if strings.ContainsAny(f.Name, "\\:") || strings.HasPrefix(f.Name, "/") || strings.Contains(f.Name, "..") {
			return "", fmt.Errorf("zip contains unsafe entry name %q", f.Name)
		}
		if f.FileInfo().IsDir() {
			return "", fmt.Errorf("zip contains directory entry %q (manifest must be at zip root)", f.Name)
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("zip contains symlink %q", f.Name)
		}
		if names[f.Name] {
			return "", fmt.Errorf("zip contains duplicate entry %q", f.Name)
		}
		names[f.Name] = true
		totalUncompressed += int64(f.UncompressedSize64)
		if f.Name == "manifest.json" {
			rc, err := f.Open()
			if err != nil {
				return "", err
			}
			manifestRaw, err = io.ReadAll(io.LimitReader(rc, maxManifestBytes+1))
			_ = rc.Close()
			if err != nil {
				return "", err
			}
		}
	}
	if totalUncompressed > maxZipBytes {
		return "", fmt.Errorf("zip uncompressed size %d exceeds %d bytes", totalUncompressed, maxZipBytes)
	}
	if manifestRaw == nil {
		return "", errors.New("zip is missing manifest.json at root")
	}
	if len(manifestRaw) > maxManifestBytes {
		return "", fmt.Errorf("manifest.json exceeds %d bytes", maxManifestBytes)
	}
	var m map[string]any
	if err := json.Unmarshal(manifestRaw, &m); err != nil {
		return "", fmt.Errorf("parse zip manifest: %w", err)
	}
	command := commandForTargetFromRaw(m, target)
	if command == "" || !names[command] {
		return "", fmt.Errorf("zip manifest runtime.command %q is missing from archive", command)
	}
	compat, _ := m["compatibility"].(map[string]any)
	osList := toStringList(compat["os"])
	if len(osList) != 1 || osList[0] != target.OS {
		return "", fmt.Errorf("zip manifest compatibility.os must be [%q], got %v", target.OS, osList)
	}
	if archList := toStringList(compat["arch"]); len(archList) != 1 || archList[0] != target.Arch {
		return "", fmt.Errorf("zip manifest compatibility.arch must be [%q], got %v", target.Arch, archList)
	}
	runtimeMap, _ := m["runtime"].(map[string]any)
	for _, rf := range toStringList(runtimeMap["required_files"]) {
		if !names[rf] {
			return "", fmt.Errorf("zip manifest required_files entry %q is missing from archive", rf)
		}
	}
	identityParts := []string{
		str(m["id"]),
		str(m["type"]),
		str(m["version"]),
		str(m["mode"]),
		str(m["name"]),
		str(m["protocol_version"]),
		str(m["media_protocol_version"]),
	}
	return strings.Join(identityParts, "|"), nil
}

func commandForTargetFromRaw(m map[string]any, target targetPlatform) string {
	runtimeMap, _ := m["runtime"].(map[string]any)
	cmd, _ := runtimeMap["command"].(string)
	if cmd == "" {
		return ""
	}
	base := stripExeSuffix(cmd)
	if target.OS == "windows" {
		return base + ".exe"
	}
	return base
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func toStringList(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	h := sha256.New()
	if _, err := io.Copy(h, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func requireStrictUint(raw map[string]any, key string, expected int) error {
	v, ok := raw[key]
	if !ok {
		return fmt.Errorf("manifest %s is required", key)
	}
	num, ok := v.(json.Number)
	if !ok {
		return fmt.Errorf("manifest %s must be an integer", key)
	}
	n, err := strconv.Atoi(num.String())
	if err != nil {
		return fmt.Errorf("manifest %s must be an integer", key)
	}
	if n != expected {
		return fmt.Errorf("manifest %s must be %d, got %d", key, expected, n)
	}
	return nil
}

func requireString(raw map[string]any, key string) (string, error) {
	v, ok := raw[key]
	if !ok {
		return "", fmt.Errorf("manifest %s is required", key)
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("manifest %s must be a string", key)
	}
	if strings.TrimSpace(s) == "" {
		return "", fmt.Errorf("manifest %s must be non-empty", key)
	}
	if s != strings.TrimSpace(s) {
		return "", fmt.Errorf("manifest %s must not have surrounding whitespace", key)
	}
	return s, nil
}

func optionalString(raw map[string]any, key string) (string, error) {
	v, ok := raw[key]
	if !ok || v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("manifest %s must be a string", key)
	}
	return s, nil
}

func requireStringList(raw map[string]any, key string) ([]string, error) {
	v, ok := raw[key]
	if !ok {
		return nil, fmt.Errorf("%s is required", key)
	}
	list, ok := v.([]any)
	if !ok || len(list) == 0 {
		return nil, fmt.Errorf("%s must be a non-empty string list", key)
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		s, ok := item.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return nil, fmt.Errorf("%s must contain only non-empty strings", key)
		}
		out = append(out, s)
	}
	return out, nil
}

func stripExeSuffix(name string) string {
	if strings.HasSuffix(strings.ToLower(name), ".exe") {
		return name[:len(name)-4]
	}
	return name
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

func compareSemVer(a, b string) int {
	pa := strings.Split(strings.SplitN(a, "-", 2)[0], ".")
	pb := strings.Split(strings.SplitN(b, "-", 2)[0], ".")
	for i := 0; i < 3; i++ {
		va, _ := strconv.Atoi(pa[i])
		vb, _ := strconv.Atoi(pb[i])
		if va < vb {
			return -1
		}
		if va > vb {
			return 1
		}
	}
	return 0
}
