import { useQuery } from "@tanstack/react-query";
import { AlertTriangle, CheckCircle2, Info, XCircle } from "lucide-react";
import { api } from "../api/client";
import { useI18n } from "../i18n";
import { errorMessage } from "../lib/format";
import { Badge } from "./ui/Badge";
import { InlineMessage } from "./ui/InlineMessage";
import { Spinner } from "./ui/Spinner";

interface Props {
  id?: string;
  taskId: number;
}

export function VerifyReportDrawer({ id, taskId }: Props) {
  const { t, lang } = useI18n();
  const report = useQuery({
    queryKey: ["verify-report", taskId],
    queryFn: ({ signal }) => api.getTaskVerifyReport(taskId, { signal }),
    staleTime: Infinity,
  });

  const fmt = (n: number) => n.toLocaleString(lang);

  const expectLabel = (v: string) => {
    switch (v) {
      case "truthy":
        return t("verifyReport.expect.truthy");
      case "non_empty":
        return t("verifyReport.expect.nonEmpty");
      case "zero_rows":
        return t("verifyReport.expect.zeroRows");
      default:
        return v;
    }
  };

  const countModeLabel = (v: string) => {
    switch (v) {
      case "exact":
        return t("verifyReport.countMode.exact");
      case "stat_ins":
        return t("verifyReport.countMode.statIns");
      case "exists_nonzero":
        return t("verifyReport.countMode.existsNonzero");
      default:
        return v;
    }
  };

  if (report.isPending) {
    return (
      <div id={id} className="trow-extra verify-report">
        <span className="muted">
          <Spinner size={12} /> {t("verifyReport.loading")}
        </span>
      </div>
    );
  }

  if (report.isError || !report.data) {
    return (
      <div id={id} className="trow-extra verify-report">
        <InlineMessage>
          {t("verifyReport.error", { msg: errorMessage(report.error) })}
        </InlineMessage>
      </div>
    );
  }

  const r = report.data;
  const o = r.objects;
  const rows = r.rows;
  const missing = r.missingObjects ?? [];
  const badIdx = r.invalidIndexes ?? [];
  const emptyViolations = rows.emptyViolations ?? [];
  const tables = r.tables ?? [];
  const sqlChecks = r.sqlChecks ?? [];
  const warnings = r.warnings ?? [];
  const preloaded = r.preloadedLibraries ?? [];
  const checksSkipped = r.checksSkipped ?? [];
  const excludedDataTables = r.excludedDataTables ?? [];
  const totalPhysicalTables =
    rows.exactCountedTables + rows.statCountedTables || o.tablesRestored;

  return (
    <div id={id} className="trow-extra verify-report">
      {(r.verifierMode ||
        preloaded.length > 0 ||
        r.timescaledbHooks ||
        checksSkipped.length > 0 ||
        excludedDataTables.length > 0) && (
        <div className="verify-report-meta">
          {r.verifierMode && (
            <Badge tone={r.verifierMode === "external" ? "info" : "neutral"}>
              {r.verifierMode === "external"
                ? t("verifyReport.mode.external")
                : t("verifyReport.mode.embedded")}
            </Badge>
          )}
          {preloaded.length > 0 && (
            <span className="chip mono">
              {t("verifyReport.preloaded", { libs: preloaded.join(", ") })}
            </span>
          )}
          {r.timescaledbHooks && (
            <Badge tone="ok">{t("verifyReport.timescaledbHooks")}</Badge>
          )}
          {checksSkipped.length > 0 && (
            <span className="chip">
              {t("verifyReport.checksSkipped", {
                items: checksSkipped.join(", "),
              })}
            </span>
          )}
          {excludedDataTables.length > 0 && (
            <span className="chip mono">
              {t("verifyReport.excludedDataTables", {
                tables: excludedDataTables.join(", "),
              })}
            </span>
          )}
        </div>
      )}
      <div className="verify-report-grid">
        <div className="verify-metric">
          <span className="verify-metric-label">{t("verifyReport.tables")}</span>
          <span className="verify-metric-val num">
            {r.tocParsed
              ? `${fmt(o.tablesRestored)}/${fmt(o.tablesExpected)}`
              : fmt(o.tablesRestored)}
            {o.partitionedTables > 0
              ? ` (${t("verifyReport.partitioned", { n: fmt(o.partitionedTables) })})`
              : ""}
          </span>
        </div>
        <div className="verify-metric">
          <span className="verify-metric-label">{t("verifyReport.rows")}</span>
          <span className="verify-metric-val num">
            {fmt(rows.totalRestored)}
          </span>
        </div>
        <div className="verify-metric">
          <span className="verify-metric-label">{t("verifyReport.views")}</span>
          <span className="verify-metric-val num">
            {r.tocParsed
              ? `${fmt(o.viewsRestored)}/${fmt(o.viewsExpected)}`
              : fmt(o.viewsRestored)}
            {o.matviewsRestored > 0 || o.matviewsExpected > 0
              ? ` · MV ${fmt(o.matviewsRestored)}/${fmt(o.matviewsExpected)}`
              : ""}
          </span>
        </div>
        <div className="verify-metric">
          <span className="verify-metric-label">
            {t("verifyReport.indexes")}
          </span>
          <span className="verify-metric-val num">
            {fmt(o.indexesRestored)}
            {o.invalidIndexes > 0 ? (
              <span className="text-danger">
                {" "}
                ({t("verifyReport.invalidCount", { n: fmt(o.invalidIndexes) })})
              </span>
            ) : null}
          </span>
        </div>
        <div className="verify-metric">
          <span className="verify-metric-label">
            {t("verifyReport.routines")}
          </span>
          <span className="verify-metric-val num">
            {r.tocParsed
              ? `${fmt(o.routinesRestored)}/${fmt(o.routinesExpected)}`
              : fmt(o.routinesRestored)}
            {" · "}
            {t("verifyReport.triggersShort", {
              got: fmt(o.triggersRestored),
              want: fmt(o.triggersExpected),
            })}
          </span>
        </div>
        <div className="verify-metric">
          <span className="verify-metric-label">
            {t("verifyReport.extensions")}
          </span>
          <span className="verify-metric-val num">
            {fmt(o.extensionsRestored)}/{fmt(o.extensionsExpected)}
          </span>
        </div>
        {(o.sequencesExpected > 0 || o.sequencesRestored > 0) && (
          <div className="verify-metric">
            <span className="verify-metric-label">
              {t("verifyReport.sequences")}
            </span>
            <span className="verify-metric-val num">
              {r.tocParsed
                ? `${fmt(o.sequencesRestored)}/${fmt(o.sequencesExpected)}`
                : fmt(o.sequencesRestored)}
            </span>
          </div>
        )}
        {(o.foreignTablesExpected > 0 || o.foreignTablesRestored > 0) && (
          <div className="verify-metric">
            <span className="verify-metric-label">
              {t("verifyReport.foreignTables")}
            </span>
            <span className="verify-metric-val num">
              {r.tocParsed
                ? `${fmt(o.foreignTablesRestored)}/${fmt(o.foreignTablesExpected)}`
                : fmt(o.foreignTablesRestored)}
            </span>
          </div>
        )}
        {(o.largeObjectsExpected > 0 || o.largeObjectsRestored > 0) && (
          <div className="verify-metric">
            <span className="verify-metric-label">
              {t("verifyReport.largeObjects")}
            </span>
            <span className="verify-metric-val num">
              {r.tocParsed
                ? `${fmt(o.largeObjectsRestored)}/${fmt(o.largeObjectsExpected)}`
                : fmt(o.largeObjectsRestored)}
            </span>
          </div>
        )}
      </div>

      {missing.length > 0 && (
        <div className="verify-alert verify-alert-danger">
          <AlertTriangle size={13} aria-hidden />
          <div>
            <strong>{t("verifyReport.missingObjects")}</strong>:{" "}
            <span className="mono">{missing.join(", ")}</span>
          </div>
        </div>
      )}

      {badIdx.length > 0 && (
        <div className="verify-alert verify-alert-danger">
          <AlertTriangle size={13} aria-hidden />
          <div>
            <strong>{t("verifyReport.invalidIndexes")}</strong>:{" "}
            <span className="mono">{badIdx.join(", ")}</span>
          </div>
        </div>
      )}

      {emptyViolations.length > 0 && (
        <div className="verify-alert verify-alert-danger">
          <AlertTriangle size={13} aria-hidden />
          <div>
            <strong>{t("verifyReport.emptyViolations")}</strong>:{" "}
            <span className="mono">{emptyViolations.join("; ")}</span>
          </div>
        </div>
      )}

      {warnings.length > 0 && (
        <div className="verify-alert verify-alert-info">
          <Info size={13} aria-hidden />
          <div>
            <strong>{t("verifyReport.warnings")}</strong>:{" "}
            {warnings.join(" · ")}
          </div>
        </div>
      )}

      {sqlChecks.length > 0 && (
        <div className="verify-section">
          <h5 className="verify-section-title">
            {t("verifyReport.sqlChecksTitle")}
          </h5>
          <div className="verify-sql-list">
            {sqlChecks.map((sc, i) => (
              <div key={`${sc.name}-${i}`} className="verify-sql-item">
                {sc.passed ? (
                  <Badge tone="ok" icon={CheckCircle2}>
                    {t("verifyReport.pass")}
                  </Badge>
                ) : (
                  <Badge tone="danger" icon={XCircle}>
                    {t("verifyReport.fail")}
                  </Badge>
                )}
                <span className="verify-sql-name">{sc.name}</span>
                <span className="chip">{expectLabel(sc.expect)}</span>
                <span className="muted num">{fmt(sc.durationMs)}ms</span>
                <code
                  className={
                    sc.passed
                      ? "muted mono verify-sql-detail"
                      : "text-danger mono verify-sql-detail"
                  }
                >
                  {sc.error ? sc.error : sc.detail}
                </code>
              </div>
            ))}
          </div>
        </div>
      )}

      {tables.length > 0 && (
        <div className="verify-section">
          <h5 className="verify-section-title">
            {t("verifyReport.tablesTitle")}
            {r.tablesTruncated ? (
              <span className="muted">
                {" "}
                (
                {t("verifyReport.tablesTruncated", {
                  n: fmt(tables.length),
                  total: fmt(totalPhysicalTables),
                })}
                )
              </span>
            ) : null}
          </h5>
          <div className="verify-table-wrap">
            <table className="verify-mini-table">
              <thead>
                <tr>
                  <th>{t("verifyReport.col.table")}</th>
                  <th className="cell-right">
                    {t("verifyReport.col.sourceEst")}
                  </th>
                  <th className="cell-right">
                    {t("verifyReport.col.restoredRows")}
                  </th>
                  <th>{t("verifyReport.col.mode")}</th>
                  <th>{t("verifyReport.col.status")}</th>
                </tr>
              </thead>
              <tbody>
                {tables.map((tb) => (
                  <tr
                    key={`${tb.schema}.${tb.name}`}
                    className={
                      tb.status === "empty_violation" ? "verify-row-danger" : ""
                    }
                  >
                    <td className="mono">
                      {tb.schema}.{tb.name}
                    </td>
                    <td className="cell-right num muted">
                      {tb.sourceEstRows !== undefined
                        ? fmt(tb.sourceEstRows)
                        : "—"}
                    </td>
                    <td className="cell-right num">{fmt(tb.restoredRows)}</td>
                    <td>
                      <span className="chip">
                        {countModeLabel(tb.countMode)}
                      </span>
                    </td>
                    <td>
                      {tb.status === "empty_violation" ? (
                        <Badge tone="danger">
                          {t("verifyReport.status.emptyViolation")}
                        </Badge>
                      ) : tb.status === "data_excluded" ? (
                        <Badge tone="neutral">
                          {t("verifyReport.status.dataExcluded")}
                        </Badge>
                      ) : (
                        <Badge tone="ok">{t("verifyReport.status.passed")}</Badge>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </div>
      )}
    </div>
  );
}
