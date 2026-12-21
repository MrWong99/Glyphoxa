import { useMutation } from "@connectrpc/connect-query";
import { toast } from "sonner";

import { AdminService, type AccessPerson } from "@gen/glyphoxa/management/v1/management_pb";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog";
import { useI18n } from "@/i18n";
import { errorMessage } from "@/lib/connectError";
import { useRefreshOverview } from "./refreshOverview";

// EraseTenantDialog is the Platform Admin's GDPR Art. 17 Tenant erasure gate
// (#829). It requires typing the target table's exact display name before the
// destructive button enables, then calls AdminService.EraseTenant and refreshes
// the Admin overview from the server.
export function EraseTenantDialog({
  person,
  onClose,
}: {
  person: AccessPerson | null;
  onClose: () => void;
}) {
  const { t } = useI18n();
  const refresh = useRefreshOverview();

  const erase = useMutation(AdminService.method.eraseTenant);

  const tenantName = (person?.tenantName || "").trim();
  const personName = person ? person.name || person.discordUserId : "";

  const handleConfirm = async () => {
    if (!person || !person.tenantId || !tenantName) return;
    onClose();
    try {
      await erase.mutateAsync({
        tenantId: person.tenantId,
        confirmTenantName: tenantName,
      });
      toast.success(t("access.toastErased", { tenant: tenantName }));
      await refresh();
    } catch (err) {
      toast.error(t("access.actionFailed", { message: errorMessage(err) }));
    }
  };

  return (
    <ConfirmDialog
      open={person !== null && Boolean(person.tenantId) && tenantName !== ""}
      onOpenChange={(next) => {
        if (!next) onClose();
      }}
      title={person ? t("access.eraseTitle", { tenant: tenantName }) : ""}
      description={person ? t("access.eraseDesc", { name: personName }) : undefined}
      confirmText={tenantName || undefined}
      confirmTextLabel={tenantName ? t("access.eraseConfirmLabel", { tenant: tenantName }) : undefined}
      confirmLabel={t("access.eraseConfirm")}
      confirmDisabled={erase.isPending}
      onConfirm={() => void handleConfirm()}
    />
  );
}
