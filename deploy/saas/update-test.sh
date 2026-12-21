#!/usr/bin/env bash
# Self-test for deploy/saas/update.sh — offline, no cluster: exercises the
# version-decision logic through --dry-run against a synthetic install state,
# pinning the target with GX_TARGET_VERSION so no network is touched. Each
# case pins one property (the scripts/ self-test discipline).
set -euo pipefail

cd "$(dirname "$0")/../.."

UPDATE=deploy/saas/update.sh

workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT

pass() { echo "update-test: PASS — $*"; }
fail() { echo "update-test: FAIL — $*" >&2; exit 1; }

# make_state DIR VERSION [extra lines...] — a minimal plausible install state.
make_state() {
  local dir="$1" version="$2"; shift 2
  mkdir -p "$dir"
  : >"$dir/values.yaml"
  {
    echo "GX_RELEASE=glyphoxa"
    echo "GX_FULLNAME=glyphoxa"
    echo "GX_NAMESPACE=glyphoxa"
    echo "GX_VERSION=${version}"
    echo "GX_VALUES_FILE=${dir}/values.yaml"
    printf '%s\n' "$@"
  } >"$dir/install.env"
}

run_update() { # DIR [args...]
  local dir="$1"; shift
  env -i PATH="$PATH" HOME="$workdir" bash "$UPDATE" --config-dir "$dir" "$@" </dev/null
}

# --- 1. no install state must fail, pointing at install.sh -----------------
if out="$(run_update "$workdir/nowhere" --dry-run 2>&1)"; then
  fail "update without install state succeeded"
fi
grep -q 'install.sh' <<<"$out" || fail "the no-state error does not point at install.sh: $out"
pass "missing install state refuses and points at install.sh"

# --- 2. same version is a no-op ---------------------------------------------
d="$workdir/uptodate"; make_state "$d" v1.2.3
out="$(run_update "$d" --dry-run --version v1.2.3 2>&1)" \
  || fail "same-version dry-run exited non-zero: $out"
grep -qi 'up to date' <<<"$out" || fail "same-version run does not say 'up to date': $out"
pass "same-version target is a clean no-op"

# --- 3. downgrades are refused, citing the ADR-0055 caveat ------------------
d="$workdir/downgrade"; make_state "$d" v1.2.3
if out="$(run_update "$d" --dry-run --version v1.1.0 2>&1)"; then
  fail "downgrade v1.2.3 -> v1.1.0 was accepted"
fi
grep -q 'ADR-0055' <<<"$out" || fail "the downgrade refusal does not cite ADR-0055: $out"
pass "downgrade is refused with the ADR-0055 caveat"

# --- 4. --force overrides the downgrade refusal -----------------------------
out="$(run_update "$d" --dry-run --version v1.1.0 --force 2>&1)" \
  || fail "forced downgrade dry-run failed: $out"
grep -q 'v1.2.3 -> v1.1.0' <<<"$out" || fail "forced downgrade plan does not show the version change: $out"
pass "--force allows the downgrade and the plan names both versions"

# --- 5. an upgrade prints a plan naming both versions and the backup posture -
d="$workdir/upgrade"; make_state "$d" v1.2.3 "GX_BACKUP_CRONJOB=glyphoxa-pgdump"
out="$(run_update "$d" --dry-run --version v1.3.0 2>&1)" \
  || fail "upgrade dry-run failed: $out"
grep -q 'v1.2.3 -> v1.3.0' <<<"$out" || fail "plan does not show the version change: $out"
grep -q 'glyphoxa-pgdump' <<<"$out" || fail "plan does not mention the pre-upgrade backup CronJob: $out"
out="$(run_update "$d" --dry-run --version v1.3.0 --skip-backup 2>&1)" \
  || fail "upgrade --skip-backup dry-run failed: $out"
grep -q 'NO pre-upgrade backup' <<<"$out" || fail "--skip-backup plan does not admit skipping the backup: $out"
pass "upgrade plan names both versions and the backup posture"

