#!/usr/bin/env bash
# Prints the stamp values that //cmd/claude-copilot:push tags the image with,
# and that //deploy/claude-copilot versions the Helm chart with, one
# "KEY value" per line. Bazel runs it from the workspace root before every
# build.
set -euo pipefail

commit=$(git rev-parse --short=12 HEAD)
branch=""
version=""

if [[ -n $(git status --porcelain) ]]; then
	# Uncommitted changes: tag only the commit, marked dirty.
	commit="${commit}-dirty"
else
	branch=$(git rev-parse --abbrev-ref HEAD)
	# A release git tag on HEAD, such as 0.1.0.
	version=$(git describe --tags --exact-match --match '[0-9]*.[0-9]*.[0-9]*' 2>/dev/null || true)
fi

echo "STABLE_GIT_COMMIT ${commit}"
echo "STABLE_GIT_BRANCH ${branch}"
echo "STABLE_VERSION ${version}"
echo "STABLE_VERSION_MINOR ${version%.*}"
echo "STABLE_VERSION_MAJOR ${version%%.*}"

# The Helm chart's version: the release, or else a prerelease named after the
# commit, which `helm install` skips unless you ask for it with --version.
# "git-" keeps a hash of only digits from starting with a 0, which semver
# refuses.
echo "STABLE_CHART_VERSION ${version:-0.0.0-git-${commit}}"
# The image tag the chart deploys: the release, or else the commit.
echo "STABLE_APP_VERSION ${version:-${commit}}"
