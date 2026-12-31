#!/bin/sh
# Prints the license texts of everything linked into the binary: Go itself and each module.
# Fails if a module has no license file. Usage: scripts/notices.sh > THIRD_PARTY_NOTICES.txt
set -eu

print_license() { # name, directory
  found=
  for f in "$2"/LICENSE* "$2"/LICENCE* "$2"/COPYING* "$2"/NOTICE*; do
    [ -f "$f" ] || continue
    found=1
    printf '\n==== %s: %s ====\n\n' "$1" "$(basename "$f")"
    cat "$f"
  done
  [ -n "$found" ] || { echo "no license file for $1 in $2" >&2; exit 1; }
}

echo "telegram-bot-mcp contains the following third-party software."
print_license "Go standard library" "$(go env GOROOT)"

# All release targets, because a dependency can be linked in on one platform only.
modules=$(for target in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64; do
  CGO_ENABLED=0 GOOS=${target%/*} GOARCH=${target#*/} go list -deps \
    -f '{{with .Module}}{{if not .Main}}{{.Path}}@{{.Version}} {{.Dir}}{{end}}{{end}}' .
done | sort -u)
[ -n "$modules" ] || { echo "go list found no modules" >&2; exit 1; }
echo "$modules" | while read -r name dir; do
  print_license "$name" "$dir"
done
