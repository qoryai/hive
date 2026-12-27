#!/bin/sh
# Print the CHANGELOG.md section of one release, without its heading, for the body of the
# GitHub release:
#
#   scripts/changelog-section.sh 0.3.0
#
# The section starts at the line "## [0.3.0] - <date>" and ends before the next "## "
# heading or the link list at the foot. It fails for a version with no section.
set -eu

version=${1:?usage: changelog-section.sh <version>}

section=$(awk -v heading="## [$version] " '
	index($0, heading) == 1 { found = 1; next }
	found && /^## / { exit }
	found && /^\[/ && /\]: / { exit }
	found { print }
' "$(dirname "$0")/../CHANGELOG.md")

if [ -z "$section" ]; then
	echo "Add a section [$version] to CHANGELOG.md before you tag v$version: it has none, or an empty one" >&2
	exit 1
fi
printf '%s\n' "$section" | sed '/./,$!d'