# --- 6. a pre-release-style tag sorts correctly (no false downgrade) --------
d="$workdir/prerelease"; make_state "$d" v1.2.3
out="$(run_update "$d" --dry-run --version v1.2.10 2>&1)" \
  || fail "v1.2.3 -> v1.2.10 was treated as a downgrade (string compare instead of version sort): $out"
pass "version comparison is numeric (v1.2.10 > v1.2.3)"

# --- 7. semver prerelease ordering: rc -> GA is an UPGRADE, GA -> rc is not --
# GNU sort -V alone gets this backwards (v1.3.0 < v1.3.0-rc1); the guard maps
# '-' to '~' to restore semver order (the repo cuts v1.2.3-rc1-style prerelease tags).
d="$workdir/rc-to-ga"; make_state "$d" v1.3.0-rc1
out="$(run_update "$d" --dry-run --version v1.3.0 2>&1)" \
  || fail "the routine rc -> GA update (v1.3.0-rc1 -> v1.3.0) was refused as a downgrade: $out"
grep -q 'v1.3.0-rc1 -> v1.3.0' <<<"$out" || fail "rc -> GA plan does not show the version change: $out"
d="$workdir/ga-to-rc"; make_state "$d" v1.3.0
if out="$(run_update "$d" --dry-run --version v1.3.0-rc1 2>&1)"; then
  fail "the GA -> rc DOWNGRADE (v1.3.0 -> v1.3.0-rc1) was waved through"
fi
grep -q 'ADR-0055' <<<"$out" || fail "the GA -> rc refusal does not cite ADR-0055: $out"
pass "prerelease ordering is semver-correct in both directions"

# --- 8. a values file repeating a top-level key is refused before the plan ---
# YAML keeps only one of two same-named blocks and helm drops the other
# without a word (#693: a second postgres: block lost persistence.size).
d="$workdir/dup-key"; make_state "$d" v1.2.3
cat >"$d/values.yaml" <<'EOF'
postgres:
  persistence:
    size: 20Gi

web:
  enabled: true

postgres:
  resources: {}
EOF
if out="$(run_update "$d" --dry-run --version v1.3.0 2>&1)"; then
  fail "a values file with two top-level postgres: blocks was accepted"
fi
grep -q 'postgres (lines 1 and 8)' <<<"$out" \
  || fail "the duplicate-key refusal does not name the key and both lines: $out"
# Only column-0 keys count: a nested key and a comment of the same name are fine.
cat >"$d/values.yaml" <<'EOF'
# postgres: tuned below
backup:
  postgres:
    enabled: true
postgres:
  persistence:
    size: 20Gi
EOF
out="$(run_update "$d" --dry-run --version v1.3.0 2>&1)" \
  || fail "a nested/commented postgres: next to one top-level block was refused: $out"
pass "a repeated top-level values key is refused with both line numbers; nested keys and comments are not"

# --- 9. an open-mode values file from before the Signup Throttle ------------
# (ADR-0069) names no fallback Plan, so the chart's default (`byok-free`)
# applies. When the file's own plan catalog lacks `byok-free`, that default
# names no synced plan and a platform-keyed signup Plan would refuse the boot:
# the upgrade then passes an empty fallback, and says so. Otherwise the default
# stands. The plan prints the exact helm arguments the upgrade runs with.
blank_arg='--set-string web.signupFallbackPlanSlug='
fallback_case() { # NAME WANT(blank|keep) — values.yaml body on stdin
  local name="$1" want="$2" dd out
  dd="$workdir/fb-$name"; make_state "$dd" v1.2.3
  cat >"$dd/values.yaml"
  out="$(run_update "$dd" --dry-run --version v1.3.0 2>&1)" || fail "$name: dry-run failed: $out"
  grep -q 'helm upgrade glyphoxa' <<<"$out" || fail "$name: the plan does not print the helm arguments: $out"
  if [ "$want" = blank ]; then
    grep -qF -- "$blank_arg" <<<"$out" || fail "$name: the upgrade keeps the chart's fallback default: $out"
    grep -q 'sets no web.signupFallbackPlanSlug' <<<"$out" || fail "$name: the blanked fallback is not called out: $out"
  elif grep -q 'signupFallbackPlanSlug' <<<"$out"; then
    fail "$name: the fallback is touched or called out: $out"
  fi
}
fallback_case custom-catalog blank <<'EOF'
web:
  admissionMode: open
  signupPlanSlug: "table-trial"
