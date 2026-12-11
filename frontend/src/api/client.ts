// Typed API client generated from the OpenAPI contract (types) plus a thin
// runtime wrapper. Generated types do not replace server-side validation.
import type { operations } from "./schema.d";
import { getLang } from "../i18n/core";

type User =
  operations["getAuthMe"]["responses"]["200"]["content"]["application/json"];
type HealthDetails =
  operations["getHealthDetails"]["responses"]["200"]["content"]["application/json"];
type HealthStatus =
  operations["getReady"]["responses"]["200"]["content"]["application/json"];

export type { User, HealthDetails, HealthStatus };

export class ApiError extends Error {
  constructor(
    public status: number,
    public code: string,
    message: string,
  ) {
    super(message);
  }
}

function csrfToken(): string {
  // Production uses the __Host- prefix; plain-HTTP dev uses the bare name.
  for (const name of ["__Host-sb_csrf", "sb_csrf"]) {
    const match = document.cookie.match(
      new RegExp(`(?:^|;\\s*)${name}=([^;]*)`),
    );
    if (match) return decodeURIComponent(match[1]);
  }
  return "";
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const headers = new Headers(init?.headers);
  if (init?.body) headers.set("Content-Type", "application/json");
  if (init?.method && init.method !== "GET")
    headers.set("X-CSRF-Token", csrfToken());
  // Server-side messages (validation errors, remediation) follow the UI language.
  headers.set("Accept-Language", getLang());

  const resp = await fetch(path, {
    ...init,
    headers,
    credentials: "same-origin",
  });
  if (resp.status === 204) return undefined as T;

  const body = (await resp.json().catch(() => ({}))) as {
    code?: string;
    message?: string;
    detail?: string;
  };
  if (!resp.ok) {
    // Error bodies carry `message`; a failed webhook test (422) carries the
    // receiver's outcome in `detail` instead.
    throw new ApiError(
      resp.status,
      body.code || "unknown",
      body.message || body.detail || resp.statusText || "Request failed",
    );
  }
  return body as T;
}

type Overview =
  operations["getOverview"]["responses"]["200"]["content"]["application/json"];
type OverviewEntry = Overview["databases"][number];
type TaskList =
  operations["listTasks"]["responses"]["200"]["content"]["application/json"];
type Task = TaskList["tasks"][number];
type DatabaseList =
  operations["listDatabases"]["responses"]["200"]["content"]["application/json"];
type Database = DatabaseList["databases"][number];
type DatabaseCreate =
  operations["createDatabase"]["requestBody"]["content"]["application/json"];
type ScheduleConfig =
  operations["getDatabaseSchedule"]["responses"]["200"]["content"]["application/json"];
type ScheduleUpdate =
  operations["putDatabaseSchedule"]["requestBody"]["content"]["application/json"];
type WebhookList =
  operations["listWebhooks"]["responses"]["200"]["content"]["application/json"];
type Webhook = WebhookList["webhooks"][number];
type WebhookCreate =
  operations["createWebhook"]["requestBody"]["content"]["application/json"];
type WebhookTest =
  operations["testWebhook"]["responses"]["200"]["content"]["application/json"];
type NotificationList =
  operations["listNotifications"]["responses"]["200"]["content"]["application/json"];
type StatsSummary =
  operations["getStats"]["responses"]["200"]["content"]["application/json"];
type FailedTask =
  operations["getTask"]["responses"]["200"]["content"]["application/json"];
type DestinationList =
  operations["listDestinations"]["responses"]["200"]["content"]["application/json"];
type Destination = DestinationList["destinations"][number];
type DestinationCreate =
  operations["createDestination"]["requestBody"]["content"]["application/json"];
type ReconcileReport =
  operations["reconcileDestination"]["responses"]["200"]["content"]["application/json"];
type SFTPHostKeyProbe =
  operations["probeSFTPHostKey"]["responses"]["200"]["content"]["application/json"];
type VerifyReport =
  operations["getTaskVerifyReport"]["responses"]["200"]["content"]["application/json"];
type VerifyChecksResponse =
  operations["getDatabaseVerifyChecks"]["responses"]["200"]["content"]["application/json"];
type VerifySQLCheck = VerifyChecksResponse["checks"][number];
type VerifyTargetList =
  operations["listVerifyTargets"]["responses"]["200"]["content"]["application/json"];
