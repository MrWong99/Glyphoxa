#!/usr/bin/env bash
# deploy/saas/update.sh — update a deploy/saas/install.sh deployment to the
# latest released Glyphoxa version (or a pinned one) and migrate the schema.
#
# What it does, in order:
#   1. loads the install state (/etc/glyphoxa/install.env, or --config-dir)
#      and targets the same cluster the install did;
#   2. resolves the latest published release (or --version vX.Y.Z);
#   3. refuses same-version re-runs and DOWNGRADES — rolling an open-admission
#      deployment back across the ADR-0055 boundary boots in allowlist posture
#      and evicts every signup (saas-operations.md's rollback caveat); --force
#      overrides both refusals once you have read that caveat;
#   4. when a backup CronJob is configured, takes a pre-upgrade pg_dump and
#      waits for it — an upgrade without a fresh dump is a bet, not an update;
#   5. downloads the target release's source tarball, idempotently adopts any
#      pre-existing hook-managed Postgres StatefulSet/Service into the Helm
#      release in place (no Postgres restart), and `helm upgrade`s with ITS
#      chart and its image tag — chart and image move in lockstep, and the
#      chart's pre-upgrade migrate hook brings the schema current BEFORE the
#      new pod rolls (ADR-0031/0034; `all` mode uses a Recreate strategy, so
#      expect a brief outage — schedule around live Voice Sessions);
#   6. verifies the rollout and records the new version in the state file.
#
# --dry-run resolves + prints the plan without touching the cluster.
set -euo pipefail

GX_CONFIG_DIR="${GX_CONFIG_DIR:-/etc/glyphoxa}"
GX_TARGET_VERSION="${GX_TARGET_VERSION:-}"   # empty = latest published release
FORCE=""
SKIP_BACKUP=""
DRY_RUN=""

usage() {
  cat <<'EOF'
usage: update.sh [options]

Options:
  --version vX.Y.Z   update to this released version (default: latest release)
  --config-dir DIR   where install.sh put values/state (default: /etc/glyphoxa)
  --skip-backup      skip the pre-upgrade pg_dump (NOT recommended)
  --force            proceed on same-version re-runs and downgrades. A
                     downgrade across the ADR-0055 boundary boots an open
                     deployment in allowlist posture and evicts every signup —
                     read docs/deploy/saas-operations.md first.
  --dry-run          resolve versions + print the plan, touch nothing
  -h, --help         this text
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    --version) GX_TARGET_VERSION="${2:?--version needs a tag}"; shift 2 ;;
    --config-dir) GX_CONFIG_DIR="${2:?--config-dir needs a path}"; shift 2 ;;
    --skip-backup) SKIP_BACKUP=1; shift ;;
    --force) FORCE=1; shift ;;
    --dry-run) DRY_RUN=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "update.sh: unknown option '$1' (see --help)" >&2; exit 2 ;;
  esac
done

log()  { printf '\n=== %s ===\n' "$*"; }
note() { printf '    %s\n' "$*"; }
die()  { echo "update.sh: ERROR: $*" >&2; exit 1; }
need_cmd() { command -v "$1" >/dev/null 2>&1 || die "required command '$1' not found"; }

# values_duplicate_keys FILE — prints each top-level key that appears more than
# once, with both line numbers. Only column-0 keys count, so comments, nested
# keys and list items are ignored. YAML keeps one of two same-named blocks and
# helm drops the other without a word (#693), so the file is refused instead.
values_duplicate_keys() {
  awk '/^[A-Za-z_][A-Za-z0-9_.-]*:([ \t]|$)/ {
    k = $1; sub(/:.*/, "", k)
    if (k in seen) printf "%s (lines %d and %d)\n", k, seen[k], NR; else seen[k] = NR
  }' "$1"
}

need_cmd curl
need_cmd tar

# ------------------------------------------------------------------- state --
STATE_FILE="${GX_CONFIG_DIR}/install.env"
[ -f "$STATE_FILE" ] \
  || die "no install state at ${STATE_FILE} — run deploy/saas/install.sh first (or pass --config-dir)"

