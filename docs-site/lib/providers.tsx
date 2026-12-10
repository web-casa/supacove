"use client";

import type { ReactNode } from "react";
import { useRouter } from "next/navigation";
import { RootProvider } from "fumadocs-ui/provider/next";
import { localePath } from "@/lib/site";
import { uiI18n } from "@/lib/ui-i18n";

/** Client wrapper: the locale switcher's callback must live on the client. */
export function Providers({ locale, children }: { locale: "zh" | "en"; children: ReactNode }) {
  const router = useRouter();
  return (
    <RootProvider
      i18n={{
        ...uiI18n.provider(locale),
        onLocaleChange: (v) => {
          // Pure static export has no server-side language negotiation; switch
          // directly between unprefixed English routes and /zh routes.
          const path = window.location.pathname.replace(/^\/zh(?=\/|$)/, "");
          router.replace(localePath(v, path === "/" ? "" : path));
        },
      }}
      search={{ options: { type: "static", api: "/api/search" } }}
    >
      {children}
    </RootProvider>
  );
}
