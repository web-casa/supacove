import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState, type FormEvent } from "react";
import { api, type DatabaseBackupOptions } from "../api/client";
import { useI18n } from "../i18n";
import { errorMessage } from "../lib/format";
import { backupOptionsQuery } from "../lib/queries";
import { useToast } from "../lib/toast";
import { Button } from "./ui/Button";
import { Field } from "./ui/Field";
import { InlineMessage } from "./ui/InlineMessage";
import { Spinner } from "./ui/Spinner";

interface Props {
  databaseId: number;
  name: string;
  onDone: () => void;
}

function parseList(raw: string): string[] {
  return raw
    .split(/[\n,]+/)
    .map((s) => s.trim())
    .filter(Boolean);
}

export function BackupOptionsForm({ databaseId, name, onDone }: Props) {
  const qc = useQueryClient();
  const toast = useToast();
  const { t } = useI18n();
  const existing = useQuery(backupOptionsQuery(databaseId));

  const [draft, setDraft] = useState<{
    includeSchemas: string;
    excludeSchemas: string;
    excludeTableData: string;
    includeGlobals: boolean;
    dumpJobs: number;
    restoreJobs: number;
  } | null>(null);

  const form = draft ?? {
    includeSchemas: (existing.data?.includeSchemas ?? []).join(", "),
    excludeSchemas: (existing.data?.excludeSchemas ?? []).join(", "),
    excludeTableData: (existing.data?.excludeTableData ?? []).join("\n"),
    includeGlobals: existing.data?.includeGlobals ?? false,
    dumpJobs: existing.data?.dumpJobs ?? 1,
    restoreJobs: existing.data?.restoreJobs ?? 1,
  };

  function patch(partial: Partial<typeof form>) {
    setDraft({ ...form, ...partial });
  }

  const save = useMutation({
    mutationFn: (payload: DatabaseBackupOptions) =>
      api.putBackupOptions(databaseId, payload),
    onSuccess: (saved) => {
      qc.setQueryData(["backup-options", databaseId], saved);
      toast("ok", t("backupOpts.toast.saved", { name }));
      onDone();
    },
  });

  function onSubmit(e: FormEvent) {
    e.preventDefault();
    save.mutate({
      includeSchemas: parseList(form.includeSchemas),
      excludeSchemas: parseList(form.excludeSchemas),
      excludeTableData: parseList(form.excludeTableData),
      includeGlobals: form.includeGlobals,
      dumpJobs: form.dumpJobs,
      restoreJobs: form.restoreJobs,
    });
  }

  if (existing.isPending) {
    return (
      <div className="subpanel">
        <p className="muted">
          <Spinner /> {t("backupOpts.loading")}
        </p>
      </div>
    );
  }

  if (existing.isError && !existing.data) {
    return (
      <div className="subpanel">
        <InlineMessage>
          {t("backupOpts.loadError", { msg: errorMessage(existing.error) })}
        </InlineMessage>
      </div>
    );
  }

  const incId = `bopt-inc-${databaseId}`;
  const excId = `bopt-exc-${databaseId}`;
  const excDataId = `bopt-exc-data-${databaseId}`;
  const globId = `bopt-glob-${databaseId}`;
  const dumpJobsId = `bopt-djobs-${databaseId}`;
  const restoreJobsId = `bopt-rjobs-${databaseId}`;

  return (
    <form className="subpanel" onSubmit={onSubmit} noValidate>
      <div className="subpanel-head">
        <h3>{t("backupOpts.title", { name })}</h3>
      </div>

      <div className="form-grid">
        <Field
          htmlFor={incId}
          label={t("backupOpts.includeSchemas")}
          hint={t("backupOpts.includeSchemasHint")}
        >
          <input
            id={incId}
            className="mono"
            type="text"
            placeholder="public, billing"
            value={form.includeSchemas}
            onChange={(e) => patch({ includeSchemas: e.target.value })}
          />
        </Field>

        <Field
          htmlFor={excId}
          label={t("backupOpts.excludeSchemas")}
          hint={t("backupOpts.excludeSchemasHint")}
        >
          <input
            id={excId}
            className="mono"
            type="text"
            placeholder="staging, scratch"
            value={form.excludeSchemas}
            onChange={(e) => patch({ excludeSchemas: e.target.value })}
          />
        </Field>
      </div>

      <Field
        htmlFor={excDataId}
        label={t("backupOpts.excludeTableData")}
        hint={t("backupOpts.excludeTableDataHint")}
      >
        <textarea
          id={excDataId}
          className="mono"
          rows={2}
          placeholder="public.audit_logs&#10;public.temp_events"
          value={form.excludeTableData}
          onChange={(e) => patch({ excludeTableData: e.target.value })}
        />
      </Field>

      <div className="form-grid">
        <Field
          htmlFor={dumpJobsId}
          label={t("backupOpts.dumpJobs")}
          hint={t("backupOpts.dumpJobsHint")}
        >
          <select
            id={dumpJobsId}
            value={form.dumpJobs}
            onChange={(e) => patch({ dumpJobs: Number(e.target.value) })}
          >
            {[1, 2, 3, 4, 6, 8].map((n) => (
              <option key={n} value={n}>
                {n === 1 ? "1 (-Fc)" : `${n} (-Fd)`}
              </option>
            ))}
          </select>
        </Field>

        <Field
          htmlFor={restoreJobsId}
          label={t("backupOpts.restoreJobs")}
          hint={t("backupOpts.restoreJobsHint")}
        >
          <select
            id={restoreJobsId}
            value={form.restoreJobs}
            onChange={(e) => patch({ restoreJobs: Number(e.target.value) })}
          >
            {[1, 2, 3, 4, 6, 8].map((n) => (
              <option key={n} value={n}>
                {n}
              </option>
            ))}
          </select>
        </Field>
      </div>

      {form.dumpJobs >= 2 && (
        <InlineMessage tone="info">
          {t("backupOpts.dumpJobsDisclosure")}
        </InlineMessage>
      )}

      <label className="checkbox-row" htmlFor={globId}>
        <input
          id={globId}
          type="checkbox"
          checked={form.includeGlobals}
          onChange={(e) => patch({ includeGlobals: e.target.checked })}
        />
        <span>
          <strong>{t("backupOpts.includeGlobals")}</strong>
          <span className="muted" style={{ display: "block" }}>
            {t("backupOpts.includeGlobalsHint")}
          </span>
        </span>
      </label>

      {save.isError && (
        <InlineMessage>{errorMessage(save.error)}</InlineMessage>
      )}

      <div className="form-actions">
        <Button
          type="submit"
          variant="primary"
          size="sm"
          loading={save.isPending}
        >
          {save.isPending ? t("backupOpts.saving") : t("backupOpts.save")}
        </Button>
        <Button type="button" variant="ghost" size="sm" onClick={onDone}>
          {t("common.cancel")}
        </Button>
      </div>
    </form>
  );
}