plans:
  enabled: true
  catalog:
    plans:
      - slug: "table-trial"
EOF
fallback_case commented-mode blank <<'EOF'
web:
  admissionMode: open   # since the beta
  signupPlanSlug: 'table-free'
plans:
  catalog:
    plans:
      - slug: table-free
EOF
fallback_case single-quoted blank <<'EOF'
web:
  admissionMode: 'open'
plans:
  catalog:
    plans:
      - slug: table-free
EOF
fallback_case catalog-has-byok-free keep <<'EOF'
web:
  admissionMode: open
  signupPlanSlug: beta-trial
plans:
  catalog:
    plans:
      - slug: beta-trial
      - slug: "byok-free"
EOF
fallback_case chart-default-catalog keep <<'EOF'
web:
  admissionMode: open
  signupPlanSlug: beta-trial
EOF
fallback_case fallback-set keep <<'EOF'
web:
  admissionMode: open
  signupFallbackPlanSlug: "table-free"
plans:
  catalog:
    plans:
      - slug: table-free
EOF
fallback_case allowlist keep <<'EOF'
web:
  admissionMode: allowlist
plans:
  catalog:
    plans:
      - slug: table-free
EOF
pass "a pre-throttle open-mode values file whose catalog lacks byok-free upgrades with an empty fallback, and says so"

# --- 10. upgrade dry-run plan mentions Postgres StatefulSet/Service adoption -
d="$workdir/adopt-plan"; make_state "$d" v1.2.3
out="$(run_update "$d" --dry-run --version v1.3.0 2>&1)" \
  || fail "adopt dry-run failed: $out"
grep -q 'adopt existing Postgres StatefulSet/Service' <<<"$out" \
  || fail "dry-run plan does not mention Postgres adoption: $out"
pass "upgrade dry-run plan names the Postgres StatefulSet/Service adoption step"

# --- 11-15. live-adoption upgrade paths (offline, stubbed kubectl/helm/curl) -
# Package the local chart once into a release-shaped tarball so stub curl serves
# it offline without touching the network.
chart_tar="$workdir/chart.tar.gz"
tar -czf "$chart_tar" --transform='s,^,Glyphoxa-v1.3.0/,' deploy/charts/glyphoxa

