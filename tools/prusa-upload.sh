#!/usr/bin/env bash
# Stage via the panel's authenticated file API, never via the print queue.
set -euo pipefail
set +x
umask 077
fail() { printf '%s\n' "$*" >&2; exit 1; }
[[ $# == 4 || ( $# == 5 && $5 == --apply-idle-stock ) ]] ||
    fail "Usage: $0 HOST PRINTER IMAGE.hex PROGRAMMER [--apply-idle-stock]"
host=$1 printer=$2 hex=$3 tool=$4
[[ $host =~ ^[a-zA-Z0-9][a-zA-Z0-9.-]*$ && -f $hex && -f $tool ]] || fail 'Invalid host or missing file'
base="http://$host/api/v1/files/sd/"
status="http://$host:8888/firmware"
http=(curl -q -fsS --max-time 90 -H 'Cache-Control: no-cache')
if [[ -n ${PANEL_CURL_CONFIG:-} ]]; then http+=(-K "$PANEL_CURL_CONFIG"); fi
sha() { sha256sum | cut -d' ' -f1; }
image_sha=$(sha < "$hex")
tool_sha=$(sha < "$tool")
ready() {
    "${http[@]}" "$status" | jq -er --arg name "$printer" --arg image "$image_sha" --arg tool "$tool_sha" '
        select(.printer == $name and .image_sha256 == $image and .programmer_sha256 == $tool)
        | .nonce | strings | select(test("^[A-Z2-7]{26}$"))'
}
nonce=$(ready) || fail 'Not idle, wrong printer, unsupported firmware or unapproved files'
# Only the management service receives the password. Keep it out of argv,
# temporary files, and the daemon HTTP API.
IFS= read -rs -p 'Panel admin password: ' password || fail 'Missing password'
[[ $password =~ ^[a-zA-Z0-9]+$ ]] || fail 'Expected an alphanumeric panel password'
dws() {
    "${http[@]}" --digest -K <(printf 'user = "admin:%s"\n' "$password") "$@"
}
put() {
    dws -X PUT -F "file=@-;filename=$1;type=application/octet-stream" "$base" |
        jq -e '.data.result.success == true and (.data.error | not)' >/dev/null
}
for file in avrdude-slic3r prusa.hex; do
    if [[ $file == prusa.hex ]]; then src=$hex expected=$image_sha; else src=$tool expected=$tool_sha; fi
    put "$file" < "$src"
    actual=$(dws "${base}${file}?contents&stream" | sha)
    [[ $actual == "$expected" ]] || fail "Readback mismatch: $file"
done
printf 'Staged and verified both files on %s.\n' "$printer"
if [[ $# == 5 ]]; then
    current=$(ready) || fail 'Printer not ready. Not applying.'
    [[ $current == "$nonce" ]] || fail 'Idle session changed. Not applying.'
    printf '%s %s %d\n%s\n' "$nonce" "$image_sha" "$(( $(date +%s) + 90 ))" "$printer" | put prusa.apply ||
        fail "Apply outcome unknown. Check $status before doing anything else."
    printf 'Update requested, not yet verified. Check %s\n' "$status"
fi
