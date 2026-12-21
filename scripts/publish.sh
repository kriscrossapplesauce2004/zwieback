#!/bin/sh
# Publishes dist/ to the orphan `bin` branch that install.sh downloads from.
# The branch is force-pushed as a single commit so old binaries don't pile up
# in the repository. Run `make publish`.
set -eu
cd "$(dirname "$0")/.."
for f in zwieback-x86_64 zwieback-aarch64 SHA256SUMS VERSION; do
	[ -f "dist/$f" ] || { echo "missing dist/$f; run make all" >&2; exit 1; }
done
(cd dist && sha256sum -c SHA256SUMS >/dev/null)
ver=$(cat dist/VERSION)
entry() { printf '%s blob %s\t%s\n' "$1" "$(git hash-object -w "dist/$2")" "$2"; }
tree=$({
	entry 100755 zwieback-x86_64
	entry 100755 zwieback-aarch64
	entry 100644 SHA256SUMS
	entry 100644 VERSION
} | git mktree)
commit=$(git commit-tree "$tree" -m "zwieback $ver binaries (from $(git rev-parse --short HEAD))")
git push -f origin "$commit:refs/heads/bin"
echo "published $ver"
