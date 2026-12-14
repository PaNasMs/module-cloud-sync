#!/bin/sh
set -eu
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/left" "$work/right"
printf 'marker\n' > "$work/left/access"
printf 'initial\n' > "$work/left/data"
transfer() {
    PATH=/nonexistent dist/bin/server onedrive-transfer --onedrive-upload-cutoff 4M \
        --config /dev/null --cache-dir "$work/cache" --retries 1 "$@"
}
bisync() {
    transfer bisync "$work/left" "$work/right" --track-renames --max-delete-renames-aware --workdir "$work/history" --max-delete 50 "$@"
}
transfer bisync "$work/left" "$work/right" --workdir "$work/history" --max-delete 50 --resync
cmp "$work/left/data" "$work/right/data"
printf 'changed\n' > "$work/right/new"
bisync --check-access --check-filename access
cmp "$work/left/new" "$work/right/new"
transfer lsjson "$work/right" -R --files-only --hash-type md5 --no-mimetype --no-modtime >/dev/null
transfer check "$work/left" "$work/right" --download
transfer hashsum SHA256 --download "$work/right/data" >/dev/null
transfer copyto "$work/right/access" "$work/sentinel"
transfer cat "$work/sentinel" > "$work/received"
cmp "$work/received" "$work/left/access"
transfer copy "$work/right" "$work/backup"
transfer sync "$work/left" "$work/backup" --max-delete 5000

# Genuine deletions still count, even when rename tracking is enabled.
mv "$work/left/data" "$work/deleted-data"
mv "$work/left/new" "$work/deleted-new"
if bisync --check-access --check-filename access 2>"$work/guard"; then
    exit 1
fi
grep -q 'too many deletes' "$work/guard"
cmp "$work/deleted-data" "$work/right/data"
cmp "$work/deleted-new" "$work/right/new"
