import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import * as clientMod from "../api/client";
import { api, ApiError } from "../api/client";
import { I18nProvider } from "../i18n";
import { DestinationsPanel } from "./DestinationsPanel";
import { RecentBackups } from "./RecentBackups";
import { ToastProvider } from "./ui/Toaster";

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

const VALID_SHA256_FP =
  "SHA256:kITwheaq57kGK6cGbBcjD21uVBHb2quLEDVsBXszzcg";

describe("SFTP & WebDAV UI", () => {
  beforeEach(() => {
    vi.restoreAllMocks();
  });

  it("supports SFTP host key probe and private key + passphrase submit", async () => {
    const probeSpy = vi.spyOn(api, "probeSFTPHostKey").mockResolvedValue({
      endpoint: "nas.example.com:22",
      fingerprint: VALID_SHA256_FP,
      keyType: "ssh-ed25519",
      publicKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAtest",
    });
    const createSpy = vi.spyOn(api, "createDestination").mockResolvedValue({
      id: 10,
      name: "nas-sftp",
      platform: "sftp",
      endpoint: "nas.example.com:22",
      region: "",
      bucket: "/backups",
      prefix: "",
      authMode: "private_key",
      hostKey: VALID_SHA256_FP,
      insecureSkipHostKey: false,
      verifyReadback: true,
      keepRemote: 10,
      keepDays: 0,
      createdAt: 1700000000,
      updatedAt: 1700000000,
    });

    wrap(<DestinationsPanel />, (qc) => {
      qc.setQueryData(["destinations"], { destinations: [] });
      qc.setQueryData(["databases"], { databases: [] });
    });

    fireEvent.click(
      screen.getByRole("button", { name: /add your first destination/i }),
    );
    fireEvent.change(screen.getByLabelText(/^platform$/i), {
      target: { value: "sftp" },
    });
    fireEvent.change(screen.getByLabelText(/^name$/i), {
      target: { value: "nas-sftp" },
    });
    fireEvent.change(screen.getByLabelText(/sftp host/i), {
      target: { value: "sftp://nas.example.com:22" },
    });

    // Probe populates fingerprint.
    fireEvent.click(screen.getByRole("button", { name: /probe host key/i }));
    await waitFor(() =>
      expect(probeSpy).toHaveBeenCalledWith("sftp://nas.example.com:22"),
    );
    expect(screen.getByDisplayValue(VALID_SHA256_FP)).toBeInTheDocument();

    // Switch to SSH private key + passphrase.
    fireEvent.change(screen.getByLabelText(/^authentication$/i), {
      target: { value: "private_key" },
    });
    fireEvent.change(screen.getByLabelText(/^username$/i), {
      target: { value: "backup" },
    });
    fireEvent.change(screen.getByLabelText(/key passphrase/i), {
      target: { value: "my-pass" },
    });
    fireEvent.change(screen.getByLabelText(/ssh private key/i), {
      target: {
        value:
          "-----BEGIN OPENSSH PRIVATE KEY-----\ntest\n-----END OPENSSH PRIVATE KEY-----",
      },
    });

    fireEvent.click(screen.getByRole("button", { name: /test and add/i }));
    await waitFor(() => expect(createSpy).toHaveBeenCalledTimes(1));
    expect(createSpy.mock.calls[0][0]).toMatchObject({
      name: "nas-sftp",
      platform: "sftp",
      endpoint: "sftp://nas.example.com:22",
      bucket: "/backups",
      accessKey: "backup",
      authMode: "private_key",
      hostKey: VALID_SHA256_FP,
      passphrase: "my-pass",
      insecureSkipHostKey: false,
    });
  });

  it("blocks SFTP submit without host key and warns when skip host key is checked", async () => {
    const createSpy = vi.spyOn(api, "createDestination").mockResolvedValue({
      id: 12,
      name: "lan-sftp",
      platform: "sftp",
      endpoint: "10.0.0.5:22",
      region: "",
      bucket: "/backups",
      prefix: "",
      authMode: "password",
      insecureSkipHostKey: true,
      verifyReadback: true,
      keepRemote: 10,
      keepDays: 0,
      createdAt: 1700000000,
      updatedAt: 1700000000,
    });

    wrap(<DestinationsPanel />, (qc) => {
      qc.setQueryData(["destinations"], { destinations: [] });
      qc.setQueryData(["databases"], { databases: [] });
    });

    fireEvent.click(
      screen.getByRole("button", { name: /add your first destination/i }),
    );
    fireEvent.change(screen.getByLabelText(/^platform$/i), {
      target: { value: "sftp" },
    });
    fireEvent.change(screen.getByLabelText(/^name$/i), {
      target: { value: "lan-sftp" },
    });
    fireEvent.change(screen.getByLabelText(/sftp host/i), {
      target: { value: "10.0.0.5:22" },
    });
    fireEvent.change(screen.getByLabelText(/^username$/i), {
      target: { value: "u" },
    });
    fireEvent.change(screen.getByLabelText(/^password$/i), {
      target: { value: "secret123" },
    });

    // Without host key or skip toggle -> submit blocked.
    fireEvent.click(screen.getByRole("button", { name: /test and add/i }));
    expect(createSpy).not.toHaveBeenCalled();

    // Check skip host key -> renders warning and submits insecureSkipHostKey=true.
    fireEvent.click(screen.getByRole("checkbox"));
    expect(
      screen.getByText(/host key pinning is disabled/i),
    ).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: /test and add/i }));
    await waitFor(() => expect(createSpy).toHaveBeenCalledTimes(1));
    expect(createSpy.mock.calls[0][0]).toMatchObject({
      platform: "sftp",
      hostKey: undefined,
      insecureSkipHostKey: true,
    });
  });

  it("clears secrets when switching platforms and submits WebDAV authMode=basic", async () => {
    const createSpy = vi.spyOn(api, "createDestination").mockResolvedValue({
      id: 11,
      name: "nc-dav",
      platform: "webdav",
      endpoint: "https://dav.example.com/remote.php/dav/files/backup",
      region: "",
      bucket: "/supacove",
      prefix: "prod",
      authMode: "basic",
      verifyReadback: true,
      keepRemote: 10,
      keepDays: 0,
      createdAt: 1700000000,
      updatedAt: 1700000000,
    });

    wrap(<DestinationsPanel />, (qc) => {
      qc.setQueryData(["destinations"], { destinations: [] });
      qc.setQueryData(["databases"], { databases: [] });
    });

    fireEvent.click(
      screen.getByRole("button", { name: /add your first destination/i }),
    );
    // Enter S3 credentials first, then switch to WebDAV -> secrets MUST clear!
    fireEvent.change(screen.getByLabelText(/access key id/i), {
      target: { value: "AKIA_SECRET_KEY" },
    });
    fireEvent.change(screen.getByLabelText(/secret access key/i), {
      target: { value: "super-sensitive-s3-secret" },
    });

    fireEvent.change(screen.getByLabelText(/^platform$/i), {
      target: { value: "webdav" },
    });
    expect(screen.getByLabelText(/^username$/i)).toHaveValue("");
    expect(screen.getByLabelText(/^password$/i)).toHaveValue("");

    fireEvent.change(screen.getByLabelText(/^name$/i), {
      target: { value: "nc-dav" },
    });
    fireEvent.change(screen.getByLabelText(/webdav url/i), {
      target: { value: "https://dav.example.com/remote.php/dav/files/backup" },
    });
    fireEvent.change(screen.getByLabelText(/^username$/i), {
      target: { value: "davuser" },
    });
    fireEvent.change(screen.getByLabelText(/^password$/i), {
      target: { value: "davpass" },
    });

    fireEvent.click(screen.getByRole("button", { name: /test and add/i }));
    await waitFor(() => expect(createSpy).toHaveBeenCalledTimes(1));
    expect(createSpy.mock.calls[0][0]).toMatchObject({
      name: "nc-dav",
      platform: "webdav",
      endpoint: "https://dav.example.com/remote.php/dav/files/backup",
      bucket: "/supacove",
      accessKey: "davuser",
      secretKey: "davpass",
      authMode: "basic",
    });
  });

  it("falls back to proxy download when /download-url returns 409 presign_unsupported", async () => {
    vi.spyOn(clientMod, "presignedUrl").mockRejectedValue(
      new ApiError(409, "presign_unsupported", "not supported"),
    );
    const replaceSpy = vi.fn();
    vi.spyOn(window, "open").mockReturnValue({
      opener: null,
      closed: false,
      close: vi.fn(),
      location: { replace: replaceSpy },
    } as unknown as Window);

    wrap(<RecentBackups />, (qc) => {
      qc.setQueryData(["overview"], {
        databases: [{ databaseId: 1, name: "prod-pg19" }],
      });
      qc.setQueryData(["tasks"], {
        tasks: [
          {
            id: 99,
            databaseId: 1,
            status: "succeeded",
            attempt: 1,
            artifactSize: 1024,
            remoteState: "committed",
            hasRecoveryKit: true,
            scheduledAt: 1700000000,
            finishedAt: 1700000010,
          },
        ],
      });
    });

    fireEvent.click(screen.getByRole("button", { name: /bucket/i }));
    await waitFor(() =>
      expect(replaceSpy).toHaveBeenCalledWith("/api/tasks/99/download"),
    );
  });
});
