import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useRef, useState, type FormEvent } from "react";
import { Plus, Trash2 } from "lucide-react";
import {
  api,
  type DatabaseVerifyConfig,
  type VerifySQLCheck,
} from "../api/client";
import { useI18n } from "../i18n";
import { control } from "../lib/form";
import { errorMessage } from "../lib/format";
import {
  verifyChecksQuery,
  verifyConfigQuery,
  verifyTargetsQuery,
} from "../lib/queries";
import { useToast } from "../lib/toast";
import { Button } from "./ui/Button";
import { Field } from "./ui/Field";
import { InlineMessage } from "./ui/InlineMessage";
import { Spinner } from "./ui/Spinner";

const MAX_CHECKS = 20;
const MAX_SQL_BYTES = 2000;

type DraftRow = VerifySQLCheck & { uid: number };
type RowErrors = Record<number, { name?: string; sql?: string }>;

function utf8Bytes(s: string): number {
  return new TextEncoder().encode(s).length;
}

interface Props {
  databaseId: number;
  name: string;
  onDone: () => void;
}

export function VerifyChecksForm({ databaseId, name, onDone }: Props) {
  const qc = useQueryClient();
  const toast = useToast();
  const { t } = useI18n();
  const nextUid = useRef(1);

  const existing = useQuery(verifyChecksQuery(databaseId));
  const existingCfg = useQuery(verifyConfigQuery(databaseId));
  const targetsList = useQuery(verifyTargetsQuery);

  const [draft, setDraft] = useState<DraftRow[] | null>(null);
  const [rowErrors, setRowErrors] = useState<RowErrors>({});
  const [routingDraft, setRoutingDraft] = useState<{
    mode: DatabaseVerifyConfig["mode"];
    targetId: number | null;
  } | null>(null);
  const [partialError, setPartialError] = useState<string | null>(null);

  const routingMode: DatabaseVerifyConfig["mode"] =
    routingDraft?.mode ?? existingCfg.data?.mode ?? "auto";
  const routingTargetId: number | null =
    routingDraft !== null
      ? routingDraft.targetId
      : (existingCfg.data?.targetId ?? null);

  // Build stable view rows: once edited, draft owns stable uids; before edit,
  // derive deterministic negative uids from server order.
  const rows: DraftRow[] =
    draft ??
    (existing.data?.checks ?? []).map((c, i) => ({
      ...c,
      uid: -(i + 1),
    }));

  function ensureDraft(): DraftRow[] {
    if (draft !== null) return draft;
    return (existing.data?.checks ?? []).map((c) => ({
      ...c,
      uid: nextUid.current++,
    }));
  }

  const save = useMutation({
    mutationFn: async (payload: {
      checks: VerifySQLCheck[];
      routing: {
        mode: DatabaseVerifyConfig["mode"];
        targetId: number | null;
      } | null;
    }) => {
      setPartialError(null);
      let savedCfg: DatabaseVerifyConfig | undefined;
      if (payload.routing !== null) {
        savedCfg = await api.putVerifyConfig(databaseId, {
          mode: payload.routing.mode,
          targetId:
            payload.routing.mode === "embedded"
              ? null
              : payload.routing.targetId,
        });
        // Sync cache immediately so a subsequent SQL check rejection never
        // leaves the UI showing stale routing state (Pi Review P1-1).
        await qc.cancelQueries({ queryKey: ["verify-config", databaseId] });
        qc.setQueryData(["verify-config", databaseId], savedCfg);
        setRoutingDraft(null);
      }
      try {
        const savedChecks = await api.putVerifyChecks(
          databaseId,
          payload.checks,
        );
        return { savedChecks, savedCfg };
      } catch (err) {
        if (savedCfg) {
          setPartialError(
            t("verifyChecks.partialSaveRoutingSaved", {
              msg: errorMessage(err),
            }),
          );
        }
        throw err;
      }
    },
    onSuccess: async ({ savedChecks }) => {
      await qc.cancelQueries({ queryKey: ["verify-checks", databaseId] });
      qc.setQueryData(["verify-checks", databaseId], savedChecks);
      setDraft(null);
      setRowErrors({});
      setPartialError(null);
      toast("ok", t("verifyChecks.toast.saved", { name }));
      onDone();
    },
  });

  function updateRow(uid: number, patch: Partial<VerifySQLCheck>) {
    const base = ensureDraft();
    const matchIdx = rows.findIndex((r) => r.uid === uid);
    if (matchIdx < 0) return;
    const next = base.map((item, i) =>
      i === matchIdx ? { ...item, ...patch } : item,
    );
    setDraft(next);
    setRowErrors((prev) => {
      const targetUid = next[matchIdx].uid;
      if (!prev[uid] && !prev[targetUid]) return prev;
      const cp = { ...prev };
      delete cp[uid];
      delete cp[targetUid];
      return cp;
    });
  }

  function addRow() {
    const base = ensureDraft();
    if (base.length >= MAX_CHECKS) return;
    setDraft([
      ...base,
      {
        uid: nextUid.current++,
        name: "",
        expect: "truthy",
        sql: "",
      },
    ]);
  }

  function removeRow(uid: number) {
    const base = ensureDraft();
    const matchIdx = rows.findIndex((r) => r.uid === uid);
    if (matchIdx < 0) return;
    setDraft(base.filter((_, i) => i !== matchIdx));
    setRowErrors({});
  }

  function onSubmit(e: FormEvent) {
    e.preventDefault();
    const nextErrors: RowErrors = {};
    const seenNames = new Map<string, number>();
    const cleaned: VerifySQLCheck[] = [];

    for (const row of rows) {
      const nm = row.name.trim();
      const sq = row.sql.trim();
      const err: { name?: string; sql?: string } = {};
      if (!nm) {
        err.name = t("verifyChecks.error.nameRequired");
      } else {
        const key = nm.toLowerCase();
        if (seenNames.has(key)) {
          err.name = t("verifyChecks.error.duplicateName");
        } else {
          seenNames.set(key, row.uid);
        }
      }
      if (!sq) {
        err.sql = t("verifyChecks.error.sqlRequired");
      } else if (utf8Bytes(sq) > MAX_SQL_BYTES) {
        err.sql = t("verifyChecks.error.sqlTooLong", { max: MAX_SQL_BYTES });
      }
      if (err.name || err.sql) {
        nextErrors[row.uid] = err;
      }
      cleaned.push({ name: nm, expect: row.expect, sql: sq });
    }

    if (Object.keys(nextErrors).length > 0) {
      setRowErrors(nextErrors);
      return;
    }
    setRowErrors({});
    save.mutate({ checks: cleaned, routing: routingDraft });
  }

  if (existing.isPending) {
    return (
      <div className="subpanel">
        <p className="muted">
          <Spinner /> {t("verifyChecks.loading")}
        </p>
      </div>
    );
  }

  if (existing.isError && !existing.data) {
    return (
      <div className="subpanel">
        <InlineMessage>
          {t("verifyChecks.loadError", { msg: errorMessage(existing.error) })}
        </InlineMessage>
      </div>
    );
  }

  return (
    <form className="subpanel verify-checks-form" onSubmit={onSubmit} noValidate>
      <div className="subpanel-head verify-checks-head">
        <div>
          <h3>{t("verifyChecks.title", { name })}</h3>
          <p className="muted">{t("verifyChecks.desc")}</p>
        </div>
        <Button
          type="button"
          variant="ghost"
          size="sm"
          icon={Plus}
          disabled={rows.length >= MAX_CHECKS}
          onClick={addRow}
        >
          {t("verifyChecks.add")}
        </Button>
      </div>

      {existing.isError && existing.data && (
        <InlineMessage tone="info">
          {t("verifyChecks.refreshWarn", { msg: errorMessage(existing.error) })}
        </InlineMessage>
      )}

      {existingCfg.isError && (
        <InlineMessage>
          {t("verifyConfig.loadError", {
            msg: errorMessage(existingCfg.error),
          })}
        </InlineMessage>
      )}

      {existingCfg.data && (
        <div className="verify-routing-box">
          <div className="verify-section-title">{t("verifyConfig.title")}</div>
          {targetsList.isError && (
            <InlineMessage>
              {t("verifyConfig.targetsError", {
                msg: errorMessage(targetsList.error),
              })}
            </InlineMessage>
          )}
          <div className="verify-routing-grid">
            <Field
              htmlFor={`vc-mode-${databaseId}`}
              label={t("verifyConfig.mode")}
            >
              <select
                id={`vc-mode-${databaseId}`}
                value={routingMode}
                onChange={(e) => {
                  const nextMode = e.target
                    .value as DatabaseVerifyConfig["mode"];
                  setRoutingDraft({
                    mode: nextMode,
                    targetId: nextMode === "embedded" ? null : routingTargetId,
                  });
                }}
              >
                <option value="auto">{t("verifyConfig.mode.auto")}</option>
                <option value="embedded">
                  {t("verifyConfig.mode.embedded")}
                </option>
                <option value="external">
                  {t("verifyConfig.mode.external")}
                </option>
              </select>
            </Field>
            <Field
              htmlFor={`vc-target-${databaseId}`}
              label={t("verifyConfig.target")}
              hint={
                routingMode === "external" && routingTargetId === null
                  ? t("verifyConfig.hint.externalNoTarget")
                  : undefined
              }
            >
              <select
                id={`vc-target-${databaseId}`}
                disabled={routingMode === "embedded" || targetsList.isError}
                value={routingTargetId === null ? "" : String(routingTargetId)}
                onChange={(e) => {
                  const raw = e.target.value;
                  setRoutingDraft({
                    mode: routingMode,
                    targetId: raw === "" ? null : Number(raw),
                  });
                }}
              >
                <option value="">{t("verifyConfig.target.envDefault")}</option>
                {(targetsList.data?.targets ?? []).map((vt) => (
                  <option key={vt.id} value={String(vt.id)}>
                    {t("verifyConfig.targetOption", {
                      name: vt.name,
                      major: vt.serverMajor,
                      n: vt.availableExts.length,
                    })}
                  </option>
                ))}
              </select>
            </Field>
          </div>
        </div>
      )}

      {rows.length === 0 ? (
        <p className="muted verify-checks-empty">{t("verifyChecks.empty")}</p>
      ) : (
        <div className="verify-checks-list">
          {rows.map((chk) => {
            const err = rowErrors[chk.uid];
            const nameId = `vc-name-${databaseId}-${chk.uid}`;
            const expectId = `vc-expect-${databaseId}-${chk.uid}`;
            const sqlId = `vc-sql-${databaseId}-${chk.uid}`;
            return (
              <div key={chk.uid} className="verify-check-card">
                <div className="verify-check-row">
                  <Field
                    htmlFor={nameId}
                    label={t("verifyChecks.field.name")}
                    error={err?.name}
                  >
                    <input
                      {...control(nameId, err?.name)}
                      type="text"
                      maxLength={80}
                      placeholder={t("verifyChecks.placeholder.name")}
                      value={chk.name}
                      onChange={(e) =>
                        updateRow(chk.uid, { name: e.target.value })
                      }
                    />
                  </Field>
                  <Field
                    htmlFor={expectId}
                    label={t("verifyChecks.field.expect")}
                  >
                    <select
                      id={expectId}
                      value={chk.expect}
                      onChange={(e) =>
                        updateRow(chk.uid, {
                          expect: e.target.value as VerifySQLCheck["expect"],
                        })
                      }
                    >
                      <option value="truthy">
                        {t("verifyChecks.expect.truthy")}
                      </option>
                      <option value="non_empty">
                        {t("verifyChecks.expect.nonEmpty")}
                      </option>
                      <option value="zero_rows">
                        {t("verifyChecks.expect.zeroRows")}
                      </option>
                    </select>
                  </Field>
                  <div className="verify-check-remove">
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      icon={Trash2}
                      aria-label={t("verifyChecks.remove")}
                      onClick={() => removeRow(chk.uid)}
                    />
                  </div>
                </div>
                <Field
                  htmlFor={sqlId}
                  label={t("verifyChecks.field.sql")}
                  error={err?.sql}
                >
                  <textarea
                    {...control(sqlId, err?.sql)}
                    className="mono"
                    rows={2}
                    maxLength={MAX_SQL_BYTES}
                    placeholder={t("verifyChecks.placeholder.sql")}
                    value={chk.sql}
                    onChange={(e) =>
                      updateRow(chk.uid, { sql: e.target.value })
                    }
                  />
                </Field>
              </div>
            );
          })}
        </div>
      )}

      {save.isError && (
        <InlineMessage>
          {partialError ?? errorMessage(save.error)}
        </InlineMessage>
      )}

      <div className="form-actions">
        <Button
          type="submit"
          variant="primary"
          size="sm"
          loading={save.isPending}
        >
          {save.isPending ? t("common.saving") : t("common.save")}
        </Button>
        <Button type="button" variant="ghost" size="sm" onClick={onDone}>
          {t("common.cancel")}
        </Button>
      </div>
    </form>
  );
}
