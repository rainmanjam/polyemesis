#!/usr/bin/env bash
# Tests for security-alert.sh, against a fake `gh`. No network, no token, and
# nothing is ever written to GitHub. Needs jq.
#
# Usage:  ./scripts/test-security-alert.sh
# The checks are single-quoted on purpose: `eval` expands them when they run,
# which also hides their use of the variables from shellcheck.
# shellcheck disable=SC2016,SC2034
set -uo pipefail

SCRIPTS="$(cd "$(dirname "$0")" && pwd)"
ALERT="$SCRIPTS/security-alert.sh"
WORKFLOW="$SCRIPTS/../.github/workflows/security.yml"

pass=0; fail=0
ok()   { printf "  \033[32mPASS\033[0m  %s\n" "$1"; pass=$((pass+1)); }
bad()  { printf "  \033[31mFAIL\033[0m  %s\n" "$1"; fail=$((fail+1)); }
step() { printf "\n\033[1m%s\033[0m\n" "$1"; }

command -v jq >/dev/null 2>&1 || { echo "jq is required"; exit 1; }

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# The fake keeps the issue list in $FAKE/issues.json and logs every call.
mkdir "$work/bin"
cat > "$work/bin/gh" <<'FAKE'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$FAKE/calls"
body=""; prev=""
for a in "$@"; do
  [ "$prev" = "--body-file" ] && body="$a"
  prev="$a"
done
save() { jq "$@" "$FAKE/issues.json" > "$FAKE/next.json"; mv -f "$FAKE/next.json" "$FAKE/issues.json"; }
case "${1:-} ${2:-}" in
  "api --paginate")
    [ -z "${FAKE_API_FAILS:-}" ] || { echo "HTTP 502" >&2; exit 1; }
    cat "$FAKE/issues.json" ;;
  "issue create")
    save --arg title "$6" --rawfile body "$body" \
      '. + [{number: (length + 1), title: $title, body: $body, user: {login: "github-actions[bot]"}}]' ;;
  "issue comment") cp "$body" "$FAKE/comment" ;;
  "issue edit") save --argjson n "$3" --rawfile body "$body" 'map(if .number == $n then .body = $body else . end)' ;;
  "issue close") save --argjson n "$3" 'map(select(.number != $n))' ;;
  *) echo "fake gh: unexpected call: $*" >&2; exit 99 ;;
esac
FAKE
chmod +x "$work/bin/gh"

export FAKE="$work/state"
reset() { mkdir -p "$FAKE"; echo '[]' > "$FAKE/issues.json"; : > "$FAKE/calls"; : > "$FAKE/comment"; }

# run <govulncheck> <npm-audit> <gitleaks> <semgrep> [event] [ref]
run() {
  : > "$FAKE/calls"
  PATH="$work/bin:$PATH" \
    RESULT_GOVULNCHECK="$1" RESULT_NPM_AUDIT="$2" RESULT_GITLEAKS="$3" RESULT_SEMGREP="$4" \
    GITHUB_EVENT_NAME="${5:-schedule}" GITHUB_REF="${6:-refs/heads/main}" \
    GH_REPO="owner/repo" RUN_URL="https://example.invalid/runs/1" ALERT_ASSIGNEE="owner" \
    bash "$ALERT" > "$FAKE/out" 2>&1
  rc=$?
}
writes() { grep -cE '^issue (create|comment|edit|close) ' "$FAKE/calls"; }
did() { grep -qE "^issue $1 " "$FAKE/calls"; }
open_count() { jq length "$FAKE/issues.json"; }
body() { jq -r '.[0].body' "$FAKE/issues.json"; }
check() { # description command...
  local what="$1"; shift
  if "$@"; then ok "$what"; else bad "$what"; sed 's/^/        /' "$FAKE/out" "$FAKE/calls"; fi
}
quiet() { [ "$rc" -eq 0 ] && [ "$(writes)" -eq 0 ]; }

