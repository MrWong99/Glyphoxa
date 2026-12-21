import { useId, useRef, useState, type ChangeEvent } from "react";
import { createConnectQueryKey, useMutation, useQuery } from "@connectrpc/connect-query";
import { useQueryClient } from "@tanstack/react-query";
import { Copy, Download, Eye, EyeOff, Pencil, Sparkles, Trash2, Upload } from "lucide-react";
import { toast } from "sonner";

import {
  AuthService,
  CampaignService,
  type Theme as ProtoTheme,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Alert } from "./ui/Alert";
import { Badge } from "./ui/Badge";
import { Button } from "./ui/Button";
import { ConfirmDialog } from "./ui/ConfirmDialog";
import { Dialog } from "./ui/Dialog";
import { ThemeStudioDialog } from "./ThemeStudioDialog";
import { ErrorState } from "./ui/ErrorState";
import { Input } from "./ui/Input";
import { Skeleton } from "./ui/Skeleton";
import { Switch } from "./ui/Switch";
import { useI18n } from "@/i18n";
import { errorMessage } from "@/lib/connectError";
import {
  BUILTIN_THEMES,
  isDraftTheme,
  protoThemeToDefinition,
  themeSwatches,
  useTheme,
  type BuiltinThemeId,
  type CustomThemeDefinition,
  type ThemeDefinition,
} from "@/lib/theme";

import "./appearance.css";

// Appearance & Theme Library sheet (ADR-0076 §§3, 5, 6, #874).
//
// Accessible from the sidebar account menu for EVERY signed-in user:
// - Personal default theme picker (Arcane Dark, Arcane Light, plus own-Tenant
//   saved themes for Tenant members; built-ins only for Tenant-less Guests).
// - Browser-local accessibility toggles ("Force my personal theme" and
//   "Strong contrast veil") for both GMs and Campaign Guests.
// - Tenant Theme Library (GM / Tenant Member only): list, live preview,
//   import (.json / .zip), export, rename, duplicate, and delete.

const MAX_THEME_NAME_RUNES = 80;

function buildDuplicateName(original: string, template: string): string {
  const suffix = template.replace("{name}", "");
  const suffixRunes = Array.from(suffix);
  const maxBaseRunes = Math.max(1, MAX_THEME_NAME_RUNES - suffixRunes.length);
  const baseRunes = Array.from(original.trim()).slice(0, maxBaseRunes).join("").trimEnd();
  return template.replace("{name}", baseRunes);
}

function downloadPackageBytes(data: Uint8Array, filename: string, contentType: string): void {
  if (typeof URL === "undefined" || typeof URL.createObjectURL !== "function") return;
  const copy = new Uint8Array(data.byteLength);
  copy.set(data);
  const blob = new Blob([copy], { type: contentType || "application/octet-stream" });
  const href = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = href;
  a.download = filename;
  a.style.display = "none";
  document.body.appendChild(a);
  a.click();
  a.remove();
  window.setTimeout(() => URL.revokeObjectURL(href), 60_000);
}

export function SwatchStrip({ theme }: { theme: ThemeDefinition }) {
  const swatches = themeSwatches(theme);
  return (
    <span className="gx-theme-swatches" aria-hidden="true">
      {swatches.map((hex, idx) => (
        <span key={idx} className="gx-theme-swatches__dot" style={{ background: hex }} />
      ))}
    </span>
  );
}

export interface AppearanceDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /** True when acting as a Campaign Guest in a host Tenant workspace. */
  isGuest: boolean;
  /** True when the user owns a Tenant of their own. */
  hasOwnTenant: boolean;
  /** User's current personal default theme ID (`""`, `"arcane-dark"`, `"arcane-light"`, or UUID). */
  defaultThemeId: string;
  /** User's resolved custom personal theme, if any. */
  defaultTheme?: ProtoTheme;
  /** Optional active campaign ID, enabling campaign-theme actions in Theme Studio. */
  campaignId?: string;
}

