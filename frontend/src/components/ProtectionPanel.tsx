import { useQuery } from "@tanstack/react-query";
import { useMemo, useState } from "react";
import { DatabaseZap, Plus } from "lucide-react";
import type { Task } from "../api/client";
import { useI18n } from "../i18n";
import { errorMessage } from "../lib/format";
import { overviewQuery, tasksQuery } from "../lib/queries";
import { bySeverity } from "../lib/status";
import { DatabaseRow } from "./DatabaseRow";
import { RegisterDatabase } from "./RegisterDatabase";
import { Button } from "./ui/Button";
import { EmptyState } from "./ui/EmptyState";
import { InlineMessage } from "./ui/InlineMessage";
import { Panel } from "./ui/Panel";
import { SkeletonRows } from "./ui/Skeleton";

// Overview: which databases lack a fresh, verified, successful backup.
export function ProtectionPanel() {
  const { t } = useI18n();
  const overview = useQuery(overviewQuery);
  const tasks = useQuery(tasksQuery);
  const [adding, setAdding] = useState(false);
  const [drawer, setDrawer] = useState<{
    databaseId: number;
    kind: "schedule" | "verifyChecks" | "backupOptions";
  } | null>(null);
  const dbs = overview.data ? bySeverity(overview.data.databases) : [];
  const tasksByDb = useMemo(() => {
    const map = new Map<number, Task[]>();
    for (const task of tasks.data?.tasks ?? []) {
      const list = map.get(task.databaseId);
      if (list) list.push(task);
      else map.set(task.databaseId, [task]);
    }
    return map;
  }, [tasks.data?.tasks]);

  return (
    <Panel
      title={t("panel.protection.title")}
      description={t("panel.protection.desc")}
      actions={
        !adding &&
        dbs.length > 0 && (
          <Button
            variant="primary"
            size="sm"
            icon={Plus}
            onClick={() => setAdding(true)}
          >
            {t("panel.protection.add")}
          </Button>
        )
      }
    >
      {adding && <RegisterDatabase onClose={() => setAdding(false)} />}

      {overview.isPending && <SkeletonRows />}
      {overview.isError && !overview.data && (
        <InlineMessage>
          {t("health.unavailable", { msg: errorMessage(overview.error) })}
        </InlineMessage>
      )}

      {overview.data && dbs.length === 0 && !adding && (
        <EmptyState
          icon={DatabaseZap}
          title={t("panel.protection.empty.title")}
          action={
            <Button
              variant="primary"
              icon={Plus}
              onClick={() => setAdding(true)}
            >
              {t("panel.protection.empty.cta")}
            </Button>
          }
        >
          {t("panel.protection.empty.body")}
        </EmptyState>
      )}

      {dbs.length > 0 && (
        <div
          className="table table-dbs stagger"
          role="table"
          aria-label={t("table.aria.databases")}
        >
          <div className="thead" role="row">
            <span role="columnheader">{t("table.col.database")}</span>
            <span role="columnheader">{t("table.col.protection")}</span>
            <span role="columnheader">{t("table.col.verification")}</span>
            <span role="columnheader">{t("table.col.recentRuns")}</span>
            <span role="columnheader">{t("table.col.lastSuccess")}</span>
            <span role="columnheader" className="sr-only">
              {t("table.col.actions")}
            </span>
          </div>
          {dbs.map((d) => (
            <DatabaseRow
              key={d.databaseId}
              entry={d}
              tasks={tasksByDb.get(d.databaseId) ?? []}
              scheduleOpen={
                drawer?.databaseId === d.databaseId &&
                drawer.kind === "schedule"
              }
              verifyChecksOpen={
                drawer?.databaseId === d.databaseId &&
                drawer.kind === "verifyChecks"
              }
              backupOptionsOpen={
                drawer?.databaseId === d.databaseId &&
                drawer.kind === "backupOptions"
              }
              onToggleSchedule={() =>
                setDrawer(
                  drawer?.databaseId === d.databaseId &&
                    drawer.kind === "schedule"
                    ? null
                    : { databaseId: d.databaseId, kind: "schedule" },
                )
              }
              onToggleVerifyChecks={() =>
                setDrawer(
                  drawer?.databaseId === d.databaseId &&
                    drawer.kind === "verifyChecks"
                    ? null
                    : { databaseId: d.databaseId, kind: "verifyChecks" },
                )
              }
              onToggleBackupOptions={() =>
                setDrawer(
                  drawer?.databaseId === d.databaseId &&
                    drawer.kind === "backupOptions"
                    ? null
                    : { databaseId: d.databaseId, kind: "backupOptions" },
                )
              }
              onCloseDrawer={() => setDrawer(null)}
            />
          ))}
        </div>
      )}
    </Panel>
  );
}
