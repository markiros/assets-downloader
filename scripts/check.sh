#!/bin/sh
set -eu

files=$(gofmt -l .)
if [ -n "$files" ]; then
    printf 'Run gofmt on these files:\n%s\n' "$files"
    exit 1
fi

go vet ./...
go test -race -cover ./...
go build -o /dev/null ./...