type VerifyTarget = VerifyTargetList["targets"][number];
type VerifyTargetCreate =
  operations["createVerifyTarget"]["requestBody"]["content"]["application/json"];
type DatabaseVerifyConfig =
  operations["getDatabaseVerifyConfig"]["responses"]["200"]["content"]["application/json"];
type DatabaseVerifyConfigUpdate =
  operations["putDatabaseVerifyConfig"]["requestBody"]["content"]["application/json"];
type DatabaseBackupOptions =
  operations["getDatabaseBackupOptions"]["responses"]["200"]["content"]["application/json"];

export type {
  Overview,
  OverviewEntry,
  Task,
  StatsSummary,
  FailedTask,
  WebhookList,
  Database,
  DatabaseCreate,
  ScheduleConfig,
  ScheduleUpdate,
  Webhook,
  WebhookCreate,
  WebhookTest,
  NotificationList,
  Destination,
  DestinationCreate,
  ReconcileReport,
  SFTPHostKeyProbe,
  VerifyReport,
  VerifyChecksResponse,
  VerifySQLCheck,
  VerifyTarget,
  VerifyTargetList,
  VerifyTargetCreate,
  DatabaseVerifyConfig,
  DatabaseVerifyConfigUpdate,
  DatabaseBackupOptions,
};

