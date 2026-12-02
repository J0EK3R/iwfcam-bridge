#!/usr/bin/env bash
# hwtest.sh - hardware acceptance check against a real camera through go2rtc.
#
# Starts a throw-away go2rtc (localhost ports only) with the bridge as exec source,
# fetches one frame and prints only sizes and validity - the picture is deleted
# immediately and never stored (a camera can show a private room).
#
# Required environment:
#   IWFCAM_IP        camera address
#   IWFCAM_PASSWORD  camera password (passed on to go2rtc and the bridge)
#   GO2RTC           path of the go2rtc binary
# Optional:
#   BRIDGE           path of the bridge binary (default: dist/iwfcam-bridge)
#
# Each run logs in to the camera exactly once.
set -euo pipefail

: "${IWFCAM_IP:?set IWFCAM_IP}" "${IWFCAM_PASSWORD:?set IWFCAM_PASSWORD}" "${GO2RTC:?set GO2RTC}"
BRIDGE=$(realpath "${BRIDGE:-$(dirname "$0")/../dist/iwfcam-bridge}")
WORK=$(mktemp -d)
GO2RTC_PID=""

# Stop go2rtc and remove the temporary files on every exit path.
cleanup() {
  [ -n "$GO2RTC_PID" ] && kill -TERM "$GO2RTC_PID" 2>/dev/null || true
  rm -r "$WORK"
}
trap cleanup EXIT

cat > "$WORK/go2rtc.yaml" <<EOF
api:
  listen: "127.0.0.1:1984"
rtsp:
  listen: "127.0.0.1:8554"
webrtc:
  listen: ""
srtp:
  listen: ""
streams:
  cam1: exec:$BRIDGE --ip $IWFCAM_IP --output {output}#killsignal=15#killtimeout=5
EOF

"$GO2RTC" -config "$WORK/go2rtc.yaml" > "$WORK/go2rtc.log" 2>&1 &
GO2RTC_PID=$!
sleep 1

# One frame through go2rtc's RTP/JPEG path.
result=$(curl -s -m 30 -o "$WORK/frame.jpg" -w '%{http_code} %{size_download}' \
  'http://127.0.0.1:1984/api/frame.jpeg?src=cam1')
echo "frame.jpeg: HTTP/bytes = $result"
size=${result#* }
[ "${result%% *}" = 200 ] && [ "$size" -gt 5000 ] || { echo "FAIL: no usable frame"; exit 1; }

# Start of image (FF D8) and end of image (FF D9) markers.
head_hex=$(head -c 2 "$WORK/frame.jpg" | od -An -tx1 | tr -d ' \n')
tail_hex=$(tail -c 2 "$WORK/frame.jpg" | od -An -tx1 | tr -d ' \n')
[ "$head_hex" = ffd8 ] && [ "$tail_hex" = ffd9 ] || { echo "FAIL: not a complete JPEG"; exit 1; }
echo "JPEG markers: ok"
rm "$WORK/frame.jpg"

# Tracks announced by the bridge (needs a consumer to keep the producer alive).
curl -s -m 8 'http://127.0.0.1:1984/api/stream.mjpeg?src=cam1' -o /dev/null &
CONSUMER_PID=$!
sleep 4
echo "tracks:"; curl -s http://127.0.0.1:1984/api/streams | grep -o '"[a-z]*, recvonly, [A-Za-z0-9/]*"' || true
wait "$CONSUMER_PID" || true
echo "PASS"
