#!/bin/sh
# Writes build/THIRD_PARTY_NOTICES.txt: the licence of every package linked into
# the darwin or linux davdrive binaries, then the NOTICE files of their modules.
# MIT, BSD and Apache-2.0 require the licence texts for binary distribution, and
# Apache-2.0 4(d) also requires a work's NOTICE file to be passed on. Run by
# GoReleaser's before hook for releases and by `mise run notices` locally.
#
# Licence texts and NOTICE files are copied verbatim. One of them, go-nfs-client's
# LICENSE_BSD-2.txt, is Windows-1252 with CRLF line endings upstream, so the
# output is not pure UTF-8; re-encoding a mixed file here would risk corrupting
# the rest of it.
set -eu

out=build/THIRD_PARTY_NOTICES.txt
mkdir -p "$(dirname "$out")"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

rule=$(printf '%80s' '' | tr ' ' =)
dashes=$(printf '%80s' '' | tr ' ' -)

# go-licenses and go list resolve packages for one GOOS, and each OS links
# modules the other does not (purego and go-sysconf on darwin, procfs on
# linux), so both release targets are listed. CGO_ENABLED=0 matches the
# release builds (.goreleaser.yaml): with cgo, rclone would also link
# go-darwin/apfs, which the release binaries do not contain. GOARCH changes
# which packages are linked but not which modules, and licences are per module.
export CGO_ENABLED=0
for os in darwin linux; do
  GOOS=$os go-licenses report . \
    --ignore github.com/ivuorinen/davdrive \
    --template tools/notices.tpl >>"$tmp/licences"
  GOOS=$os go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Dir}}{{end}}{{end}}' . >>"$tmp/modules"
done

{
  cat <<EOF
Third-party notices for davdrive

davdrive release binaries include the packages below. Each is listed with its
licence, followed by the licence text its authors ship. The NOTICE files of
their modules follow the licences. davdrive's own licence is in LICENSE.

EOF

  # A package linked on both OSes appears in both reports; keep its first block.
  # Each block starts with the rule line followed by the package path.
  LC_ALL=C awk -v rule="$rule" '
    $0 == rule {
      getline name
      keep = !(name in seen)
      seen[name] = 1
      if (keep) { print rule; print name }
      next
    }
    keep
  ' "$tmp/licences"

  printf '\n%s\nNOTICE files\n%s\n' "$rule" "$rule"
  # The file names go-licenses' save command treats as NOTICE files.
  sort -u "$tmp/modules" | while read -r path dir; do
    for f in NOTICE NOTICE.txt NOTICE.md; do
      [ -f "$dir/$f" ] || continue
      printf '\n%s/%s\n%s\n' "$path" "$f" "$dashes"
      cat "$dir/$f"
    done
  done
} >"$out"
echo "wrote $out"
