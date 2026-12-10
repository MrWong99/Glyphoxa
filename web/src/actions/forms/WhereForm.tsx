import { useState } from "react";

import { Alert } from "@/components/ui/Alert";
import { Button } from "@/components/ui/Button";
import { Select } from "@/components/ui/Select";
import { useI18n } from "@/i18n";
import { useLiveSession } from "@/lib/useLiveSession";
import { placeSentence } from "../executors";
import { useMapSource, usePinSource } from "../useActionSources";
import type { Prefill } from "../types";
import { FormStatus, submitOnModEnter, useFormRun } from "./shared";

import "../actions.css";

// The Where form: where the party is right now (the Party Marker, ADR-0060),
// and two selects to move it — a map, then optionally one of its pins.
// "Nowhere" takes the party off the map.

// Radix Select has no empty value: the two "nothing" choices get one.
const NOWHERE = "__nowhere";
const NO_PIN = "__no-pin";

export function WhereForm({ prefill }: { prefill?: Prefill }) {
  const { t } = useI18n();
  const { host, status, run, busy } = useFormRun();
  const { partyMarker } = useLiveSession();
  const maps = useMapSource(host !== null);
  // Opened from the line (`/where Saltmarsh`) the form starts on what was
  // typed; opened from its tile, on where the party is.
  const [mapId, setMapId] = useState(prefill?.map ?? partyMarker?.mapId ?? "");
  const [pinId, setPinId] = useState(prefill?.map !== undefined ? (prefill.at ?? "") : (partyMarker?.pinId ?? ""));
  // A prefill that names no map of this campaign (the `none` keyword) is "Nowhere".
  const map = maps.items.find((m) => m.id === mapId);
  const pins = usePinSource(map?.id ?? "", host !== null);
  const pin = map ? pins.items.find((p) => p.id === pinId) : undefined;

  if (!host) return null;

  // Both sources set a hint on exactly the GM-only ones.
  const gmOnly = map?.hint !== undefined || pin?.hint !== undefined;
  // What is sent is what the two selects show. Until the maps are there, and
  // the pins of the chosen map, they show nothing yet — and "no map" sent now
  // would take the party off the map, "no pin" would drop the pin it stands on.
  const settled = maps.state === "ready" && (map === undefined || pins.state === "ready");
  const submit = () => {
    if (busy || !settled) return;
    void run({
      action: "where",
      mapId: map?.id ?? "",
      mapName: map?.label ?? "",
      pinId: pin?.id ?? "",
      pinLabel: pin?.label ?? "",
    });
  };

  return (
    <div
      className="gx-action-form"
      role="group"
      aria-label={t("actions.whereTitle")}
      onKeyDown={submitOnModEnter(submit)}
    >
      <p className="gx-action-form__now">{placeSentence(partyMarker, t)}</p>
      <Select
        label={t("actions.whereMap")}
        options={[
          { value: NOWHERE, label: t("actions.whereNowhere") },
          ...maps.items.map((m) => ({ value: m.id, label: m.hint ? `${m.label} · ${m.hint}` : m.label })),
        ]}
        value={maps.state === "ready" ? (map?.id ?? NOWHERE) : undefined}
        onValueChange={(value) => {
          setMapId(value === NOWHERE ? "" : value);
          setPinId("");
        }}
        disabled={maps.state !== "ready"}
        placeholder={
          maps.state === "error"
            ? t("actions.loadFailed", { what: t("actions.kindMaps") })
            : t("actions.loading", { what: t("actions.kindMaps") })
        }
      />
      <Select
        label={t("actions.wherePin")}
        options={[
          { value: NO_PIN, label: t("actions.whereNoPin") },
          ...pins.items.map((p) => ({ value: p.id, label: p.hint ? `${p.label} · ${p.hint}` : p.label })),
        ]}
        value={pin?.id ?? NO_PIN}
        onValueChange={(value) => setPinId(value === NO_PIN ? "" : value)}
        disabled={map === undefined || pins.state !== "ready"}
      />
      {gmOnly && <Alert tone="warning">{t("actions.whereGmOnlyWarning")}</Alert>}
      <div className="gx-action-form__actions">
        <Button onClick={submit} loading={busy} disabled={!settled}>
          {t("actions.moveParty")}
        </Button>
      </div>
      <FormStatus status={status} />
    </div>
  );
}
