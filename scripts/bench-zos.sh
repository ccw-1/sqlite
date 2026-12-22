#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
go test -run '^$' -bench . -benchtime=1s -count=3
