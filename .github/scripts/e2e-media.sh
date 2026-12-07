#!/usr/bin/env bash
# Publishes or removes a PR's e2e recordings on the orphan branch `e2e-media` (plans/11b-e2e-tests.md).
#   e2e-media.sh publish <pr> <dir containing pr-<pr>/>     replaces pr-<pr>/ on the branch
#   e2e-media.sh remove  <pr>                                deletes pr-<pr>/ from the branch
# Needs GH_TOKEN and GITHUB_REPOSITORY. This is the only thing that ever pushes to e2e-media, and it
# never force-pushes: a lost race is retried on top of the new tip.
set -euo pipefail
mode=$1; pr=$2; src=${3:-}
work=$(mktemp -d)
here=$(pwd)
[ -n "$src" ] && src=$(cd "$src" && pwd)
cd "$work"
git init -q
git checkout -q -b e2e-media
git config core.autocrlf false
git config user.name "github-actions[bot]"
git config user.email "41898282+github-actions[bot]@users.noreply.github.com"
git remote add origin "https://x-access-token:${GH_TOKEN}@github.com/${GITHUB_REPOSITORY}.git"

for attempt in 1 2 3 4; do
  if git fetch -q origin e2e-media 2>/dev/null; then git reset -q --hard FETCH_HEAD; fi
  rm -rf "pr-${pr}"
  if [ "$mode" = publish ]; then cp -r "$src/pr-${pr}" "pr-${pr}"; fi
  git add -A
  if git diff --cached --quiet; then echo "e2e-media: nothing to change"; break; fi
  git commit -q -m "e2e recordings for PR #${pr} (${mode})"
  if git push -q origin e2e-media; then echo "e2e-media: ${mode} pr-${pr} done"; break; fi
  echo "e2e-media: push raced, retrying ($attempt)"
  sleep $((attempt * 2))
done
cd "$here"; rm -rf "$work"
