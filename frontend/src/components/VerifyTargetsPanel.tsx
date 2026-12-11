import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState, type FormEvent } from "react";
import { PlugZap, Plus, Server, ShieldAlert, Trash2 } from "lucide-react";
import { api, type VerifyTarget } from "../api/client";
import { useI18n } from "../i18n";
import { control, hasErrors } from "../lib/form";
import { errorMessage } from "../lib/format";
import { verifyTargetsQuery } from "../lib/queries";
import { useToast } from "../lib/toast";
import { Badge } from "./ui/Badge";
import { Button } from "./ui/Button";
import { ConfirmButton } from "./ui/ConfirmButton";
import { EmptyState } from "./ui/EmptyState";
import { Field } from "./ui/Field";
import { InlineMessage } from "./ui/InlineMessage";
import { Panel } from "./ui/Panel";
import { SkeletonRows } from "./ui/Skeleton";

const HIGHLIGHT_EXTS = [
  "postgis",
  "timescaledb",
  "vector",
  "pg_cron",
  "pg_partman",
  "pgaudit",
  "pg_repack",
  "hypopg",
  "pg_stat_statements",
];

function validPgUri(s: string): boolean {
  const v = s.trim();
  return v.startsWith("postgresql://") || v.startsWith("postgres://");
}

function VerifyTargetRow({ target }: { target: VerifyTarget }) {
  const qc = useQueryClient();
  const toast = useToast();
  const { t } = useI18n();

  const probe = useMutation({
    mutationFn: () => api.testVerifyTarget(target.id),
    onSuccess: (updated) => {
      qc.invalidateQueries({ queryKey: ["verify-targets"] });
      toast(
        "ok",
        t("verifyTargets.toast.probed", {
          name: updated.name,
          major: updated.serverMajor,
          n: updated.availableExts.length,
        }),
      );
    },
    onError: (e) => toast("danger", errorMessage(e)),
  });

  const del = useMutation({
    mutationFn: () => api.deleteVerifyTarget(target.id),
    onSuccess: () => {
      toast("ok", t("verifyTargets.toast.removed", { name: target.name }));
      qc.invalidateQueries({ queryKey: ["verify-targets"] });
    },
    onError: (e) => toast("danger", errorMessage(e)),
  });

  const featuredExts = HIGHLIGHT_EXTS.filter((ext) =>
    target.availableExts.includes(ext),
  );

  return (
    <div className="row">
      <div className="row-main">
        <div className="row-title">
          <strong>{target.name}</strong>
          <Badge tone="neutral">PG {target.serverMajor}</Badge>
          {target.isSuperuser ? (
            <Badge tone="ok">{t("verifyTargets.badge.superuser")}</Badge>
          ) : (
            <Badge tone="info">{t("verifyTargets.badge.createdb")}</Badge>
          )}
          <span className="chip">
            {t("verifyTargets.extCount", { n: target.availableExts.length })}
          </span>
          {target.allowSameHost && (
            <Badge tone="warn" icon={ShieldAlert}>
              {t("verifyTargets.badge.sameHost")}
            </Badge>
          )}
        </div>
        <div className="row-sub mono">
          {target.host}:{target.port}/{target.dbname} · sslmode={target.sslMode}
        </div>
        {featuredExts.length > 0 && (
          <div className="verify-target-exts">
            {featuredExts.map((ext) => (
              <span key={ext} className="chip mono">
                {ext}
              </span>
            ))}
          </div>
        )}
      </div>
      <div className="row-actions">
        <Button
          type="button"
          variant="ghost"
          size="sm"
          icon={PlugZap}
          loading={probe.isPending}
          onClick={() => probe.mutate()}
        >
          {t("verifyTargets.test")}
        </Button>
        <ConfirmButton
          icon={Trash2}
          label={t("verifyTargets.remove")}
          prompt={t("verifyTargets.removePrompt", { name: target.name })}
          confirmLabel={t("verifyTargets.remove")}
          pending={del.isPending}
          onConfirm={() => del.mutate()}
        />
      </div>
    </div>
  );
}

