#!/bin/sh
# Self-test of the git guard hooks: pre-commit, commit-msg, pre-push.
# Every case runs in a FRESH throwaway repository (plus a bare "remote") under one new temp dir.
# Fictional patterns and identities only; fake secrets are generated at runtime and never stored elsewhere.
# Nothing is deleted: the temp dir is printed at the end for inspection.
set -u
G="$(cd "$(dirname "$0")" && pwd)"
T=$(mktemp -d "${TMPDIR:-/tmp}/guard-test-XXXXXX")
PATS="$T/outside/patterns.txt"
mkdir -p "$T/outside"
printf '# fictional test patterns\nzeta-host-[0-9]+\ncorp\\.example-internal\\.test\n10\\.99\\.[0-9]+\\.[0-9]+\n(^|[^a-z0-9])jdoe([^a-z0-9]|$)\n' > "$PATS"
ID_NAME="Example Bot"; ID_MAIL="bot@example.invalid"
export TZ=UTC
pass=0; failn=0; n=0; OUT="$T/out"

new_repo() {   # fresh work repo + bare remote, guard configured; cd into the work repo
  n=$((n+1)); R="$T/case$n"
  mkdir -p "$R/work" && git init -q --bare "$R/remote.git" && cd "$R/work" && git init -q -b main \
    && git config user.name "$ID_NAME" && git config user.email "$ID_MAIL" \
    && git config core.hooksPath "$G" && git config guard.forbiddenPatternsFile "$PATS" \
    && git config guard.allowedIdentity "$ID_NAME <$ID_MAIL>" && git remote add origin "$R/remote.git"
}
check() {      # name expect command...   expect: ok | block:<text the refusal must contain>
  name=$1; expect=$2; shift 2
  if "$@" >"$OUT" 2>&1; then got=ok; else got=block; fi
  why=${expect#block:}
  if [ "$got" = "${expect%%:*}" ] && { [ "$got" = ok ] || grep -qF -- "$why" "$OUT"; }; then
    pass=$((pass+1)); echo "PASS  $name ($got)"
  else failn=$((failn+1)); echo "FAIL  $name (expected $expect, got $got)"; sed 's/^/      /' "$OUT"; fi
}
quiet() {      # name text — the last hook output must not contain text
  if grep -qF -- "$2" "$OUT"; then failn=$((failn+1)); echo "FAIL  $1"; else pass=$((pass+1)); echo "PASS  $1"; fi
}
cm()   { git add -A && git commit -q -m "$1"; }
cmnv() { git add -A && git commit -q --no-verify -m "$1"; }   # simulates a commit made where the hooks did not run
fake_token() { echo "ghp_$(head -c 400 /dev/urandom | tr -dc 'A-Za-z0-9' | head -c 36)"; }

echo "== pre-commit: content, names, configuration"
new_repo; git config --unset guard.forbiddenPatternsFile; echo hello > a.txt
check "1  no patterns file configured -> blocked" "block:no forbidden-patterns file configured" cm c
new_repo; cat "$PATS" > inside.txt; git config guard.forbiddenPatternsFile "$PWD/inside.txt"; echo hi > b.txt
check "2  patterns file inside the repository -> blocked" "block:must live OUTSIDE the repository" cm c
new_repo; printf '# only comments\n\n' > "$T/outside/empty.txt"; git config guard.forbiddenPatternsFile "$T/outside/empty.txt"; echo hi > b.txt
check "3  empty patterns file -> blocked" "block:has no patterns" cm c
new_repo; echo "clean change" > c.txt
check "4  clean change -> allowed" ok cm "add notes"
new_repo; tok=$(fake_token); printf 'GITHUB_TOKEN = "%s"\n' "$tok" > config.py
check "5  staged GitHub token -> blocked (gitleaks)" "block:gitleaks reported a possible secret in the staged" cm c
quiet "6  secret value not printed" "$tok"
new_repo; echo "deploy to zeta-host-7 tonight" > notes.md
check "7  forbidden pattern in content -> blocked" "block:forbidden pattern in staged changes" cm c
quiet "8  matched text not printed" "zeta-host-7"
new_repo; mkdir -p docs && echo ok > "docs/corp.example-internal.test.md"
check "9  forbidden pattern in a file name -> blocked" "block:forbidden pattern in a staged file name" cm c
new_repo; echo x > d.txt
check "10 gitleaks missing from PATH -> blocked" "block:gitleaks is not installed" env PATH=/usr/bin:/bin sh -c 'git add -A && git commit -q -m c'

echo "== pre-commit: identity and timezone"
new_repo; git config --unset guard.allowedIdentity; echo x > e.txt
check "11 no allowed identity configured -> blocked" "block:no allowed identity configured" cm c
new_repo; echo x > e.txt; git add -A
check "12 different author name -> blocked" "block:author identity is not the allowed identity" git commit -q -m c --author "Jane Roe <$ID_MAIL>"
new_repo; git config user.email "jdoe@example.invalid"; echo x > e.txt
check "13 private e-mail as identity -> blocked" "block:identity is not the allowed identity" cm c
quiet "14 identity not printed" "jdoe@example.invalid"
new_repo; echo x > e.txt; git add -A
check "15 local timezone (Asia/Tokyo) -> blocked" "block:date is not in UTC" env TZ=Asia/Tokyo git commit -q -m c
new_repo; echo x > e.txt; git add -A
check "16 author date with +0100 -> blocked" "block:author date is not in UTC" git commit -q -m c --date "2026-01-01T10:00:00+0100"
new_repo; echo x > e.txt; git add -A
check "17 old date given in UTC -> allowed" ok git commit -q -m c --date "2026-01-01T10:00:00+0000"

echo "== commit-msg"
new_repo; echo x > f.txt
check "18 forbidden pattern in the message -> blocked" "block:forbidden pattern in the commit message" cm "fix deploy on zeta-host-3"
quiet "19 matched text not printed" "zeta-host-3"
new_repo; echo x > f.txt; tok=$(fake_token)
check "20 secret in the message -> blocked" "block:possible secret in the commit message" cm "temporary token $tok"
quiet "21 secret value not printed" "$tok"
new_repo; echo x > f.txt; printf 'update docs\n\n# moved from zeta-host-4\n' > "$T/msg$n"; git add -A
check "22 '#' line with a forbidden pattern (-F keeps it) -> blocked" "block:forbidden pattern in the commit message" git commit -q -F "$T/msg$n"
new_repo; echo x > f.txt
check "23 clean message -> allowed" ok cm "update docs"

echo "== pre-push: everything that leaves the machine"
new_repo; echo one > g.txt; cm "first"
check "24 clean history -> push allowed" ok git push -q origin main
echo two > h.txt; cm "second"
check "25 only new commits checked, clean -> push allowed" ok git push -q origin main
new_repo; echo "server zeta-host-9" > i.txt; cmnv "add i"; echo "server example" > i.txt; cm "clean i"
check "26 forbidden content removed later but in history -> push blocked" "block:i.txt:1: forbidden pattern" git push -q origin main
quiet "27 matched text not printed" "zeta-host-9"
check "28 remote received nothing" ok test "$(git --git-dir="$R/remote.git" rev-list --all | wc -l)" -eq 0
new_repo; echo x > j.txt; cmnv "notes about corp.example-internal.test"
check "29 forbidden pattern in an old message -> push blocked" "block:message line 1: forbidden pattern" git push -q origin main
new_repo; tok=$(fake_token); printf 'TOKEN = "%s"\n' "$tok" > k.py; cmnv "k"; echo 'TOKEN = ""' > k.py; cm "remove token"
check "30 secret removed later but in history -> push blocked" "block:possible secret in the commits being pushed" git push -q origin main
quiet "31 secret value not printed" "$tok"
new_repo; echo x > l.txt; git add -A; TZ=Asia/Tokyo git commit -q --no-verify -m "l"
check "32 commit with a local timezone in history -> push blocked" "block:date is not in UTC" git push -q origin main
new_repo; echo x > m.txt; git add -A; git commit -q --no-verify -m "m" --author "Jane Roe <jane@example.invalid>"
check "33 commit by another identity in history -> push blocked" "block:identity is not the allowed identity" git push -q origin main
new_repo; echo x > o.txt; cm "o"
check "34 forbidden branch name on the remote -> push blocked" "block:name of the pushed ref" git push -q origin main:zeta-host-5
new_repo; echo "server zeta-host-8" > q.txt; cmnv "q"; git update-ref refs/remotes/origin/main HEAD
check "36 stale remote-tracking ref claims it is pushed -> still scanned, blocked" "block:q.txt:1: forbidden pattern" git push -q origin main
new_repo; echo ok > r.txt; cm "r"; git push -q origin main; echo "via zeta-host-2" > r.txt; cmnv "r2"
check "37 update of an existing branch with a bad commit -> push blocked" "block:r.txt:1: forbidden pattern" git push -q origin main
new_repo; echo x > p.txt; cm "p"
check "35 gitleaks missing from PATH -> push blocked" "block:gitleaks is not installed" env PATH=/usr/bin:/bin git push -q origin main

echo "-----"; echo "$pass passed, $failn failed   (temp dir: $T)"
[ "$failn" -eq 0 ]
