import { useMutation, useQuery } from "@tanstack/react-query";
import { useState } from "react";
import {
  ChevronDown,
  ChevronUp,
  Cloud,
  CloudUpload,
  Download,
  History,
  KeyRound,
  LifeBuoy,
  Wrench,
} from "lucide-react";
import {
  ApiError,
  artifactDownloadPath,
  globalsDownloadPath,
  kitDownloadPath,
  presignedUrl,
  type Task,
} from "../api/client";
import { useI18n } from "../i18n";
import { errorMessage, humanBytes } from "../lib/format";
import { overviewQuery, tasksQuery } from "../lib/queries";
import { taskStatusMeta, verifyMeta } from "../lib/status";
import { Badge, StatusBadge } from "./ui/Badge";
import { Button, LinkButton } from "./ui/Button";
import { EmptyState } from "./ui/EmptyState";
import { InlineMessage } from "./ui/InlineMessage";
import { Panel } from "./ui/Panel";
import { RelativeTime } from "./ui/RelativeTime";
import { SkeletonRows } from "./ui/Skeleton";
import { VerifyReportDrawer } from "./VerifyReportDrawer";

const PAGE = 10;

function TaskRow({
  task: t,
  databaseName,
}: {
  task: Task;
  databaseName?: string;
}) {
  const { t: tr, lang } = useI18n();
  const [fallbackUrl, setFallbackUrl] = useState<string | null>(null);
  const [reportOpen, setReportOpen] = useState(false);
  // The presigned URL is short-lived, so it is fetched on click, not up front.
  // Open a blank window synchronously during the user gesture so strict popup
  // blockers do not swallow the async redirect; if blocked, expose an inline link.
  // If the backend returns 409 presign_unsupported (e.g. a historical SFTP or
  // WebDAV task after a database switched destinations), seamlessly redirect
  // through the same-origin streaming proxy endpoint instead.
  const bucket = useMutation({
    mutationFn: async () => {
      const win = window.open("", "_blank");
      if (win) win.opener = null;
      try {
        const url = await presignedUrl(t.id);
        return { url, win };
      } catch (err) {
        if (
          err instanceof ApiError &&
          err.status === 409 &&
          err.code === "presign_unsupported"
        ) {
          return { url: artifactDownloadPath(t.id), win };
        }
        win?.close();
        throw err;
      }
    },
    onSuccess: ({ url, win }) => {
      const safe =
        url.startsWith("/api/") ||
        /^https?:\/\//i.test(url);
      if (!safe) {
        win?.close();
        return;
      }
      if (win && !win.closed) {
        setFallbackUrl(null);
        win.location.replace(url);
      } else {
        setFallbackUrl(url);
      }
    },
  });
  // Kit and local ciphertext endpoints stream with Content-Disposition: attachment
  // so large backups stream directly to disk without buffering in browser memory.
  const status = taskStatusMeta(t.status);
  const verify = verifyMeta(t.verifyStatus);
  const committed = t.remoteState === "committed";
  const when = t.finishedAt ?? t.startedAt ?? t.scheduledAt;

  return (
    <div
      className={`trow-group tone-${status.tone}${t.status === "running" ? " trow-running" : ""}`}
      role="rowgroup"
    >
      <div className="trow" role="row">
        <div className="cell cell-main" role="cell">
          <span className="num muted">#{t.id}</span>
          <span className="db-name truncate">
            {databaseName ?? tr("backups.dbFallback", { id: t.databaseId })}
          </span>
          {t.attempt > 1 && (
            <span className="chip">
              {tr("backups.attempt", { n: t.attempt })}
            </span>
          )}
          {t.archiveFormat === "directory_tar" && (
            <span className="chip mono">
              {tr("backups.badge.parallelDir", { n: t.dumpJobs ?? 2 })}
            </span>
          )}
        </div>
        <div className="cell" role="cell">
          <StatusBadge meta={status} />
        </div>
        <div className="cell cell-badges" role="cell">
          {verify && <StatusBadge meta={verify} />}
          {t.hasVerifyReport && (
            <Button
              variant="ghost"
              size="sm"
              icon={reportOpen ? ChevronUp : ChevronDown}
              aria-expanded={reportOpen}
              aria-controls={`verify-report-${t.id}`}
              onClick={() => setReportOpen((o) => !o)}
            >
              {t.verifyRows !== undefined
                ? tr("backups.reportWithRows", {
                    rows: t.verifyRows.toLocaleString(lang),
                  })
                : tr("backups.report")}
            </Button>
          )}
          {committed && (
            <Badge tone="info" icon={Cloud}>
              {tr("backups.badge.remote")}
            </Badge>
          )}
          {t.remoteState === "uploading" && (
            <Badge tone="neutral" icon={CloudUpload}>
              {tr("backups.badge.uploading")}
            </Badge>
          )}
        </div>
        <div className="cell num cell-right" role="cell">
          {humanBytes(t.artifactSize)}
        </div>
        <div className="cell cell-right tip-end" role="cell">
          {when ? <RelativeTime at={when} /> : <span className="muted">—</span>}
        </div>
        <div className="cell cell-actions" role="cell">
          {t.status === "succeeded" && t.hasRecoveryKit && (
            <LinkButton
              variant="ghost"
              size="sm"
              icon={LifeBuoy}
              href={kitDownloadPath(t.id)}
              download={`restore-job${t.id}.sh`}
            >
              {tr("backups.kit")}
            </LinkButton>
          )}
          {t.status === "succeeded" && t.hasGlobals && (
            <LinkButton
              variant="ghost"
              size="sm"
              icon={KeyRound}
              href={globalsDownloadPath(t.id)}
              download={`backup-job${t.id}.globals.sql.age`}
            >
              {tr("backups.globals")}
            </LinkButton>
          )}
          {t.status === "succeeded" && committed && (
            <Button
              variant="ghost"
              size="sm"
              icon={Cloud}
              loading={bucket.isPending}
              onClick={() => bucket.mutate()}
            >
              {tr("backups.bucketDl")}
            </Button>
          )}
          {t.status === "succeeded" &&
            !committed &&
            t.remoteState !== "deleted" && (
              <LinkButton
                variant="ghost"
                size="sm"
                icon={Download}
                href={artifactDownloadPath(t.id)}
                download={
                  t.archiveFormat === "directory_tar"
                    ? `backup-job${t.id}.dir.tar.age`
                    : `backup-job${t.id}.dump.age`
                }
              >
                {tr("backups.download")}
              </LinkButton>
            )}
        </div>
      </div>
      {t.status === "failed" && (t.remediation || t.errorMessage) && (
        <div className="trow-extra remediation">
          <Wrench size={13} aria-hidden />
          <div>
            <span className="remediation-title">
              {tr("backups.howToFix")}
              {t.errorClass ? (
                <span className="chip">{t.errorClass}</span>
              ) : null}
            </span>
            {t.errorMessage && (
              <p className="mono text-danger">{t.errorMessage}</p>
            )}
            {t.remediation && <p>{t.remediation}</p>}
          </div>
        </div>
      )}
      {fallbackUrl && (
        <div className="trow-extra">
          <InlineMessage tone="info">
            <a
              href={fallbackUrl}
              target="_blank"
              rel="noopener noreferrer"
              onClick={() => setFallbackUrl(null)}
            >
              {tr("backups.openLink")}
            </a>
          </InlineMessage>
        </div>
      )}
      {bucket.isError && (
        <div className="trow-extra">
          <InlineMessage>
            {tr("backups.linkError", { msg: errorMessage(bucket.error) })}
          </InlineMessage>
        </div>
      )}
      {reportOpen && t.hasVerifyReport && (
        <VerifyReportDrawer id={`verify-report-${t.id}`} taskId={t.id} />
      )}
    </div>
  );
}

