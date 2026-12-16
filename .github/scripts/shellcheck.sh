#!/usr/bin/env bash
# Check every shell script in the repository, with or without a .sh name.
# Templates (*.in) are not scripts yet; their tests check what they become.
set -euo pipefail
scripts=()
while IFS= read -r file; do
	[ -f "$file" ] || continue
	case $file in *.in) continue ;; esac
	if head -n 1 "$file" | LC_ALL=C grep -aqE '^#!.*[/ ](ba|da)?sh( |$)'; then scripts+=("$file"); fi
done < <(git ls-files --cached --others --exclude-standard)
[ "${#scripts[@]}" -gt 0 ]
printf '%s\n' "${scripts[@]}"
shellcheck "${scripts[@]}"