export const api = {
  // me() resolves to null on 401 so stale cached users never keep the UI in
  // an authenticated state after logout or session expiry (review P1-11).
  me: async ({ signal }: { signal?: AbortSignal } = {}): Promise<User | null> => {
    try {
      return await request<User>("/api/auth/me", { signal });
    } catch (e) {
      if (e instanceof ApiError && e.status === 401) return null;
      throw e;
    }
  },
  login: (username: string, password: string) =>
    request<User>("/api/auth/login", {
      method: "POST",
      body: JSON.stringify({ username, password }),
    }),
  bootstrap: (token: string, username: string, password: string) =>
    request<User>("/api/auth/bootstrap", {
      method: "POST",
      body: JSON.stringify({ token, username, password }),
    }),
  logout: () => request<void>("/api/auth/logout", { method: "POST" }),
  healthDetails: ({ signal }: { signal?: AbortSignal } = {}) =>
    request<HealthDetails>("/api/health/details", { signal }),
  ready: ({ signal }: { signal?: AbortSignal } = {}) =>
    request<HealthStatus>("/api/ready", { signal }),

  // Phase 7 surface.
  overview: ({ signal }: { signal?: AbortSignal } = {}) =>
    request<Overview>("/api/overview", { signal }),
  databases: ({ signal }: { signal?: AbortSignal } = {}) =>
    request<DatabaseList>("/api/databases", { signal }),
  createDatabase: (body: DatabaseCreate) =>
    request<Database>("/api/databases", {
      method: "POST",
      body: JSON.stringify(body),
    }),
  deleteDatabase: (id: number) =>
    request<void>(`/api/databases/${id}`, { method: "DELETE" }),
  backupNow: (id: number) =>
    request<
      operations["triggerBackup"]["responses"]["202"]["content"]["application/json"]
    >(`/api/databases/${id}/backups`, { method: "POST" }),
  tasks: ({ signal }: { signal?: AbortSignal } = {}) =>
    request<TaskList>("/api/tasks", { signal }),
  getTaskVerifyReport: (id: number, { signal }: { signal?: AbortSignal } = {}) =>
    request<VerifyReport>(`/api/tasks/${id}/verify-report`, { signal }),
  getVerifyChecks: (id: number, { signal }: { signal?: AbortSignal } = {}) =>
    request<VerifyChecksResponse>(`/api/databases/${id}/verify-checks`, {
      signal,
    }),
  putVerifyChecks: (id: number, checks: VerifySQLCheck[]) =>
    request<VerifyChecksResponse>(`/api/databases/${id}/verify-checks`, {
      method: "PUT",
      body: JSON.stringify({ checks }),
    }),
  getVerifyConfig: (id: number, { signal }: { signal?: AbortSignal } = {}) =>
    request<DatabaseVerifyConfig>(`/api/databases/${id}/verify-config`, {
      signal,
    }),
  putVerifyConfig: (id: number, body: DatabaseVerifyConfigUpdate) =>
    request<DatabaseVerifyConfig>(`/api/databases/${id}/verify-config`, {
      method: "PUT",
      body: JSON.stringify(body),
    }),
  verifyTargets: ({ signal }: { signal?: AbortSignal } = {}) =>
    request<VerifyTargetList>("/api/verify-targets", { signal }),
  createVerifyTarget: (body: VerifyTargetCreate) =>
    request<VerifyTarget>("/api/verify-targets", {
      method: "POST",
      body: JSON.stringify(body),
    }),
  testVerifyTarget: (id: number) =>
    request<VerifyTarget>(`/api/verify-targets/${id}/test`, { method: "POST" }),
  deleteVerifyTarget: (id: number) =>
    request<void>(`/api/verify-targets/${id}`, { method: "DELETE" }),
  getSchedule: (id: number, { signal }: { signal?: AbortSignal } = {}) =>
    request<ScheduleConfig>(`/api/databases/${id}/schedule`, { signal }),
  putSchedule: (id: number, body: ScheduleUpdate) =>
    request<ScheduleConfig>(`/api/databases/${id}/schedule`, {
      method: "PUT",
      body: JSON.stringify(body),
    }),
  webhooks: ({ signal }: { signal?: AbortSignal } = {}) =>
    request<WebhookList>("/api/webhooks", { signal }),
  createWebhook: (body: WebhookCreate) =>
    request<Webhook>("/api/webhooks", {
      method: "POST",
      body: JSON.stringify(body),
    }),
  deleteWebhook: (id: number) =>
    request<void>(`/api/webhooks/${id}`, { method: "DELETE" }),
  testWebhook: (body: WebhookCreate) =>
    request<WebhookTest>("/api/webhooks/test", {
      method: "POST",
      body: JSON.stringify(body),
    }),
  testWebhookById: (id: number) =>
    request<WebhookTest>(`/api/webhooks/${id}/test`, { method: "POST" }),
  notifications: ({ signal }: { signal?: AbortSignal } = {}) =>
    request<NotificationList>("/api/notifications", { signal }),
  destinations: ({ signal }: { signal?: AbortSignal } = {}) =>
    request<DestinationList>("/api/destinations", { signal }),
  createDestination: (body: DestinationCreate) =>
    request<Destination>("/api/destinations", {
      method: "POST",
      body: JSON.stringify(body),
    }),
  deleteDestination: (id: number) =>
    request<void>(`/api/destinations/${id}`, { method: "DELETE" }),
  testDestination: (id: number) =>
    request<{ status: string }>(`/api/destinations/${id}/test`, {
      method: "POST",
    }),
  reconcileDestination: (id: number) =>
    request<ReconcileReport>(`/api/destinations/${id}/reconcile`, {
      method: "POST",
    }),
  probeSFTPHostKey: (endpoint: string) =>
    request<SFTPHostKeyProbe>("/api/destinations/probe/sftp", {
      method: "POST",
      body: JSON.stringify({ endpoint }),
    }),
  /** null clears the assignment: backups stay on the instance. */
  assignDestination: (databaseId: number, destinationId: number | null) =>
    request<{ status: string }>(`/api/databases/${databaseId}/destination`, {
      method: "PUT",
      body: JSON.stringify({ destinationId }),
    }),
  stats: ({ signal }: { signal?: AbortSignal } = {}) =>
    request<StatsSummary>("/api/stats", { signal }),
  getBackupOptions: (
    databaseId: number,
    { signal }: { signal?: AbortSignal } = {},
  ) =>
    request<DatabaseBackupOptions>(
      `/api/databases/${databaseId}/backup-options`,
      { signal },
    ),
  putBackupOptions: (databaseId: number, body: DatabaseBackupOptions) =>
    request<DatabaseBackupOptions>(
      `/api/databases/${databaseId}/backup-options`,
      {
        method: "PUT",
        body: JSON.stringify(body),
      },
    ),
};

// Kit and artifact downloads are same-origin GETs carrying the session
// cookie; plain navigation links are the simplest correct delivery.
export const kitDownloadPath = (taskId: number) =>
  `/api/tasks/${taskId}/recovery-kit`;
export const artifactDownloadPath = (taskId: number) =>
  `/api/tasks/${taskId}/download`;
export const globalsDownloadPath = (taskId: number) =>
  `/api/tasks/${taskId}/globals`;
export const presignedUrl = async (taskId: number): Promise<string> => {
  const r = await request<{ url: string }>(`/api/tasks/${taskId}/download-url`);
  return r.url;
};