# Parsed line-wise (KEY=raw value), NOT sourced — values like a cron schedule
# contain spaces/globs that `source` would mangle. install.sh writes the file.
while IFS='=' read -r k v; do
  case "$k" in
    GX_*) printf -v "$k" '%s' "$v" ;;
  esac
done <"$STATE_FILE"

for req in GX_RELEASE GX_NAMESPACE GX_VERSION GX_VALUES_FILE; do
  [ -n "${!req-}" ] || die "${STATE_FILE} is missing ${req} — re-run deploy/saas/install.sh"
done
GX_FULLNAME="${GX_FULLNAME:-$GX_RELEASE}"
GX_REPO="${GX_REPO:-MrWong99/Glyphoxa}"
GX_TIMEOUT="${GX_TIMEOUT:-600s}"
[ -f "$GX_VALUES_FILE" ] || die "values file ${GX_VALUES_FILE} (from state) does not exist"
DUP_KEYS="$(values_duplicate_keys "$GX_VALUES_FILE" | paste -sd ';' -)"
[ -z "$DUP_KEYS" ] \
  || die "${GX_VALUES_FILE} repeats a top-level key — YAML keeps only one block and silently drops the other: ${DUP_KEYS}. Merge the blocks into one and re-run."

# values_blank_fallback FILE — succeeds when FILE is an open-mode values file
# from before the Signup Throttle (ADR-0069) whose own plan catalog lacks
# `byok-free`: no web.signupFallbackPlanSlug, so the chart's default
# (`byok-free`) would apply and name no synced plan — which refuses the boot
# behind a platform-keyed signup Plan. A file with no catalog of its own keeps
# the chart's catalog, which has `byok-free`.
values_blank_fallback() {
  local f="$1"
  grep -Eq "^[[:space:]]+admissionMode:[[:space:]]*[\"']?open[\"']?[[:space:]]*(#.*)?$" "$f" || return 1
  ! grep -Eq '^[[:space:]]+signupFallbackPlanSlug:' "$f" || return 1
  grep -Eq '^[[:space:]]+catalog:' "$f" || return 1
  ! grep -Eq "^[[:space:]]*-?[[:space:]]*slug:[[:space:]]*[\"']?byok-free[\"']?[[:space:]]*(#.*)?$" "$f"
}

# Such a file updates with an empty fallback: a BYOK signup Plan never needs
# one; a platform-keyed one then REFUSES Young Accounts and signups past the
# daily trial budget rather than moving them to BYOK, until the operator names
# the BYOK plan.
FALLBACK_ARGS=()
FALLBACK_NOTE=""
if values_blank_fallback "$GX_VALUES_FILE"; then
  FALLBACK_ARGS=(--set-string "web.signupFallbackPlanSlug=")
  FALLBACK_NOTE="${GX_VALUES_FILE} sets no web.signupFallbackPlanSlug and its catalog has no byok-free — \
updating with none (ADR-0069). If web.signupPlanSlug is a platform-keyed trial, add your BYOK plan's slug \
there so Young Accounts and signups past the daily trial budget land on it instead of being refused."
fi

# Target the cluster the install recorded, unless the caller already exported
# a KUBECONFIG of their own.
if [ -z "${KUBECONFIG-}" ] && [ -n "${GX_KUBECONFIG-}" ] && [ -f "$GX_KUBECONFIG" ]; then
  export KUBECONFIG="$GX_KUBECONFIG"
fi
export PATH="${PATH}:/usr/local/bin"   # k3s symlinks kubectl here

# ---------------------------------------------------------------- versions --
log "Resolving versions"

# Deployed version: what the web Deployment actually runs beats the state
# record (someone may have helm-upgraded by hand); fall back to the state.
CURRENT="$GX_VERSION"
if [ -z "$DRY_RUN" ]; then
  need_cmd kubectl
  live="$(kubectl -n "$GX_NAMESPACE" get "deployment/${GX_FULLNAME}-web" \
      -o jsonpath='{.spec.template.spec.containers[0].image}' 2>/dev/null || true)"
  case "$live" in
    *:*) CURRENT="${live##*:}" ;;
  esac
fi

