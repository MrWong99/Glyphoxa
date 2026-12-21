import type { ReactNode } from "react";
import { TransportProvider } from "@connectrpc/connect-query";
import { QueryClientProvider, type QueryClient } from "@tanstack/react-query";
import type { Transport } from "@connectrpc/connect";

import { I18nProvider } from "@/i18n";
import { ThemeProvider } from "@/lib/theme";

// Wraps the app in the Connect transport + one root QueryClient (ADR-0018),
// plus the display-language provider. Transport and QueryClient are injectable
// so the vitest render test can swap a router transport for the live one and a
// fresh QueryClient per test (no shared cache, no network); i18n needs no
// injection — its context DEFAULT is already a working English catalog.
export function Providers({
  transport,
  queryClient,
  children,
}: {
  transport: Transport;
  queryClient: QueryClient;
  children: ReactNode;
}) {
  return (
    <TransportProvider transport={transport}>
      <QueryClientProvider client={queryClient}>
        <I18nProvider>
          <ThemeProvider>{children}</ThemeProvider>
        </I18nProvider>
      </QueryClientProvider>
    </TransportProvider>
  );
}
