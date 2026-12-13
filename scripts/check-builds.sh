#!/bin/sh
set -eu

check_binary() {
    binary="dist/assets-downloader-$1-$2"
    description=$(file -b "$binary")
    if ! printf '%s\n' "$description" | grep -Eq "$3"; then
        echo "Unexpected binary: $binary ($description)" >&2
        exit 1
    fi
}

check_binary darwin amd64 'Mach-O 64-bit executable x86_64'
check_binary darwin arm64 'Mach-O 64-bit executable arm64'
check_binary linux amd64 'ELF 64-bit .*executable, x86-64'
check_binary linux arm64 'ELF 64-bit .*executable, ARM aarch64'

binary="dist/assets-downloader-$(go env GOHOSTOS)-$(go env GOHOSTARCH)"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
"$binary" version
"$binary" init --config "$work/config.yaml"
"$binary" validate --config "$work/config.yaml"
