# lumichera_media_ffmpeg

Standalone managed FFmpeg media processing plugin (`mode=managed`, `grpc/1/mtls`) for Lumichera.

## Capabilities
- `MediaProcessor.GetCapabilities` / `ConfigureSession`
- `MediaProcessor.Probe` (pure demux metadata + HTML codec strings)
- `MediaProcessor.ExtractFrame` (hardware decode with single software retry + lossless upright PNG stream, zero `libvips` dependency)
- `MediaProcessor.TranscodeSegment` (HLS MPEG-TS transcoding with single active hardware limiter across `off` / `observe` / `enforce` GPU scheduler modes, reverse mTLS `MediaSource.ReadAt`, and `host.gpu.v1` integration)

## Build

The plugin links FFmpeg 7.0.2 shared libraries through CGO (`CGO_ENABLED=1`).
Runtime libraries are bundled next to the executable inside each release ZIP.

### Windows (`windows/amd64`)

Requires Go, MinGW-w64 `gcc`, `pkg-config` and the FFmpeg n7.0.2 shared dev package extracted to `dev\n7.0.2\` (contains `include/`, `lib/`, `lib\pkgconfig\*.pc` and `bin\*.dll`).

```powershell
powershell -ExecutionPolicy Bypass -File .\scripts\build.ps1 -Targets windows/amd64
```

The script runs `go test ./internal/sdk/...` and `go test -v ./internal/media/...` (failing if the real FFmpeg integration test is skipped), builds the binary, verifies `--check` with a clean `PATH`, copies the FFmpeg runtime DLLs from the package's `bin\` directory (the seven core DLLs plus any extra runtime DLL such as `postproc-58.dll` shipped by GyanD builds) along with `FFMPEG-LICENSE.txt` / `THIRD-PARTY-NOTICES.txt`, and writes:

- `dist\lumichera_media_ffmpeg-<version>-windows-amd64.zip`

### Linux (`linux/amd64`)

Run on an Ubuntu/Debian 22.04 linux/amd64 host (or GitHub Actions `ubuntu-22.04`; the resulting binary requires glibc >= 2.35). Build dependencies: `build-essential nasm pkg-config git curl xz-utils patchelf zlib1g-dev libx264-dev libx265-dev libvpx-dev libdav1d-dev libopus-dev libva-dev`.

```bash
bash scripts/build-linux.sh
```

The script builds FFmpeg n7.0.2 shared libraries into `dev/n7.0.2-linux/` when missing (SHA-256 pinned, see `scripts/build-ffmpeg-linux.sh`), compiles the plugin with a `DT_RPATH` of `$ORIGIN` (`-Wl,--disable-new-dtags,-rpath,$ORIGIN`), bundles the FFmpeg libraries and their third-party transitive dependencies (glibc/libgcc/libstdc++ come from the host), sets `patchelf --set-rpath '$ORIGIN'` on the binary and every bundled `.so`, copies the FFmpeg license and notices, verifies `--check` in a clean environment, and writes:

- `dist/lumichera_media_ffmpeg-<version>-linux-amd64.zip`

### Packaging and Release

`cmd/pack` implements manifest staging, deterministic ZIP creation and `release-assets.json` (V1) generation. `FFMPEG-LICENSE.txt` and `THIRD-PARTY-NOTICES.txt` are packaged at the ZIP root but are not listed in `runtime.required_files`:

```powershell
go run ./cmd/pack -mode stage   -manifest manifest.json -staging dist\staging -dist dist -targets windows/amd64
go run ./cmd/pack -mode package -manifest manifest.json -staging dist\staging -dist dist -targets windows/amd64
go run ./cmd/pack -mode assets  -manifest manifest.json -staging dist\staging -dist dist -targets windows/amd64,linux/amd64
```

`-mode assets` requires every listed platform ZIP to exist in `dist/` and writes the complete `dist/release-assets.json`; build scripts intentionally do not emit a partial single-platform `release-assets.json`.

- [.github/workflows/ci.yml](.github/workflows/ci.yml) builds, tests, self-checks and packages both platforms on every push/PR and uploads the resulting ZIPs as `ci-windows-amd64` / `ci-linux-amd64` artifacts (useful for running the static `inspect` / `verify-release` checks before publishing).
- [.github/workflows/release.yml](.github/workflows/release.yml) publishes a GitHub Release on a `v*` tag push (or manually via `workflow_dispatch` with an existing tag): it validates the tag against `manifest.version`, builds both platform ZIPs, generates the combined `release-assets.json`, and publishes a non-draft GitHub Release whose `prerelease` flag matches the version suffix.

> **Publication status**: local integration (appendix B.7) and release acceptance (§8 Managed MediaProcessing / §8 发布验收) are complete; static checks with `inspect` / `verify-release` at control commit `623392f` pass for both `windows/amd64` and `linux/amd64`. Registration and publishing follow the guide §6 flow: `lumichera_plugin_registry` registration (`registry/plugins/lumichera_media_ffmpeg.yaml`), GitHub Release with both ZIPs and `release-assets.json`, Registry candidate review and signed publication.

### Manual self-check

```powershell
.\media-plugin-ffmpeg.exe --check
# ok plugin=lumichera_media_ffmpeg version=1.0.0 media_protocol=1 transport=grpc/1/mtls
```