export function AppearanceDialog({
  open,
  onOpenChange,
  isGuest,
  hasOwnTenant,
  defaultThemeId,
  defaultTheme,
  campaignId,
}: AppearanceDialogProps) {
  const { t } = useI18n();
  const queryClient = useQueryClient();
  const {
    livePreview,
    setLivePreview,
    clearLivePreview,
    setPersonalTheme,
    forcePersonal,
    setForcePersonal,
    strongVeil,
    setStrongVeil,
  } = useTheme();

  // Tenant Theme Library is available when acting in the user's own Tenant
  // (ListThemes is GM / Tenant Member only and refused for Guest workspaces).
  const canManageLibrary = !isGuest && hasOwnTenant;

  const listQ = useQuery(
    CampaignService.method.listThemes,
    {},
    { enabled: open && canManageLibrary },
  );

  const [inlineError, setInlineError] = useState<string | null>(null);
  const [renamingId, setRenamingId] = useState<string | null>(null);
  const [renameValue, setRenameValue] = useState("");
  const [deleteTarget, setDeleteTarget] = useState<ProtoTheme | null>(null);
  const [busyId, setBusyId] = useState<string | null>(null);
  const [studioOpen, setStudioOpen] = useState(false);
  const fileInputRef = useRef<HTMLInputElement>(null);

  const forcePersonalId = useId();
  const strongVeilId = useId();

  const invalidateThemes = () => {
    void queryClient.invalidateQueries({
      queryKey: createConnectQueryKey({ schema: CampaignService.method.listThemes, cardinality: "finite" }),
    });
  };
  const invalidateCurrentUser = () => {
    void queryClient.invalidateQueries({
      queryKey: createConnectQueryKey({ schema: AuthService.method.getCurrentUser, cardinality: "finite" }),
    });
  };
  const invalidateActiveCampaign = () => {
    void queryClient.invalidateQueries({
      queryKey: createConnectQueryKey({ schema: CampaignService.method.getActiveCampaign, cardinality: "finite" }),
    });
  };

  const setDefaultMut = useMutation(CampaignService.method.setUserDefaultTheme, {
    onSuccess: (res) => {
      setInlineError(null);
      if (res.defaultTheme) {
        const def = protoThemeToDefinition(res.defaultTheme);
        if (def) setPersonalTheme(def);
      } else if (res.defaultThemeId === "arcane-light") {
        setPersonalTheme(BUILTIN_THEMES["arcane-light"]);
      } else {
        setPersonalTheme(BUILTIN_THEMES["arcane-dark"]);
      }
      invalidateCurrentUser();
    },
    onError: (err) => {
      setInlineError(t("theme.personalSaveError", { message: errorMessage(err) }));
    },
  });

  const importMut = useMutation(CampaignService.method.importThemePackage, {
    onSuccess: () => {
      setInlineError(null);
      invalidateThemes();
    },
    onError: (err) => {
      setInlineError(t("theme.importError", { message: errorMessage(err) }));
    },
  });

  const updateMut = useMutation(CampaignService.method.updateTheme, {
    onSuccess: (res) => {
      setInlineError(null);
      setRenamingId(null);
      setRenameValue("");
      invalidateThemes();
      invalidateCurrentUser();
      invalidateActiveCampaign();
      if (res.theme) {
        toast.success(t("theme.renameSuccess", { name: res.theme.name }));
      }
    },
    onError: (err) => {
      setInlineError(t("theme.renameError", { message: errorMessage(err) }));
    },
  });

  const exportMut = useMutation(CampaignService.method.exportThemePackage, {
    onError: (err) => {
      setInlineError(t("theme.exportError", { message: errorMessage(err) }));
    },
  });

  const deleteMut = useMutation(CampaignService.method.deleteTheme, {
    onSuccess: (_res, vars) => {
      setInlineError(null);
      const deletedName = deleteTarget?.name ?? "";
      setDeleteTarget(null);
      if (livePreview?.id === vars.id) clearLivePreview();
      if (defaultThemeId === vars.id) setPersonalTheme(BUILTIN_THEMES["arcane-dark"]);
      invalidateThemes();
      invalidateCurrentUser();
      invalidateActiveCampaign();
      if (deletedName) {
        toast.success(t("theme.deleteSuccess", { name: deletedName }));
      }
    },
    onError: (err) => {
      setDeleteTarget(null);
      setInlineError(t("theme.deleteError", { message: errorMessage(err) }));
    },
  });

  const savedThemes = listQ.data?.themes ?? [];
  const parsedLibrary: Array<{ proto: ProtoTheme; def: CustomThemeDefinition }> = [];
  for (const pb of savedThemes) {
    const def = protoThemeToDefinition(pb);
    if (def) parsedLibrary.push({ proto: pb, def });
  }

  // Personal picker choices: always built-in Arcane Dark & Arcane Light, plus
  // saved Tenant themes (for Tenant members) or the user's already-bound own
  // custom theme when acting as a Guest who also owns a Tenant.
  const personalCustomChoices: Array<{ id: string; name: string; def: ThemeDefinition }> = [];
  if (canManageLibrary) {
    for (const item of parsedLibrary) {
      personalCustomChoices.push({ id: item.proto.id, name: item.proto.name, def: item.def });
    }
  } else if (defaultTheme) {
    const def = protoThemeToDefinition(defaultTheme);
    if (def) personalCustomChoices.push({ id: defaultTheme.id, name: defaultTheme.name, def });
  }

  const effectiveSelectedPersonalId = defaultThemeId || "arcane-dark";

  const selectPersonal = (themeId: string) => {
    setInlineError(null);
    setDefaultMut.mutate({ themeId });
  };

  const handleImportFile = async (e: ChangeEvent<HTMLInputElement>) => {
    const file = e.target.files?.[0];
    e.target.value = "";
    if (!file) return;
    setInlineError(null);
    try {
      const buf = await file.arrayBuffer();
      const res = await importMut.mutateAsync({
        filename: file.name,
        data: new Uint8Array(buf),
        nameOverride: "",
      });
      if (res.theme) {
        toast.success(t("theme.importSuccess", { name: res.theme.name }));
      }
    } catch (err) {
      setInlineError(t("theme.importError", { message: errorMessage(err) }));
    }
  };

  const handleExport = async (pb: ProtoTheme) => {
    setInlineError(null);
    setBusyId(pb.id);
    try {
      const res = await exportMut.mutateAsync({ id: pb.id });
      downloadPackageBytes(res.data, res.filename, res.contentType);
    } catch {
      // Handled by exportMut.onError
    } finally {
      setBusyId(null);
    }
  };

  const handleDuplicate = async (pb: ProtoTheme) => {
    setInlineError(null);
    setBusyId(pb.id);
    try {
      const exported = await exportMut.mutateAsync({ id: pb.id });
      const copyName = buildDuplicateName(pb.name, t("theme.duplicateCopySuffix", { name: "{name}" }));
      const imported = await importMut.mutateAsync({
        filename: exported.filename,
        data: exported.data,
        nameOverride: copyName,
      });
      if (imported.theme) {
        toast.success(t("theme.duplicateSuccess", { name: imported.theme.name }));
      }
    } catch (err) {
      setInlineError(t("theme.duplicateError", { message: errorMessage(err) }));
    } finally {
      setBusyId(null);
    }
  };

  const submitRename = (pb: ProtoTheme, def: CustomThemeDefinition) => {
    const nextName = renameValue.trim();
    if (!nextName) return;
    const nextManifest = { ...def.manifest, name: nextName };
    updateMut.mutate({
      id: pb.id,
      manifestJson: JSON.stringify(nextManifest),
      assets: [],
      removeSurfaces: [],
    });
  };

  const builtins: Array<{ id: BuiltinThemeId; label: string; def: ThemeDefinition }> = [
    { id: "arcane-dark", label: t("theme.builtinArcaneDark"), def: BUILTIN_THEMES["arcane-dark"] },
    { id: "arcane-light", label: t("theme.builtinArcaneLight"), def: BUILTIN_THEMES["arcane-light"] },
  ];

  return (
    <>
      <Dialog
        open={open}
        onOpenChange={(next) => {
          if (!next) {
            setInlineError(null);
            setRenamingId(null);
          }
          onOpenChange(next);
        }}
        variant="sheet"
        size="md"
        title={t("theme.dialogTitle")}
        description={t("theme.dialogDesc")}
      >
        <div className="gx-appearance">
          {inlineError && (
            <Alert tone="danger">{inlineError}</Alert>
          )}

          {livePreview && (
            <Alert tone="info">
              <div className="gx-appearance__section-head">
                <span>
                  {t(isDraftTheme(livePreview) ? "theme.previewDraftBanner" : "theme.previewBanner", {
                    name: livePreview.kind === "builtin" ? livePreview.name : livePreview.manifest.name,
                  })}
                </span>
                <Button variant="secondary" size="sm" onClick={clearLivePreview}>
                  {t("theme.exitPreview")}
                </Button>
              </div>
            </Alert>
          )}

          {/* ── 1. Personal default theme ───────────────────────────────── */}
          <section className="gx-appearance__section">
            <h3 className="gx-appearance__section-title">{t("theme.sectionPersonal")}</h3>
            <p className="gx-appearance__hint">
              {isGuest && !hasOwnTenant ? t("theme.sectionPersonalGuestHint") : t("theme.sectionPersonalHint")}
            </p>
            <div className="gx-theme-choices" role="group" aria-label={t("theme.sectionPersonal")}>
              {builtins.map((item) => {
                const selected = effectiveSelectedPersonalId === item.id;
                return (
                  <button
                    key={item.id}
                    type="button"
                    className="gx-theme-choice"
                    aria-pressed={selected}
                    disabled={setDefaultMut.isPending}
                    onClick={() => selectPersonal(item.id)}
                  >
                    <span className="gx-theme-choice__top">
                      <span className="gx-theme-choice__name">{item.label}</span>
                      <Badge size="sm" variant="neutral">
                        {item.def.kind === "builtin" && item.def.mode === "light"
                          ? t("theme.modeLight")
                          : t("theme.modeDark")}
                      </Badge>
                    </span>
                    <SwatchStrip theme={item.def} />
                  </button>
                );
              })}

              {personalCustomChoices.map((item) => {
                const selected = effectiveSelectedPersonalId === item.id;
                const mode = item.def.kind === "custom" ? item.def.manifest.mode : item.def.mode;
                return (
                  <button
                    key={item.id}
                    type="button"
                    className="gx-theme-choice"
                    aria-pressed={selected}
                    disabled={setDefaultMut.isPending}
                    onClick={() => selectPersonal(item.id)}
                  >
                    <span className="gx-theme-choice__top">
                      <span className="gx-theme-choice__name">{item.name}</span>
                      <Badge size="sm" variant="arcane">
                        {mode === "light" ? t("theme.modeLight") : t("theme.modeDark")}
                      </Badge>
                    </span>
                    <SwatchStrip theme={item.def} />
                  </button>
                );
              })}
            </div>
          </section>

          {/* ── 2. Browser-local readability preferences ────────────────── */}
          <section className="gx-appearance__section">
            <h3 className="gx-appearance__section-title">{t("theme.sectionBrowser")}</h3>
            <div className="gx-appearance__toggles">
              <div className="gx-appearance__toggle-row">
                <div className="gx-appearance__toggle-copy">
                  <label htmlFor={forcePersonalId} className="gx-appearance__toggle-label">
                    {t("theme.forcePersonalLabel")}
                  </label>
                  <p className="gx-appearance__hint">{t("theme.forcePersonalHint")}</p>
                </div>
                <Switch
                  id={forcePersonalId}
                  checked={forcePersonal}
                  onCheckedChange={setForcePersonal}
                  aria-label={t("theme.forcePersonalLabel")}
                />
              </div>

              <div className="gx-appearance__toggle-row">
                <div className="gx-appearance__toggle-copy">
                  <label htmlFor={strongVeilId} className="gx-appearance__toggle-label">
                    {t("theme.strongVeilLabel")}
                  </label>
                  <p className="gx-appearance__hint">{t("theme.strongVeilHint")}</p>
                </div>
                <Switch
                  id={strongVeilId}
                  checked={strongVeil}
                  onCheckedChange={setStrongVeil}
                  aria-label={t("theme.strongVeilLabel")}
                />
              </div>
            </div>
          </section>

          {/* ── 3. Tenant Theme Library (GM / Tenant Member only) ───────── */}
          {canManageLibrary && (
            <section className="gx-appearance__section">
              <div className="gx-appearance__section-head">
                <h3 className="gx-appearance__section-title">
                  {t("theme.sectionLibrary")}{" "}
                  {listQ.data && (
                    <Badge size="sm" variant="neutral">
                      {t("theme.libraryCount", { count: savedThemes.length })}
                    </Badge>
                  )}
                </h3>
                <div className="gx-theme-row__actions">
                  <Button
                    variant="primary"
                    size="sm"
                    iconStart={<Sparkles />}
                    onClick={() => setStudioOpen(true)}
                  >
                    {t("theme.studioOpenButton")}
                  </Button>
                  <input
                    ref={fileInputRef}
                    type="file"
                    accept=".json,.zip,application/json,application/zip"
                    className="gx-appearance__file-input"
                    aria-label={t("theme.importButton")}
                    onChange={(e) => void handleImportFile(e)}
                  />
                  <Button
                    variant="secondary"
                    size="sm"
                    iconStart={<Upload />}
                    loading={importMut.isPending}
                    onClick={() => fileInputRef.current?.click()}
                  >
                    {importMut.isPending ? t("theme.importing") : t("theme.importButton")}
                  </Button>
                </div>
              </div>

              {listQ.isPending ? (
                <Skeleton lines={3} label={t("common.loading")} />
              ) : listQ.isError ? (
                <ErrorState
                  size="inline"
                  title={t("theme.libraryLoadError")}
                  message={errorMessage(listQ.error)}
                  onRetry={() => void listQ.refetch()}
                  retrying={listQ.isFetching}
                />
              ) : parsedLibrary.length === 0 ? (
                <p className="gx-appearance__hint">{t("theme.libraryEmpty")}</p>
              ) : (
                <ul className="gx-theme-list">
                  {parsedLibrary.map(({ proto, def }) => {
                    const isPreviewing = livePreview?.id === proto.id;
                    const isRenaming = renamingId === proto.id;
                    const rowBusy = busyId === proto.id || updateMut.isPending || deleteMut.isPending;

                    return (
                      <li
                        key={proto.id}
                        className="gx-theme-row"
                        data-previewing={isPreviewing ? "true" : undefined}
                      >
                        <div className="gx-theme-row__head">
                          <div className="gx-theme-row__meta">
                            <div className="gx-theme-row__title-line">
                              <span className="gx-theme-row__name">{proto.name}</span>
                              <Badge size="sm" variant="neutral">
                                {proto.mode === "light" ? t("theme.modeLight") : t("theme.modeDark")}
                              </Badge>
                              {proto.assets.length > 0 && (
                                <Badge size="sm" variant="info">
                                  {t("theme.wallpaperCount", { count: proto.assets.length })}
                                </Badge>
                              )}
                              {isPreviewing && (
                                <Badge size="sm" variant="arcane">
                                  {t("theme.previewBadge")}
                                </Badge>
                              )}
                            </div>
                            {proto.description && <p className="gx-theme-row__desc">{proto.description}</p>}
                          </div>
                          <SwatchStrip theme={def} />
                        </div>

                        {isRenaming ? (
                          <form
                            className="gx-theme-row__rename"
                            onSubmit={(ev) => {
                              ev.preventDefault();
                              submitRename(proto, def);
                            }}
                          >
                            <Input
                              value={renameValue}
                              onChange={(ev) => setRenameValue(ev.target.value)}
                              placeholder={t("theme.renamePlaceholder")}
                              aria-label={t("theme.renamePlaceholder")}
                              autoFocus
                            />
                            <Button
                              type="submit"
                              size="sm"
                              variant="primary"
                              loading={updateMut.isPending}
                              disabled={renameValue.trim() === ""}
                            >
                              {t("theme.renameSave")}
                            </Button>
                            <Button
                              type="button"
                              size="sm"
                              variant="ghost"
                              onClick={() => {
                                setRenamingId(null);
                                setRenameValue("");
                              }}
                            >
                              {t("common.cancel")}
                            </Button>
                          </form>
                        ) : (
                          <div className="gx-theme-row__actions">
                            <Button
                              size="sm"
                              variant={isPreviewing ? "primary" : "secondary"}
                              iconStart={isPreviewing ? <EyeOff /> : <Eye />}
                              onClick={() => (isPreviewing ? clearLivePreview() : setLivePreview(def))}
                            >
                              {isPreviewing ? t("theme.stopPreviewAction") : t("theme.previewAction")}
                            </Button>
                            <Button
                              size="sm"
                              variant="ghost"
                              iconStart={<Pencil />}
                              disabled={rowBusy}
                              onClick={() => {
                                setRenamingId(proto.id);
                                setRenameValue(proto.name);
                              }}
                            >
                              {t("theme.renameAction")}
                            </Button>
                            <Button
                              size="sm"
                              variant="ghost"
                              iconStart={<Copy />}
                              disabled={rowBusy}
                              onClick={() => void handleDuplicate(proto)}
                            >
                              {t("theme.duplicateAction")}
                            </Button>
                            <Button
                              size="sm"
                              variant="ghost"
                              iconStart={<Download />}
                              disabled={rowBusy}
                              onClick={() => void handleExport(proto)}
                            >
                              {t("theme.exportAction")}
                            </Button>
                            <Button
                              size="sm"
                              variant="danger"
                              iconStart={<Trash2 />}
                              disabled={rowBusy}
                              onClick={() => setDeleteTarget(proto)}
                            >
                              {t("theme.deleteAction")}
                            </Button>
                          </div>
                        )}
                      </li>
                    );
                  })}
                </ul>
              )}
            </section>
          )}
        </div>
      </Dialog>

      {canManageLibrary && (
        <ThemeStudioDialog
          open={studioOpen}
          onOpenChange={setStudioOpen}
          campaignId={campaignId}
        />
      )}

      <ConfirmDialog
        open={deleteTarget !== null}
        onOpenChange={(next) => {
          if (!next) setDeleteTarget(null);
        }}
        title={t("theme.deleteTitle", { name: deleteTarget?.name ?? "" })}
        description={t("theme.deleteDesc")}
        confirmLabel={t("theme.deleteConfirm")}
        destructive
        onConfirm={() => {
          if (deleteTarget) deleteMut.mutate({ id: deleteTarget.id });
        }}
      />
    </>
  );
}
