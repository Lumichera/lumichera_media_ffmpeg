#!/usr/bin/env bash
# Builds FFmpeg n7.0.2 shared libraries (linux/amd64) into FFMPEG_PREFIX.
# Used by scripts/build-linux.sh when the target prefix does not exist yet.
set -euo pipefail

FFMPEG_VERSION="${FFMPEG_VERSION:-7.0.2}"
FFMPEG_TARBALL_SHA256="8646515b638a3ad303e23af6a3587734447cb8fc0a0c064ecdb8e95c4fd8b389"
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
FFMPEG_PREFIX="${FFMPEG_PREFIX:-$ROOT_DIR/dev/n7.0.2-linux}"
NV_CODEC_HEADERS_TAG="${NV_CODEC_HEADERS_TAG:-n12.2.72.0}"
CACHE_DIR="${FFMPEG_CACHE_DIR:-${TMPDIR:-/tmp}/lumichera-ffmpeg-build}"

if [ -f "$FFMPEG_PREFIX/lib/libavcodec.so.61" ] && [ -f "$FFMPEG_PREFIX/lib/pkgconfig/libavcodec.pc" ]; then
  echo "FFmpeg prefix already present: $FFMPEG_PREFIX"
  exit 0
fi

mkdir -p "$CACHE_DIR" "$FFMPEG_PREFIX"

if [ ! -f "$FFMPEG_PREFIX/lib/pkgconfig/ffnvcodec.pc" ]; then
  if [ ! -d "$CACHE_DIR/nv-codec-headers" ]; then
    git clone --depth 1 --branch "$NV_CODEC_HEADERS_TAG" \
      https://github.com/FFmpeg/nv-codec-headers.git "$CACHE_DIR/nv-codec-headers"
  fi
  make -C "$CACHE_DIR/nv-codec-headers" install PREFIX="$FFMPEG_PREFIX"
fi

tarball="$CACHE_DIR/ffmpeg-$FFMPEG_VERSION.tar.xz"
if [ ! -f "$tarball" ]; then
  curl -fsSL -o "$tarball" "https://ffmpeg.org/releases/ffmpeg-$FFMPEG_VERSION.tar.xz"
fi
echo "$FFMPEG_TARBALL_SHA256  $tarball" | sha256sum -c -

src_dir="$CACHE_DIR/ffmpeg-$FFMPEG_VERSION"
if [ ! -d "$src_dir" ]; then
  tar -xJf "$tarball" -C "$CACHE_DIR"
fi

cd "$src_dir"
export PKG_CONFIG_PATH="$FFMPEG_PREFIX/lib/pkgconfig:${PKG_CONFIG_PATH:-}"

# Feature set intentionally matches the Plugin capabilities: H.264/HEVC/VP9
# software fallbacks, AV1 decode via libdav1d, VAAPI and NVIDIA NVDEC/NVENC.
./configure \
  --prefix="$FFMPEG_PREFIX" \
  --enable-shared --disable-static \
  --disable-doc --disable-debug \
  --enable-gpl --enable-version3 \
  --disable-autodetect \
  --enable-zlib \
  --enable-libx264 --enable-libx265 --enable-libvpx --enable-libdav1d --enable-libopus \
  --enable-ffnvcodec --enable-vaapi --enable-nvenc --enable-nvdec --enable-cuvid

make -j"$(nproc)"
make install

# Bundle the license text next to the installed libraries.
if [ -f "$src_dir/COPYING.GPLv3" ]; then
  cp "$src_dir/COPYING.GPLv3" "$FFMPEG_PREFIX/FFMPEG-LICENSE.txt"
elif [ -f "$src_dir/LICENSE.md" ]; then
  cp "$src_dir/LICENSE.md" "$FFMPEG_PREFIX/FFMPEG-LICENSE.txt"
fi
echo "FFmpeg $FFMPEG_VERSION installed to $FFMPEG_PREFIX"
