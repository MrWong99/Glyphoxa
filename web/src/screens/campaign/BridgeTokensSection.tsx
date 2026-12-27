import { useId, useState, type FormEvent } from "react";
import { useMutation, useQuery } from "@connectrpc/connect-query";
import { useQueryClient } from "@tanstack/react-query";
import { timestampDate, timestampMs } from "@bufbuild/protobuf/wkt";
import { toast } from "sonner";
import { KeyRound, Link2 } from "lucide-react";

import {
  CampaignService,
  type BridgePairingCode,
  type MachineToken,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Alert } from "@/components/ui/Alert";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog";
import { CopyButton } from "@/components/ui/CopyButton";
import { Dialog, DialogClose } from "@/components/ui/Dialog";
import { Input } from "@/components/ui/Input";
import { QueryBoundary } from "@/components/ui/QueryBoundary";
import { Skeleton } from "@/components/ui/Skeleton";
import { useI18n, type Lang, type MessageKey, type TFunc } from "@/i18n";
import { errorMessage } from "@/lib/connectError";
import { invalidateMethodQueries } from "@/lib/queryClient";

const ALL_SCOPES: { id: string; label: MessageKey }[] = [
  { id: "map:write", label: "campaigns.bridgeScopeMapWrite" },
  { id: "kg:read", label: "campaigns.bridgeScopeKgRead" },
  { id: "kg:write", label: "campaigns.bridgeScopeKgWrite" },
  { id: "recap:read", label: "campaigns.bridgeScopeRecapRead" },
  { id: "glyphoxa:read", label: "campaigns.bridgeScopeGlyphoxaRead" },
  { id: "cast:write", label: "campaigns.bridgeScopeCastWrite" },
  { id: "campaign:write", label: "campaigns.bridgeScopeCampaignWrite" },
  { id: "session:write", label: "campaigns.bridgeScopeSessionWrite" },
];

type TokenState = "active" | "expired" | "revoked";

function tokenState(tok: MachineToken, now: number = Date.now()): TokenState {
  if (tok.revokedAt) return "revoked";
  if (tok.expiresAt && timestampMs(tok.expiresAt) <= now) return "expired";
  return "active";
}

function fmtDate(d: Date, lang: Lang): string {
  return d.toLocaleDateString(lang, { dateStyle: "medium" });
}

function fmtTime(d: Date, lang: Lang): string {
  return d.toLocaleTimeString(lang, { timeStyle: "short" });
}

function tokenMeta(tok: MachineToken, t: TFunc, lang: Lang): string {
  const used = tok.lastUsedAt
    ? t("campaigns.bridgeLastUsed", { date: fmtDate(timestampDate(tok.lastUsedAt), lang) })
    : t("campaigns.bridgeNeverUsed");
  const exp = tok.expiresAt
    ? t("campaigns.bridgeExpires", { date: fmtDate(timestampDate(tok.expiresAt), lang) })
    : t("campaigns.bridgeNeverExpires");
  return `${used} · ${exp}`;
}

