#!/usr/bin/env bash
# Write, in Markdown, what the signing job would sign, for the person who
# approves it. VERSION and EPOCH describe the new release; gh finds the last one.
#
#   review.sh RELEASES_DIR ZYGOTE_DIR PACKAGES_DIR
set -euo pipefail
releases=$1
zygote=$2
packages=$3
old=$(mktemp -d)

# The newest published release that has signed releases attached, other than
# this one.
last=
while IFS= read -r tag; do
	[ "$tag" != "$VERSION" ] || continue
	if gh release download "$tag" -R "$GITHUB_REPOSITORY" -D "$old" -p 'chtc-spark*.json' 2>/dev/null; then
		last=$tag
		break
	fi
done < <(gh release list -R "$GITHUB_REPOSITORY" --exclude-drafts --limit 20 --json tagName --jq '.[].tagName')

echo "# Signing $VERSION, epoch $EPOCH"
echo
echo "Commit \`$GITHUB_SHA\`. Approve the \`release-signing\` environment to sign what is below."
echo
if [ -n "$last" ]; then
	echo "Compared with $last: https://github.com/$GITHUB_REPOSITORY/compare/$last...$GITHUB_SHA"
else
	echo "There is no earlier signed release to compare with."
fi
echo
echo "## htc-zygote, which runs as root on every host"
echo
echo '```'
(cd "$zygote" && sha256sum -- *)
echo '```'
echo
echo "Its packages; the signing changes the RPMs, and the update lists them as they are then:"
echo
echo '```'
(cd "$packages" && sha256sum -- *)
echo '```'
for dir in "$releases"/*/; do
	name=$(basename "$dir")
	before=none
	if [ -n "$last" ] && [ -f "$old/$name-$last.json" ]; then before=$old/$name-$last.json; fi
	echo
	echo "## $name"
	echo
	spark/tools/release-diff "$before" "$dir"
done
