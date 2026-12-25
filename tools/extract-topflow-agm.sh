#!/usr/bin/env bash
# Extract Qualcomm SDX75 AudioReach userspace runtime from a user-supplied
# stock TopFlow (MU5252) p58_system.img into a private tarball for /opt/qti-audio.
# Stock proprietary binaries are NEVER committed into this Git repository.
set -euo pipefail

if [ $# -lt 2 ]; then
  echo "Usage: $0 <path/to/p58_system.img> <output/topflow-agm-runtime.tar.gz>" >&2
  exit 2
fi

IMG="$1"
OUT="$2"
[ -f "$IMG" ] || { echo "Missing image: $IMG" >&2; exit 1; }

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

mkdir -p "$WORK/opt/qti-audio/bin" "$WORK/opt/qti-audio/lib" "$WORK/opt/qti-audio/etc/acdbdata/IDP"

BINS=(
  /usr/bin/servicemanager
  /usr/bin/agm_server
  /usr/bin/agmplay
  /usr/bin/agmcap
  /usr/bin/agmhostless
  /usr/bin/qtitinyplay
  /usr/bin/qtitinycap
  /usr/bin/qtitinymix
  /usr/bin/qtitinypcminfo
  /usr/bin/hal_voice_test
)

LIBS=(
  libagm.so
  libagm_pcm_plugin.so
  libagm_mixer_plugin.so
  libagm_compress_plugin.so
  libagm_pcm_passthrough_plugin.so
  libagm_mixer_passthrough_plugin.so
  libagm_compress_passthrough_plugin.so
  libagmclientwrapper.so
  libagmmixer.so
  libagmproxy.so
  libagmserverwrapper.so
  libar_gsl.so
  libar_osal.so
  libar_util.so
  libats.so
  libaudio_log_utils.so
  libacdb.so
  libacdbdata.so
  libgpr.so
  libspf.so
  libpal.so
  libsndcardparser.so
  libtinyalsa.so
  libtinycompress.so
  libselinux.so.1
)

VERSIONED_LIBS=(
  "libaudioroute.so.0.0.0:libaudioroute.so.0:libaudioroute.so"
  "libcutils.so.0.0.0:libcutils.so.0:libcutils.so"
  "libbinder.so.0.0.0:libbinder.so.0:libbinder.so"
  "libutils.so.0.0.0:libutils.so.0:libutils.so"
  "libbase.so.0.0.0:libbase.so.0:libbase.so"
  "libdmabufheap.so.0.0.0:libdmabufheap.so.0:libdmabufheap.so"
  "libion.so.0.0.0:libion.so.0:libion.so"
  "libexpat.so.1.11.1:libexpat.so.1:libexpat.so"
  "libfts.so.0.0.0:libfts.so.0:libfts.so"
  "libpcre2-8.so.0.11.2:libpcre2-8.so.0:libpcre2-8.so"
  "libstdc++.so.6.0.30:libstdc++.so.6:libstdc++.so"
)

for b in "${BINS[@]}"; do
  base=$(basename "$b")
  debugfs -R "dump $b $WORK/opt/qti-audio/bin/$base" "$IMG" >/dev/null 2>&1 || true
  [ -f "$WORK/opt/qti-audio/bin/$base" ] && chmod 0755 "$WORK/opt/qti-audio/bin/$base"
done

for l in "${LIBS[@]}"; do
  debugfs -R "dump /usr/lib/$l $WORK/opt/qti-audio/lib/$l" "$IMG" >/dev/null 2>&1 || true
done

for spec in "${VERSIONED_LIBS[@]}"; do
  IFS=':' read -r real soname bare <<< "$spec"
  debugfs -R "dump /usr/lib/$real $WORK/opt/qti-audio/lib/$real" "$IMG" >/dev/null 2>&1 || true
  if [ -f "$WORK/opt/qti-audio/lib/$real" ]; then
    ln -sf "$real" "$WORK/opt/qti-audio/lib/$soname"
    ln -sf "$soname" "$WORK/opt/qti-audio/lib/$bare"
  fi
done

for e in card-defs.xml mixer_paths.xml resourcemanager.xml; do
  debugfs -R "dump /etc/$e $WORK/opt/qti-audio/etc/$e" "$IMG" >/dev/null 2>&1 || true
done

for a in acdb_cal.acdb workspaceFile.qwsp; do
  debugfs -R "dump /etc/acdbdata/IDP/$a $WORK/opt/qti-audio/etc/acdbdata/IDP/$a" "$IMG" >/dev/null 2>&1 || true
done

mkdir -p "$(dirname "$OUT")"
tar -C "$WORK" -czf "$OUT" opt/qti-audio
echo "Packaged private AGM runtime: $OUT"
