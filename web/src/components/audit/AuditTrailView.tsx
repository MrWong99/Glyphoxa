import { useMemo, useState, type FormEvent } from "react";
import { useQuery } from "@connectrpc/connect-query";
import { timestampDate, timestampFromDate } from "@bufbuild/protobuf/wkt";
import { History, RefreshCw, RotateCcw } from "lucide-react";

import {
  AdminService,
  AuditOutcomeCategory,
  CampaignService,
  ProviderService,
  type AuditEvent,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { EmptyState } from "@/components/ui/EmptyState";
import { ErrorState } from "@/components/ui/ErrorState";
import { Input } from "@/components/ui/Input";
import { Select } from "@/components/ui/Select";
import { Skeleton } from "@/components/ui/Skeleton";
import { errorMessage } from "@/lib/connectError";
import { useI18n, type TFunc } from "@/i18n";

import "./audit.css";

// GDPR-minimal Audit Trail viewer (ADR-0068 amendment, #751).
// Used in two modes:
//   - "admin":  Platform Admin deployment-wide view (AdminService.ListAuditEvents)
//   - "tenant": Tenant GM lightweight overview (ProviderService.ListTenantAuditEvents)
//
// Strictly read-only, no CSV export, and never displays IP addresses, user
// agents, or request payloads (those stay SQL-only and do not exist on the
// wire message).

type TimeRange = "24h" | "7d" | "30d" | "90d" | "180d";
type OutcomeFilter = "all" | "ok" | "denied" | "error";

const DEFAULT_RANGE: TimeRange = "30d";
const ALL_CAMPAIGNS = "__all__";
const DAY_MS = 24 * 60 * 60 * 1000;
const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

const RANGE_MS: Record<TimeRange, number> = {
  "24h": DAY_MS,
  "7d": 7 * DAY_MS,
  "30d": 30 * DAY_MS,
  "90d": 90 * DAY_MS,
  "180d": 180 * DAY_MS,
};

function outcomeFilterToProto(v: OutcomeFilter): AuditOutcomeCategory {
  switch (v) {
    case "ok":
      return AuditOutcomeCategory.OK;
    case "denied":
      return AuditOutcomeCategory.DENIED;
    case "error":
      return AuditOutcomeCategory.ERROR;
    default:
      return AuditOutcomeCategory.UNSPECIFIED;
  }
}

/** Shortens a Connect procedure path for readability while keeping the raw string in title. */
function formatAction(action: string): string {
  const prefix = "/glyphoxa.management.v1.";
  if (action.startsWith(prefix)) {
    return action.slice(prefix.length).replace("/", " / ");
  }
  return action;
}

function sourceLabel(t: TFunc, source: string): string {
  switch (source) {
    case "web":
      return t("audit.sourceWeb");
    case "http":
      return t("audit.sourceHttp");
    case "auth":
      return t("audit.sourceAuth");
    case "discord":
      return t("audit.sourceDiscord");
    default:
      return source || t("audit.none");
  }
}

function outcomeBadge(
  t: TFunc,
  cat: AuditOutcomeCategory,
): { variant: "success" | "warning" | "danger" | "neutral"; label: string } {
  switch (cat) {
    case AuditOutcomeCategory.OK:
      return { variant: "success", label: t("audit.outcomeOk") };
    case AuditOutcomeCategory.DENIED:
      return { variant: "warning", label: t("audit.outcomeDenied") };
    case AuditOutcomeCategory.ERROR:
      return { variant: "danger", label: t("audit.outcomeError") };
    default:
      return { variant: "neutral", label: t("audit.none") };
  }
}

export function AuditTrailView({ mode }: { mode: "admin" | "tenant" }) {
  const { t, lang } = useI18n();
  const isAdmin = mode === "admin";

  // Anchor time for computing the relative time-range `since` timestamp without
  // churning TanStack Query keys on every render.
  const [anchorMs, setAnchorMs] = useState(() => Date.now());
  const [range, setRange] = useState<TimeRange>(DEFAULT_RANGE);
  const [outcome, setOutcome] = useState<OutcomeFilter>("all");
  const [campaignId, setCampaignId] = useState("");
  const [campaignInput, setCampaignInput] = useState("");
  const [campaignError, setCampaignError] = useState<string | null>(null);
  const [actionInput, setActionInput] = useState("");
  const [action, setAction] = useState("");
  const [actorInput, setActorInput] = useState("");
  const [actor, setActor] = useState("");

  // Keyset pagination state: priorEvents holds pages loaded before pageToken.
  const [pageToken, setPageToken] = useState("");
  const [priorEvents, setPriorEvents] = useState<AuditEvent[]>([]);

  const campaignsQ = useQuery(CampaignService.method.listCampaigns, { includeArchived: true }, { enabled: !isAdmin });
  const campaigns = campaignsQ.data?.campaigns ?? [];

  const since = useMemo(() => timestampFromDate(new Date(anchorMs - RANGE_MS[range])), [anchorMs, range]);
  const outcomeCategory = outcomeFilterToProto(outcome);

  const adminQuery = useQuery(
    AdminService.method.listAuditEvents,
    {
      since,
      campaignId,
      action,
      outcomeCategory,
      actor,
      pageToken,
    },
    { enabled: isAdmin },
  );

  const tenantQuery = useQuery(
    ProviderService.method.listTenantAuditEvents,
    {
      since,
      campaignId,
      action,
      outcomeCategory,
      pageToken,
    },
    { enabled: !isAdmin },
  );

  const activeQuery = isAdmin ? adminQuery : tenantQuery;
  const pageEvents = activeQuery.data?.events ?? [];
  const nextPageToken = activeQuery.data?.nextPageToken ?? "";
  const events = pageToken ? [...priorEvents, ...pageEvents] : pageEvents;

  const resetPaging = () => {
    setPageToken("");
    setPriorEvents([]);
  };

  const handleRangeChange = (next: string) => {
    setRange(next as TimeRange);
    setAnchorMs(Date.now());
    resetPaging();
  };

  const handleOutcomeChange = (next: string) => {
    setOutcome(next as OutcomeFilter);
    resetPaging();
  };

  const handleTenantCampaignChange = (next: string) => {
    setCampaignId(next === ALL_CAMPAIGNS ? "" : next);
    resetPaging();
  };

  const handleApply = (e: FormEvent) => {
    e.preventDefault();
    if (isAdmin) {
      const trimmedCampaign = campaignInput.trim();
      if (trimmedCampaign !== "" && !UUID_RE.test(trimmedCampaign)) {
        setCampaignError(t("audit.invalidCampaignId"));
        return;
      }
      setCampaignError(null);
      setCampaignId(trimmedCampaign);
      setActor(actorInput.trim());
    }
    setAction(actionInput.trim());
    resetPaging();
  };

  const handleReset = () => {
    setRange(DEFAULT_RANGE);
    setOutcome("all");
    setCampaignId("");
    setCampaignInput("");
    setCampaignError(null);
    setAction("");
    setActionInput("");
    setActor("");
    setActorInput("");
    setAnchorMs(Date.now());
    resetPaging();
  };

  const handleRefresh = () => {
    const now = Date.now();
    const sameAnchor = now === anchorMs && pageToken === "";
    setAnchorMs(now);
    resetPaging();
    if (sameAnchor) {
      void activeQuery.refetch();
    }
  };

  const hasActiveFilters =
    range !== DEFAULT_RANGE ||
    outcome !== "all" ||
    campaignId !== "" ||
    action !== "" ||
    (isAdmin && actor !== "") ||
    actionInput.trim() !== "" ||
    (isAdmin && (actorInput.trim() !== "" || campaignInput.trim() !== ""));

  const dateFmt = useMemo(
    () => new Intl.DateTimeFormat(lang, { dateStyle: "short", timeStyle: "medium" }),
    [lang],
  );

  const activeError = activeQuery.error ?? activeQuery.failureReason;
  const initialError = !activeQuery.data && priorEvents.length === 0 && Boolean(activeError);
  const initialPending = activeQuery.isPending && !initialError && priorEvents.length === 0;
  const pageError = !activeQuery.data && priorEvents.length > 0 && Boolean(activeError);

  return (
    <div className="gx-audit" data-testid={`audit-trail-${mode}`}>
      <p className="gx-audit__lede" role="note">
        {isAdmin ? t("audit.adminLede") : t("audit.tenantLede")}
      </p>

      <form className="gx-audit__filters" onSubmit={handleApply}>
        <div className="gx-audit__filter-grid">
          <Select
            label={t("audit.filterRange")}
            value={range}
            onValueChange={handleRangeChange}
            options={[
              { value: "24h", label: t("audit.range24h") },
              { value: "7d", label: t("audit.range7d") },
              { value: "30d", label: t("audit.range30d") },
              { value: "90d", label: t("audit.range90d") },
              { value: "180d", label: t("audit.range180d") },
            ]}
          />

          <Select
            label={t("audit.filterOutcome")}
            value={outcome}
            onValueChange={handleOutcomeChange}
            options={[
              { value: "all", label: t("audit.outcomeAll") },
              { value: "ok", label: t("audit.outcomeOk") },
              { value: "denied", label: t("audit.outcomeDenied") },
              { value: "error", label: t("audit.outcomeError") },
            ]}
          />

          {isAdmin ? (
            <Input
              label={t("audit.filterCampaign")}
              placeholder={t("audit.campaignIdPlaceholder")}
              value={campaignInput}
              error={campaignError}
              maxLength={64}
              voiceInput={false}
              onChange={(e) => {
                setCampaignInput(e.target.value);
                if (campaignError) setCampaignError(null);
              }}
            />
          ) : (
            <Select
              label={t("audit.filterCampaign")}
              value={campaignId || ALL_CAMPAIGNS}
              onValueChange={handleTenantCampaignChange}
              options={[
                { value: ALL_CAMPAIGNS, label: t("audit.allCampaigns") },
                ...campaigns.map((c) => ({ value: c.id, label: c.name })),
              ]}
            />
          )}

          <Input
            label={t("audit.filterAction")}
            placeholder={t("audit.actionPlaceholder")}
            value={actionInput}
            maxLength={128}
            voiceInput={false}
            onChange={(e) => setActionInput(e.target.value)}
          />

          {isAdmin && (
            <Input
              label={t("audit.filterActor")}
              placeholder={t("audit.actorPlaceholder")}
              value={actorInput}
              maxLength={128}
              voiceInput={false}
              onChange={(e) => setActorInput(e.target.value)}
            />
          )}
        </div>

        <div className="gx-audit__filter-actions">
          <Button type="submit" variant="primary" size="sm">
            {t("audit.applyFilters")}
          </Button>
          {hasActiveFilters && (
            <Button type="button" variant="ghost" size="sm" iconStart={<RotateCcw size={14} />} onClick={handleReset}>
              {t("audit.clearFilters")}
            </Button>
          )}
          <Button
            type="button"
            variant="secondary"
            size="sm"
            iconStart={<RefreshCw size={14} />}
            loading={activeQuery.isFetching && priorEvents.length === 0}
            onClick={handleRefresh}
          >
            {t("audit.refresh")}
          </Button>
        </div>
      </form>

      {initialPending ? (
        <Skeleton.Row count={5} label={t("audit.loading")} />
      ) : initialError ? (
        <ErrorState
          title={t("audit.loadErrorTitle")}
          message={errorMessage(activeError)}
          onRetry={() => void activeQuery.refetch()}
          retrying={activeQuery.isFetching}
        />
      ) : events.length === 0 ? (
        <EmptyState
          icon={<History size={22} />}
          title={t("audit.emptyTitle")}
          description={t("audit.emptyBody")}
          size={isAdmin ? "panel" : "inline"}
        />
      ) : (
        <>
          <div
            className="gx-table-wrap gx-audit__table-wrap"
            tabIndex={0}
            role="region"
            aria-label={t("audit.tableCaption")}
          >
            <table className="gx-audit__table">
              <caption>{t("audit.tableCaption")}</caption>
              <thead>
                <tr>
                  <th scope="col">{t("audit.colTime")}</th>
                  <th scope="col">{t("audit.colActor")}</th>
                  <th scope="col">{t("audit.colSource")}</th>
                  <th scope="col">{t("audit.colAction")}</th>
                  <th scope="col">{t("audit.colCampaign")}</th>
                  <th scope="col">{t("audit.colTargets")}</th>
                  <th scope="col">{t("audit.colOutcome")}</th>
                </tr>
              </thead>
              <tbody>
                {events.map((ev) => (
                  <AuditRow key={String(ev.id)} ev={ev} isAdmin={isAdmin} dateFmt={dateFmt} />
                ))}
              </tbody>
            </table>
          </div>

          {pageError && (
            <ErrorState
              size="inline"
              title={t("audit.loadErrorTitle")}
              message={errorMessage(activeError)}
              onRetry={() => void activeQuery.refetch()}
              retrying={activeQuery.isFetching}
            />
          )}

          {(nextPageToken !== "" || (pageToken !== "" && activeQuery.isFetching)) && (
            <div className="gx-audit__more">
              <Button
                type="button"
                variant="secondary"
                size="sm"
                loading={activeQuery.isFetching}
                disabled={activeQuery.isFetching || nextPageToken === ""}
                onClick={() => {
                  setPriorEvents(events);
                  setPageToken(nextPageToken);
                }}
              >
                {t("audit.loadMore")}
              </Button>
            </div>
          )}
        </>
      )}
    </div>
  );
}

function AuditRow({
  ev,
  isAdmin,
  dateFmt,
}: {
  ev: AuditEvent;
  isAdmin: boolean;
  dateFmt: Intl.DateTimeFormat;
}) {
  const { t } = useI18n();
  const atText = ev.at ? dateFmt.format(timestampDate(ev.at)) : t("audit.none");
  const actorPrimary = ev.actorName || (isAdmin ? ev.actorDiscordId : "") || t("audit.actorSystem");
  const targets = Object.entries(ev.targets ?? {}).sort(([a], [b]) => a.localeCompare(b));
  const badge = outcomeBadge(t, ev.outcomeCategory);
  const campaignDisplay = ev.campaignName || (ev.campaignId ? ev.campaignId.slice(0, 8) : "");

  return (
    <tr>
      <td className="gx-audit__time">{atText}</td>
      <td>
        <div className="gx-audit__actor">
          <div className="gx-audit__actor-line">
            <span className="gx-audit__actor-name">{actorPrimary}</span>
            {ev.guest && (
              <Badge variant="neutral" size="sm">
                {t("audit.guestBadge")}
              </Badge>
            )}
          </div>
          {isAdmin && ev.actorName && ev.actorDiscordId && (
            <span className="gx-audit__sub">{ev.actorDiscordId}</span>
          )}
          {isAdmin && (ev.tenantName || ev.tenantId) && (
            <span className="gx-audit__sub">{ev.tenantName || ev.tenantId.slice(0, 8)}</span>
          )}
        </div>
      </td>
      <td>
        <Badge variant="neutral" size="sm">
          {sourceLabel(t, ev.source)}
        </Badge>
      </td>
      <td>
        <span className="gx-audit__action" title={ev.action}>
          {formatAction(ev.action)}
        </span>
      </td>
      <td className="gx-audit__campaign" title={ev.campaignId || undefined}>
        {campaignDisplay || t("audit.none")}
      </td>
      <td>
        {targets.length === 0 ? (
          t("audit.none")
        ) : (
          <ul className="gx-audit__targets">
            {targets.map(([k, v]) => (
              <li key={k} className="gx-audit__target">
                {k}={v}
              </li>
            ))}
          </ul>
        )}
      </td>
      <td>
        <div className="gx-audit__outcome">
          <Badge variant={badge.variant} size="sm">
            {badge.label}
          </Badge>
          {ev.outcome && ev.outcome !== "ok" && (
            <span className="gx-audit__outcome-raw">{ev.outcome}</span>
          )}
        </div>
      </td>
    </tr>
  );
}
