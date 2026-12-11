import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { I18nProvider } from "../i18n";
import { RecentBackups } from "./RecentBackups";
import { ToastProvider } from "./ui/Toaster";
import { VerifyChecksForm } from "./VerifyChecksForm";
import { VerifyTargetsPanel } from "./VerifyTargetsPanel";

function wrap(ui: React.ReactNode) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  return render(
    <QueryClientProvider client={qc}>
      <I18nProvider>
        <ToastProvider>{ui}</ToastProvider>
      </I18nProvider>
    </QueryClientProvider>,
  );
}

describe("Deep restore verification UI", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("loads, adds, validates, and saves custom SQL verification assertions", async () => {
    const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(
      async (input, init) => {
        const url = String(input);
        if (url.endsWith("/api/databases/7/verify-checks") && (!init?.method || init.method === "GET")) {
          return new Response(JSON.stringify({ checks: [] }), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          });
        }
        if (url.endsWith("/api/databases/7/verify-checks") && init?.method === "PUT") {
          const parsed = JSON.parse(String(init.body));
          return new Response(JSON.stringify(parsed), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          });
        }
        return new Response("{}", { status: 404 });
      },
    );

    const onDone = vi.fn();
    wrap(<VerifyChecksForm databaseId={7} name="orders-db" onDone={onDone} />);

    await screen.findByText(/No custom SQL assertions configured/i);
    fireEvent.click(screen.getByRole("button", { name: /Add assertion/i }));

    const nameInput = screen.getByLabelText("Name");
    const sqlInput = screen.getByLabelText(/Read-only SQL/i);
    fireEvent.change(nameInput, { target: { value: "orders non-empty" } });
    fireEvent.change(sqlInput, {
      target: { value: "SELECT count(*) > 0 FROM public.orders" },
    });

    fireEvent.click(screen.getByRole("button", { name: /^Save$/i }));

    await waitFor(() => expect(onDone).toHaveBeenCalledTimes(1));
    const putCall = fetchMock.mock.calls.find(
      ([u, init]) =>
        String(u).endsWith("/api/databases/7/verify-checks") &&
        init?.method === "PUT",
    );
    expect(putCall).toBeTruthy();
    const sent = JSON.parse(String(putCall?.[1]?.body));
    expect(sent.checks).toEqual([
      {
        name: "orders non-empty",
        expect: "truthy",
        sql: "SELECT count(*) > 0 FROM public.orders",
      },
    ]);
  });

  it("lazily fetches and renders deep verification report in RecentBackups", async () => {
    const fetchMock = vi
      .spyOn(globalThis, "fetch")
      .mockImplementation(async (input) => {
        const url = String(input);
        if (url.endsWith("/api/tasks")) {
          return new Response(
            JSON.stringify({
              tasks: [
                {
                  id: 42,
                  databaseId: 7,
                  status: "succeeded",
                  attempt: 1,
                  artifactSize: 123456,
                  verifyStatus: "verified",
                  verifyTables: 4,
                  verifyRows: 850,
                  hasVerifyReport: true,
                  hasRecoveryKit: true,
                  scheduledAt: 1730000000,
                  finishedAt: 1730000010,
                },
              ],
            }),
            { status: 200, headers: { "Content-Type": "application/json" } },
          );
        }
        if (url.endsWith("/api/overview")) {
          return new Response(
            JSON.stringify({
              databases: [
                {
                  databaseId: 7,
                  name: "orders-db",
                  platform: "generic",
                  state: "protected",
                },
              ],
            }),
            { status: 200, headers: { "Content-Type": "application/json" } },
          );
        }
        if (url.endsWith("/api/tasks/42/verify-report")) {
          return new Response(
            JSON.stringify({
              version: 1,
              tocParsed: true,
              tableCountBasis: "toc_user_objects",
              verifierMode: "external",
              preloadedLibraries: ["pg_cron", "pg_stat_statements"],
              timescaledbHooks: true,
              checksSkipped: ["acl"],
              objects: {
                tablesExpected: 4,
                tablesRestored: 4,
                partitionedTables: 1,
                viewsExpected: 1,
                viewsRestored: 1,
                matviewsExpected: 1,
                matviewsRestored: 1,
                sequencesExpected: 2,
                sequencesRestored: 2,
                foreignTablesExpected: 0,
                foreignTablesRestored: 0,
                indexesExpected: 2,
                indexesRestored: 4,
                invalidIndexes: 0,
                triggersExpected: 1,
                triggersRestored: 1,
                routinesExpected: 1,
                routinesRestored: 1,
                extensionsExpected: 2,
                extensionsRestored: 2,
                largeObjectsExpected: 0,
                largeObjectsRestored: 0,
              },
              rows: {
                totalRestored: 850,
                exactCountedTables: 3,
                statCountedTables: 0,
              },
              tables: [
                {
                  schema: "public",
                  name: "orders",
                  sourceEstRows: 500,
                  restoredRows: 500,
                  countMode: "exact",
                  status: "passed",
                },
              ],
              sqlChecks: [
                {
                  name: "orders non-empty",
                  expect: "truthy",
                  passed: true,
                  durationMs: 4,
                  detail: "1 row (t)",
                },
                {
                  name: "negative guard",
                  expect: "zero_rows",
                  passed: false,
                  durationMs: 6,
                  detail: "expected 0 rows, got >= 1",
                  error: "ERROR: permission denied for function pg_read_file",
                },
              ],
            }),
            { status: 200, headers: { "Content-Type": "application/json" } },
          );
        }
        return new Response("{}", { status: 404 });
      });

    wrap(<RecentBackups />);

    const toggleBtn = await screen.findByRole("button", {
      name: /Report \(850 rows\)/i,
    });
    // Pi P2-14: verify-report MUST NOT be fetched before user expands the row.
    expect(
      fetchMock.mock.calls.some(([u]) => String(u).includes("/verify-report")),
    ).toBe(false);

    fireEvent.click(toggleBtn);

    await screen.findByText("public.orders");
    expect(screen.getByText("orders non-empty")).toBeTruthy();
    expect(screen.getByText("4/4 (1 partitioned)")).toBeTruthy();
    expect(
      screen.getByText("ERROR: permission denied for function pg_read_file"),
    ).toBeTruthy();
    expect(screen.getByText("External PG")).toBeTruthy();
    expect(screen.getByText("TimescaleDB pre/post hooks")).toBeTruthy();
    expect(screen.getByText(/Preloaded: pg_cron, pg_stat_statements/i)).toBeTruthy();
    expect(screen.getByText(/Skipped checks: acl/i)).toBeTruthy();
  });

  it("manages external verification targets and clears sensitive input on cancel", async () => {
    const targets: unknown[] = [];
    const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(
      async (input, init) => {
        const url = String(input);
        if (url.endsWith("/api/verify-targets") && (!init?.method || init.method === "GET")) {
          return new Response(JSON.stringify({ targets }), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          });
        }
        if (url.endsWith("/api/verify-targets") && init?.method === "POST") {
          const body = JSON.parse(String(init.body));
          const created = {
            id: 3,
            name: body.name,
            host: "198.51.100.20",
            port: "5432",
            dbname: "postgres",
            sslMode: "require",
            serverVersion: "PostgreSQL 18.2",
            serverMajor: 18,
            availableExts: ["postgis", "timescaledb", "vector"],
            isSuperuser: true,
            allowSameHost: Boolean(body.allowSameHost),
            dataAckAt: 1730000000,
            createdAt: 1730000000,
            updatedAt: 1730000000,
          };
          targets.push(created);
          return new Response(JSON.stringify(created), {
            status: 201,
            headers: { "Content-Type": "application/json" },
          });
        }
        return new Response("{}", { status: 404 });
      },
    );

    wrap(<VerifyTargetsPanel />);
    await screen.findByText(/No external verification targets/i);

    fireEvent.click(screen.getByRole("button", { name: /Add target/i }));
    fireEvent.change(screen.getByLabelText(/PostgreSQL connection URI/i), {
      target: {
        value: "postgresql://verifier:secret@198.51.100.20:5432/postgres?sslmode=require",
      },
    });
    // Cancelling clears sensitive URI (Pi Review P2-5).
    fireEvent.click(screen.getByRole("button", { name: /^Cancel$/i }));
    fireEvent.click(screen.getByRole("button", { name: /Add target/i }));
    expect(
      (screen.getByLabelText(/PostgreSQL connection URI/i) as HTMLInputElement).value,
    ).toBe("");

    fireEvent.change(screen.getByLabelText("Name"), {
      target: { value: "staging-pg18" },
    });
    fireEvent.change(screen.getByLabelText(/PostgreSQL connection URI/i), {
      target: {
        value: "postgresql://verifier:secret@198.51.100.20:5432/postgres?sslmode=require",
      },
    });
    // Without ack checkbox, submission must be blocked client-side.
    fireEvent.click(screen.getByRole("button", { name: /Probe & save/i }));
    await screen.findByText(/must confirm temporary decrypted data/i);
    expect(
      fetchMock.mock.calls.some(
        ([u, init]) => String(u).endsWith("/api/verify-targets") && init?.method === "POST",
      ),
    ).toBe(false);

    // Check ack checkbox and submit.
    fireEvent.click(screen.getByLabelText(/decrypted backup data/i));
    fireEvent.click(screen.getByRole("button", { name: /Probe & save/i }));
    await screen.findByText("staging-pg18");
    expect(screen.getByText("PG 18")).toBeTruthy();
    expect(screen.getByText("Superuser")).toBeTruthy();
    expect(screen.getByText("postgis")).toBeTruthy();
  });

  it("saves per-database routing strategy and surfaces partial-save errors honestly", async () => {
    let failChecksOnce = true;
    const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(
      async (input, init) => {
        const url = String(input);
        if (url.endsWith("/api/verify-targets")) {
          return new Response(
            JSON.stringify({
              targets: [
                {
                  id: 3,
                  name: "staging-pg18",
                  host: "198.51.100.20",
                  port: "5432",
                  dbname: "postgres",
                  sslMode: "require",
                  serverVersion: "PostgreSQL 18.2",
                  serverMajor: 18,
                  availableExts: ["postgis", "timescaledb", "vector"],
                  isSuperuser: true,
                  allowSameHost: false,
                  dataAckAt: 1730000000,
                  createdAt: 1730000000,
                  updatedAt: 1730000000,
                },
              ],
            }),
            { status: 200, headers: { "Content-Type": "application/json" } },
          );
        }
        if (url.endsWith("/api/databases/7/verify-checks") && (!init?.method || init.method === "GET")) {
          return new Response(JSON.stringify({ checks: [] }), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          });
        }
        if (url.endsWith("/api/databases/7/verify-config") && (!init?.method || init.method === "GET")) {
          return new Response(JSON.stringify({ mode: "auto", targetId: null }), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          });
        }
        if (url.endsWith("/api/databases/7/verify-config") && init?.method === "PUT") {
          return new Response(String(init.body), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          });
        }
        if (url.endsWith("/api/databases/7/verify-checks") && init?.method === "PUT") {
          if (failChecksOnce) {
            failChecksOnce = false;
            return new Response(
              JSON.stringify({ code: "invalid_sql", message: "disallowed keyword" }),
              { status: 400, headers: { "Content-Type": "application/json" } },
            );
          }
          return new Response(String(init.body), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          });
        }
        return new Response("{}", { status: 404 });
      },
    );

    const onDone = vi.fn();
    wrap(<VerifyChecksForm databaseId={7} name="geo-db" onDone={onDone} />);
    const modeSelect = await screen.findByLabelText(/Verifier mode/i);
    fireEvent.change(modeSelect, { target: { value: "external" } });
    const targetSelect = screen.getByLabelText(/External verification target/i);
    fireEvent.change(targetSelect, { target: { value: "3" } });
    fireEvent.click(screen.getByRole("button", { name: /^Save$/i }));

    // Routing saved, checks rejected -> explicit partial-save message shown (Pi Review P1-1).
    await screen.findByText(/Verification routing was saved, but SQL assertions failed/i);
    expect(onDone).not.toHaveBeenCalled();

    const putCfg = fetchMock.mock.calls.find(
      ([u, init]) =>
        String(u).endsWith("/api/databases/7/verify-config") &&
        init?.method === "PUT",
    );
    expect(putCfg).toBeTruthy();
    expect(JSON.parse(String(putCfg?.[1]?.body))).toEqual({
      mode: "external",
      targetId: 3,
    });
  });

  it("shows explicit error banner when routing or external target list fails to load", async () => {
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = String(input);
      if (url.endsWith("/api/databases/7/verify-checks")) {
        return new Response(JSON.stringify({ checks: [] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.endsWith("/api/databases/7/verify-config")) {
        return new Response(JSON.stringify({ mode: "auto", targetId: null }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.endsWith("/api/verify-targets")) {
        return new Response(
          JSON.stringify({ code: "internal", message: "db busy" }),
          { status: 500, headers: { "Content-Type": "application/json" } },
        );
      }
      return new Response("{}", { status: 404 });
    });

    wrap(<VerifyChecksForm databaseId={7} name="geo-db" onDone={vi.fn()} />);
    await screen.findByText(/Could not load external targets: db busy/i);
    expect(
      (screen.getByLabelText(/External verification target/i) as HTMLSelectElement)
        .disabled,
    ).toBe(true);
  });
});