TARGET="$GX_TARGET_VERSION"
if [ -z "$TARGET" ]; then
  # `|| true` so a curl failure reaches the actionable die below instead of
  # errexit killing the script with only curl's terse stderr.
  TARGET="$(curl -fsSL -H 'Accept: application/vnd.github+json' \
      "https://api.github.com/repos/${GX_REPO}/releases/latest" \
    | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1 || true)"
  [ -n "$TARGET" ] || die "could not resolve the latest release of ${GX_REPO} (network? rate limit?) — pin one with --version"
fi

note "deployed: ${CURRENT}"
note "target:   ${TARGET}"

if [ "$TARGET" = "$CURRENT" ] && [ -z "$FORCE" ]; then
  log "Already up to date (${CURRENT}) — nothing to do"
  exit 0
fi

# Refuse when the target is the LOWER version. Plain `sort -V` alone is wrong
# for prerelease tags (GNU version sort puts v1.3.0 BEFORE v1.3.0-rc1 — the
# inverse of semver, so an rc→GA update would be refused and a GA→rc downgrade
# waved through); mapping the semver '-' to dpkg-style '~' (which sorts before
# the bare version) restores semver order for the v1.2.3[-suffix] tags this
# repo cuts (release-image.yml publishes v1.2.3-rc1-style prereleases too). Downgrades are not a symmetric
# operation here: an open-admission deployment rolled back across the ADR-0055
# boundary boots in allowlist posture and evicts every signup (see
# saas-operations.md, rollback caveat).
LOWER="$(printf '%s\n%s\n' "$CURRENT" "$TARGET" | sed 's/-/~/' | sort -V | head -n1 | tr '~' '-')"
if [ "$TARGET" != "$CURRENT" ] \
  && [ "$LOWER" = "$TARGET" ] \
  && [ -z "$FORCE" ]; then
  die "refusing to DOWNGRADE ${CURRENT} -> ${TARGET}: across the ADR-0055 boundary this \
boots an open deployment in allowlist posture and evicts every signup \
(docs/deploy/saas-operations.md). --force if you have read that and mean it."
fi

# The helm arguments after the release and chart, shared by the plan and the
# upgrade so the plan shows exactly what runs.
HELM_ARGS=(
  --namespace "$GX_NAMESPACE"
  --values "$GX_VALUES_FILE"
  --set-string "image.tag=${TARGET}"
  "${FALLBACK_ARGS[@]}"
  --wait --timeout "$GX_TIMEOUT"
)

if [ -n "$DRY_RUN" ]; then
  log "DRY RUN — plan"
  note "would update ${CURRENT} -> ${TARGET} (release '${GX_RELEASE}', namespace '${GX_NAMESPACE}')"
  if [ -n "${GX_BACKUP_CRONJOB-}" ] && [ -z "$SKIP_BACKUP" ]; then
    note "would take a pre-upgrade pg_dump via CronJob '${GX_BACKUP_CRONJOB}'"
  else
    note "would take NO pre-upgrade backup ($([ -n "$SKIP_BACKUP" ] && echo '--skip-backup' || echo 'none configured'))"
  fi
  note "would adopt existing Postgres StatefulSet/Service (${GX_FULLNAME}-postgres) into Helm release '${GX_RELEASE}' if still hook-managed (no restart)"
  note "would helm upgrade with the ${TARGET} chart + image (migrate hook runs first)"
  note "would run: helm upgrade ${GX_RELEASE} <${TARGET} chart> ${HELM_ARGS[*]}"
  [ -z "$FALLBACK_NOTE" ] || note "$FALLBACK_NOTE"
  exit 0
fi

need_cmd helm
need_cmd kubectl

# ------------------------------------------------------------------ backup --
if [ -n "${GX_BACKUP_CRONJOB-}" ] && [ -z "${GX_BACKUP_RECIPIENT-}" ]; then
  note "WARNING: backup CronJob '${GX_BACKUP_CRONJOB}' writes UNENCRYPTED dumps (ADR-0073). AFTER this update,"
  note "         re-run install.sh of ${TARGET} with GX_BACKUP_RECIPIENT set; see docs/deploy/backup-restore.md"
