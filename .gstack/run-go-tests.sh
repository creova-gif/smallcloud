#!/bin/sh
# gstack pregate runner for Go: {files} expands to repo-relative *_test.go
# paths, but `go test` wants packages — map each file to its directory.
set -e
pkgs=$(for f in "$@"; do d=$(dirname "$f"); [ "$d" = . ] && d=; printf './%s\n' "$d"; done | sort -u)
exec go test -count=1 $pkgs
