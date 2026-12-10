import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { api } from "../api/client";
import { I18nProvider } from "../i18n";
import { ToastProvider } from "./ui/Toaster";
import { RelativeTime } from "./ui/RelativeTime";
import { ScheduleForm } from "./ScheduleForm";
import { WebhooksPanel } from "./WebhooksPanel";

function wrap(ui: React.ReactNode, seed?: (qc: QueryClient) => void) {
  const qc = new QueryClient({
    defaultOptions: {
      queries: { retry: false, staleTime: Infinity },
      mutations: { retry: false },
    },
  });
  seed?.(qc);
  return render(
    <I18nProvider>
      <QueryClientProvider client={qc}>
        <ToastProvider>{ui}</ToastProvider>
      </QueryClientProvider>
    </I18nProvider>,
  );
}

describe("Batch 4 UI regressions", () => {
  beforeEach(() => {
    vi.restoreAllMocks();
  });

  it("RelativeTime guards invalid timestamps without throwing", () => {
    wrap(<RelativeTime at={Number.NaN} />);
    expect(screen.getByText("—")).toBeInTheDocument();
  });

  it("WebhooksPanel row test calls POST /api/webhooks/{id}/test instead of submitting masked URL", async () => {
    const testById = vi
      .spyOn(api, "testWebhookById")
      .mockResolvedValue({ delivered: true });
    const testRaw = vi.spyOn(api, "testWebhook");

    wrap(<WebhooksPanel />, (qc) => {
      qc.setQueryData(["webhooks"], {
        webhooks: [
          {
            id: 42,
            name: "ops",
            url: "https://hooks.example.com/***",
            events: ["backup_failed"],
            createdAt: 1700000000,
          },
        ],
      });
    });
    const btn = await screen.findByRole("button", { name: /send test/i });
    fireEvent.click(btn);

    await waitFor(() => expect(testById).toHaveBeenCalledWith(42));
    expect(testRaw).not.toHaveBeenCalled();
  });

  it("ScheduleForm sends only touched fields and links heartbeat hint via aria-describedby", async () => {
    vi.spyOn(api, "getSchedule").mockResolvedValue({
      databaseId: 7,
      cronExpr: "0 3 * * *",
      cronTz: "UTC",
      maxAgeHours: 24,
      paused: false,
      heartbeatUrl: "https://hc-ping.com/***",
      heartbeatPeriodHours: 24,
      heartbeatGraceHours: 2,
      lastScheduledAt: 0,
      lastHeartbeatAt: 0,
    });
    const put = vi.spyOn(api, "putSchedule").mockResolvedValue({
      databaseId: 7,
      cronExpr: "0 4 * * *",
      cronTz: "UTC",
      maxAgeHours: 24,
      paused: false,
      heartbeatUrl: "https://hc-ping.com/***",
      heartbeatPeriodHours: 24,
      heartbeatGraceHours: 2,
      lastScheduledAt: 0,
      lastHeartbeatAt: 0,
    });

    wrap(<ScheduleForm databaseId={7} name="prod" onDone={vi.fn()} />);
    const cronInput = await screen.findByDisplayValue("0 3 * * *");
    const hbInput = screen.getByLabelText(/heartbeat url/i);
    expect(hbInput).toHaveAttribute("aria-describedby", "hb-7-msg");
    expect(document.getElementById("hb-7-msg")?.textContent).toContain(
      "https://hc-ping.com/***",
    );

    fireEvent.change(cronInput, { target: { value: "0 4 * * *" } });
    fireEvent.click(screen.getByRole("button", { name: /^save$/i }));

    await waitFor(() => expect(put).toHaveBeenCalledTimes(1));
    const [, body] = put.mock.calls[0];
    // Only the touched field is submitted so concurrent edits are preserved.
    expect(body).toEqual({ cronExpr: "0 4 * * *" });
  });
});
