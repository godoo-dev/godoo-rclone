#!/bin/sh
set -eu

unformatted=$(gofmt -l .)
if [ -n "$unformatted" ]; then
    printf 'Run gofmt on these files:\n%s\n' "$unformatted" >&2
    exit 1
fi

go run github.com/fzipp/gocyclo/cmd/gocyclo@v0.6.0 -over 20 .
go vet ./...
go test ./...