step "a failure, then the same failure"
reset
run failure success success success
check "the first failure opens one issue" eval '[ $rc -eq 0 ] && did create && [ $(open_count) -eq 1 ]'
check "it has the plain title" eval '[ "$(jq -r ".[0].title" "$FAKE/issues.json")" = "Security check is failing on main" ]'
check "it names the failed part and links the run" eval 'body | grep -q "Go code" && body | grep -q "example.invalid/runs/1" && ! body | grep -q JavaScript'
check "it is assigned to the owner, who is then notified" grep -qE "^issue create .*--assignee owner$" "$FAKE/calls"
check "it mentions nobody" eval '! body | grep -q "@"'
run failure success success success push
check "the same failure again is quiet" quiet

step "the failing set changes"
run failure failure success success
check "a changed set comments once and opens nothing" eval '[ $rc -eq 0 ] && did comment && ! did create && grep -q JavaScript "$FAKE/comment"'
run failure failure success success
check "and the new set is then quiet" quiet
run success failure success success
check "a shrinking set comments too" eval 'did comment && ! did close'

step "cancelled and unclear runs"
run cancelled cancelled cancelled cancelled
check "a cancelled run does nothing" quiet
run success cancelled success success
check "a partly cancelled run is not a pass" quiet
run success skipped success success
check "a skipped scan is an error, never a pass" eval '[ $rc -ne 0 ] && [ $(writes) -eq 0 ]'
run success "" success success
check "a missing result is an error, never a pass" eval '[ $rc -ne 0 ] && [ $(writes) -eq 0 ]'
run success cancelled failure success
check "a real failure beside a cancelled scan is still reported" did comment

step "runs that must never touch the tracker"
for event in pull_request workflow_dispatch; do
  run failure failure failure failure "$event"
  check "$event: no gh call at all" eval '[ $rc -eq 0 ] && [ ! -s "$FAKE/calls" ]'
done
run success success success success push refs/heads/feature/x
check "another branch: no gh call at all" eval '[ $rc -eq 0 ] && [ ! -s "$FAKE/calls" ]'

step "recovery"
run success success success success push
check "a full pass comments and closes" eval '[ $rc -eq 0 ] && did close && grep -q -- "--comment All security scans passed" "$FAKE/calls" && [ $(open_count) -eq 0 ]'
run success success success success
check "a pass with no alert writes nothing" quiet

step "not ours, and not knowable"
reset
echo '[{"number":7,"title":"Security check is failing on main","body":"","user":{"login":"someone"}}]' > "$FAKE/issues.json"
run success success success success
check "somebody else's issue with our title is not closed" quiet
reset
export FAKE_API_FAILS=1
run failure success success success
unset FAKE_API_FAILS
check "if the lookup fails, nothing is opened and the step fails" eval '[ $rc -ne 0 ] && [ $(writes) -eq 0 ]'

step "the workflow is wired to it"
# Every job in security.yml is a scan, except the alert itself and the shim
# that only repeats npm-audit's verdict. A new scan has to be added to both.
jobs="$(sed -n '/^jobs:/,$p' "$WORKFLOW" | sed -n 's/^  \([a-z0-9_-]*\):$/\1/p' | grep -vxE 'alert|npm-audit-result')"
alert_job="$(sed -n '/^  alert:/,$p' "$WORKFLOW")"
in_alert() { grep -qF -- "$1" <<<"$alert_job"; }
needs=" $(sed -n 's/^    needs: \[\(.*\)\]$/\1/p' <<<"$alert_job" | tr -d ',') "
for job in $jobs; do
  var="RESULT_$(printf '%s' "$job" | tr 'a-z-' 'A-Z_')"
  check "the alert job waits for $job and passes its result on" eval \
    '[[ "$needs" == *" $job "* ]] && in_alert "$var: \${{ needs.$job.result }}" && grep -q "^record $job \"\${$var:-}\"" "$ALERT"'
done
check "all four scans were found" eval '[ $(wc -w <<<"$jobs") -ge 4 ]'
check "the alert job runs only on schedule and push on main, never a cancelled run" \
  in_alert "if: \${{ !cancelled() && github.ref == 'refs/heads/main' && (github.event_name == 'schedule' || github.event_name == 'push') }}"
check "the alert job names the repository owner as assignee" in_alert "ALERT_ASSIGNEE: \${{ github.repository_owner }}"
check "only the alert job may write issues" eval '[ "$(grep -cE "^ +issues: write" "$WORKFLOW")" -eq 1 ] && in_alert "issues: write"'

printf "\n%d passed, %d failed\n" "$pass" "$fail"
[ "$fail" -eq 0 ]
