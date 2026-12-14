#!/bin/sh
set -eu
npm ci
npm run build
mkdir -p dist/bin
go test -tags pam ./...
go build -trimpath -tags pam -o dist/bin/server ./cmd/server
sh scripts/test_onedrive.sh
CLOUD_SYNC_TEST_SERVER="$PWD/dist/bin/server" go test -tags pam ./internal/syncer -run "^TestBundledConflictPreference$"
npm test
python3 scripts/test_package.py
python3 scripts/package.py
