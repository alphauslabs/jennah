#!/usr/bin/env bash
set -euo pipefail

EXPECTED_JOBS=(
  build
  test-postgres
  test-spanner
  test-app
  test-docs
  test-deploy
  secrets
)

usage() {
  cat <<'EOF'
Usage: ./scripts/release-tag.sh [--dry-run] <tag>

Creates and pushes an annotated release tag on main only after the default.yml
GitHub Actions workflow and all required CI checks pass for HEAD.

Supported tag formats:
  vMAJOR.MINOR.PATCH
  jnh-vMAJOR.MINOR.PATCH

Options:
  --dry-run   Run all checks and print what would be tagged without modifying git or pushing.
  -h, --help  Show this help message and exit.
EOF
}

die() {
  echo "release-tag: $*" >&2
  exit 1
}

DRY_RUN=0
TAG=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --dry-run)
      DRY_RUN=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    -*)
      die "unknown option: $1"
      ;;
    *)
      if [[ -n "$TAG" ]]; then
        die "unexpected extra argument: $1"
      fi
      TAG="$1"
      shift
      ;;
  esac
done

if [[ -z "$TAG" ]]; then
  usage >&2
  exit 1
fi

if [[ ! "$TAG" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ && ! "$TAG" =~ ^jnh-v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  die "invalid tag '$TAG'; expected vMAJOR.MINOR.PATCH or jnh-vMAJOR.MINOR.PATCH"
fi

for cmd in git gh jq; do
  command -v "$cmd" >/dev/null 2>&1 || die "required tool not found on PATH: $cmd"
done

if [[ -n "$(git status --porcelain)" ]]; then
  die "working tree is not clean; commit or stash changes before tagging"
fi

BRANCH="$(git rev-parse --abbrev-ref HEAD)"
if [[ "$BRANCH" != "main" ]]; then
  die "must be on branch 'main' to tag a release (current branch: '$BRANCH')"
fi

echo "Fetching origin/main and tags..."
git fetch origin main --tags

LOCAL_SHA="$(git rev-parse HEAD)"
ORIGIN_SHA="$(git rev-parse origin/main)"
if [[ "$LOCAL_SHA" != "$ORIGIN_SHA" ]]; then
  die "HEAD ($LOCAL_SHA) does not match origin/main ($ORIGIN_SHA)"
fi

if git rev-parse -q --verify "refs/tags/${TAG}" >/dev/null; then
  die "tag '${TAG}' already exists locally"
fi

if git ls-remote --exit-code --tags origin "refs/tags/${TAG}" >/dev/null 2>&1; then
  die "tag '${TAG}' already exists on origin"
fi

REPO="$(gh repo view --json nameWithOwner --jq '.nameWithOwner')"
[[ -n "$REPO" ]] || die "failed to determine GitHub repository via gh"

echo "Checking default.yml workflow runs for ${REPO}@${LOCAL_SHA} on main..."
RUNS_JSON="$(gh api "repos/${REPO}/actions/workflows/default.yml/runs?head_sha=${LOCAL_SHA}&branch=main&per_page=10")"

SUCCESS_RUN_ID="$(printf '%s' "$RUNS_JSON" | jq -r '
  [.workflow_runs[]? | select(.status == "completed" and .conclusion == "success")] | first | .id // empty
')"
SUCCESS_RUN_URL="$(printf '%s' "$RUNS_JSON" | jq -r '
  [.workflow_runs[]? | select(.status == "completed" and .conclusion == "success")] | first | .html_url // empty
')"

if [[ -z "$SUCCESS_RUN_ID" || -z "$SUCCESS_RUN_URL" ]]; then
  echo "release-tag: no completed green default.yml run found for ${LOCAL_SHA} on main:" >&2
  printf '%s' "$RUNS_JSON" | jq -r '
    if (.workflow_runs | length) == 0 then
      "  (no runs found)"
    else
      .workflow_runs[] | "  - run \(.id): status=\(.status) conclusion=\(.conclusion // "none") \(.html_url)"
    end
  ' >&2
  exit 1
fi

echo "Checking jobs for workflow run ${SUCCESS_RUN_ID} (${REPO}@${LOCAL_SHA})..."
JOBS_JSON="$(gh api "repos/${REPO}/actions/runs/${SUCCESS_RUN_ID}/jobs?per_page=100")"

FAILED=0
for job in "${EXPECTED_JOBS[@]}"; do
  JOB_STATUS="$(printf '%s' "$JOBS_JSON" | jq -r --arg name "$job" '
    [.jobs[]? | select(.name == $name)]
    | sort_by(.completed_at // .started_at // "")
    | last
    | if . == null then "missing" else "\(.status)/\(.conclusion // "none")" end
  ')"
  echo "  - ${job}: ${JOB_STATUS}"
  if [[ "$JOB_STATUS" != "completed/success" ]]; then
    FAILED=1
  fi
done

if [[ "$FAILED" -ne 0 ]]; then
  die "one or more required CI checks are not green for ${LOCAL_SHA}; refusing to tag ${TAG}"
fi

echo "All required checks passed (workflow run: ${SUCCESS_RUN_URL})."

if [[ "$DRY_RUN" -eq 1 ]]; then
  echo "[dry-run] Would create annotated tag '${TAG}' at ${LOCAL_SHA} and push to origin."
  exit 0
fi

git tag -a "$TAG" -m "$TAG"
git push origin "$TAG"
echo "Tagged and pushed ${TAG} at ${LOCAL_SHA}."
