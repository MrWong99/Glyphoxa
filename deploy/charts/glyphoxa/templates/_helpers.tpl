{{/*
Naming + label helpers shared by every template in the chart.

The names here are load-bearing: the Postgres Service name is what both the
assembled connection URL and the migrate Job's pg_isready wait target resolve
by DNS, so they all flow from one helper.
*/}}

{{/* Base name, honouring nameOverride / fullnameOverride like the Helm starter. */}}
{{- define "glyphoxa.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "glyphoxa.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{- define "glyphoxa.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Common labels stamped on every object. */}}
{{- define "glyphoxa.labels" -}}
helm.sh/chart: {{ include "glyphoxa.chart" . }}
{{ include "glyphoxa.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "glyphoxa.selectorLabels" -}}
app.kubernetes.io/name: {{ include "glyphoxa.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/* Object names derived from the release. */}}
{{- define "glyphoxa.postgres.fullname" -}}
{{- printf "%s-postgres" (include "glyphoxa.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "glyphoxa.secretName" -}}
{{- printf "%s-db" (include "glyphoxa.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "glyphoxa.migrate.fullname" -}}
{{- printf "%s-migrate" (include "glyphoxa.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "glyphoxa.seed.fullname" -}}
{{- printf "%s-seed" (include "glyphoxa.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "glyphoxa.plans.fullname" -}}
{{- printf "%s-plans" (include "glyphoxa.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "glyphoxa.voice.fullname" -}}
{{- printf "%s-voice" (include "glyphoxa.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "glyphoxa.web.fullname" -}}
{{- printf "%s-web" (include "glyphoxa.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "glyphoxa.ollama.fullname" -}}
{{- printf "%s-ollama" (include "glyphoxa.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "glyphoxa.cloudflared.fullname" -}}
{{- printf "%s-cloudflared" (include "glyphoxa.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "glyphoxa.backup.fullname" -}}
{{- printf "%s-backup" (include "glyphoxa.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "glyphoxa.monitoring.fullname" -}}
{{- printf "%s-monitoring" (include "glyphoxa.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "glyphoxa.monitoring.serviceAccountName" -}}
{{- if .Values.monitoring.serviceAccount.create }}
{{- default (include "glyphoxa.monitoring.fullname" .) .Values.monitoring.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.monitoring.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
The backup CronJob's dump container (#520), factored out because it runs in a
different slot depending on the off-site flag: as an initContainer when a push
follows it (Kubernetes gives no ordering between two regular containers, and a
partially-written dump must never be pushed), and as the pod's only container
when it does not.

The image is the SAME Postgres image the chart runs (glyphoxa.postgres.image),
so pg_dump's version always matches the server it dumps — a newer server than
client is the classic "server version mismatch" failure, and pinning them
together makes it unrepresentable.

The dump is custom-format (-Fc): compressed, and the input `pg_restore` takes
(see docs/deploy/backup-restore.md). The DSN comes from the same app Secret key
the app itself uses, so a backup can never target a different database than the
deployment. `set -eu` plus writing the produced filename into /backup/.latest
gives the off-site push an unambiguous handle; rotation runs only AFTER a
successful dump, so a failing dump never deletes the last good one.

The dump is piped through age encryption to the operator's PUBLIC key and only
ever written encrypted (ADR-0073): no plaintext reaches the volume, and nothing
in the cluster can decrypt it. `pipefail` is why this is bash: without it a
failed pg_dump would leave a valid-looking encryption of half a dump. The
rotation also matches the plain `.dump` files an older chart wrote, so those age
out by themselves.

The dump is written under a .partial name and renamed only on success: a
pg_dump killed mid-write (DB restart, OOM, ENOSPC on the PVC) must never leave
a truncated file matching the glyphoxa-*.dump glob the restore runbook (and the
next retry's rotation) trusts. Stale partials from crashed runs are swept at
start so retried Jobs cannot accumulate them toward a disk-full wedge.
*/}}
{{- define "glyphoxa.backup.dumpContainer" -}}
- name: pg-dump
  image: {{ include "glyphoxa.postgres.image" . }}
  imagePullPolicy: {{ .Values.postgres.image.pullPolicy }}
  command: ["/bin/bash", "-c"]
  args:
    - |
      set -euo pipefail
      rm -f /backup/*.partial
      dump="/backup/glyphoxa-$(date -u +%Y%m%dT%H%M%SZ).dump.age"
      pg_dump "$GLYPHOXA_DATABASE_URL" -Fc | /tools/glyphoxa backup encrypt -to "$GLYPHOXA_BACKUP_RECIPIENT" > "${dump}.partial"
      mv "${dump}.partial" "${dump}"
      printf '%s' "${dump}" > /backup/.latest
      find /backup \( -name 'glyphoxa-*.dump.age' -o -name 'glyphoxa-*.dump' \) -mtime +{{ .Values.backup.retentionDays }} -delete
      echo "backup: wrote ${dump} (encrypted, retention {{ .Values.backup.retentionDays }}d)"
  env:
    - name: GLYPHOXA_DATABASE_URL
      valueFrom:
        secretKeyRef:
          name: {{ include "glyphoxa.secretName" . }}
          key: database-url
    - name: GLYPHOXA_BACKUP_RECIPIENT
      value: {{ .Values.backup.encryption.recipient | quote }}
  volumeMounts:
    - name: backup
      mountPath: /backup
    - name: tools
      mountPath: /tools
      readOnly: true
  resources:
    {{- toYaml .Values.backup.resources | nindent 4 }}
{{- end }}

{{/*
The init container that brings the encryption tool to the dump container
(ADR-0073): the Postgres image has none, and the app image is FROM scratch, so
the static app binary copies itself into a shared emptyDir.
*/}}
{{- define "glyphoxa.backup.toolsContainer" -}}
- name: tools
  image: {{ include "glyphoxa.image" . }}
  imagePullPolicy: {{ .Values.image.pullPolicy }}
  args: ["backup", "install-self", "/tools/glyphoxa"]
  volumeMounts:
    - name: tools
      mountPath: /tools
  resources:
    {{- toYaml .Values.backup.resources | nindent 4 }}
{{- end }}

{{/*
The embeddings endpoint the web/voice pods dial (GLYPHOXA_OLLAMA_URL, ADR-0011).

An explicit ollamaUrl always wins (an external server, a host-network Ollama).
Otherwise, when the chart deploys its OWN Ollama (#517), it derives the
in-cluster Service URL — same helper the Service name comes from, so the two can
never drift. With neither, this renders EMPTY and the callers omit the env var:
the binary keeps its loopback default, which cannot work in a pod, so semantic
memory (L2) stalls loudly while everything else keeps working — the documented
pre-#517 behaviour.
*/}}
{{- define "glyphoxa.ollamaURL" -}}
{{- if .Values.ollamaUrl -}}
{{- .Values.ollamaUrl -}}
{{- else if .Values.ollama.enabled -}}
{{- printf "http://%s:%d" (include "glyphoxa.ollama.fullname" .) (int .Values.ollama.port) -}}
{{- end -}}
{{- end }}

{{/*
Validate the Web Instance Mode (ADR-0005). `web` serves the operator console +
Connect API only; `all` additionally drives the voice loop in-process for
single-pod sessions (ADR-0039). Any other value would deploy a pod that exits(2)
at runtime ("unknown mode"), so reject it at render time with an actionable
message instead — mirroring the snowflake guard's fail-fast philosophy.
*/}}
{{- define "glyphoxa.web.mode" -}}
{{- if or (eq . "web") (eq . "all") -}}
{{- . -}}
{{- else -}}
{{- fail (printf "web.mode must be \"web\" or \"all\", got %q — \"web\" serves the console + Connect API only; \"all\" additionally drives the in-process voice loop (ADR-0039, single-pod)." .) -}}
{{- end -}}
{{- end }}

{{/*
Validate the Admission Mode (ADR-0055). `allowlist` is invite-only: the
Platform Admins (operatorIds) and whoever they admit from the Admin screen, plus
Campaign Guests, may complete a login (ADR-0065). `open` admits any Discord User
who completes OAuth — each signup founds a fresh Tenant; operatorIds stays the
Platform Admin list and is not needed to sign in. The binary
refuses to boot on an unparsable GLYPHOXA_ADMISSION_MODE, so — like
[glyphoxa.web.mode] — reject a bad value at render time with an actionable
message instead of deploying a pod that dies on its boot preflight.
*/}}
{{- define "glyphoxa.web.admissionMode" -}}
{{- if or (eq . "allowlist") (eq . "open") -}}
{{- . -}}
{{- else -}}
{{- fail (printf "web.admissionMode must be \"allowlist\" or \"open\", got %q — \"allowlist\" is invite-only: the web.operatorIds Platform Admins and whoever they admit from the Admin screen (ADR-0065); \"open\" admits any Discord User who completes OAuth (self-signup, ADR-0055)." .) -}}
{{- end -}}
{{- end }}

{{/*
Render a Discord snowflake ID (guild/channel) as an exact string, rejecting any
non-string value with an actionable error.

Snowflakes are 64-bit IDs whose magnitude exceeds float64's 53-bit integer
precision, so a value parsed as a NUMBER is already truncated before any
template logic runs — `111111111111111111` becomes `111111111111111104`. That
happens at the YAML/`--set` boundary (a bare `--set voice.guild=111...`, or
Helm's --reuse-values re-serializing through JSON), where int64 coercion can no
longer recover the lost digits. So rather than silently deploy a pod with a
wrong ID that fails confusingly at runtime, fail the render and tell the operator
to quote it (a YAML string, or `--set-string`).
*/}}
{{- define "glyphoxa.voice.snowflake" -}}
{{- if kindIs "string" . -}}
{{- . -}}
{{- else -}}
{{- fail (printf "Discord snowflake ID %v must be a quoted string, not a number — a 64-bit ID loses precision as a float. Set it as a YAML string (guild: \"111...\") or use --set-string." .) -}}
{{- end -}}
{{- end }}

{{/*
The single Glyphoxa image reference (ADR-0034). tag falls back to the chart
appVersion so an unset tag still pins a matching image.
*/}}
{{- define "glyphoxa.image" -}}
{{- $tag := .Values.image.tag | default .Chart.AppVersion -}}
{{- printf "%s:%s" .Values.image.repository $tag -}}
{{- end }}

{{/* The pgvector Postgres image reference. */}}
{{- define "glyphoxa.postgres.image" -}}
{{- printf "%s:%s" .Values.postgres.image.repository .Values.postgres.image.tag -}}
{{- end }}

{{/*
The voice Deployment's image. It defaults to the shared [glyphoxa.image] (one
image, ADR-0034) but lets voice.image.repository/tag override either field
independently — handy for pinning the voice pod to a different build without
moving the migrate/seed Jobs.
*/}}
{{- define "glyphoxa.voice.image" -}}
{{- $repo := .Values.voice.image.repository | default .Values.image.repository -}}
{{- $tag := .Values.voice.image.tag | default .Values.image.tag | default .Chart.AppVersion -}}
{{- printf "%s:%s" $repo $tag -}}
{{- end }}

{{/*
The web Deployment's image. Like [glyphoxa.voice.image] it defaults to the
shared [glyphoxa.image] (one image, ADR-0034) but lets web.image.repository/tag
override either field independently.
*/}}
{{- define "glyphoxa.web.image" -}}
{{- $repo := .Values.web.image.repository | default .Values.image.repository -}}
{{- $tag := .Values.web.image.tag | default .Values.image.tag | default .Chart.AppVersion -}}
{{- printf "%s:%s" $repo $tag -}}
{{- end }}

{{/*
The app Secret's stringData body (the key: value lines under `stringData:`),
factored into a named template so both secret.yaml renders it AND the web
Deployment can sha256 it for its checksum/secret pod annotation (#121) — a
cross-template `include` of the whole Secret file is not visible to a
single-template helm-unittest suite, but a named partial always is. Keys are
unindented here; the caller applies `nindent 2`. The DB + cipher keys are
unconditional; the shared credential keys are gated on voice-or-web and the web
OAuth keys on web. The bot token and the OAuth keys are `required` under their
gates so a deploy can never start without a working gateway login. The three
provider keys are NOT required: they are only the env fallback of the hybrid
BYOK policy (ADR-0004/ADR-0039) — a BYOK deployment leaves them empty and
Tenants bring their own keys via Provider Configs; only a deployment providing
managed provider usage (platform keys, ADR-0054) fills them. They still always
render under the gate, possibly empty, because the voice/web Deployments
reference them by secretKeyRef unconditionally — omitting the keys would
dead-end the pods at CreateContainerConfigError. `operator-ids` follows the
same render-but-maybe-empty shape with a mode-conditional requirement
(ADR-0055): `required` only in the `allowlist` Admission Mode, where it is the
admission gate; in `open` mode it is the platform-admin list and may be empty.
`open` mode instead requires a non-blank signup plan slug (trimmed, exactly
like the binary's fatal open-mode boot preflight); the slug value itself is
passed through verbatim — the binary trims it again on read.
*/}}
{{- define "glyphoxa.secretStringData" -}}
database-url: {{ include "glyphoxa.databaseURL" . | quote }}
username: {{ .Values.database.user | quote }}
password: {{ .Values.database.password | quote }}
database: {{ .Values.database.name | quote }}
app-secret: {{ required "appSecret is required: a base64-encoded 32-byte credential-cipher key (ADR-0004) the seed Job uses to seal placeholder provider credentials. Generate one with `openssl rand -base64 32`." .Values.appSecret | quote }}
{{- with .Values.blobKey }}
blob-key: {{ . | quote }}
{{- end }}
{{- with .Values.blobKeyPrevious }}
blob-key-previous: {{ . | quote }}
{{- end }}
{{- if or .Values.voice.enabled .Values.web.enabled }}
discord-bot-token: {{ required "discordBotToken is required when voice.enabled or web.enabled: the Discord bot token the voice pod joins the gateway with (and the web tier's base session bot)." .Values.discordBotToken | quote }}
elevenlabs-api-key: {{ .Values.elevenLabsApiKey | quote }}
gemini-api-key: {{ .Values.geminiApiKey | quote }}
groq-api-key: {{ .Values.groqApiKey | quote }}
anthropic-api-key: {{ .Values.anthropicApiKey | quote }}
{{- include "glyphoxa.llmDefaultGuard" . }}
{{- end }}
{{- if .Values.web.enabled }}
discord-oauth-client-id: {{ required "web.oauth.clientId is required when web.enabled: the Discord OAuth application's Client ID (ADR-0016/0039). A Web Instance refuses to boot without a usable login (ADR-0041)." .Values.web.oauth.clientId | quote }}
discord-oauth-client-secret: {{ required "web.oauth.clientSecret is required when web.enabled: the Discord OAuth application's Client Secret." .Values.web.oauth.clientSecret | quote }}
discord-oauth-redirect-url: {{ include "glyphoxa.web.oauthRedirectURL" . | quote }}
{{- $admissionMode := include "glyphoxa.web.admissionMode" .Values.web.admissionMode }}
{{- if eq $admissionMode "open" }}
{{- /* Trimmed, like the binary's boot preflight (signupPlanPreflight trims
before its empty check): a whitespace-only slug would slip past a naive
non-empty guard here yet still fatally refuse at boot — the whole point of
this guard is to catch that at render time instead. */}}
{{- if not (.Values.web.signupPlanSlug | default "" | trim) }}
{{- fail "open admission needs a signup plan (ADR-0055): every open-mode signup is bound to a default Plan at Tenant creation, and the web pod's boot preflight is fatal without one. Set web.signupPlanSlug to a plan slug and include that plan in plans.catalog (plans.enabled=true) so the plans-sync hook syncs it before the pod boots." }}
{{- end }}
operator-ids: {{ .Values.web.operatorIds | default "" | quote }}
{{- else }}
operator-ids: {{ required "web.operatorIds is required when web.enabled: a comma/whitespace-separated list of Discord User snowflakes (the operator allowlist, ADR-0041). A Web Instance refuses to boot without at least one. (In the `open` Admission Mode — web.admissionMode, ADR-0055 — the list is the platform-admin roster instead and may be empty.)" .Values.web.operatorIds | quote }}
{{- end }}
admission-mode: {{ $admissionMode | quote }}
signup-plan-slug: {{ .Values.web.signupPlanSlug | default "" | quote }}
{{- end }}
{{- end }}

{{/*
The Web Instance's TLS Secret name (#121). An externally supplied
ingress.tls.secretName wins verbatim; otherwise a release-derived name that
cert-manager provisions the certificate into when the cert-manager path is on.
*/}}
{{- define "glyphoxa.web.tlsSecretName" -}}
{{- .Values.ingress.tls.secretName | default (printf "%s-tls" (include "glyphoxa.web.fullname" .)) -}}
{{- end }}

{{/*
The external scheme the Ingress presents (#121). TLS terminates at the ingress
(ADR-0039) whenever a Secret is referenced — either an external one or the
cert-manager-provisioned one — so the operator reaches the console over https;
a host-only Ingress with no TLS is plain http (e.g. TLS terminated further out).
This drives the OAuth redirect URL's scheme so the advertised callback matches
what the browser actually hits.
*/}}
{{- define "glyphoxa.web.ingressScheme" -}}
{{- if or .Values.ingress.certManager.enabled .Values.ingress.tls.secretName -}}https{{- else -}}http{{- end -}}
{{- end }}

{{/*
The Discord OAuth redirect URL the Web Instance advertises (DISCORD_OAUTH_REDIRECT_URL).

An explicitly set web.oauth.redirectUrl ALWAYS wins — an operator override is
authoritative regardless of the Ingress. This is the escape hatch for an external
load balancer that terminates TLS in front of a plain-HTTP Ingress: the app's own
Ingress is http but the browser hits https, so the operator registers the https
callback explicitly and the chart must not clobber it with a derived http:// value
(else the browser withholds the Secure state cookie → login dead-ends).

Only when it is unset is the URL DERIVED from ingress.host plus the fixed callback
path the OAuth handler serves (/auth/discord/callback, cmd/glyphoxa/main.go), so
the redirect can never drift from the host the Ingress terminates (AC #121). With
the Ingress disabled AND no explicit value there is nothing to advertise, so the
render fails fast (required). Keeping the resolution here means the app Secret
(which the pod reads) and the install notes share one source of truth.
*/}}
{{- define "glyphoxa.web.oauthRedirectURL" -}}
{{- if .Values.web.oauth.redirectUrl -}}
{{- .Values.web.oauth.redirectUrl -}}
{{- else if .Values.ingress.enabled -}}
{{- $host := required "ingress.host is required when ingress.enabled: it drives both the Ingress route and the Discord OAuth redirect URL the Web Instance advertises (#121)." .Values.ingress.host -}}
{{- printf "%s://%s/auth/discord/callback" (include "glyphoxa.web.ingressScheme" .) $host -}}
{{- else -}}
{{- required "web.oauth.redirectUrl is required when web.enabled and the Ingress is disabled: the Discord OAuth redirect URL registered on the application. With an Ingress enabled it is derived from ingress.host instead." .Values.web.oauth.redirectUrl -}}
{{- end -}}
{{- end }}

{{/*
The privacy-policy URL the Bot links from its Voice Session transcription
disclosure (GLYPHOXA_PRIVACY_POLICY_URL, #519).

An explicit privacyPolicyUrl always wins (the policy may live on another host).
Otherwise it is DERIVED from the Ingress — same host and scheme the console is
served on, plus the SPA's /privacy route — so the link can never drift from the
deployment the players are actually using. With no explicit value and no
Ingress there is nothing trustworthy to advertise, so this renders EMPTY and the
callers omit the env var entirely: the disclosure still posts, just without a
link. Deliberately not `required` — a missing policy link must never keep a
Voice Session from starting.
*/}}
{{- define "glyphoxa.privacyPolicyURL" -}}
{{- if .Values.privacyPolicyUrl -}}
{{- .Values.privacyPolicyUrl -}}
{{- else if and .Values.ingress.enabled .Values.ingress.host -}}
{{- printf "%s://%s/privacy" (include "glyphoxa.web.ingressScheme" .) .Values.ingress.host -}}
{{- end -}}
{{- end }}

{{/*
The public web-console origin the Bot uses for Discord links such as `/record stop`
playback and download URLs (GLYPHOXA_PUBLIC_URL, ADR-0081).

Precedence mirrors glyphoxa.web.oauthRedirectURL and glyphoxa.privacyPolicyURL:
  1. Explicit publicUrl (trimmed, trailing slash stripped).
  2. Origin (scheme://host[:port]) extracted from web.oauth.redirectUrl when set
     — covers deployments behind an external TLS-terminating proxy/tunnel where
     Ingress is disabled or plain HTTP.
  3. Ingress host + scheme when ingress.enabled and ingress.host are set.
With none available, renders EMPTY and callers omit GLYPHOXA_PUBLIC_URL rather
than emitting a broken link.
*/}}
{{- define "glyphoxa.publicURL" -}}
{{- $explicit := .Values.publicUrl | default "" | trim | trimSuffix "/" -}}
{{- if $explicit -}}
{{- $explicit -}}
{{- else -}}
{{- $web := .Values.web | default dict -}}
{{- $oauth := $web.oauth | default dict -}}
{{- $redir := $oauth.redirectUrl | default "" | trim -}}
{{- $origin := regexFind "^https?://[^/?#]+" $redir -}}
{{- if $origin -}}
{{- $origin -}}
{{- else -}}
{{- $ingress := .Values.ingress | default dict -}}
{{- if and $ingress.enabled $ingress.host -}}
{{- printf "%s://%s" (include "glyphoxa.web.ingressScheme" .) $ingress.host -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
Voice Session Audio Recording retention env (GLYPHOXA_RECORDING_TTL, ADR-0081),
shared by the voice and web pods so recording expiry assignment and the periodic
purge loop always agree. Emitted when recordings.ttl is non-empty; missing
recordings block (--reuse-values upgrade safety) or empty string omits the env
var so the binary's 168h (7d) default applies.
*/}}
{{- define "glyphoxa.recordingEnv" -}}
{{- with .Values.recordings }}
{{- $ttl := "" -}}
{{- if not (kindIs "invalid" .ttl) }}{{- $ttl = toString .ttl | trim -}}{{- end -}}
{{- if $ttl }}
# Retention TTL for GM-controlled Voice Session Audio Recordings (ADR-0081).
- name: GLYPHOXA_RECORDING_TTL
  value: {{ $ttl | quote }}
{{- end }}
{{- end }}
{{- end }}

{{/*
The platform key VALUE behind a default LLM provider (#702): the chart value
whose env var that provider's adapter falls back to. Empty output for a provider
this build does not have.
*/}}
{{- define "glyphoxa.llmDefaultKeyValueName" -}}
{{- $names := dict "groq" "groqApiKey" "anthropic" "anthropicApiKey" "gemini" "geminiApiKey" -}}
{{- $llm := .Values.llm | default dict -}}
{{- get $names ($llm.defaultProvider | default "" | trim | lower) -}}
{{- end }}

{{/*
Render-time mirror of the binary's fatal boot check on the deployment-default
LLM (#702): an unknown llm.defaultProvider, or one whose platform key is empty,
stops `helm install/upgrade` with the value to fix instead of crash-looping the
pods. It renders nothing; it is included from the Secret's stringData so every
template that hashes or renders the Secret runs it. Unset is always valid — and
so is a values tree with no llm block at all (a release whose reused values
predate #702).
*/}}
{{- define "glyphoxa.llmDefaultGuard" -}}
{{- $llm := .Values.llm | default dict -}}
{{- $provider := $llm.defaultProvider | default "" | trim | lower -}}
{{- if $provider -}}
{{- $valueName := include "glyphoxa.llmDefaultKeyValueName" . -}}
{{- if not $valueName -}}
{{- fail (printf "llm.defaultProvider %q is not an LLM provider this build has: use groq, anthropic or gemini (or leave it empty for the code default, Gemini)." $provider) -}}
{{- end -}}
{{- if not (index .Values $valueName | default "" | trim) -}}
{{- fail (printf "llm.defaultProvider=%s needs its platform key: set %s. Tenants without their own key could not speak, and the binary refuses to boot without it." $provider $valueName) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
Deployment-default LLM env (#702), shared by the voice and web pods so the voice
loop and the web tier's off-session engines + Configuration screen resolve the
same default. Each key is emitted ONLY when set, so a stock install renders no
env var and the binary's code default (Groq, openai/gpt-oss-120b) applies.
*/}}
{{- define "glyphoxa.llmDefaultEnv" -}}
{{- with .Values.llm }}
{{- if .defaultProvider }}
# The provider a Tenant with no LLM Provider Config of its own runs on (#702).
- name: GLYPHOXA_LLM_DEFAULT_PROVIDER
  value: {{ .defaultProvider | trim | lower | quote }}
{{- end }}
{{- if .defaultModel }}
# The model asked of the default provider (#702).
- name: GLYPHOXA_LLM_DEFAULT_MODEL
  value: {{ .defaultModel | trim | quote }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Butler web search env (ADR-0071), shared by the voice and web pods: the voice
loop runs in the voice pod under `mode: split` and in the web pod under
`mode: all`, and the web search runs beside it either way.

Emitted ONLY when webSearch.backend is set, so a stock install renders no env
var and the binary's default applies (auto: web search is on wherever an
Anthropic key resolves for the Tenant). The binary treats an unknown value as
"off" and logs an error; the chart refuses it at render time instead, so a typo
is fixed before the pods roll rather than found in a log. A values tree with no
webSearch block at all (a release whose reused values predate it) is valid.

The kill switch must not fail open. YAML reads an UNQUOTED `off` (and `no`,
`false`) as the boolean false, which `default ""` would turn into "unset":
no env var, a clean render, and web search left on. So the kind is checked
before anything else: false means "off"; true (`on`, `yes`) names no backend
and is refused; any other non-string is refused.
*/}}
{{- define "glyphoxa.webSearchEnv" -}}
{{- $ws := .Values.webSearch | default dict -}}
{{- $raw := $ws.backend -}}
{{- $backend := "" -}}
{{- if kindIs "bool" $raw -}}
{{- if $raw -}}
{{- fail "webSearch.backend true is not a web search backend: use auto, gemini, anthropic or off (or leave it empty for auto). An unquoted `on` or `yes` is read as true." -}}
{{- end -}}
{{- $backend = "off" -}}
{{- else if kindIs "string" $raw -}}
{{- $backend = $raw | trim | lower -}}
{{- else if not (kindIs "invalid" $raw) -}}
{{- fail (printf "webSearch.backend %v is not a web search backend: use auto, gemini, anthropic or off (or leave it empty for auto)." $raw) -}}
{{- end -}}
{{- if $backend }}
{{- if not (has $backend (list "auto" "gemini" "anthropic" "off")) -}}
{{- fail (printf "webSearch.backend %q is not a web search backend: use auto, gemini, anthropic or off (or leave it empty for auto)." $backend) -}}
{{- end }}
# Which Search Backend serves the Butler's web search (ADR-0071); "off" disables it.
- name: GLYPHOXA_WEB_SEARCH_BACKEND
  value: {{ $backend | quote }}
{{- end }}
{{- end }}

{{/*
Planning Call plane switch (ADR-0074, ADR-0057), shared by the voice and web
pods of a split deployment. It renders GLYPHOXA_PLANNING_CALL_PLANE=off, which
stops new Planning Calls (a running one stays stoppable), in two cases:

- the operator set voice.planningCalls to false;
- web.mode is `web` and the release has no claim-plane worker that could host
  a call: the voice Deployment is disabled, or it has a static guild and is
  therefore the standalone node. A start could then only time out, so the web
  pod is told not to offer one.

Otherwise it renders nothing and the binary's default (on) applies. A web pod
under `web.mode: all` does not read the variable: it runs calls in-process.
Only a literal false switches it off, so a values file that leaves the key out
keeps the default. Include it inside a container's `env:` list.
*/}}
{{- define "glyphoxa.planningCallPlaneEnv" -}}
{{- $switchedOff := eq (toString .Values.voice.planningCalls) "false" }}
{{- $noWorker := and (eq .Values.web.mode "web") (or (not .Values.voice.enabled) (ne (toString .Values.voice.guild) "")) }}
{{- if or $switchedOff $noWorker }}
# No new Planning Calls through the claim plane (see voice.planningCalls).
- name: GLYPHOXA_PLANNING_CALL_PLANE
  value: "off"
{{- end }}
{{- end }}

{{/*
Idle Close env (ADR-0061), shared by the voice and web pods so a split
deployment and an `all`-Mode one cannot drift: the voice loop runs in the voice
pod under `mode: split` and in the web pod under `mode: all`, and the watchdog
lives beside it either way.

Every key is emitted ONLY when set away from its default, so a stock install
renders NO env var here and the binary's own defaults (15m window, 30s sweep,
200 connect cycles, both process ceilings off, 45s media stall window) apply —
the same "unset means byte-identical" posture maxVoiceSessions uses. Include it
inside a container's `env:` list; it emits nothing at all when idleClose is
left untouched.
*/}}
{{- define "glyphoxa.idleCloseEnv" -}}
{{- with .Values.idleClose }}
{{- if .window }}
# How long a Voice Session may process no audio before its Voice Instance closes
# it (ADR-0061). "off" disables idle closing.
- name: GLYPHOXA_VOICE_IDLE_CLOSE_WINDOW
  value: {{ .window | quote }}
{{- end }}
{{- if .sweep }}
# How often the Idle Close watchdog checks (default 30s).
- name: GLYPHOXA_VOICE_IDLE_CLOSE_SWEEP
  value: {{ .sweep | quote }}
{{- end }}
{{/*
The three integer knobs test for "explicitly set" (kindIs "invalid" is Helm's
nil), NOT for "greater than zero". The difference is load-bearing for
maxConnectCycles, whose BINARY default is 200: treating an explicit 0 as
"omit the env var" would hand back the 200 the operator was trying to turn
off, silently. 0 means disabled to the binary, so it has to be rendered.
The `int` coercion is only reached once the key is known to be non-nil.
*/}}
{{- if not (kindIs "invalid" .maxConnectCycles) }}
# Reconnect-churn ceiling: a Voice Session past this many Discord connect cycles
# has leaked a per-cycle world that many times and is closed. 0 disables.
- name: GLYPHOXA_VOICE_MAX_CONNECT_CYCLES
  value: {{ int .maxConnectCycles | quote }}
{{- end }}
{{- if not (kindIs "invalid" .heapCeilingMiB) }}
# Process heap ceiling in MiB: over it, the Voice Instance sheds its quietest
# Voice Session. Size it comfortably under the container memory limit. 0 disables.
- name: GLYPHOXA_VOICE_HEAP_CEILING_MIB
  value: {{ int .heapCeilingMiB | quote }}
{{- end }}
{{- if not (kindIs "invalid" .goroutineCeiling) }}
# Process goroutine ceiling: same shed as the heap ceiling. 0 disables.
- name: GLYPHOXA_VOICE_GOROUTINE_CEILING
  value: {{ int .goroutineCeiling | quote }}
{{- end }}
{{- /*
An UNQUOTED `off` in a values file is YAML-1.1 boolean false, which a naive
truthiness gate would silently drop — the operator asked to disable the
verdict and got the default instead. Coerce bools back to the words the
binary understands before the emptiness check.
*/ -}}
{{- $msw := .mediaStallWindow }}
{{- if kindIs "bool" $msw }}
{{- $msw = ternary "on" "off" $msw }}
{{- end }}
{{- if $msw }}
# How long inbound voice RTP may be absent — despite keepalive echoes or
# speaking announcements proving the socket should be receiving — before the
# media watchdog rebuilds the voice connection (ADR-0064). "off" disables the
# verdict; the liveness log keeps running.
- name: GLYPHOXA_VOICE_MEDIA_STALL_WINDOW
  value: {{ $msw | quote }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Hook ordering weights. The app Secret comes up first (pre-install,pre-upgrade
at -10) so both regular resources on initial install and pre-upgrade Jobs on
upgrade can mount it. On upgrade (and for external-DB installs where Postgres
already exists), the migrate (-5), seed (-4), plans ConfigMap (-4), and
plans-sync (-3) hooks run in ascending weight order ahead of the regular
release resources (Postgres Service/StatefulSet and the voice + web
Deployments). On fresh in-cluster Postgres installs, Postgres and the DB Jobs
render as regular resources so pre-install hooks cannot deadlock waiting for
Postgres.

  -10  app Secret (pre-install,pre-upgrade)
   -5  migrate Job (pre-upgrade, or pre-install,pre-upgrade for external DB)
   -4  seed Job + plans ConfigMap
   -3  plans-sync Job
    0  Postgres Service/StatefulSet + voice/web Deployments — regular resources
*/}}
{{- define "glyphoxa.dbHookWeight" -}}-10{{- end }}

{{/*
The DB connection URL. When the operator sets database.url it wins verbatim
(external Postgres); otherwise the chart assembles a DSN against the in-cluster
Postgres Service so the host can never drift from the Service name.

User and password are percent-encoded (#151): the raw values also feed
POSTGRES_USER/POSTGRES_PASSWORD, so any URL-reserved character Postgres happily
accepts would otherwise make the DSN unparseable (or parse to the wrong
credential) for the migrate hook and the app. urlquery (Go's QueryEscape)
encodes a SPACE as '+', but net/url userinfo decoding — what pgx uses — keeps
'+' literal, so that one character must be re-encoded as %20; a literal '+' in
the credential is already %2B at that point, so the replace can only ever hit
an encoded space. urlquery leaves alphanumerics untouched, so default-style
credentials render exactly as before. Host and DB name come from the chart,
not operator free-text, and stay unescaped.
*/}}
{{- define "glyphoxa.databaseURL" -}}
{{- if .Values.database.url -}}
{{- .Values.database.url -}}
{{- else -}}
{{- $host := include "glyphoxa.postgres.fullname" . -}}
{{- $port := .Values.postgres.service.port | int -}}
{{- $user := .Values.database.user | urlquery | replace "+" "%20" -}}
{{- $password := .Values.database.password | urlquery | replace "+" "%20" -}}
{{- printf "postgres://%s:%s@%s:%d/%s?sslmode=%s" $user $password $host $port .Values.database.name .Values.database.sslmode -}}
{{- end -}}
{{- end }}

{{/*
Platform Spend Ceiling env (#685), shared by the web and voice pods. Rendered
whenever the value is set, 0 included: 0 switches the ceiling off, so it must
reach the binary rather than fall back to the binary's $50 default.
*/}}
{{- define "glyphoxa.platformSpendCeilingEnv" -}}
{{- if not (kindIs "invalid" .Values.platformSpendCeilingUsd) }}
# Monthly bound on the deployment's total Platform Key spend (open mode).
- name: GLYPHOXA_PLATFORM_SPEND_CEILING_USD
  value: {{ .Values.platformSpendCeilingUsd | toString | quote }}
{{- end }}
{{- end }}

{{/*
Go GC soft memory limit env (GOMEMLIMIT, #608), shared by the web and voice
pods. Takes a dict with keys:
  - root: the top-level chart context (.)
  - component: "web" or "voice"
  - resources: the container's resources block (.Values.<component>.resources)

Why Helm-computed instead of resourceFieldRef: Kubernetes Downward API divisors
only allow powers of 10/1024 (no 0.9 scaling) and emit bare integers with no
unit suffix (divisor: 1Mi emits e.g. "512", which Go's runtime parses as 512
bytes!). Computing from resources.limits.memory × gomemlimit.ratio here renders
a Go-valid MiB/KiB/B value directly and catches invalid units at render time.

Missing gomemlimit block (e.g. --reuse-values from before #608) defaults safely
to enabled: true, ratio: 0.9. When gomemlimit.enabled is false, or when neither
an explicit override nor resources.limits.memory is set, renders nothing.
*/}}
{{- define "glyphoxa.gomemlimitEnv" -}}
{{- $cfg := .root.Values.gomemlimit | default dict -}}
{{- $enabled := true -}}
{{- if hasKey $cfg "enabled" -}}
  {{- if not (kindIs "bool" $cfg.enabled) -}}
    {{- fail (printf "gomemlimit.enabled must be a boolean, got %v" $cfg.enabled) -}}
  {{- end -}}
  {{- $enabled = $cfg.enabled -}}
{{- end -}}
{{- if $enabled -}}
  {{- $overrideRaw := "" -}}
  {{- if hasKey $cfg .component -}}
    {{- $overrideRaw = index $cfg .component -}}
  {{- end -}}
  {{- $override := "" -}}
  {{- if kindIs "bool" $overrideRaw -}}
    {{- if $overrideRaw -}}
      {{- fail (printf "gomemlimit.%s must be a Go GOMEMLIMIT string (e.g. \"460MiB\", \"off\") or empty, got true" .component) -}}
    {{- end -}}
    {{- $override = "off" -}}
  {{- else if or (kindIs "float64" $overrideRaw) (kindIs "int64" $overrideRaw) (kindIs "int" $overrideRaw) -}}
    {{- $f := float64 $overrideRaw -}}
    {{- $i := int64 $f -}}
    {{- if and (ge $f 0.0) (eq $f (float64 $i)) -}}
      {{- $override = printf "%d" $i -}}
    {{- else -}}
      {{- fail (printf "gomemlimit.%s %v is not a valid Go GOMEMLIMIT: use non-negative integer bytes with optional Go suffix B, KiB, MiB, GiB, TiB, or \"off\" (not Kubernetes suffixes like Mi/Gi)" .component $overrideRaw) -}}
    {{- end -}}
  {{- else if not (kindIs "invalid" $overrideRaw) -}}
    {{- $override = toString $overrideRaw | trim -}}
  {{- end -}}
  {{- $value := "" -}}
  {{- if $override -}}
    {{- if and (ne $override "off") (not (regexMatch "^[0-9]+(B|KiB|MiB|GiB|TiB)?$" $override)) -}}
      {{- fail (printf "gomemlimit.%s %q is not a valid Go GOMEMLIMIT: use non-negative integer bytes with optional Go suffix B, KiB, MiB, GiB, TiB, or \"off\" (not Kubernetes suffixes like Mi/Gi)" .component $override) -}}
    {{- end -}}
    {{- $value = $override -}}
  {{- else -}}
    {{- $res := .resources | default dict -}}
    {{- $limits := $res.limits | default dict -}}
    {{- if and (hasKey $limits "memory") (not (kindIs "invalid" $limits.memory)) (ne (toString $limits.memory | trim) "") -}}
      {{- $ratioRaw := 0.9 -}}
      {{- if and (hasKey $cfg "ratio") (not (kindIs "invalid" $cfg.ratio)) -}}
        {{- $ratioRaw = $cfg.ratio -}}
      {{- end -}}
      {{- $ratioStr := toString $ratioRaw | trim -}}
      {{- if not (regexMatch "^[0-9]+(\\.[0-9]+)?$" $ratioStr) -}}
        {{- fail (printf "gomemlimit.ratio must be a number in (0, 1], got %q" $ratioStr) -}}
      {{- end -}}
      {{- $ratio := float64 $ratioStr -}}
      {{- if or (le $ratio 0.0) (gt $ratio 1.0) -}}
        {{- fail (printf "gomemlimit.ratio must be in (0, 1], got %v" $ratio) -}}
      {{- end -}}
      {{- $memStr := toString $limits.memory | trim -}}
      {{- if not (regexMatch "^([0-9]+(\\.[0-9]+)?|\\.[0-9]+)(([eE][+-]?[0-9]+)|(Ki|Mi|Gi|Ti|Pi|Ei|k|M|G|T|P|E|m))?$" $memStr) -}}
        {{- fail (printf "%s.resources.limits.memory %q is not a valid Kubernetes memory quantity for GOMEMLIMIT calculation" .component $memStr) -}}
      {{- end -}}
      {{- $suffix := regexFind "(Ki|Mi|Gi|Ti|Pi|Ei|k|M|G|T|P|E|m)$" $memStr -}}
      {{- $numStr := trimSuffix $suffix $memStr -}}
      {{- $mults := dict
        ""   1.0
        "m"  0.001
        "k"  1000.0
        "M"  1000000.0
        "G"  1000000000.0
        "T"  1000000000000.0
        "P"  1000000000000000.0
        "E"  1000000000000000000.0
        "Ki" 1024.0
        "Mi" 1048576.0
        "Gi" 1073741824.0
        "Ti" 1099511627776.0
        "Pi" 1125899906842624.0
        "Ei" 1152921504606846976.0
      -}}
      {{- $bytes := mulf (float64 $numStr) (index $mults $suffix) -}}
      {{- $target := floor (mulf $bytes $ratio) -}}
      {{- if lt $target 1.0 -}}
        {{- fail (printf "%s.resources.limits.memory %q scaled by gomemlimit.ratio %v is less than 1 byte" .component $memStr $ratio) -}}
      {{- end -}}
      {{- if ge $target 10485760.0 -}}
        {{- $value = printf "%dMiB" (int64 (floor (divf $target 1048576.0))) -}}
      {{- else if ge $target 10240.0 -}}
        {{- $value = printf "%dKiB" (int64 (floor (divf $target 1024.0))) -}}
      {{- else -}}
        {{- $value = printf "%dB" (int64 $target) -}}
      {{- end -}}
    {{- end -}}
  {{- end -}}
  {{- if $value }}
# Go GC soft memory limit (~90% of limits.memory by default, #608) in Go byte-count syntax.
- name: GOMEMLIMIT
  value: {{ $value | quote }}
  {{- end -}}
{{- end -}}
{{- end }}

{{/*
The blob encryption keys (ADR-0073), shared by the web and voice pods. Both are
optional: without blobKey the binary derives the key from GLYPHOXA_SECRET.
*/}}
{{- define "glyphoxa.blobKeyEnv" -}}
{{- if .Values.blobKey }}
- name: GLYPHOXA_BLOB_KEY
  valueFrom:
    secretKeyRef:
      name: {{ include "glyphoxa.secretName" . }}
      key: blob-key
{{- end }}
{{- if .Values.blobKeyPrevious }}
- name: GLYPHOXA_BLOB_KEY_PREVIOUS
  valueFrom:
    secretKeyRef:
      name: {{ include "glyphoxa.secretName" . }}
      key: blob-key-previous
{{- end }}
{{- end }}

{{/*
Render a non-negative integer env value without turning blank or typo values
into "0" (which disables protective Signup Throttle bounds). Blank/unset renders
"" so the binary keeps its default; any other non-integer fails template render.
*/}}
{{- define "glyphoxa.nonNegInt" -}}
{{- $v := "" -}}
{{- if not (kindIs "invalid" .v) }}{{- $v = toString .v | trim -}}{{- end -}}
{{- if eq $v "" -}}
""
{{- else if regexMatch "^[0-9]+(\\.[0-9]+)?(e\\+?[0-9]+)?$" $v -}}
{{- $f := float64 $v -}}
{{- $i := int64 $f -}}
{{- if eq $f (float64 $i) -}}
{{- $i | quote -}}
{{- else -}}
{{- fail (printf "%s must be a non-negative integer, got %q" .name $v) -}}
{{- end -}}
{{- else -}}
{{- fail (printf "%s must be a non-negative integer, got %q" .name $v) -}}
{{- end -}}
{{- end }}

{{/*
Go runtime profiling & goroutine-leak sampling env (#625, #586), shared by the
web and voice pods so enabling profiling is declarative in Helm instead of
out-of-band `kubectl set env` patches. Emits nothing under defaults (all off).
*/}}
{{- define "glyphoxa.pprofEnv" -}}
{{- with .Values.pprof }}
{{- $block := include "glyphoxa.nonNegInt" (dict "name" "pprof.blockRate" "v" .blockRate) | trim | trimAll "\"" -}}
{{- $mutex := include "glyphoxa.nonNegInt" (dict "name" "pprof.mutexFraction" "v" .mutexFraction) | trim | trimAll "\"" -}}
{{- if .enabled }}
- name: GLYPHOXA_PPROF
  value: "1"
{{- if and (ne $block "") (gt (int64 $block) 0) }}
- name: GLYPHOXA_PPROF_BLOCK_RATE
  value: {{ $block | quote }}
{{- end }}
{{- if and (ne $mutex "") (gt (int64 $mutex) 0) }}
- name: GLYPHOXA_PPROF_MUTEX_FRACTION
  value: {{ $mutex | quote }}
{{- end }}
{{- end }}
{{- $leakInterval := "" -}}
{{- if not (kindIs "invalid" .goroutineLeakSampleInterval) }}{{- $leakInterval = toString .goroutineLeakSampleInterval | trim -}}{{- end -}}
{{- if ne $leakInterval "" }}
- name: GLYPHOXA_GOROUTINE_LEAK_SAMPLE_INTERVAL
  value: {{ $leakInterval | quote }}
{{- end }}
{{- end }}
{{- end }}
