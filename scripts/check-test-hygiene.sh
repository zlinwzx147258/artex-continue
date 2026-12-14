#!/usr/bin/env bash
# check-test-hygiene.sh -- R185 false-green guard.
#
# Purpose: a green `go test` run must not be mistaken for "the tests ran".
# This script looks for the structural causes of false green in this repo:
#
#   1. bare t.Skip/t.Skipf on a DATABASE availability condition, which bypasses
#      ARTEX_REQUIRE_TEST_DB and therefore stays green in strict CI;
#   2. a TestMain that abandons the run and calls os.Exit(m.Run()) directly on a
#      skip path, which skips every DB test and still exits 0 under strict mode;
#   3. the strict switch being spelled or interpreted in more than one way.
#
# Exit codes: 0 = clean, 1 = violations found, 2 = usage/setup problem.
#
# This file is pure ASCII on purpose: it runs from Git Bash on Windows, where a
# literal UTF-8 byte in a shell script depends on the console code page. Only
# file:line is printed; skip MESSAGES are never echoed raw.
#
# LIMITATION: the DB markers below are ASCII spellings (postgres / database /
# DSN / ...). A skip message written ONLY in Chinese would not be classified;
# when you add one, either use an ASCII marker in the message or add it here.

set -uo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT" || { echo "cannot cd to $REPO_ROOT" >&2; exit 2; }

VIOLATIONS=0
INFOS=0

say()   { printf '%s\n' "$*"; }
head2() { printf '\n== %s ==\n' "$*"; }
bad()   { VIOLATIONS=$((VIOLATIONS + 1)); printf 'VIOLATION  %s\n' "$*"; }
info()  { INFOS=$((INFOS + 1)); printf 'info       %s\n' "$*"; }

# The DB-availability call sites must go through the packages' single helpers:
#   server/     -> f169DBUnavailable  (F169)
#   db/, agent/ -> f178DBUnavailable  (F178)
# A t.Skip/t.Skipf whose own line states a database condition is a bare skip: it
# answers the strict switch differently from its neighbours.
is_db_skip_line() {
    grep -qiE 'postgres|database|db config|test db|no dsn|DSN|unreachable' <<<"$1"
}

# Guard rails: these skips are deliberate and must stay bare.
#   - refusing to touch the PRODUCTION database is always the correct verdict and
#     must not become a failure under strict mode;
#   - refusing to pollute a shared DB with an isolated-database test (f110);
#   - -short mode, platform not supported, python3 absent: not database facts.
is_justified_skip_line() {
    grep -qiE 'production database|this test creates and drops databases|artex_f110|p-?short|not supported|no volume usage|python3 unavailable|python3 at' <<<"$1"
}

head2 "1. bare database skips (must use f169DBUnavailable / f178DBUnavailable)"
while IFS= read -r hit; do
    [ -z "$hit" ] && continue
    file=${hit%%:*}
    rest=${hit#*:}
    line=${rest%%:*}
    text=${rest#*:}
    case "$file" in
        *f169_dbavail_test.go|*f178_dbavail_test.go) continue ;;   # the helpers themselves
        *f169_autocreate_test.go) continue ;;                       # production-DSN refusals
    esac
    if is_justified_skip_line "$text"; then
        info "$file:$line justified bare skip (kept on purpose)"
        continue
    fi
    # Structural guard, message-agnostic: a skip whose enclosing condition calls a
    # production-DSN / isolated-DB guard is a deliberate refusal, not a false green.
    # This catches guard sites whose message is not written in English.
    ctx=$(sed -n "$((line > 3 ? line - 3 : 1)),${line}p" "$file" 2>/dev/null)
    if grep -qiE 'IsProductionDSN|production database|artex_f110|isolated' <<<"$ctx"; then
        info "$file:$line justified bare skip (enclosing production/isolation guard)"
        continue
    fi
    if is_db_skip_line "$text"; then
        bad "$file:$line bare DB skip bypasses ARTEX_REQUIRE_TEST_DB"
    fi
done < <(grep -rn --include='*_test.go' -E 't\.Skip(f)?\(' server db agent 2>/dev/null)

head2 "2. strict switch wired on every TestMain skip path"
# f108TestMainNoDB covers only "no configuration". A resolved-but-unusable
# database (sql.Open / Ping / pin / advisory lock) used to call os.Exit(m.Run())
# directly: every DB test skipped and the package still exited 0 under strict
# mode. Exactly ONE os.Exit(m.Run()) may remain per TestMain -- the normal end of
# a suite with a healthy database. Comment lines are ignored.
while IFS= read -r hit; do
    [ -z "$hit" ] && continue
    file=${hit%%:*}
    rest=${hit#*:}
    line=${rest%%:*}
    text=${rest#*:}
    trimmed=$(printf '%s' "$text" | sed -e 's/^[[:space:]]*//')
    case "$trimmed" in
        //*|'*'*) continue ;;
    esac
    count=$(grep -c '^[[:space:]]*os\.Exit(m\.Run())' "$file" 2>/dev/null || echo 0)
    if [ "$count" -gt 1 ]; then
        bad "$file:$line  direct os.Exit(m.Run()) on a skip path ignores ARTEX_REQUIRE_TEST_DB"
    fi
done < <(grep -rn --include='*_test.go' 'os\.Exit(m\.Run())' server db agent 2>/dev/null)

head2 "3. ARTEX_REQUIRE_TEST_DB has a single spelling"
# One variable, one meaning. Reading it any other way reintroduces the split.
while IFS= read -r hit; do
    [ -z "$hit" ] && continue
    info "$hit reads ARTEX_REQUIRE_TEST_DB (verify it accepts 1/true)"
done < <(grep -rn --include='*.go' 'Getenv("ARTEX_REQUIRE_TEST_DB")' server db agent llmrec 2>/dev/null)

head2 "4. operational reminder"
say "A run is only evidence when it has: ARTEX_CONFIG + ARTEX_PG_DSN, -v, and a"
say "reported SKIP count. Run the strict pass separately:"
say "  ARTEX_REQUIRE_TEST_DB=1 go test ./server/ -count=1 -v"

printf '\n---------------------------------------------\n'
printf 'violations: %d\n' "$VIOLATIONS"
printf 'informational: %d\n' "$INFOS"
if [ "$VIOLATIONS" -gt 0 ]; then
    say "RESULT: FAIL (false-green sources present)"
    exit 1
fi
say "RESULT: PASS (no bare database skips, strict switch wired)"
exit 0