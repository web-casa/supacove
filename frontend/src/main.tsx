import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { QueryClientProvider } from "@tanstack/react-query";
import App from "./App";
import { ErrorBoundary } from "./components/ui/ErrorBoundary";
import { I18nProvider } from "./i18n";
import { newSessionQueryClient } from "./lib/session";
import "@fontsource-variable/geist";
import "@fontsource-variable/geist-mono";
import "./index.css";

const queryClient = newSessionQueryClient();

createRoot(document.getElementById("root")!).render(
  <StrictMode>
    <ErrorBoundary>
      <I18nProvider>
        <QueryClientProvider client={queryClient}>
          <App />
        </QueryClientProvider>
      </I18nProvider>
    </ErrorBoundary>
  </StrictMode>,
);