fi
if [ -n "${GX_BACKUP_CRONJOB-}" ] && [ -z "$SKIP_BACKUP" ]; then
  log "Pre-upgrade backup (CronJob ${GX_BACKUP_CRONJOB})"
  if cj_err="$(kubectl -n "$GX_NAMESPACE" get "cronjob/${GX_BACKUP_CRONJOB}" -o name 2>&1)"; then
    JOB="${GX_BACKUP_CRONJOB}-pre-$(date +%Y%m%d%H%M%S)"
    kubectl -n "$GX_NAMESPACE" create job --from="cronjob/${GX_BACKUP_CRONJOB}" "$JOB"
    # A failed dump ABORTS the update: upgrading without the backup you
    # configured is exactly the surprise this step exists to prevent. Poll
    # both terminal conditions so a deterministic pg_dump failure surfaces in
    # seconds instead of eating the whole timeout.
    t="${GX_TIMEOUT%s}"; case "$t" in *[!0-9]*|"") t=600 ;; esac
    deadline=$((SECONDS + t))
    while :; do
      cond="$(kubectl -n "$GX_NAMESPACE" get "job/${JOB}" \
        -o jsonpath='{range .status.conditions[?(@.status=="True")]}{.type}{end}' 2>/dev/null || true)"
      case "$cond" in
        *Complete*) break ;;
        *Failed*) die "pre-upgrade backup Job ${JOB} FAILED — fix the backup (kubectl -n ${GX_NAMESPACE} logs job/${JOB}), or --skip-backup at your own risk" ;;
      esac
      [ "$SECONDS" -lt "$deadline" ] \
        || die "pre-upgrade backup Job ${JOB} did not complete within ${GX_TIMEOUT} — fix the backup (or --skip-backup at your own risk)"
      sleep 5
    done
    note "dump written under ${GX_BACKUP_DIR:-<backup dir>} on the node"
  elif grep -qi 'notfound' <<<"$cj_err"; then
    # The state promises a backup that is not there — that is a broken backup,
    # not a missing feature: refuse rather than silently update without one.
    die "state names backup CronJob '${GX_BACKUP_CRONJOB}' but namespace '${GX_NAMESPACE}' has none — \
restore it (kubectl apply -f ${GX_CONFIG_DIR}/backup-cronjob.yaml) or pass --skip-backup to update without a backup"
  else
    die "cannot check the backup CronJob: ${cj_err}"
  fi
elif [ -n "$SKIP_BACKUP" ]; then
  note "skipping the pre-upgrade backup (--skip-backup)"
else
  note "WARNING: no backup configured (install.sh's backup option was declined) — updating without one"
fi

# ------------------------------------------------------------------- chart --
log "Fetching the ${TARGET} chart"
WORKDIR="$(mktemp -d)"
trap 'rm -rf "$WORKDIR"' EXIT
curl -fsSL "https://github.com/${GX_REPO}/archive/refs/tags/${TARGET}.tar.gz" \
  | tar -xz -C "$WORKDIR"
CHART_DIR="$(echo "$WORKDIR"/*/deploy/charts/glyphoxa)"
[ -d "$CHART_DIR" ] || die "release ${TARGET} has no deploy/charts/glyphoxa"

