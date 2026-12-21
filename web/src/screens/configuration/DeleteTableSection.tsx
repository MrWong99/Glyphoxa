import { useState } from "react";
import { useMutation } from "@connectrpc/connect-query";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";

import { AuthService } from "@gen/glyphoxa/management/v1/management_pb";
import { Alert } from "@/components/ui/Alert";
import { Button } from "@/components/ui/Button";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog";
import { useI18n } from "@/i18n";
import { errorMessage } from "@/lib/connectError";
import { isCurrentUserProbe } from "@/lib/queryClient";

// DeleteTableSection is the GM's self-service GDPR Art. 17 erasure control
// (#829). It sits inside TableCard behind an explicit confirmation dialog that
// requires typing the exact current table name. On success the server revokes
// all active sessions and clears cookies; dropping all cached tenant queries
// except GetCurrentUser and resetting GetCurrentUser forces AuthGate's active
// observer to re-probe, receive CodeUnauthenticated, and redirect cleanly to
// /login without coupling this screen to @tanstack/react-router (ADR-0063).
export function DeleteTableSection({ tenantName }: { tenantName: string }) {
  const { t } = useI18n();
  const queryClient = useQueryClient();
  const [confirmOpen, setConfirmOpen] = useState(false);

  const trimmed = tenantName.trim();

  const remove = useMutation(AuthService.method.deleteTenant, {
    onSuccess: () => {
      toast.success(t("config.toastTableDeleted", { name: trimmed }));
      // Remove every cached tenant query except the session probe, then reset
      // the session probe so active observers (AuthGate) refetch it instead of
      // being destroyed by queryClient.clear().
      queryClient.removeQueries({ predicate: (q) => !isCurrentUserProbe(q.queryKey) });
      void queryClient.resetQueries({ predicate: (q) => isCurrentUserProbe(q.queryKey) });
    },
  });

  const handleConfirm = () => {
    setConfirmOpen(false);
    if (!trimmed || remove.isPending) return;
    remove.mutate({ confirmTenantName: trimmed });
  };

  return (
    <div className="gx-table-card__danger">
      <div className="gx-table-card__danger-copy">
        <h3 className="gx-table-card__danger-title">{t("config.deleteTableTitle")}</h3>
        <p className="gx-table-card__delete">{t("config.deleteTableDesc")}</p>
      </div>
      {remove.isError && (
        <Alert tone="danger" title={t("config.couldntDeleteTable")}>
          {errorMessage(remove.error)}
        </Alert>
      )}
      <div>
        <Button
          type="button"
          variant="danger"
          size="sm"
          disabled={!trimmed}
          loading={remove.isPending}
          onClick={() => {
            remove.reset();
            setConfirmOpen(true);
          }}
        >
          {t("config.deleteTableButton")}
        </Button>
      </div>
      <ConfirmDialog
        open={confirmOpen}
        onOpenChange={setConfirmOpen}
        title={t("config.deleteTableDialogTitle", { name: trimmed })}
        description={t("config.deleteTableDialogDesc")}
        confirmText={trimmed}
        confirmTextLabel={t("config.deleteTableConfirmLabel", { name: trimmed })}
        confirmLabel={t("config.deleteTableConfirm")}
        confirmDisabled={remove.isPending}
        onConfirm={handleConfirm}
      />
    </div>
  );
}
