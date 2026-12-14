# Shared helpers for the git guard hooks (pre-commit, commit-msg, pre-push). Sourced, never executed.
#
# Configuration (per repository, `git config --local`):
#   guard.forbiddenPatternsFile  path to a file OUTSIDE the repository: one extended regular expression per line,
#                                case-insensitive, # = comment (env GUARD_FORBIDDEN_PATTERNS_FILE overrides it)
#   guard.allowedIdentity        the only author/committer allowed, exactly "Name <email>"
#   guard.requireUtc             true (default) = author and committer dates must be +0000 (a timezone reveals location)
#
# Every check fails closed. Findings name the place and the pattern number, never the matched text.

guard_fail() { printf '%s: %s\n' "${GUARD_HOOK:-guard}" "$*" >&2; exit 1; }

guard_need_gitleaks() {
  command -v gitleaks >/dev/null 2>&1 || guard_fail "gitleaks is not installed — refusing (https://github.com/gitleaks/gitleaks)"
}

# Prints the patterns file path. Use as: pf=$(guard_patterns_file) || exit 1
guard_patterns_file() {
  pf=$(git config --get guard.forbiddenPatternsFile || true)
  [ -n "${GUARD_FORBIDDEN_PATTERNS_FILE:-}" ] && pf=$GUARD_FORBIDDEN_PATTERNS_FILE
  [ -n "$pf" ] || guard_fail "no forbidden-patterns file configured (git config guard.forbiddenPatternsFile /path/outside/repo/patterns.txt)"
  [ -r "$pf" ] && [ -f "$pf" ] || guard_fail "forbidden-patterns file is not readable: configured path does not exist"
  grep -qv '^[[:space:]]*\(#\|$\)' "$pf" || guard_fail "forbidden-patterns file has no patterns (an empty list would let everything through)"
  top=$(git rev-parse --show-toplevel) || guard_fail "not inside a work tree"
  case "$(cd "$(dirname "$pf")" && pwd -P)/" in
    "$(cd "$top" && pwd -P)"/*) guard_fail "the forbidden-patterns file must live OUTSIDE the repository" ;;
  esac
  printf '%s\n' "$pf"
}

# stdin: lines "<label><TAB><text>". $1 = patterns file. Prints "<label>: forbidden pattern #n" per hit.
# Exit 0 = clean, 3 = hit, anything else = scanner error (callers treat every non-zero as a failure).
guard_scan_lines() {
  awk -v pf="$1" '
    BEGIN { n = 0
            while ((r = (getline l < pf)) > 0) { sub(/\r$/, "", l); if (l ~ /^[ \t]*(#|$)/) continue; pat[++n] = tolower(l) }
            if (r < 0) { err = 1; exit } }
    { t = index($0, "\t"); lab = substr($0, 1, t - 1); low = tolower(substr($0, t + 1))
      for (i = 1; i <= n; i++) if (low ~ pat[i]) { printf "  %s: forbidden pattern #%d\n", lab, i; bad = 1 } }
    END { if (err) exit 2; exit bad ? 3 : 0 }'
}

# stdin: unified diff produced with -U0. $1 = label prefix. stdout: "<prefix><path>:<line><TAB><added text>".
guard_diff_lines() {
  awk -v pre="$1" '
    /^\+\+\+ / { f = substr($0, 5); sub(/^b\//, "", f); next }
    /^@@/ { if (match($0, /\+[0-9]+/)) ln = substr($0, RSTART + 1, RLENGTH - 1) - 1; next }
    /^\+/ { ln++; printf "%s%s:%d\t%s\n", pre, f, ln, substr($0, 2) }'
}

# $1 = label, $2 = "Name <email>", $3 = timezone (+hhmm), $4 = patterns file.
# Never prints the identity itself (it may be the private value being blocked).
guard_check_identity() {
  allowed=$(git config --get guard.allowedIdentity || true)
  [ -n "$allowed" ] || guard_fail "no allowed identity configured (git config guard.allowedIdentity 'Name <email>')"
  requtc=$(git config --type=bool --get guard.requireUtc || echo true)
  [ "$2" = "$allowed" ] || guard_fail "$1 identity is not the allowed identity (guard.allowedIdentity)"
  if [ "$requtc" = true ] && [ "$3" != "+0000" ]; then
    guard_fail "$1 date is not in UTC — the timezone reveals a location (commit with TZ=UTC; for an old date: --date='... +0000')"
  fi
  out=$(printf '%s identity\t%s\n' "$1" "$2" | guard_scan_lines "$4") || { printf '%s\n' "$out" >&2; guard_fail "$1 identity matches a forbidden pattern"; }
}
