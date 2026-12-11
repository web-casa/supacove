import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState, type FormEvent } from "react";
import {
  FolderSync,
  HardDriveUpload,
  KeyRound,
  PlugZap,
  Plus,
  ShieldAlert,
  Trash2,
} from "lucide-react";
import {
  api,
  type Destination,
  type DestinationCreate,
  type ReconcileReport,
} from "../api/client";
import { useI18n } from "../i18n";
import { control, hasErrors, isHttpUrl, shown } from "../lib/form";
import { errorMessage } from "../lib/format";
import { databasesQuery, destinationsQuery } from "../lib/queries";
import { useToast } from "../lib/toast";
import { Badge } from "./ui/Badge";
import { Button } from "./ui/Button";
import { ConfirmButton } from "./ui/ConfirmButton";
import { EmptyState } from "./ui/EmptyState";
import { Field } from "./ui/Field";
import { InlineMessage } from "./ui/InlineMessage";
import { Panel } from "./ui/Panel";
import { SkeletonRows } from "./ui/Skeleton";

type Platform = NonNullable<DestinationCreate["platform"]>;
type SFTPAuthMode = "password" | "private_key";
const PLATFORMS: Platform[] = ["s3", "r2", "b2", "sftp", "webdav"];
const BUCKET_RE = /^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$/;
const PREFIX_RE = /^[A-Za-z0-9/_.-]*$/;

function isS3Family(p: Platform): boolean {
  return p === "s3" || p === "r2" || p === "b2";
}

