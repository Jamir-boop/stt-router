#!/bin/bash
# Patches OpenWhispr in app.asar. The script applies two patches:
#   1. It points the OpenAI Realtime client at the local stt-router.
#   2. It clears the hover look of the dictation pill when the window hides.
# Patch 2 changes the size of one file, so the script rebuilds the asar header
# (sizes, offsets, hashes). All other files keep their bytes.
# The script applies only the missing patches. It writes nothing when a target
# text is not found exactly one time.
# An OpenWhispr update replaces app.asar and removes the patches: run this again.
#   sudo openwhispr-patch.sh            apply
#   sudo openwhispr-patch.sh --restore  put the original file back
set -euo pipefail
ASAR="${OPENWHISPR_ASAR:-/opt/OpenWhispr/resources/app.asar}"
if [ "${1:-}" = "--restore" ]; then
  cp -p "$ASAR.orig" "$ASAR"
  echo "restored $ASAR"
  exit 0
fi
exec python3 -I - "$ASAR" <<'PY'
import hashlib, json, os, shutil, struct, sys
path = sys.argv[1]
URL_OLD = b"wss://api.openai.com/v1/realtime?intent=transcription"
URL_NEW = b"ws://127.0.0.1:8330/v1/realtime?intent=transcription&"
assert len(URL_OLD) == len(URL_NEW)  # same length keeps the file size and every offset valid
# HOVER goes right after ANCHOR. The anchor stays in the patched file, so MARKER shows that the patch is applied.
ANCHOR = b"function cp(){let[e,t]=(0,X.useState)(!1),[n,r]=(0,X.useState)(!1),"
MARKER = b"__owHoverReset"
HOVER = MARKER + b"=(0,X.useEffect)(()=>window.electronAPI?.onMainWindowVisibilityChanged?.(v=>{v||t(!1)}),[]),"


def pack_header(header):
    # Size pickle (u32 4, u32 header pickle size), then header pickle (u32 payload size, u32 JSON length, JSON, zero padding to 4).
    # With padded = JSON length rounded up to 4: header pickle size = 8 + padded, payload size = 4 + padded.
    raw = json.dumps(header, separators=(",", ":"), ensure_ascii=False).encode()
    pad = -len(raw) % 4
    return struct.pack("<4I", 4, 8 + len(raw) + pad, 4 + len(raw) + pad, len(raw)) + raw + bytes(pad)


def packed_files(directory, prefix=""):
    for name, node in directory["files"].items():
        if "files" in node:
            yield from packed_files(node, prefix + name + "/")
        elif "offset" in node:  # unpacked files have no data in the archive
            yield prefix + name, node


with open(path, "rb") as f:
    buf = bytearray(f.read())
json_len = struct.unpack_from("<I", buf, 12)[0]
base = 16 + (json_len + 3) // 4 * 4  # the file data starts here
header = json.loads(buf[16:16 + json_len])
if pack_header(header) != buf[:base]:
    sys.exit("unexpected asar header layout: this OpenWhispr version needs a new patch")
files = list(packed_files(header))


def find(needle):  # every hit inside the data of one packed file: (name, node, position)
    hits = []
    for name, node in files:
        start = base + int(node["offset"])
        end = start + node["size"]
        i = buf.find(needle, start, end)
        while i >= 0:
            hits.append((name, node, i))
            i = buf.find(needle, i + 1, end)
    return hits


old_url, new_url = find(URL_OLD), find(URL_NEW)
anchor, marker = find(ANCHOR), find(MARKER)
if len(old_url) + len(new_url) != 1:
    sys.exit(f"realtime URL: found {len(old_url)} old and {len(new_url)} new, expected 1 in all: this OpenWhispr version needs a new patch")
url_done = bool(new_url)
hover_done = len(anchor) == 1 and buf.startswith(MARKER, anchor[0][2] + len(ANCHOR))
if len(anchor) != 1 or len(marker) != int(hover_done):
    sys.exit(f"pill hover anchor: found {len(anchor)}, expected 1; marker found {len(marker)}, expected {int(hover_done)}: this OpenWhispr version needs a new patch")
if url_done and hover_done:
    print("already patched:", path)
    sys.exit(0)
if not url_done and not hover_done:
    shutil.copy2(path, path + ".orig")  # only a pristine file can become the .orig

_, url_node, url_at = (old_url or new_url)[0]
_, pill, anchor_at = anchor[0]
applied, edits = [], []
if not url_done:
    edits.append((url_at, url_at + len(URL_OLD), URL_NEW))
    applied.append("realtime URL")
if not hover_done:
    at = anchor_at + len(ANCHOR)
    edits.append((at, at, HOVER))
    applied.append("pill hover reset")
    pill_end = int(pill["offset"]) + pill["size"]
    for _, node in files:  # the files stored after the pill move by the inserted length
        if int(node["offset"]) >= pill_end:
            node["offset"] = str(int(node["offset"]) + len(HOVER))
    pill["size"] += len(HOVER)
for start, end, text in sorted(edits, reverse=True):  # last edit first: the earlier positions stay valid
    buf[start:end] = text
for node in (url_node, pill):  # a changed file needs new hashes (this also repairs the stale URL file hash that an older script version left)
    start = base + int(node["offset"])
    data = bytes(buf[start:start + node["size"]])
    block = node["integrity"]["blockSize"]
    node["integrity"].update(hash=hashlib.sha256(data).hexdigest(), blocks=[hashlib.sha256(data[i:i + block]).hexdigest() for i in range(0, len(data), block)])

tmp = path + ".tmp"
with open(tmp, "wb") as f:
    f.write(pack_header(header))
    f.write(memoryview(buf)[base:])
shutil.copymode(path, tmp)
os.replace(tmp, path)
print("patched", path, "(" + ", ".join(applied) + ") - restart OpenWhispr")
PY