export function VerifyTargetsPanel() {
  const qc = useQueryClient();
  const toast = useToast();
  const { t } = useI18n();
  const list = useQuery(verifyTargetsQuery);

  const [open, setOpen] = useState(false);
  const [name, setName] = useState("");
  const [uri, setUri] = useState("");
  const [ack, setAck] = useState(false);
  const [allowSameHost, setAllowSameHost] = useState(false);
  const [touched, setTouched] = useState<Record<string, boolean>>({});
  const [submitted, setSubmitted] = useState(false);

  const errors = {
    name:
      name.trim().length < 1 || name.trim().length > 100
        ? t("verifyTargets.error.name")
        : null,
    uri: !validPgUri(uri) ? t("verifyTargets.error.uri") : null,
    ack: !ack ? t("verifyTargets.error.ack") : null,
  };
  const errOf = (k: keyof typeof errors) =>
    submitted || touched[k] ? (errors[k] ?? undefined) : undefined;

  const create = useMutation({
    mutationFn: () =>
      api.createVerifyTarget({
        name: name.trim(),
        connectionUri: uri.trim(),
        acknowledgeDataCopy: ack,
        allowSameHost,
      }),
    onSuccess: (created) => {
      toast("ok", t("verifyTargets.toast.created", { name: created.name }));
      qc.invalidateQueries({ queryKey: ["verify-targets"] });
      setName("");
      setUri("");
      setAck(false);
      setAllowSameHost(false);
      setTouched({});
      setSubmitted(false);
      setOpen(false);
    },
  });

  function onSubmit(e: FormEvent) {
    e.preventDefault();
    setSubmitted(true);
    if (hasErrors(errors)) return;
    create.mutate();
  }

  const targets = list.data?.targets ?? [];

  return (
    <Panel
      title={t("verifyTargets.title")}
      description={t("verifyTargets.desc")}
      actions={
        <Button
          type="button"
          variant={open ? "ghost" : "primary"}
          size="sm"
          icon={open ? undefined : Plus}
          onClick={() => {
            setOpen((v) => {
              if (v) {
                // Clear sensitive URI and acknowledgement when cancelling (Pi Review P2-5).
                setUri("");
                setAck(false);
                setAllowSameHost(false);
                setTouched({});
                setSubmitted(false);
              }
              return !v;
            });
            create.reset();
          }}
        >
          {open ? t("common.cancel") : t("verifyTargets.add")}
        </Button>
      }
    >
      {open && (
        <form className="subpanel" onSubmit={onSubmit} noValidate>
          <div className="form-grid-conn">
            <Field
              htmlFor="vt-name"
              label={t("verifyTargets.field.name")}
              error={errOf("name")}
            >
              <input
                {...control("vt-name", errOf("name"))}
                type="text"
                maxLength={100}
                placeholder={t("verifyTargets.placeholder.name")}
                value={name}
                onBlur={() => setTouched((p) => ({ ...p, name: true }))}
                onChange={(e) => setName(e.target.value)}
              />
            </Field>
            <Field
              htmlFor="vt-uri"
              label={t("verifyTargets.field.uri")}
              hint={t("verifyTargets.hint.uri")}
              error={errOf("uri")}
            >
              <input
                {...control("vt-uri", errOf("uri"), true)}
                type="password"
                className="mono"
                autoComplete="off"
                placeholder={t("verifyTargets.placeholder.uri")}
                value={uri}
                onBlur={() => setTouched((p) => ({ ...p, uri: true }))}
                onChange={(e) => setUri(e.target.value)}
              />
            </Field>
          </div>

          <div className="verify-target-checks">
            <label className="verify-checkbox-label" htmlFor="vt-ack">
              <input
                id="vt-ack"
                type="checkbox"
                checked={ack}
                aria-invalid={errOf("ack") ? true : undefined}
                aria-describedby={errOf("ack") ? "vt-ack-err" : undefined}
                onChange={(e) => setAck(e.target.checked)}
              />
              <span>{t("verifyTargets.field.ack")}</span>
            </label>
            {errOf("ack") && (
              <div id="vt-ack-err">
                <InlineMessage>{errOf("ack")}</InlineMessage>
              </div>
            )}
            <label className="verify-checkbox-label">
              <input
                type="checkbox"
                checked={allowSameHost}
                onChange={(e) => setAllowSameHost(e.target.checked)}
              />
              <span>{t("verifyTargets.field.allowSameHost")}</span>
            </label>
          </div>

          {create.isError && (
            <InlineMessage>{errorMessage(create.error)}</InlineMessage>
          )}

          <div className="form-actions">
            <Button
              type="submit"
              variant="primary"
              size="sm"
              loading={create.isPending}
            >
              {t("verifyTargets.submit")}
            </Button>
          </div>
        </form>
      )}

      {list.isPending && <SkeletonRows rows={2} />}
      {list.isError && (
        <InlineMessage>
          {t("verifyTargets.loadError", { msg: errorMessage(list.error) })}
        </InlineMessage>
      )}
      {!list.isPending && !list.isError && targets.length === 0 && (
        <EmptyState icon={Server} title={t("verifyTargets.emptyTitle")}>
          {t("verifyTargets.empty")}
        </EmptyState>
      )}
      {targets.length > 0 && (
        <div className="list">
          {targets.map((vt) => (
            <VerifyTargetRow key={vt.id} target={vt} />
          ))}
        </div>
      )}
    </Panel>
  );
}