// Recent tasks with kit/artifact downloads (kit = Phase 5 recovery kit).
export function RecentBackups() {
  const { t } = useI18n();
  const tasks = useQuery(tasksQuery);
  const overview = useQuery(overviewQuery);
  const [showAll, setShowAll] = useState(false);
  const list = tasks.data?.tasks ?? [];
  const names = new Map(
    overview.data?.databases.map((d) => [d.databaseId, d.name]),
  );
  const visible = showAll ? list : list.slice(0, PAGE);

  return (
    <Panel title={t("backups.title")} description={t("backups.desc")}>
      {tasks.isPending && <SkeletonRows rows={4} />}
      {tasks.isError && !tasks.data && (
        <InlineMessage>
          {t("backups.unavailable", { msg: errorMessage(tasks.error) })}
        </InlineMessage>
      )}
      {tasks.data && list.length === 0 && (
        <EmptyState icon={History} title={t("backups.empty.title")}>
          {t("backups.empty.body")}
        </EmptyState>
      )}
      {list.length > 0 && (
        <div
          className="table table-tasks stagger"
          role="table"
          aria-label={t("backups.aria")}
        >
          <div className="thead" role="row">
            <span role="columnheader">{t("backups.col.backup")}</span>
            <span role="columnheader">{t("backups.col.status")}</span>
            <span role="columnheader">{t("backups.col.checks")}</span>
            <span role="columnheader" className="cell-right">
              {t("backups.col.size")}
            </span>
            <span role="columnheader" className="cell-right">
              {t("backups.col.when")}
            </span>
            <span role="columnheader" className="sr-only">
              {t("backups.col.downloads")}
            </span>
          </div>
          {visible.map((task) => (
            <TaskRow
              key={task.id}
              task={task}
              databaseName={names.get(task.databaseId)}
            />
          ))}
        </div>
      )}
      {list.length > PAGE && (
        <div className="panel-foot">
          <Button
            variant="ghost"
            size="sm"
            onClick={() => setShowAll(!showAll)}
          >
            {showAll
              ? t("common.showLatest", { n: PAGE })
              : t("common.showAll", { n: list.length })}
          </Button>
        </div>
      )}
    </Panel>
  );
}