export function BridgeTokensSection({ campaignId }: { campaignId: string }) {
  const { t, lang } = useI18n();
  const titleId = useId();
  const queryClient = useQueryClient();

  const listQ = useQuery(CampaignService.method.listMachineTokens, { campaignId }, { retry: false });

  const refresh = () =>
    invalidateMethodQueries(queryClient, CampaignService.method.listMachineTokens);

  const [mintMode, setMintMode] = useState<"pair" | "token" | null>(null);
  const [revokingToken, setRevokingToken] = useState<MachineToken | null>(null);
  const [cancellingCode, setCancellingCode] = useState<BridgePairingCode | null>(null);

  const revokeToken = useMutation(CampaignService.method.revokeMachineToken, {
    onError: (err) => toast.error(t("campaigns.bridgeActionFailed", { message: errorMessage(err) })),
  });
  const revokeCode = useMutation(CampaignService.method.revokeBridgePairingCode, {
    onError: (err) => toast.error(t("campaigns.bridgeActionFailed", { message: errorMessage(err) })),
  });

  const tokens = listQ.data?.tokens ?? [];
  const pairingCodes = listQ.data?.pairingCodes ?? [];

  return (
    <section className="gx-settings-section" aria-labelledby={titleId}>
      <h2 id={titleId} className="gx-settings-section__title">
        {t("campaigns.sectionBridge")}
      </h2>
      <p className="gx-settings-row__desc">{t("campaigns.bridgeLede")}</p>

      <div className="gx-bridge-actions">
        <Button variant="secondary" iconStart={<Link2 />} onClick={() => setMintMode("pair")}>
          {t("campaigns.bridgePairAction")}
        </Button>
        <Button variant="secondary" iconStart={<KeyRound />} onClick={() => setMintMode("token")}>
          {t("campaigns.bridgeCreateAction")}
        </Button>
      </div>

      <QueryBoundary
        query={listQ}
        errorTitle={t("campaigns.bridgeLoadError")}
        skeleton={<Skeleton.Row count={2} label={t("campaigns.bridgeLoading")} />}
      >
        {tokens.length === 0 && pairingCodes.length === 0 ? (
          <p className="gx-settings-row__desc">{t("campaigns.bridgeEmpty")}</p>
        ) : (
          <>
            {pairingCodes.length > 0 && (
              <div className="gx-bridge-group">
                <h3 className="gx-bridge-group__title">{t("campaigns.bridgePairingHeading")}</h3>
                <ul className="gx-bridge-list">
                  {pairingCodes.map((p) => (
                    <li key={p.id} className="gx-bridge-row">
                      <div className="gx-bridge-row__main">
                        <div className="gx-bridge-row__head">
                          <span className="gx-bridge-row__name">{p.name}</span>
                          <Badge variant={p.visibility === "gm" ? "arcane" : "neutral"}>
                            {p.visibility === "gm"
                              ? t("campaigns.bridgeVisibilityGM")
                              : t("campaigns.bridgeVisibilityPlayer")}
                          </Badge>
                        </div>
                        <div className="gx-bridge-row__scopes">
                          {p.scopes.map((s) => (
                            <Badge key={s} variant="neutral">
                              {s}
                            </Badge>
                          ))}
                        </div>
                        {p.expiresAt && (
                          <p className="gx-bridge-row__meta">
                            {t("campaigns.bridgeCodeExpires", {
                              date: fmtTime(timestampDate(p.expiresAt), lang),
                            })}
                          </p>
                        )}
                      </div>
                      <Button
                        variant="ghost"
                        size="sm"
                        disabled={revokeCode.isPending}
                        onClick={() => setCancellingCode(p)}
                      >
                        {t("campaigns.bridgeCancelCode")}
                      </Button>
                    </li>
                  ))}
                </ul>
              </div>
            )}

            {tokens.length > 0 && (
              <div className="gx-bridge-group">
                <h3 className="gx-bridge-group__title">{t("campaigns.bridgeTokensHeading")}</h3>
                <ul className="gx-bridge-list">
                  {tokens.map((tok) => {
                    const st = tokenState(tok);
                    return (
                      <li key={tok.id} className="gx-bridge-row" data-state={st}>
                        <div className="gx-bridge-row__main">
                          <div className="gx-bridge-row__head">
                            <span className="gx-bridge-row__name">{tok.name}</span>
                            <span className="gx-bridge-row__suffix">glx_…{tok.lastFour}</span>
                            <Badge
                              variant={
                                st === "active" ? "success" : st === "revoked" ? "danger" : "neutral"
                              }
                            >
                              {st === "active"
                                ? t("campaigns.bridgeStateActive")
                                : st === "revoked"
                                  ? t("campaigns.bridgeStateRevoked")
                                  : t("campaigns.bridgeStateExpired")}
                            </Badge>
                            <Badge variant={tok.visibility === "gm" ? "arcane" : "neutral"}>
                              {tok.visibility === "gm"
                                ? t("campaigns.bridgeVisibilityGM")
                                : t("campaigns.bridgeVisibilityPlayer")}
                            </Badge>
                          </div>
                          <div className="gx-bridge-row__scopes">
                            {tok.scopes.map((s) => (
                              <Badge key={s} variant="neutral">
                                {s}
                              </Badge>
                            ))}
                          </div>
                          <p className="gx-bridge-row__meta">{tokenMeta(tok, t, lang)}</p>
                        </div>
                        {st === "active" && (
                          <Button
                            variant="danger"
                            size="sm"
                            disabled={revokeToken.isPending}
                            onClick={() => setRevokingToken(tok)}
                          >
                            {t("campaigns.bridgeRevoke")}
                          </Button>
                        )}
                      </li>
                    );
                  })}
                </ul>
              </div>
            )}
          </>
        )}
      </QueryBoundary>

      {mintMode && (
        <MintBridgeCredentialDialog
          mode={mintMode}
          campaignId={campaignId}
          onClose={() => setMintMode(null)}
          onCreated={() => void refresh()}
        />
      )}

      <ConfirmDialog
        open={revokingToken !== null}
        onOpenChange={(open) => {
          if (!open) setRevokingToken(null);
        }}
        title={revokingToken ? t("campaigns.bridgeRevokeTitle", { name: revokingToken.name }) : ""}
        description={t("campaigns.bridgeRevokeDesc")}
        confirmLabel={t("campaigns.bridgeRevoke")}
        destructive
        onConfirm={() => {
          const target = revokingToken;
          setRevokingToken(null);
          if (!target) return;
          revokeToken.mutate(
            { campaignId, id: target.id },
            {
              onSuccess: () => {
                toast.success(t("campaigns.bridgeRevoked", { name: target.name }));
                void refresh();
              },
            },
          );
        }}
      />

      <ConfirmDialog
        open={cancellingCode !== null}
        onOpenChange={(open) => {
          if (!open) setCancellingCode(null);
        }}
        title={
          cancellingCode ? t("campaigns.bridgeCancelCodeTitle", { name: cancellingCode.name }) : ""
        }
        description={t("campaigns.bridgeCancelCodeDesc")}
        confirmLabel={t("campaigns.bridgeCancelCode")}
        onConfirm={() => {
          const target = cancellingCode;
          setCancellingCode(null);
          if (!target) return;
          revokeCode.mutate(
            { campaignId, id: target.id },
            {
              onSuccess: () => {
                toast.success(t("campaigns.bridgeCodeCancelled", { name: target.name }));
                void refresh();
              },
            },
          );
        }}
      />
    </section>
  );
}