# adopt_postgres_resources — idempotently transfers ownership of an existing
# hook-created Postgres StatefulSet and headless Service into the Helm release
# in place (issue #824) so `helm upgrade` adopts them without deleting or
# recreating Postgres. Already-adopted resources and external-DB installs
# (NotFound) are clean no-ops; resources owned by a different Helm release fail
# loudly instead of overwriting ownership.
adopt_postgres_resources() {
  local res meta managed_by rel_name rel_ns hook hook_weight hook_delete
  local -a ann_args
  for res in "statefulset/${GX_FULLNAME}-postgres" "service/${GX_FULLNAME}-postgres"; do
    if ! meta="$(kubectl -n "$GX_NAMESPACE" get "$res" \
      -o jsonpath='{.metadata.labels.app\.kubernetes\.io/managed-by}|{.metadata.annotations.meta\.helm\.sh/release-name}|{.metadata.annotations.meta\.helm\.sh/release-namespace}|{.metadata.annotations.helm\.sh/hook}|{.metadata.annotations.helm\.sh/hook-weight}|{.metadata.annotations.helm\.sh/hook-delete-policy}' 2>&1)"; then
      if grep -qi 'notfound' <<<"$meta"; then
        continue
      fi
      die "cannot inspect ${res} for Helm adoption: ${meta}"
    fi

    IFS='|' read -r managed_by rel_name rel_ns hook hook_weight hook_delete <<<"$meta"

    if { [ -n "$rel_name" ] && [ "$rel_name" != "$GX_RELEASE" ]; } \
      || { [ -n "$rel_ns" ] && [ "$rel_ns" != "$GX_NAMESPACE" ]; }; then
      die "refusing to adopt ${res}: already owned by Helm release '${rel_name:-<unset>}' (namespace '${rel_ns:-<unset>}'), expected '${GX_RELEASE}' ('${GX_NAMESPACE}')"
    fi

    if [ "$managed_by" = "Helm" ] \
      && [ "$rel_name" = "$GX_RELEASE" ] \
      && [ "$rel_ns" = "$GX_NAMESPACE" ] \
      && [ -z "$hook" ] \
      && [ -z "$hook_weight" ] \
      && [ -z "$hook_delete" ]; then
      continue
    fi

    note "adopting ${res} into Helm release '${GX_RELEASE}' (namespace '${GX_NAMESPACE}')"
    if [ "$managed_by" != "Helm" ]; then
      kubectl -n "$GX_NAMESPACE" label "$res" \
        app.kubernetes.io/managed-by=Helm --overwrite
    fi
    ann_args=(
      "meta.helm.sh/release-name=${GX_RELEASE}"
      "meta.helm.sh/release-namespace=${GX_NAMESPACE}"
    )
    [ -n "$hook" ] && ann_args+=("helm.sh/hook-")
    [ -n "$hook_weight" ] && ann_args+=("helm.sh/hook-weight-")
    [ -n "$hook_delete" ] && ann_args+=("helm.sh/hook-delete-policy-")
    kubectl -n "$GX_NAMESPACE" annotate "$res" "${ann_args[@]}" --overwrite
  done
}

# ----------------------------------------------------------------- upgrade --
log "Upgrading ${CURRENT} -> ${TARGET}"
[ -z "$FALLBACK_NOTE" ] || note "$FALLBACK_NOTE"
adopt_postgres_resources
if ! helm upgrade "$GX_RELEASE" "$CHART_DIR" "${HELM_ARGS[@]}"; then
  log "UPGRADE FAILED — diagnostics"
  kubectl -n "$GX_NAMESPACE" get pods -o wide 2>/dev/null || true
  kubectl -n "$GX_NAMESPACE" logs "job/${GX_FULLNAME}-migrate" --tail=40 2>/dev/null || true
  note "roll back with:  helm -n ${GX_NAMESPACE} rollback ${GX_RELEASE}"
  note "                 (then restore the pre-upgrade dump if the migrate hook already ran:"
  note "                  see docs/deploy/backup-restore.md — encrypted dumps need the age private key)"
  note "NOTE the ADR-0055 rollback caveat before rolling an open deployment back."
  die "helm upgrade to ${TARGET} failed"
fi

kubectl -n "$GX_NAMESPACE" rollout status "deployment/${GX_FULLNAME}-web" --timeout "$GX_TIMEOUT"

# ------------------------------------------------------------------- state --
# Record the deployed version (line-rewrite, keeping the rest of the file).
tmp="$(mktemp)"
sed "s/^GX_VERSION=.*/GX_VERSION=${TARGET}/" "$STATE_FILE" >"$tmp"
chmod 600 "$tmp"
mv "$tmp" "$STATE_FILE"

log "Done — ${GX_RELEASE} is on ${TARGET}"
note "deployed image: $(kubectl -n "$GX_NAMESPACE" get "deployment/${GX_FULLNAME}-web" -o jsonpath='{.spec.template.spec.containers[0].image}' 2>/dev/null || echo '<unknown>')"
note "state updated:  ${STATE_FILE}"