function validSFTPEndpoint(s: string): boolean {
  if (!s || /\s/.test(s)) return false;
  const trimmed = s.startsWith("sftp://") ? s.slice("sftp://".length) : s;
  if (!trimmed || /[/?#@]/.test(trimmed)) return false;
  let host = trimmed;
  if (trimmed.startsWith("[")) {
    const close = trimmed.indexOf("]");
    if (close <= 1) return false;
    host = trimmed.slice(1, close);
    const rest = trimmed.slice(close + 1);
    if (rest) {
      if (!rest.startsWith(":")) return false;
      const p = Number(rest.slice(1));
      if (!Number.isInteger(p) || p < 1 || p > 65535) return false;
    }
  } else {
    const colon = trimmed.lastIndexOf(":");
    if (colon > 0) {
      host = trimmed.slice(0, colon);
      const p = Number(trimmed.slice(colon + 1));
      if (!Number.isInteger(p) || p < 1 || p > 65535) return false;
    }
  }
  return host.length > 0;
}

function validWebDAVEndpoint(s: string): boolean {
  if (!isHttpUrl(s)) return false;
  const u = new URL(s);
  return u.search === "" && u.hash === "" && u.username === "" && u.password === "";
}

function hasControlChar(s: string): boolean {
  for (let i = 0; i < s.length; i += 1) {
    const code = s.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) return true;
  }
  return false;
}

function hasTraversalSegment(s: string): boolean {
  return s.split("/").some((seg) => seg === "..");
}

function validRemoteDir(dir: string): boolean {
  if (!dir || hasControlChar(dir) || hasTraversalSegment(dir) || dir.includes("\\")) {
    return false;
  }
  return true;
}

function validHostKey(hk: string): boolean {
  const s = hk.trim();
  if (!s) return false;
  if (s.startsWith("SHA256:")) {
    return /^SHA256:[A-Za-z0-9+/]{43}=?$/.test(s);
  }
  const parts = s.split(/\s+/);
  return (
    parts.length >= 2 &&
    /^(ssh-ed25519|ecdsa-sha2-nistp(256|384|521)|rsa-sha2-(256|512)|ssh-rsa)$/.test(
      parts[0],
    )
  );
}

function formatLocation(dest: Destination): string {
  const b = dest.bucket.replace(/\/+$/, "");
  const p = (dest.prefix ?? "").replace(/^\/+/, "");
  if (dest.platform === "sftp" || dest.platform === "webdav") {
    const base = b || "/";
    return p ? `${base === "/" ? "" : base}/${p}` : base;
  }
  return `${dest.bucket}/${dest.prefix ?? ""}`;
}

function Reconciled({ report }: { report: ReconcileReport }) {
  const { t } = useI18n();
  const drift =
    (report.orphaned?.length ?? 0) +
    (report.missing?.length ?? 0) +
    (report.uncommitted?.length ?? 0);
  return (
    <InlineMessage tone={drift === 0 ? "ok" : "warn"}>
      {t("dest.reconcile.result", {
        remote: report.remoteObjects,
        matched: report.matched,
        orphaned: report.orphaned?.length ?? 0,
        missing: report.missing?.length ?? 0,
        uncommitted: report.uncommitted?.length ?? 0,
      })}
    </InlineMessage>
  );
}

function DestinationRow({
  dest,
  usedBy,
}: {
  dest: Destination;
  /** Names of the databases that upload here. */
  usedBy: string[];
}) {
  const qc = useQueryClient();
  const toast = useToast();
  const { t } = useI18n();
  const test = useMutation({
    mutationFn: () => api.testDestination(dest.id),
  });
  const reconcile = useMutation({
    mutationFn: () => api.reconcileDestination(dest.id),
  });
  const del = useMutation({
    mutationFn: () => api.deleteDestination(dest.id),
    onSuccess: () => {
      toast("ok", t("dest.toast.removed", { name: dest.name }));
      qc.invalidateQueries({ queryKey: ["destinations"] });
      qc.invalidateQueries({ queryKey: ["stats"] });
    },
  });
  const location = formatLocation(dest);
  const feedback =
    test.data || test.error || reconcile.data || reconcile.error || del.error;

  return (
    <div className="trow-group" role="rowgroup">
      <div className="trow" role="row">
        <div className="cell cell-main" role="cell">
          <span className="db-name truncate">{dest.name}</span>
          <span className="chip">{dest.platform}</span>
          {dest.platform === "sftp" && dest.insecureSkipHostKey && (
            <Badge tone="warn" icon={ShieldAlert}>
              {t("dest.badge.unverifiedHostKey")}
            </Badge>
          )}
        </div>
        <div className="cell cell-stack" role="cell">
          <span className="mono truncate" title={location}>
            {location}
          </span>
          {dest.endpoint && (
            <span
              className="mono muted truncate cell-note"
              title={dest.endpoint}
            >
              {dest.endpoint}
            </span>
          )}
        </div>
        <div className="cell" role="cell">
          <span className="muted">
            {dest.keepDays > 0
              ? t("dest.keep.both", { n: dest.keepRemote, days: dest.keepDays })
              : t("dest.keep.copies", { n: dest.keepRemote })}
          </span>
        </div>
        <div className="cell cell-badges" role="cell">
          {usedBy.length === 0 ? (
            <span className="muted">{t("dest.unused")}</span>
          ) : (
            usedBy.map((name) => (
              <span className="chip" key={name}>
                {name}
              </span>
            ))
          )}
        </div>
        <div className="cell cell-actions tip-end" role="cell">
          <Button
            size="sm"
            icon={PlugZap}
            loading={test.isPending}
            onClick={() => {
              reconcile.reset();
              test.mutate();
            }}
          >
            {t("dest.test")}
          </Button>
          <Button
            variant="ghost"
            size="sm"
            icon={FolderSync}
            tip={t("dest.reconcileTip")}
            loading={reconcile.isPending}
            onClick={() => {
              test.reset();
              reconcile.mutate();
            }}
          />
          <ConfirmButton
            icon={Trash2}
            tip={t("dest.removeTip")}
            prompt={t("dest.removePrompt", { name: dest.name })}
            confirmLabel={t("common.remove")}
            pending={del.isPending}
            onConfirm={() => del.mutate()}
          />
        </div>
      </div>
      {feedback && (
        <div className="trow-extra">
          {test.data && (
            <InlineMessage tone="ok">{t("dest.test.ok")}</InlineMessage>
          )}
          {test.error && (
            <InlineMessage>
              {t("dest.test.failed", { msg: errorMessage(test.error) })}
            </InlineMessage>
          )}
          {reconcile.data && <Reconciled report={reconcile.data} />}
          {reconcile.error && (
            <InlineMessage>{errorMessage(reconcile.error)}</InlineMessage>
          )}
          {del.error && (
            <InlineMessage>{errorMessage(del.error)}</InlineMessage>
          )}
        </div>
      )}
    </div>
  );
}

function AddDestination({ onClose }: { onClose: () => void }) {
  const qc = useQueryClient();
  const toast = useToast();
  const { t } = useI18n();
  const [name, setName] = useState("");
  const [platform, setPlatform] = useState<Platform>("s3");
  const [endpoint, setEndpoint] = useState("");
  const [region, setRegion] = useState("");
  const [bucket, setBucket] = useState("");
  const [prefix, setPrefix] = useState("");
  const [accessKey, setAccessKey] = useState("");
  const [secretKey, setSecretKey] = useState("");
  const [authMode, setAuthMode] = useState<SFTPAuthMode>("password");
  const [hostKey, setHostKey] = useState("");
  const [passphrase, setPassphrase] = useState("");
  const [insecureSkipHostKey, setInsecureSkipHostKey] = useState(false);
  const [keepRemote, setKeepRemote] = useState("10");
  const [keepDays, setKeepDays] = useState("0");
  const [submitted, setSubmitted] = useState(false);

  const create = useMutation({
    mutationFn: (body: DestinationCreate) => api.createDestination(body),
    onSuccess: (dest) => {
      toast("ok", t("dest.toast.added", { name: dest.name }));
      qc.invalidateQueries({ queryKey: ["destinations"] });
      qc.invalidateQueries({ queryKey: ["stats"] });
      onClose();
    },
  });

  const probe = useMutation({
    mutationFn: (epVal: string) => api.probeSFTPHostKey(epVal),
    onSuccess: (res) => {
      setHostKey(res.fingerprint);
      setInsecureSkipHostKey(false);
    },
  });

  const s3Family = isS3Family(platform);
  const isSftp = platform === "sftp";
  const isWebdav = platform === "webdav";
  const needsEndpoint = platform !== "s3";
  const ep = endpoint.trim();
  const validS3Endpoint = (s: string) => {
    if (!isHttpUrl(s)) return false;
    const u = new URL(s);
    return u.pathname === "/" && u.search === "" && u.hash === "";
  };
  const copiesTrim = keepRemote.trim();
  const daysTrim = keepDays.trim();
  const copies = /^\d+$/.test(copiesTrim) ? Number(copiesTrim) : Number.NaN;
  const days = /^\d+$/.test(daysTrim) ? Number(daysTrim) : Number.NaN;
  const errors = {
    name: name.trim() === "" ? t("dest.error.name") : null,
    endpoint:
      ep === ""
        ? needsEndpoint
          ? t("dest.error.endpointRequired")
          : null
        : isSftp
          ? validSFTPEndpoint(ep)
            ? null
            : t("dest.error.sftpEndpoint")
          : isWebdav
            ? validWebDAVEndpoint(ep)
              ? null
              : t("dest.error.webdavEndpoint")
            : validS3Endpoint(ep)
              ? null
              : t("dest.error.endpoint"),
    region:
      platform === "b2" && region.trim() === "" ? t("dest.error.region") : null,
    bucket: s3Family
      ? BUCKET_RE.test(bucket.trim())
        ? null
        : t("dest.error.bucket")
      : validRemoteDir(bucket.trim())
        ? null
        : t("dest.error.remoteDir"),
    prefix:
      PREFIX_RE.test(prefix.trim()) && !hasTraversalSegment(prefix.trim())
        ? null
        : t("dest.error.prefix"),
    accessKey: s3Family
      ? accessKey.trim().length < 3
        ? t("dest.error.accessKey")
        : null
      : accessKey.trim() === ""
        ? t("dest.error.username")
        : null,
    secretKey: s3Family
      ? secretKey.length < 8
        ? t("dest.error.secretKey")
        : null
      : isSftp && authMode === "private_key"
        ? secretKey.includes("BEGIN") && secretKey.includes("PRIVATE KEY")
          ? null
          : t("dest.error.privateKey")
        : secretKey.length === 0
          ? t("dest.error.password")
          : null,
    hostKey:
      isSftp && !insecureSkipHostKey
        ? validHostKey(hostKey)
          ? null
          : t("dest.error.hostKey")
        : null,
    keepRemote:
      Number.isInteger(copies) && copies >= 1
        ? null
        : t("dest.error.keepRemote"),
    keepDays:
      Number.isInteger(days) && days >= 0 ? null : t("dest.error.keepDays"),
  };
  const visible = shown(errors, submitted);

  function onPlatformChange(next: Platform) {
    setPlatform(next);
    setSubmitted(false);
    // Clear endpoint and credential fields whenever platform changes so S3
    // secrets or SSH private keys can never be sent to another protocol.
    setEndpoint("");
    setRegion("");
    setAccessKey("");
    setSecretKey("");
    setPassphrase("");
    setHostKey("");
    setInsecureSkipHostKey(false);
    setAuthMode("password");
    probe.reset();
    create.reset();
    if (next === "sftp") setBucket("/backups");
    else if (next === "webdav") setBucket("/supacove");
    else if (bucket.startsWith("/")) setBucket("");
  }

  function onSubmit(e: FormEvent) {
    e.preventDefault();
    setSubmitted(true);
    if (hasErrors(errors)) return;
    const payload: DestinationCreate = {
      name: name.trim(),
      platform,
      endpoint: ep || undefined,
      region: s3Family ? region.trim() || undefined : undefined,
      bucket: bucket.trim(),
      prefix: prefix.trim() || undefined,
      accessKey: accessKey.trim(),
      secretKey,
      insecureSkipHostKey: isSftp ? insecureSkipHostKey : false,
      verifyReadback: true,
      keepRemote: copies,
      keepDays: days,
    };
    if (isSftp) {
      payload.authMode = authMode;
      payload.hostKey = insecureSkipHostKey ? undefined : hostKey.trim();
      if (authMode === "private_key" && passphrase) {
        payload.passphrase = passphrase;
      }
    } else if (isWebdav) {
      payload.authMode = "basic";
    }
    create.mutate(payload);
  }

  return (
    <form
      className="subpanel form"
      onSubmit={onSubmit}
      noValidate
      aria-label={t("dest.addForm.aria")}
    >
      <div className="subpanel-head">
        <h3>{t("dest.add")}</h3>
        <p className="muted">{t("dest.addForm.desc")}</p>
      </div>
      <div className="form-grid form-grid-3">
        <Field
          label={t("dest.field.name")}
          htmlFor="dest-name"
          error={visible.name}
        >
          <input
            {...control("dest-name", visible.name)}
            value={name}
            maxLength={100}
            placeholder={isSftp ? "nas-sftp" : isWebdav ? "nextcloud-dav" : "offsite-s3"}
            autoFocus
            onChange={(e) => setName(e.target.value)}
          />
        </Field>
        <Field label={t("dest.field.platform")} htmlFor="dest-platform">
          <select
            id="dest-platform"
            value={platform}
            onChange={(e) => onPlatformChange(e.target.value as Platform)}
          >
            {PLATFORMS.map((p) => (
              <option key={p} value={p}>
                {t(`dest.platform.${p}`)}
              </option>
            ))}
          </select>
        </Field>
        {s3Family && (
          <Field
            label={t("dest.field.region")}
            htmlFor="dest-region"
            hint={t(`dest.hint.region.${platform as "s3" | "r2" | "b2"}`)}
            error={visible.region}
          >
            <input
              {...control("dest-region", visible.region)}
              className="mono"
              value={region}
              autoComplete="off"
              onChange={(e) => setRegion(e.target.value)}
            />
          </Field>
        )}
        {isSftp && (
          <Field label={t("dest.field.authMode")} htmlFor="dest-auth-mode">
            <select
              id="dest-auth-mode"
              value={authMode}
              onChange={(e) => {
                setAuthMode(e.target.value as SFTPAuthMode);
                setSecretKey("");
                setPassphrase("");
              }}
            >
              <option value="password">{t("dest.authMode.password")}</option>
              <option value="private_key">
                {t("dest.authMode.privateKey")}
              </option>
            </select>
          </Field>
        )}
      </div>
      <Field
        label={t(
          isSftp
            ? "dest.field.sftpEndpoint"
            : isWebdav
              ? "dest.field.webdavEndpoint"
              : "dest.field.endpoint",
        )}
        htmlFor="dest-endpoint"
        hint={t(
          isSftp
            ? "dest.hint.sftpEndpoint"
            : isWebdav
              ? "dest.hint.webdavEndpoint"
              : needsEndpoint
                ? "dest.hint.endpoint"
                : "dest.hint.endpointS3",
        )}
        error={visible.endpoint}
      >
        <input
          {...control("dest-endpoint", visible.endpoint)}
          className="mono"
          value={endpoint}
          autoComplete="off"
          placeholder={
            isSftp
              ? "backup.example.com:22"
              : isWebdav
                ? "https://dav.example.com/remote.php/dav/files/backup"
                : "https://"
          }
          onChange={(e) => {
            setEndpoint(e.target.value);
            if (isSftp) {
              if (probe.data) setHostKey("");
              probe.reset();
            }
          }}
        />
      </Field>
      {isSftp && (
        <>
          <Field
            label={t("dest.field.hostKey")}
            htmlFor="dest-host-key"
            hint={t("dest.hint.hostKey")}
            error={visible.hostKey}
          >
            <div className="input-with-action">
              <input
                {...control("dest-host-key", visible.hostKey)}
                className="mono"
                value={hostKey}
                disabled={insecureSkipHostKey}
                autoComplete="off"
                placeholder="SHA256:..."
                onChange={(e) => setHostKey(e.target.value)}
              />
              <Button
                size="sm"
                icon={KeyRound}
                loading={probe.isPending}
                disabled={!validSFTPEndpoint(ep)}
                onClick={() => probe.mutate(ep)}
              >
                {probe.isPending
                  ? t("dest.probingHostKey")
                  : t("dest.probeHostKey")}
              </Button>
            </div>
          </Field>
          {probe.data && (
            <InlineMessage tone="ok">
              {t("dest.probeOk", {
                type: probe.data.keyType,
                fp: probe.data.fingerprint,
              })}
            </InlineMessage>
          )}
          {probe.isError && (
            <InlineMessage>{errorMessage(probe.error)}</InlineMessage>
          )}
          <div className="check-row">
            <label className="check">
              <input
                type="checkbox"
                checked={insecureSkipHostKey}
                onChange={(e) => setInsecureSkipHostKey(e.target.checked)}
              />
              <span>{t("dest.skipHostKeyLabel")}</span>
            </label>
          </div>
          {insecureSkipHostKey && (
            <InlineMessage tone="warn">
              {t("dest.skipHostKeyWarn")}
            </InlineMessage>
          )}
        </>
      )}
      <div className="form-grid form-grid-register">
        <Field
          label={t(s3Family ? "dest.field.bucket" : "dest.field.remoteDir")}
          htmlFor="dest-bucket"
          hint={t(
            isSftp
              ? "dest.hint.remoteDirSftp"
              : isWebdav
                ? "dest.hint.remoteDirWebdav"
                : "dest.hint.bucket",
          )}
          error={visible.bucket}
        >
          <input
            {...control("dest-bucket", visible.bucket)}
            className="mono"
            value={bucket}
            autoComplete="off"
            onChange={(e) => setBucket(e.target.value)}
          />
        </Field>
        <Field
          label={t("dest.field.prefix")}
          htmlFor="dest-prefix"
          hint={t("dest.hint.prefix")}
          error={visible.prefix}
        >
          <input
            {...control("dest-prefix", visible.prefix)}
            className="mono"
            value={prefix}
            autoComplete="off"
            placeholder="supacove"
            onChange={(e) => setPrefix(e.target.value)}
          />
        </Field>
      </div>
      {isSftp && authMode === "private_key" ? (
        <>
          <div className="form-grid form-grid-register">
            <Field
              label={t("dest.field.username")}
              htmlFor="dest-access"
              error={visible.accessKey}
            >
              <input
                {...control("dest-access", visible.accessKey)}
                className="mono"
                value={accessKey}
                autoComplete="off"
                onChange={(e) => setAccessKey(e.target.value)}
              />
            </Field>
            <Field
              label={t("dest.field.passphrase")}
              htmlFor="dest-passphrase"
              hint={t("dest.hint.passphrase")}
            >
              <input
                id="dest-passphrase"
                type="password"
                className="mono"
                value={passphrase}
                autoComplete="new-password"
                onChange={(e) => setPassphrase(e.target.value)}
              />
            </Field>
          </div>
          <Field
            label={t("dest.field.privateKey")}
            htmlFor="dest-secret"
            hint={t("dest.hint.privateKey")}
            error={visible.secretKey}
          >
            <textarea
              {...control("dest-secret", visible.secretKey)}
              className="mono"
              rows={5}
              value={secretKey}
              placeholder="-----BEGIN OPENSSH PRIVATE KEY-----"
              onChange={(e) => setSecretKey(e.target.value)}
            />
          </Field>
        </>
      ) : (
        <div className="form-grid form-grid-register">
          <Field
            label={t(s3Family ? "dest.field.accessKey" : "dest.field.username")}
            htmlFor="dest-access"
            error={visible.accessKey}
          >
            <input
              {...control("dest-access", visible.accessKey)}
              className="mono"
              value={accessKey}
              autoComplete="off"
              onChange={(e) => setAccessKey(e.target.value)}
            />
          </Field>
          <Field
            label={t(s3Family ? "dest.field.secretKey" : "dest.field.password")}
            htmlFor="dest-secret"
            hint={t("dest.hint.secretKey")}
            error={visible.secretKey}
          >
            <input
              {...control("dest-secret", visible.secretKey)}
              type="password"
              className="mono"
              value={secretKey}
              autoComplete="new-password"
              onChange={(e) => setSecretKey(e.target.value)}
            />
          </Field>
        </div>
      )}
      <div className="form-grid form-grid-3">
        <Field
          label={t("dest.field.keepRemote")}
          htmlFor="dest-keep"
          hint={t("dest.hint.keepRemote")}
          error={visible.keepRemote}
        >
          <input
            {...control("dest-keep", visible.keepRemote)}
            type="number"
            min={1}
            value={keepRemote}
            onChange={(e) => setKeepRemote(e.target.value)}
          />
        </Field>
        <Field
          label={t("dest.field.keepDays")}
          htmlFor="dest-days"
          hint={t("dest.hint.keepDays")}
          error={visible.keepDays}
        >
          <input
            {...control("dest-days", visible.keepDays)}
            type="number"
            min={0}
            value={keepDays}
            onChange={(e) => setKeepDays(e.target.value)}
          />
        </Field>
      </div>

      {create.isError && (
        <InlineMessage>{errorMessage(create.error)}</InlineMessage>
      )}

      <div className="form-actions">
        <Button
          type="submit"
          variant="primary"
          icon={Plus}
          loading={create.isPending}
        >
          {create.isPending ? t("dest.testing") : t("dest.addSubmit")}
        </Button>
        <Button variant="ghost" onClick={onClose} disabled={create.isPending}>
          {t("common.cancel")}
        </Button>
      </div>
    </form>
  );
}

// Storage destinations: list / add / test / reconcile / remove.
export function DestinationsPanel() {
  const { t } = useI18n();
  const dests = useQuery(destinationsQuery);
  const dbs = useQuery(databasesQuery);
  const [adding, setAdding] = useState(false);
  const list = dests.data?.destinations ?? [];
  const usersOf = (id: number) =>
    (dbs.data?.databases ?? [])
      .filter((d) => d.destinationId === id)
      .map((d) => d.name);

  return (
    <Panel
      title={t("dest.title")}
      description={t("dest.desc")}
      actions={
        !adding &&
        list.length > 0 && (
          <Button
            variant="primary"
            size="sm"
            icon={Plus}
            onClick={() => setAdding(true)}
          >
            {t("dest.add")}
          </Button>
        )
      }
    >
      {adding && <AddDestination onClose={() => setAdding(false)} />}
      {dests.isPending && <SkeletonRows rows={2} />}
      {dests.isError && !dests.data && (
        <InlineMessage>
          {t("dest.unavailable", { msg: errorMessage(dests.error) })}
        </InlineMessage>
      )}
      {dests.data && list.length === 0 && !adding && (
        <EmptyState
          icon={HardDriveUpload}
          title={t("dest.empty.title")}
          action={
            <Button
              variant="primary"
              icon={Plus}
              onClick={() => setAdding(true)}
            >
              {t("dest.empty.cta")}
            </Button>
          }
        >
          {t("dest.empty.body")}
        </EmptyState>
      )}
      {list.length > 0 && (
        <div
          className="table table-dests stagger"
          role="table"
          aria-label={t("dest.aria")}
        >
          <div className="thead" role="row">
            <span role="columnheader">{t("dest.col.name")}</span>
            <span role="columnheader">{t("dest.col.location")}</span>
            <span role="columnheader">{t("dest.col.retention")}</span>
            <span role="columnheader">{t("dest.col.usedBy")}</span>
            <span role="columnheader" className="sr-only">
              {t("table.col.actions")}
            </span>
          </div>
          {list.map((d) => (
            <DestinationRow key={d.id} dest={d} usedBy={usersOf(d.id)} />
          ))}
        </div>
      )}
    </Panel>
  );
}