make_stubs() { # BIN_DIR LOG_FILE STS_META SVC_META [STS_RC] [SVC_RC]
  local bin="$1" log_file="$2" sts_meta="$3" svc_meta="$4"
  local sts_rc="${5:-0}" svc_rc="${6:-0}"
  mkdir -p "$bin"

  cat >"$bin/curl" <<EOF
#!/usr/bin/env bash
cat "${chart_tar}"
EOF
  chmod +x "$bin/curl"

  cat >"$bin/helm" <<EOF
#!/usr/bin/env bash
printf 'helm %s\n' "\$*" >>"${log_file}"
EOF
  chmod +x "$bin/helm"

  cat >"$bin/kubectl" <<EOF
#!/usr/bin/env bash
printf 'kubectl %s\n' "\$*" >>"${log_file}"
# Args start with: -n <ns> <verb> <target> ...
if [ "\${3-}" = "get" ]; then
  case "\${4-}" in
    deployment/*-web)
      printf 'ghcr.io/mrwong99/glyphoxa:v1.2.3'
      exit 0
      ;;
    statefulset/*-postgres)
      if [ "${sts_rc}" -ne 0 ]; then
        printf '%s\n' "${sts_meta}" >&2
        exit "${sts_rc}"
      fi
      printf '%s' "${sts_meta}"
      exit 0
      ;;
    service/*-postgres)
      if [ "${svc_rc}" -ne 0 ]; then
        printf '%s\n' "${svc_meta}" >&2
        exit "${svc_rc}"
      fi
      printf '%s' "${svc_meta}"
      exit 0
      ;;
  esac
fi
exit 0
EOF
  chmod +x "$bin/kubectl"
}

run_update_stubbed() { # BIN_DIR DIR [args...]
  local bin="$1" dir="$2"; shift 2
  env -i PATH="${bin}:${PATH}" HOME="$workdir" bash "$UPDATE" --config-dir "$dir" "$@" </dev/null
}

# --- 11. hook-created Postgres StatefulSet + Service are adopted before upgrade
d="$workdir/adopt-live"; make_state "$d" v1.2.3
bin="$workdir/bin-adopt-live"; logf="$workdir/adopt-live.log"; : >"$logf"
# StatefulSet lacks managed-by + release annotations and has stale hook annotations;
# Service already has managed-by=Helm, lacks release annotations, and has hook annotations.
make_stubs "$bin" "$logf" \
  "|||pre-install,pre-upgrade|-10|before-hook-creation" \
  "Helm|||pre-install,pre-upgrade|-10|before-hook-creation"
out="$(run_update_stubbed "$bin" "$d" --version v1.3.0 --skip-backup 2>&1)" \
  || fail "live-adoption upgrade failed: $out"
grep -q 'kubectl -n glyphoxa label statefulset/glyphoxa-postgres app.kubernetes.io/managed-by=Helm --overwrite' "$logf" \
  || fail "StatefulSet missing managed-by was not labeled: $(cat "$logf")"
if grep -q 'kubectl -n glyphoxa label service/glyphoxa-postgres' "$logf"; then
  fail "Service already carrying managed-by=Helm was redundantly labeled: $(cat "$logf")"
fi
grep -q 'kubectl -n glyphoxa annotate statefulset/glyphoxa-postgres meta.helm.sh/release-name=glyphoxa meta.helm.sh/release-namespace=glyphoxa helm.sh/hook- helm.sh/hook-weight- helm.sh/hook-delete-policy- --overwrite' "$logf" \
  || fail "StatefulSet was not annotated for Helm adoption: $(cat "$logf")"
grep -q 'kubectl -n glyphoxa annotate service/glyphoxa-postgres meta.helm.sh/release-name=glyphoxa meta.helm.sh/release-namespace=glyphoxa helm.sh/hook- helm.sh/hook-weight- helm.sh/hook-delete-policy- --overwrite' "$logf" \
  || fail "Service was not annotated for Helm adoption: $(cat "$logf")"
if grep -q 'kubectl .* delete ' "$logf"; then
  fail "adoption must never delete Postgres resources: $(cat "$logf")"
fi
adopt_line="$(grep -n 'annotate service/glyphoxa-postgres' "$logf" | cut -d: -f1 | head -n1)"
helm_line="$(grep -n '^helm upgrade ' "$logf" | cut -d: -f1 | head -n1)"
[ -n "$adopt_line" ] && [ -n "$helm_line" ] && [ "$adopt_line" -lt "$helm_line" ] \
  || fail "adoption did not run before helm upgrade: $(cat "$logf")"
grep -q '^GX_VERSION=v1.3.0$' "$d/install.env" \
  || fail "install.env was not updated after live-adoption upgrade"
pass "hook-created Postgres StatefulSet/Service are labeled, annotated, and stripped of hook annotations before helm upgrade"

# --- 12. already-adopted Postgres resources are an idempotent no-op ----------
d="$workdir/adopt-idempotent"; make_state "$d" v1.2.3
bin="$workdir/bin-adopt-idempotent"; logf="$workdir/adopt-idempotent.log"; : >"$logf"
make_stubs "$bin" "$logf" "Helm|glyphoxa|glyphoxa|||" "Helm|glyphoxa|glyphoxa|||"
out="$(run_update_stubbed "$bin" "$d" --version v1.3.0 --skip-backup 2>&1)" \
  || fail "already-adopted upgrade failed: $out"
if grep -Eq 'kubectl .* (label|annotate) ' "$logf"; then
  fail "already-adopted resources should not be mutated: $(cat "$logf")"
fi
grep -q '^helm upgrade ' "$logf" || fail "helm upgrade did not run on idempotent path: $(cat "$logf")"
pass "already-adopted Postgres StatefulSet/Service are an idempotent no-op"

# --- 13. missing Postgres (external DB / fresh install) is a clean no-op -----
d="$workdir/adopt-extdb"; make_state "$d" v1.2.3
bin="$workdir/bin-adopt-extdb"; logf="$workdir/adopt-extdb.log"; : >"$logf"
make_stubs "$bin" "$logf" \
  'Error from server (NotFound): statefulsets.apps "glyphoxa-postgres" not found' \
  'Error from server (NotFound): services "glyphoxa-postgres" not found' \
  1 1
out="$(run_update_stubbed "$bin" "$d" --version v1.3.0 --skip-backup 2>&1)" \
  || fail "external-DB upgrade failed: $out"
if grep -Eq 'kubectl .* (label|annotate) ' "$logf"; then
  fail "NotFound Postgres resources should not trigger label/annotate: $(cat "$logf")"
fi
grep -q '^helm upgrade ' "$logf" || fail "helm upgrade did not run on external-DB path: $(cat "$logf")"
pass "missing Postgres resources (external DB / fresh install) are skipped cleanly"

# --- 14. Postgres owned by a different Helm release is refused ---------------
d="$workdir/adopt-conflict"; make_state "$d" v1.2.3
bin="$workdir/bin-adopt-conflict"; logf="$workdir/adopt-conflict.log"; : >"$logf"
make_stubs "$bin" "$logf" "Helm|other-release|glyphoxa|||" "Helm|glyphoxa|glyphoxa|||"
if out="$(run_update_stubbed "$bin" "$d" --version v1.3.0 --skip-backup 2>&1)"; then
  fail "adoption overwrote a StatefulSet owned by another Helm release: $out"
fi
grep -q 'other-release' <<<"$out" || fail "ownership conflict error does not name the existing release: $out"
if grep -Eq '^(helm upgrade|kubectl .* (label|annotate)) ' "$logf"; then
  fail "ownership conflict mutated resources or ran helm upgrade: $(cat "$logf")"
fi
pass "Postgres owned by another Helm release is refused before mutating or upgrading"

# --- 15. non-NotFound kubectl errors fail loudly -----------------------------
d="$workdir/adopt-err"; make_state "$d" v1.2.3
bin="$workdir/bin-adopt-err"; logf="$workdir/adopt-err.log"; : >"$logf"
make_stubs "$bin" "$logf" \
  'Error from server (Forbidden): statefulsets.apps "glyphoxa-postgres" is forbidden' \
  "Helm|glyphoxa|glyphoxa|||" \
  1 0
if out="$(run_update_stubbed "$bin" "$d" --version v1.3.0 --skip-backup 2>&1)"; then
  fail "Forbidden kubectl error during adoption was swallowed: $out"
fi
grep -q 'Forbidden' <<<"$out" || fail "kubectl error did not surface Forbidden: $out"
if grep -q '^helm upgrade ' "$logf"; then
  fail "helm upgrade ran despite adoption inspection error: $(cat "$logf")"
fi
pass "non-NotFound kubectl errors abort adoption before helm upgrade"

echo "update-test: OK"
