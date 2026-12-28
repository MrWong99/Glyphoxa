import { useEffect, useRef, useState } from "react";
import { useQuery, useMutation } from "@connectrpc/connect-query";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";

import { ProviderService } from "@gen/glyphoxa/management/v1/management_pb";
import { AdvancedCard } from "@/components/ui/AdvancedCard";
import { Alert } from "@/components/ui/Alert";
import { Button } from "@/components/ui/Button";
import { Input } from "@/components/ui/Input";
import { errorMessage } from "@/lib/connectError";
import { invalidateMethodQueries } from "@/lib/queryClient";
import { useI18n, type TFunc } from "@/i18n";

// The per-session spend caps (#130, ADR-0046), labelled by what they DO: the
// soft cap pauses new AI replies, the hard cap ends the session. Both figures
// are estimates and apply from the next session. The collapsed header states
// the current limits, so the GM does not have to open it to know.
//
// Validated here before the server sees it: an amount is a non-negative
// number, and the session can only end at or above where replies pause (the
// server enforces the same, ADR-0046). Save is off until something changed.

/**
 * A field's text as a cap: undefined for blank (= no cap), NaN when
 * unreadable. A decimal comma reads like a point ("2,50" is 2.5), because the
 * German placeholder writes it so. The fields are text, not type="number": a
 * number field reports an entry it cannot parse as "", which would read as
 * "no cap" and let Save clear a stored limit without a word (#725 review).
 */
function parseCap(v: string): number | undefined {
  const s = v.trim();
  if (s === "") return undefined;
  // Digits with at most one decimal separator; nothing else (no exponent, no sign).
  if (!/^\d*(?:[.,]\d*)?$/.test(s) || s === "." || s === ",") return NaN;
  return Number(s.replace(",", "."));
}

const usd = (lang: string, n: number) =>
  n.toLocaleString(lang, { style: "currency", currency: "USD", minimumFractionDigits: 2 });

/** The collapsed header: the limits in force, or that there are none. */
function capsSummary(t: TFunc, lang: string, soft?: number, hard?: number): string {
  if (soft !== undefined && hard !== undefined)
    return t("config.capsBoth", { pause: usd(lang, soft), end: usd(lang, hard) });
  if (soft !== undefined) return t("config.capsPauseOnly", { pause: usd(lang, soft) });
  if (hard !== undefined) return t("config.capsEndOnly", { end: usd(lang, hard) });
  return t("config.capsNone");
}

export function SpendLimitsCard({
  anchor,
  openSignal = 0,
}: {
  anchor: string;
  /** Bumped when the checklist links here: the card (re)opens on arrival. */
  openSignal?: number;
}) {
  const { t, lang } = useI18n();
  const queryClient = useQueryClient();
  const capsQuery = useQuery(ProviderService.method.getSpendCaps, {});
  const stored = capsQuery.data?.caps;
  const save = useMutation(ProviderService.method.setSpendCaps, {
    onSuccess: (res) => {
      dirty.current = false;
      toast.success(
        t("config.toastLimitsSaved", { limits: capsSummary(t, lang, res.caps?.softUsd, res.caps?.hardUsd) }),
      );
      void invalidateMethodQueries(queryClient, ProviderService.method.getSpendCaps);
    },
  });

  const [soft, setSoft] = useState("");
  const [hard, setHard] = useState("");
  // The seed is guarded so a slow load or a post-save refetch never clobbers typing.
  const dirty = useRef(false);
  useEffect(() => {
    if (capsQuery.data && !dirty.current) {
      setSoft(stored?.softUsd != null ? String(stored.softUsd) : "");
      setHard(stored?.hardUsd != null ? String(stored.hardUsd) : "");
    }
  }, [capsQuery.data, stored]);
  const edit = (set: (v: string) => void) => (v: string) => {
    dirty.current = true;
    save.reset();
    set(v);
  };

  const softV = parseCap(soft);
  const hardV = parseCap(hard);
  const invalid = (n: number | undefined) => n !== undefined && (!Number.isFinite(n) || n < 0);
  const softError = invalid(softV) ? t("config.capInvalid") : null;
  const hardError = invalid(hardV)
    ? t("config.capInvalid")
    : softV !== undefined && hardV !== undefined && !softError && hardV < softV
      ? t("config.capHardBelowSoft")
      : null;
  const changed = softV !== stored?.softUsd || hardV !== stored?.hardUsd;

  const header = capsQuery.isSuccess
    ? capsSummary(t, lang, stored?.softUsd, stored?.hardUsd)
    : t("config.spendingLimitsHint");

  return (
    <section
      id={anchor}
      tabIndex={-1}
      className="gx-setup-section"
      aria-label={t("config.spendingLimitsTitle")}
      data-guide-target="setup.spend"
    >
      {/* Keyed on the signal: each arrival from the checklist remounts it open.
          The fields' text lives up here, so a remount loses nothing typed. */}
      <AdvancedCard key={openSignal} defaultOpen={openSignal > 0} title={t("config.spendingLimitsTitle")} hint={header}>
        <div className="gx-spendcaps">
          <p className="gx-spendcaps__lede">{t("config.spendCapsLede")}</p>
          {capsQuery.isError && (
            <Alert
              tone="danger"
              action={
                <Button
                  size="sm"
                  variant="secondary"
                  loading={capsQuery.isFetching}
                  onClick={() => void capsQuery.refetch()}
                >
                  {t("common.retry")}
                </Button>
              }
            >
              {t("config.spendCapsLoadError", { message: errorMessage(capsQuery.error) })}
            </Alert>
          )}
          <div className="gx-spendcaps__inputs">
            <Input
              label={t("config.softLimitLabel")}
              inputMode="decimal"
              autoComplete="off"
              placeholder={t("config.softLimitPlaceholder")}
              hint={t("config.softLimitHint")}
              error={softError}
              value={soft}
              onChange={(e) => edit(setSoft)(e.target.value)}
            />
            <Input
              label={t("config.hardLimitLabel")}
              inputMode="decimal"
              autoComplete="off"
              placeholder={t("config.hardLimitPlaceholder")}
              hint={t("config.hardLimitHint")}
              error={hardError}
              value={hard}
              onChange={(e) => edit(setHard)(e.target.value)}
            />
          </div>
          {save.isError && (
            <Alert tone="danger" title={t("config.couldntSaveLimits")}>
              {errorMessage(save.error)}
            </Alert>
          )}
          <div className="gx-spendcaps__save">
            <Button
              variant="primary"
              size="sm"
              loading={save.isPending}
              // Held until the stored caps have been read: blank means "clear
              // that cap", so a Save before the seed lands (or after a failed
              // read) would wipe limits the GM never saw.
              disabled={!capsQuery.isSuccess || !changed || Boolean(softError || hardError)}
              onClick={() => save.mutate({ softUsd: softV, hardUsd: hardV })}
            >
              {t("config.saveSpendingLimits")}
            </Button>
          </div>
        </div>
      </AdvancedCard>
    </section>
  );
}
