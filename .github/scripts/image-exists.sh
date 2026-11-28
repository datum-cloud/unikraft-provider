#!/usr/bin/env bash
# Usage: image-exists.sh <image-ref> <output-name>
#
# Prints "<output-name>=true" when the registry has <image-ref> and
# "<output-name>=false" when it answers that the tag does not exist. Any other
# failure (auth, network, rate limit) exits non-zero, so a caller never treats
# a broken lookup as a missing image.
set -euo pipefail

ref="$1"
name="$2"

if err="$(docker buildx imagetools inspect "$ref" 2>&1 >/dev/null)"; then
  echo "${name}=true"
# Only the registry's own answer for a missing tag counts as "missing": buildx
# prints "ERROR: <ref>: not found", and some registries say MANIFEST_UNKNOWN.
# A looser match would also catch "command not found" and trigger a rebuild.
elif grep -Eqi -- ': not found[[:space:]]*$|manifest[_ ]unknown' <<<"$err"; then
  echo "${name}=false"
else
  echo "looking up ${ref} failed: ${err}" >&2
  exit 1
fi