function MintBridgeCredentialDialog({
  mode,
  campaignId,
  onClose,
  onCreated,
}: {
  mode: "pair" | "token";
  campaignId: string;
  onClose: () => void;
  onCreated: () => void;
}) {
  const { t } = useI18n();
  const [name, setName] = useState(mode === "pair" ? "Foundry VTT" : "");
  const [visibility, setVisibility] = useState<"gm" | "player">("gm");
  const [scopes, setScopes] = useState<string[]>(["map:write", "kg:write"]);
  const [expiryDays, setExpiryDays] = useState("0");
  const [validationError, setValidationError] = useState<string | null>(null);
  const [createdSecret, setCreatedSecret] = useState<string | null>(null);

  const createPair = useMutation(CampaignService.method.createBridgePairingCode);
  const createTok = useMutation(CampaignService.method.createMachineToken);
  const pending = createPair.isPending || createTok.isPending;

  const toggleScope = (scope: string) => {
    setScopes((prev) =>
      prev.includes(scope) ? prev.filter((s) => s !== scope) : [...prev, scope],
    );
  };

  const handleSubmit = (e: FormEvent) => {
    e.preventDefault();
    const trimmed = name.trim();
    if (!trimmed) {
      setValidationError(t("campaigns.bridgeNameRequired"));
      return;
    }
    if (scopes.length === 0) {
      setValidationError(t("campaigns.bridgeScopesRequired"));
      return;
    }
    const parsedDays = Number(expiryDays.trim() || "0");
    if (!Number.isInteger(parsedDays) || parsedDays < 0 || parsedDays > 365) {
      setValidationError(t("campaigns.bridgeExpiryInvalid"));
      return;
    }
    setValidationError(null);

    if (mode === "pair") {
      createPair.mutate(
        {
          campaignId,
          name: trimmed,
          visibility,
          scopes,
          tokenExpiresInDays: parsedDays,
        },
        {
          onSuccess: (res) => {
            setCreatedSecret(res.rawCode);
            onCreated();
          },
          onError: (err) => setValidationError(errorMessage(err)),
        },
      );
    } else {
      createTok.mutate(
        {
          campaignId,
          name: trimmed,
          visibility,
          scopes,
          expiresInDays: parsedDays,
        },
        {
          onSuccess: (res) => {
            setCreatedSecret(res.rawToken);
            onCreated();
          },
          onError: (err) => setValidationError(errorMessage(err)),
        },
      );
    }
  };

  if (createdSecret !== null) {
    return (
      <Dialog
        open
        onOpenChange={(open) => {
          if (!open) onClose();
        }}
        title={
          mode === "pair"
            ? t("campaigns.bridgePairCreatedTitle")
            : t("campaigns.bridgeTokenCreatedTitle")
        }
        closeOnOutsideClick={false}
        footer={
          <DialogClose>
            <Button onClick={onClose}>{t("common.close")}</Button>
          </DialogClose>
        }
      >
        <div className="gx-bridge-form">
          <Alert tone="warning">
            {mode === "pair"
              ? t("campaigns.bridgePairCreatedWarn")
              : t("campaigns.bridgeTokenCreatedWarn")}
          </Alert>
          <div className="gx-bridge-secret">
            <code data-testid="bridge-created-secret">{createdSecret}</code>
            <CopyButton text={createdSecret} showLabel />
          </div>
        </div>
      </Dialog>
    );
  }

  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) onClose();
      }}
      title={
        mode === "pair"
          ? t("campaigns.bridgePairDialogTitle")
          : t("campaigns.bridgeCreateDialogTitle")
      }
      description={
        mode === "pair"
          ? t("campaigns.bridgePairDialogDesc")
          : t("campaigns.bridgeCreateDialogDesc")
      }
      closeOnOutsideClick={false}
      footer={
        <>
          <DialogClose>
            <Button variant="ghost" disabled={pending}>
              {t("common.cancel")}
            </Button>
          </DialogClose>
          <Button type="submit" form="gx-bridge-mint-form" disabled={pending}>
            {mode === "pair"
              ? t("campaigns.bridgePairSubmit")
              : t("campaigns.bridgeCreateSubmit")}
          </Button>
        </>
      }
    >
      <form id="gx-bridge-mint-form" className="gx-bridge-form" onSubmit={handleSubmit}>
        {validationError && <Alert tone="danger">{validationError}</Alert>}

        <Input
          label={t("campaigns.bridgeNameLabel")}
          placeholder={t("campaigns.bridgeNamePlaceholder")}
          value={name}
          onChange={(e) => setName(e.target.value)}
          maxLength={120}
          required
        />

        <fieldset className="gx-bridge-fieldset">
          <legend>{t("campaigns.bridgeVisibilityLabel")}</legend>
          <label className="gx-bridge-option">
            <input
              type="radio"
              name="bridge-visibility"
              value="gm"
              checked={visibility === "gm"}
              onChange={() => setVisibility("gm")}
            />
            <span>
              <strong>{t("campaigns.bridgeVisibilityGM")}</strong>
              <span className="gx-bridge-option__hint">
                {t("campaigns.bridgeVisibilityGMDesc")}
              </span>
            </span>
          </label>
          <label className="gx-bridge-option">
            <input
              type="radio"
              name="bridge-visibility"
              value="player"
              checked={visibility === "player"}
              onChange={() => setVisibility("player")}
            />
            <span>
              <strong>{t("campaigns.bridgeVisibilityPlayer")}</strong>
              <span className="gx-bridge-option__hint">
                {t("campaigns.bridgeVisibilityPlayerDesc")}
              </span>
            </span>
          </label>
        </fieldset>

        <fieldset className="gx-bridge-fieldset">
          <legend>{t("campaigns.bridgeScopesLabel")}</legend>
          {ALL_SCOPES.map((s) => (
            <label key={s.id} className="gx-bridge-option">
              <input
                type="checkbox"
                checked={scopes.includes(s.id)}
                onChange={() => toggleScope(s.id)}
              />
              <span>{t(s.label)}</span>
            </label>
          ))}
        </fieldset>

        <Input
          label={t("campaigns.bridgeExpiryLabel")}
          type="number"
          min={0}
          max={365}
          value={expiryDays}
          onChange={(e) => setExpiryDays(e.target.value)}
        />
      </form>
    </Dialog>
  );
}
