#!/usr/bin/env bash
# Tells the owner, through one GitHub issue, that the `security` workflow is
# failing on main -- and closes that issue when a later run passes.
#
# WHY THIS EXISTS
#
# The scheduled security run went red week after week and nobody noticed: a
# red run on a schedule blocks nothing and sits on a tab nobody opens.
#
# WHAT IT DOES
#
#   a scan failed, no alert open          open one
#   a scan failed, same set as the alert  nothing
#   a scan failed, different set          comment, and record the new set
#   every scan passed                     comment on the alert and close it
#   cancelled, and nothing failed         nothing: not a failure, not a pass
#
# The failed set is remembered in a hidden marker in the issue body. Not in
# comments, which anyone can write. The issue is matched on its title AND on
# having been opened by the Actions bot, so a look-alike is left alone.
#
# Environment (security.yml's `alert` job sets the first six):
#   RESULT_GOVULNCHECK RESULT_NPM_AUDIT RESULT_GITLEAKS RESULT_SEMGREP
#   GH_REPO RUN_URL
#   GITHUB_EVENT_NAME GITHUB_REF   set by the runner
#   GH_TOKEN                       read by gh itself
#
# Usage:  ./scripts/security-alert.sh
set -euo pipefail

TITLE="Security check is failing on main"
BOT="github-actions[bot]"

# Checked here as well as in the job's `if:`, so that no edit to the workflow
# alone can make a pull request or a branch write to the issue tracker.
case "${GITHUB_EVENT_NAME:-}" in
  schedule | push) ;;
  *) echo "event '${GITHUB_EVENT_NAME:-}' does not raise alerts"; exit 0 ;;
esac
if [ "${GITHUB_REF:-}" != "refs/heads/main" ]; then
  echo "ref '${GITHUB_REF:-}' is not main; no alert"
  exit 0
fi

: "${GH_REPO:?}" "${RUN_URL:?}" "${ALERT_ASSIGNEE:?}"

failed=""   # job ids, comma separated, always in the order below
details=""  # the same jobs in plain language, one bullet each
cancelled=0
unknown=""

record() { # job-id result description
  case "$2" in
    success) ;;
    failure)
      failed="${failed:+$failed,}$1"
      details="${details}- $3 (\`$1\`)"$'\n'
      ;;
    cancelled) cancelled=1 ;;
    *) unknown="$1 reported '$2'" ;;
  esac
}

record govulncheck "${RESULT_GOVULNCHECK:-}" "Known security holes in the Go code's dependencies"
record npm-audit "${RESULT_NPM_AUDIT:-}" "Known security holes in the JavaScript dependencies"
record gitleaks "${RESULT_GITLEAKS:-}" "Passwords or keys committed to the repository"
record semgrep "${RESULT_SEMGREP:-}" "Risky patterns in the source code"

if [ -z "$failed" ]; then
  # "Skipped" or missing means a scan did not run. That must never close an
  # alert, and must not pass quietly either.
  if [ -n "$unknown" ]; then
    echo "::error::cannot tell whether the scans passed: $unknown"
    exit 1
  fi
  if [ "$cancelled" -eq 1 ]; then
    echo "a scan was cancelled and none failed; leaving any alert as it is"
    exit 0
  fi
fi

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# The list API rather than search: search lags behind, and a lagging answer
# opens duplicates. Under `set -e` a failed lookup stops here, so "could not
# look" is never read as "there is no alert".
gh api --paginate \
  "repos/${GH_REPO}/issues?state=open&creator=github-actions%5Bbot%5D&per_page=100" \
  > "$work/issues.json"
numbers="$(jq -r --arg title "$TITLE" --arg bot "$BOT" \
  '.[] | select(.title == $title and .user.login == $bot and .pull_request == null) | .number' \
  "$work/issues.json")"

if [ -z "$failed" ]; then
  if [ -z "$numbers" ]; then
    echo "all scans passed and no alert is open"
    exit 0
  fi
  for n in $numbers; do
    gh issue close "$n" --repo "$GH_REPO" \
      --comment "All security scans passed on main, so this is closed: $RUN_URL"
    echo "closed alert #$n"
  done
  exit 0
fi

marker="<!-- security-alert-failed: $failed -->"
cat > "$work/body.md" <<BODY
The security check failed on the main branch. These parts failed:

${details}
Details of the run: $RUN_URL

This issue is updated if the list of failing parts changes, and closes by itself once a later run on main passes.

$marker
BODY

if [ -z "$numbers" ]; then
  gh issue create --repo "$GH_REPO" --title "$TITLE" --body-file "$work/body.md" \
    --assignee "$ALERT_ASSIGNEE"
  echo "opened an alert for: $failed"
  exit 0
fi

# One alert is the normal case; if there are several, keep the oldest current.
n="$(printf '%s\n' "$numbers" | sort -n | head -n 1)"
previous="$(jq -r --argjson n "$n" '.[] | select(.number == $n) | .body // ""' "$work/issues.json" \
  | sed -n 's/.*<!-- security-alert-failed: \([a-z,-]*\) -->.*/\1/p')"
if [ "$previous" = "$failed" ]; then
  echo "alert #$n already covers: $failed"
  exit 0
fi

cat > "$work/comment.md" <<COMMENT
The list of failing parts has changed. Now failing:

${details}
Details of the run: $RUN_URL
COMMENT
# Comment first: if the edit then fails, the next run comments again, which is
# better than a new set being recorded that nobody was told about.
gh issue comment "$n" --repo "$GH_REPO" --body-file "$work/comment.md"
gh issue edit "$n" --repo "$GH_REPO" --body-file "$work/body.md"
echo "updated alert #$n: $failed"
