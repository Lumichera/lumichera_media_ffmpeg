#!/usr/bin/env bash
# Builds, self-checks and packages lumichera_media_ffmpeg for linux/amd64.
# Requires an Ubuntu/Debian host with FFmpeg build dependencies installed
# (see .github/workflows/ci.yml) or an existing FFMPEG_PREFIX with FFmpeg 7.0.2 shared libs.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

TARGET="linux/amd64"
FFMPEG_PREFIX="${FFMPEG_PREFIX:-$ROOT_DIR/dev/n7.0.2-linux}"
STAGING_DIR="${STAGING_DIR:-$ROOT_DIR/dist/staging}"
DIST_DIR="${DIST_DIR:-$ROOT_DIR/dist}"
SKIP_TESTS="${SKIP_TESTS:-0}"

if [ "$(uname -s)" != "Linux" ] || [ "$(uname -m)" != "x86_64" ]; then
  echo "build-linux.sh must run on linux/amd64 (got $(uname -s)/$(uname -m))" >&2
  exit 1
fi

bash "$ROOT_DIR/scripts/build-ffmpeg-linux.sh"
[ -f "$FFMPEG_PREFIX/lib/pkgconfig/libavcodec.pc" ] || {
  echo "missing pkg-config files under $FFMPEG_PREFIX/lib/pkgconfig" >&2
  exit 1
}

if ! command -v patchelf >/dev/null 2>&1; then
  echo "patchelf is required to set \$ORIGIN rpath on bundled shared libraries" >&2
  exit 1
fi

export CGO_ENABLED=1
export GOOS=linux
export GOARCH=amd64
export PKG_CONFIG_PATH="$FFMPEG_PREFIX/lib/pkgconfig"
# DT_RPATH ($ORIGIN) is resolved transitively so dependencies of bundled FFmpeg
# libraries are found next to the plugin binary inside the ZIP.
export CGO_LDFLAGS="-Wl,--disable-new-dtags,-rpath,\$ORIGIN"

if [ "$SKIP_TESTS" != "1" ]; then
  TEST_LOG="$(mktemp)"
  trap 'rm -f "$TEST_LOG"' EXIT
  PATH="$FFMPEG_PREFIX/bin:$PATH" \
    LD_LIBRARY_PATH="$FFMPEG_PREFIX/lib:${LD_LIBRARY_PATH:-}" \
    go test -count=1 -v ./internal/sdk/... ./internal/media/... 2>&1 | tee "$TEST_LOG"
  if grep -q -- '--- SKIP: TestMediaServerTranscodeAndExtractRegressions' "$TEST_LOG"; then
    echo "real FFmpeg integration test was skipped; install ffmpeg/ffprobe and re-run" >&2
    exit 1
  fi
  grep -q -- '--- PASS: TestMediaServerTranscodeAndExtractRegressions' "$TEST_LOG" || {
    echo "real FFmpeg integration test did not run" >&2
    exit 1
  }
fi

rm -rf "$STAGING_DIR/linux-amd64"
go run ./cmd/pack -mode stage -manifest manifest.json -staging "$STAGING_DIR" -dist "$DIST_DIR" -targets "$TARGET"

STAGE_DIR="$STAGING_DIR/linux-amd64"
BIN_NAME="media-plugin-ffmpeg"
go build -trimpath -ldflags "-s -w" -o "$STAGE_DIR/$BIN_NAME" .

for pair in avcodec:61 avdevice:61 avfilter:10 avformat:61 avutil:59 swresample:5 swscale:8; do
  name="${pair%%:*}"
  major="${pair##*:}"
  src="$(find "$FFMPEG_PREFIX/lib" -maxdepth 1 -name "lib${name}.so.${major}*" | sort | head -n 1)"
  if [ -z "$src" ]; then
    echo "missing FFmpeg runtime library lib${name}.so.${major} under $FFMPEG_PREFIX/lib" >&2
    exit 1
  fi
  cp -L "$src" "$STAGE_DIR/lib${name}.so.${major}"
done

# Bundle every non-glibc transitive dependency next to the binary.
queue=("$STAGE_DIR/$BIN_NAME" "$STAGE_DIR"/lib*.so.*)
while [ "${#queue[@]}" -gt 0 ]; do
  lib="${queue[0]}"
  queue=("${queue[@]:1}")
  while read -r name arrow target _rest; do
    case "$name" in
      ld-linux*|linux-vdso*|libc.so.6|libm.so.6|libdl.so.2|libpthread.so.0|librt.so.1|libresolv.so.2|libutil.so.1|libmvec.so.1|libanl.so.1|libnsl.so.1|libgcc_s.so.1|libstdc++.so.6)
        continue
        ;;
    esac
    if [ "$arrow" = "=>" ]; then
      if [ "$target" = "not found" ]; then
        echo "unresolved shared library dependency: $name (required by $(basename "$lib"))" >&2
        exit 1
      fi
      dep="$target"
    else
      dep="$name"
    fi
    base="$(basename "$dep")"
    case "$base" in
      ld-linux*|linux-vdso*|libc.so.6|libm.so.6|libdl.so.2|libpthread.so.0|librt.so.1|libresolv.so.2|libutil.so.1|libmvec.so.1|libanl.so.1|libnsl.so.1|libgcc_s.so.1|libstdc++.so.6)
        continue
        ;;
    esac
    if [ ! -f "$STAGE_DIR/$base" ]; then
      cp -L "$dep" "$STAGE_DIR/$base"
      queue+=("$STAGE_DIR/$base")
    fi
  done < <(LD_LIBRARY_PATH="$FFMPEG_PREFIX/lib:$STAGE_DIR:${LD_LIBRARY_PATH:-}" ldd "$lib" 2>/dev/null || true)
done

# Ensure every bundled ELF resolves its own dependencies from the package directory.
patchelf --set-rpath '$ORIGIN' "$STAGE_DIR/$BIN_NAME"
for lib in "$STAGE_DIR"/*.so*; do
  patchelf --set-rpath '$ORIGIN' "$lib"
done

if [ ! -f "$FFMPEG_PREFIX/FFMPEG-LICENSE.txt" ]; then
  echo "missing $FFMPEG_PREFIX/FFMPEG-LICENSE.txt; remove the cached FFmpeg prefix and rebuild" >&2
  exit 1
fi
cp "$FFMPEG_PREFIX/FFMPEG-LICENSE.txt" "$STAGE_DIR/FFMPEG-LICENSE.txt"
cp "$ROOT_DIR/scripts/THIRD-PARTY-NOTICES.txt" "$STAGE_DIR/THIRD-PARTY-NOTICES.txt"

PLUGIN_ID="$(python3 -c 'import json;print(json.load(open("manifest.json"))["id"])')"
PLUGIN_VERSION="$(python3 -c 'import json;print(json.load(open("manifest.json"))["version"])')"
EXPECTED_CHECK="ok plugin=${PLUGIN_ID} version=${PLUGIN_VERSION} media_protocol=1 transport=grpc/1/mtls"
CHECK_OUT="$(cd "$STAGE_DIR" && env -i PATH=/usr/bin:/bin "./$BIN_NAME" --check)"
if [ "$CHECK_OUT" != "$EXPECTED_CHECK" ]; then
  echo "isolated --check mismatch: got '$CHECK_OUT', want '$EXPECTED_CHECK'" >&2
  exit 1
fi

go run ./cmd/pack -mode package -manifest manifest.json -staging "$STAGING_DIR" -dist "$DIST_DIR" -targets "$TARGET"
