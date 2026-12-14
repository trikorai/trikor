#!/bin/sh
# Shallow-clones every repo in test/corpus/repos.txt into test/corpus/repos/ (skips existing ones).
set -u
dir="test/corpus/repos"
mkdir -p "$dir"
grep -v '^#' test/corpus/repos.txt | while read -r repo; do
	[ -n "$repo" ] || continue
	dest="$dir/$(echo "$repo" | tr / _)"
	if [ ! -d "$dest" ]; then
		git clone -q --depth 1 "https://github.com/$repo.git" "$dest" || echo "clone failed: $repo"
	fi
done
