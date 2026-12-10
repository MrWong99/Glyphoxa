import { useEffect, useState } from "react";
import { useQuery } from "@connectrpc/connect-query";

import { SessionService } from "@gen/glyphoxa/management/v1/management_pb";
import { Alert } from "@/components/ui/Alert";
import { Button } from "@/components/ui/Button";
import { Dialog, DialogClose } from "@/components/ui/Dialog";
import { Select } from "@/components/ui/Select";
import { useI18n } from "@/i18n";
import { errorMessage, errorReason } from "@/lib/connectError";
import { REASON_KEYS } from "@/screens/session/startStopError";

import "../actions.css";

// Posting a recap to Discord is public and cannot be taken back from here, so
// it ALWAYS asks first — whatever was typed, from whichever surface. The
// dialog names the session, lets the GM choose the channel, says who will be
// able to read it, and warns when a recap has yet to be written (which spends
// AI allowance). Nothing is written or posted before Post is pressed.
//
// Host-owned: the Table Action host renders one and resolves the run with
// what the GM chose here.

export type PostChannel = { id: string; name: string };

export function RecapPostDialog({
  open,
  stamp,
  typedChannelId,
  cached,
  onCancel,
  onConfirm,
}: {
  open: boolean;
  /** When the session to recap started, as a short stamp; "" when unknown. */
  stamp: string;
  /** The channel named on the line (`in:#recaps`); "" when none was. */
  typedChannelId: string;
  /** A recap of this session is already written in this tab. */
  cached: boolean;
  onCancel: () => void;
  onConfirm: (channel: PostChannel) => void;
}) {
  const { t } = useI18n();
  // The share dialog's read, with its input and options: one cache entry.
  const channelsQ = useQuery(SessionService.method.listShareChannels, {}, { enabled: open });
  const [picked, setPicked] = useState<string | null>(null);
  // Every opening starts from the pre-selection, not from the last visit's pick.
  useEffect(() => {
    if (!open) setPicked(null);
  }, [open]);

  const channels = channelsQ.data?.channels ?? [];
  const has = (id: string) => id !== "" && channels.some((c) => c.id === id);
  const last = channelsQ.data?.lastShareChannelId ?? "";
  // What the GM picked here → the channel typed on the line → where the
  // campaign last shared → the first channel.
  const selected = picked ?? (has(typedChannelId) ? typedChannelId : has(last) ? last : (channels[0]?.id ?? ""));
  const channel = channels.find((c) => c.id === selected);

  const failed = channelsQ.isError && channelsQ.data === undefined;
  const reasonKey = failed ? REASON_KEYS.get(errorReason(channelsQ.error)) : undefined;

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!next) onCancel();
      }}
      size="sm"
      title={t("actions.postDialogTitle")}
      description={stamp !== "" ? t("actions.postDialogSession", { stamp }) : undefined}
      footer={
        <>
          <DialogClose>
            <Button variant="ghost">{t("common.cancel")}</Button>
          </DialogClose>
          <Button onClick={() => channel && onConfirm({ id: channel.id, name: channel.name })} disabled={!channel}>
            {t("actions.postConfirm")}
          </Button>
        </>
      }
    >
      <div className="gx-action-form">
        {failed ? (
          <Alert tone="danger">{reasonKey ? t(reasonKey) : errorMessage(channelsQ.error)}</Alert>
        ) : channelsQ.data !== undefined && channels.length === 0 ? (
          <Alert tone="warning">{t("actions.postNoChannels")}</Alert>
        ) : (
          <Select
            label={t("actions.postChannel")}
            placeholder={channelsQ.isPending ? t("session.loadingChannels") : t("session.pickChannel")}
            options={channels.map((c) => ({ value: c.id, label: `#${c.name}` }))}
            value={selected || undefined}
            onValueChange={setPicked}
            disabled={channelsQ.isPending}
          />
        )}
        {channel && <p className="gx-action-form__now">{t("actions.postEveryone", { channel: channel.name })}</p>}
        {!cached && (
          <Alert tone="info" title={t("actions.usesAllowance")}>
            {t("actions.usesAllowanceNote")}
          </Alert>
        )}
      </div>
    </Dialog>
  );
}
