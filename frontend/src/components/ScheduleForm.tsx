import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState, type FormEvent } from "react";
import { api, type ScheduleUpdate } from "../api/client";
import { useI18n } from "../i18n";
import { control, hasErrors, isHttpUrl, shown } from "../lib/form";
import { errorMessage } from "../lib/format";
import { useToast } from "../lib/toast";
import { Button } from "./ui/Button";
import { Field } from "./ui/Field";
import { InlineMessage } from "./ui/InlineMessage";
import { RelativeTime } from "./ui/RelativeTime";
import { Spinner } from "./ui/Spinner";

const MAX_HOURS = 8760;
const TIMEZONES: string[] =
  typeof Intl.supportedValuesOf === "function"
    ? Intl.supportedValuesOf("timeZone")
    : [];

function validTimezone(tz: string): boolean {
  try {
    new Intl.DateTimeFormat(undefined, { timeZone: tz });
    return true;
  } catch {
    return false;
  }
}

interface Props {
  databaseId: number;
  name: string;
  onDone: () => void;
}

export function ScheduleForm({ databaseId, name, onDone }: Props) {
  const qc = useQueryClient();
  const toast = useToast();
  const { t } = useI18n();
  const existing = useQuery({
    queryKey: ["schedule", databaseId],
    queryFn: ({ signal }) => api.getSchedule(databaseId, { signal }),
  });
  // Only the fields the user touched; everything else falls through to the
  // server's current values. Numeric inputs use string drafts so clearing a
  // field does not snap to 0 mid-edit.
  const [form, setForm] = useState<{
    cronExpr?: string;
    cronTz?: string;
    maxAgeHours?: string;
    paused?: boolean;
    heartbeatUrl?: string;
    heartbeatClear?: boolean;
    heartbeatPeriodHours?: string;
    heartbeatGraceHours?: string;
  }>({});
  const [submitted, setSubmitted] = useState(false);
  const cur = existing.data;
  const curHb = cur?.heartbeatUrl ?? "";
  // Backend masks configured heartbeat URLs (scheme://host/***). Never prefill
  // the redacted display string into the editable input or PUT payload.
  const hasStoredHb = curHb !== "" && curHb !== "-";

  const parseHours = (s: string): number =>
    /^\d+$/.test(s.trim()) ? Number(s.trim()) : Number.NaN;
  const hoursError = (s: string): string | null => {
    const v = parseHours(s);
    if (!Number.isInteger(v) || v < 0) return t("schedule.error.hoursWhole");
    if (v > MAX_HOURS) return t("schedule.error.hoursMax", { n: MAX_HOURS });
    return null;
  };

  const v = {
    cronExpr: form.cronExpr ?? cur?.cronExpr ?? "",
    cronTz: form.cronTz ?? cur?.cronTz ?? "UTC",
    maxAgeHours: form.maxAgeHours ?? String(cur?.maxAgeHours ?? 0),
    paused: form.paused ?? cur?.paused ?? false,
    heartbeatUrl:
      form.heartbeatUrl ?? (hasStoredHb ? "" : (cur?.heartbeatUrl ?? "")),
    heartbeatClear: form.heartbeatClear ?? false,
    heartbeatPeriodHours:
      form.heartbeatPeriodHours ?? String(cur?.heartbeatPeriodHours ?? 0),
    heartbeatGraceHours:
      form.heartbeatGraceHours ?? String(cur?.heartbeatGraceHours ?? 0),
  };

  const hbTrim = v.heartbeatUrl.trim();
  const hbIsUrl = hbTrim !== "" && hbTrim !== "-";
  const hbWillBeActive = hasStoredHb
    ? !v.heartbeatClear && hbTrim !== "-"
    : hbIsUrl;

  const save = useMutation({
    mutationFn: () => {
      // Send ONLY fields the user actually modified so concurrent edits from
      // another session are not clobbered by stale cached values.
      const payload: ScheduleUpdate = {};
      if (form.cronExpr !== undefined) payload.cronExpr = form.cronExpr.trim();
      if (form.cronTz !== undefined) payload.cronTz = form.cronTz.trim();
      if (form.maxAgeHours !== undefined)
        payload.maxAgeHours = parseHours(form.maxAgeHours);
      if (form.paused !== undefined) payload.paused = form.paused;
      if (form.heartbeatPeriodHours !== undefined)
        payload.heartbeatPeriodHours = parseHours(form.heartbeatPeriodHours);
      if (form.heartbeatGraceHours !== undefined)
        payload.heartbeatGraceHours = parseHours(form.heartbeatGraceHours);
      if (hasStoredHb) {
        if (form.heartbeatClear) payload.heartbeatUrl = "";
        else if (form.heartbeatUrl !== undefined && hbTrim !== "")
          payload.heartbeatUrl = hbTrim;
        // Otherwise omit heartbeatUrl so the backend preserves the encrypted URL.
      } else if (form.heartbeatUrl !== undefined) {
        payload.heartbeatUrl = hbTrim;
      }
      return api.putSchedule(databaseId, payload);
    },
    onSuccess: (saved) => {
      qc.setQueryData(["schedule", databaseId], saved);
      qc.invalidateQueries({ queryKey: ["overview"] });
      toast("ok", t("schedule.toast.saved", { name }));
      onDone();
    },
  });

  const cron = v.cronExpr.trim();
  const tzTrim = v.cronTz.trim();
  const periodNum = parseHours(v.heartbeatPeriodHours);
  const errors = {
    cronExpr:
      cron !== "" && !cron.startsWith("@") && cron.split(/\s+/).length !== 5
        ? t("schedule.error.cron")
        : null,
    cronTz:
      tzTrim === "" || validTimezone(tzTrim) ? null : t("schedule.error.tz"),
    maxAgeHours: hoursError(v.maxAgeHours),
    heartbeatUrl:
      hbIsUrl && (!isHttpUrl(hbTrim) || hbTrim.includes("/***"))
        ? t("schedule.error.hbUrl")
        : null,
    heartbeatPeriodHours:
      hoursError(v.heartbeatPeriodHours) ??
      (hbWillBeActive && periodNum <= 0 ? t("schedule.error.period") : null),
    heartbeatGraceHours: hoursError(v.heartbeatGraceHours),
  };
  const visible = shown(errors, submitted);

  function onSubmit(e: FormEvent) {
    e.preventDefault();
    setSubmitted(true);
    if (hasErrors(errors)) return;
    save.mutate();
  }

  const id = (field: string) => `${field}-${databaseId}`;

  if (existing.isPending) {
    return (
      <div className="subpanel">
        <p className="muted">
          <Spinner /> {t("schedule.loading")}
        </p>
      </div>
    );
  }
  if (existing.isError && !existing.data) {
    return (
      <div className="subpanel">
        <InlineMessage>
          {t("schedule.unavailable", { msg: errorMessage(existing.error) })}
        </InlineMessage>
        <div className="form-actions">
          <Button size="sm" onClick={() => existing.refetch()}>
            {t("common.retry")}
          </Button>
          <Button variant="ghost" size="sm" onClick={onDone}>
            {t("common.close")}
          </Button>
        </div>
      </div>
    );
  }

  return (
    <form
      className="subpanel form"
      onSubmit={onSubmit}
      noValidate
      aria-label={t("schedule.aria", { name })}
    >
      <div className="subpanel-head">
        <h3>{t("schedule.title")}</h3>
        <p className="muted">
          {t("schedule.lastScheduled")}{" "}
          {cur?.lastScheduledAt ? (
            <RelativeTime at={cur.lastScheduledAt} />
          ) : (
            t("common.never")
          )}{" "}
          · {t("schedule.lastHeartbeat")}{" "}
          {cur?.lastHeartbeatAt ? (
            <RelativeTime at={cur.lastHeartbeatAt} />
          ) : (
            t("common.never")
          )}
        </p>
      </div>

      <div className="form-grid form-grid-3">
        <Field
          label={t("schedule.field.cron")}
          htmlFor={id("cron")}
          error={visible.cronExpr}
          hint={t("schedule.hint.cron")}
        >
          <input
            {...control(id("cron"), visible.cronExpr, true)}
            className="mono"
            placeholder="0 3 * * *"
            value={v.cronExpr}
            spellCheck={false}
            onChange={(e) =>
              setForm((f) => ({ ...f, cronExpr: e.target.value }))
            }
          />
        </Field>
        <Field
          label={t("schedule.field.tz")}
          htmlFor={id("tz")}
          error={visible.cronTz}
        >
          <input
            {...control(id("tz"), visible.cronTz)}
            list={id("tz-list")}
            placeholder="UTC"
            value={v.cronTz}
            spellCheck={false}
            onChange={(e) => setForm((f) => ({ ...f, cronTz: e.target.value }))}
          />
          <datalist id={id("tz-list")}>
            {TIMEZONES.map((tz) => (
              <option key={tz} value={tz} />
            ))}
          </datalist>
        </Field>
        <Field
          label={t("schedule.field.maxAge")}
          htmlFor={id("maxage")}
          error={visible.maxAgeHours}
          hint={t("schedule.hint.maxAge")}
        >
          <input
            {...control(id("maxage"), visible.maxAgeHours, true)}
            className="num"
            type="number"
            min={0}
            max={MAX_HOURS}
            value={v.maxAgeHours}
            onChange={(e) =>
              setForm((f) => ({ ...f, maxAgeHours: e.target.value }))
            }
          />
        </Field>
        <Field
          label={t("schedule.field.hbUrl")}
          htmlFor={id("hb")}
          error={visible.heartbeatUrl}
          hint={
            hasStoredHb
              ? v.heartbeatClear
                ? t("schedule.hbClearing")
                : t("schedule.hbStored", { url: curHb })
              : t("schedule.hint.hbUrl")
          }
        >
          <div className="input-affix">
            <input
              {...control(id("hb"), visible.heartbeatUrl, true)}
              className="mono"
              placeholder={hasStoredHb ? curHb : "https://hc-ping.com/…"}
              value={v.heartbeatUrl}
              readOnly={hasStoredHb && v.heartbeatClear}
              aria-disabled={hasStoredHb && v.heartbeatClear ? true : undefined}
              spellCheck={false}
              onChange={(e) =>
                setForm((f) => ({
                  ...f,
                  heartbeatUrl: e.target.value,
                  heartbeatClear: false,
                }))
              }
            />
            {hasStoredHb && (
              <Button
                variant="ghost"
                size="sm"
                aria-describedby={`${id("hb")}-msg`}
                onClick={() =>
                  setForm((f) => ({
                    ...f,
                    heartbeatClear: !v.heartbeatClear,
                    heartbeatUrl: "",
                  }))
                }
              >
                {v.heartbeatClear
                  ? t("schedule.hbKeep")
                  : t("schedule.hbClear")}
              </Button>
            )}
          </div>
        </Field>
        <Field
          label={t("schedule.field.period")}
          htmlFor={id("hbp")}
          error={visible.heartbeatPeriodHours}
        >
          <input
            {...control(id("hbp"), visible.heartbeatPeriodHours)}
            className="num"
            type="number"
            min={0}
            max={MAX_HOURS}
            value={v.heartbeatPeriodHours}
            onChange={(e) =>
              setForm((f) => ({ ...f, heartbeatPeriodHours: e.target.value }))
            }
          />
        </Field>
        <Field
          label={t("schedule.field.grace")}
          htmlFor={id("hbg")}
          error={visible.heartbeatGraceHours}
        >
          <input
            {...control(id("hbg"), visible.heartbeatGraceHours)}
            className="num"
            type="number"
            min={0}
            max={MAX_HOURS}
            value={v.heartbeatGraceHours}
            onChange={(e) =>
              setForm((f) => ({ ...f, heartbeatGraceHours: e.target.value }))
            }
          />
        </Field>
      </div>

      <label className="switch">
        <input
          type="checkbox"
          role="switch"
          checked={v.paused}
          onChange={(e) =>
            setForm((f) => ({ ...f, paused: e.target.checked }))
          }
        />
        <span className="switch-track" aria-hidden />
        <span>
          {t("schedule.pause")}
          <span className="muted switch-note">{t("schedule.pauseNote")}</span>
        </span>
      </label>

      {save.isError && (
        <InlineMessage>{errorMessage(save.error)}</InlineMessage>
      )}
      <div className="form-actions">
        <Button type="submit" variant="primary" loading={save.isPending}>
          {save.isPending ? t("common.saving") : t("common.save")}
        </Button>
        <Button variant="ghost" onClick={onDone} disabled={save.isPending}>
          {t("common.cancel")}
        </Button>
      </div>
    </form>
  );
}
