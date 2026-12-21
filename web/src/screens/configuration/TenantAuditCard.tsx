import { AdvancedCard } from "@/components/ui/AdvancedCard";
import { AuditTrailView } from "@/components/audit/AuditTrailView";
import { useI18n } from "@/i18n";

// Lightweight Tenant-scoped Audit Trail disclosure on Setup (ADR-0068 amendment,
// #751). Closed by default so first-time GMs see a clean Setup path; opening it
// loads the Tenant's own read-only activity ("who changed what and when").
// Setup is strictly GM-only (never reachable by Campaign Guests).

export function TenantAuditCard() {
  const { t } = useI18n();

  return (
    <section className="gx-setup-section" aria-label={t("audit.tenantCardTitle")}>
      <AdvancedCard title={t("audit.tenantCardTitle")} hint={t("audit.tenantCardHint")}>
        <AuditTrailView mode="tenant" />
      </AdvancedCard>
    </section>
  );
}
