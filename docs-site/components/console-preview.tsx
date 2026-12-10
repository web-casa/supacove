"use client";

import { useEffect, useRef, useState } from "react";
import {
  CheckCircle2,
  Download,
  HardDrive,
  HeartPulse,
  KeyRound,
  Play,
  PlugZap,
  Send,
  ShieldCheck,
  Terminal,
} from "lucide-react";
import { Mark } from "@/components/logo";

export interface ConsoleTab {
  readonly id: "overview" | "backups" | "storage" | "notifications";
  readonly label: string;
  readonly caption: string;
  readonly url: string;
}

type Lang = "zh" | "en";
type BackupStage = "idle" | "dump" | "encrypt" | "upload" | "verify" | "done";

interface DbItem {
  readonly id: string;
  readonly name: string;
  readonly platform: string;
  readonly env: string;
  readonly pg: string;
  readonly cron: string;
  readonly size: string;
  readonly ago: { zh: string; en: string };
  readonly dest: string;
  readonly hb: string;
}

const DEMO_DBS: readonly DbItem[] = [
  {
    id: "saas-prod",
    name: "saas-prod",
    platform: "supabase",
    env: "production",
    pg: "PG 17.6",
    cron: "0 2 * * *",
    size: "18.4 MiB",
    ago: { zh: "12 分钟前", en: "12m ago" },
    dest: "pgsty-silo-offsite",
    hb: "https://hc-ping.com/***",
  },
  {
    id: "analytics-dw",
    name: "analytics-dw",
    platform: "neon",
    env: "production",
    pg: "PG 17.4",
    cron: "0 */6 * * *",
    size: "46.2 MiB",
    ago: { zh: "38 分钟前", en: "38m ago" },
    dest: "pgsty-silo-offsite",
    hb: "https://hc-ping.com/***",
  },
  {
    id: "staging-app",
    name: "staging-app",
    platform: "generic",
    env: "staging",
    pg: "PG 18.2",
    cron: "0 4 * * 0",
    size: "6.1 MiB",
    ago: { zh: "2 小时前", en: "2h ago" },
    dest: "cf-r2-archive",
    hb: "—",
  },
];

const COPY = {
  zh: {
    nav: {
      overview: "总览",
      backups: "备份",
      storage: "存储",
      notifications: "通知",
    },
    pqcPill: "ML-KEM-768 + X25519",
    hint: "可交互预览 · 试试点击「立即备份」「测试连通」「恢复套件」或「发送测试」",
    kpi: [
      { label: "已保护数据库", value: "3 / 3", sub: "100% 在 SLA 内", tone: "ok" as const },
      { label: "最近 24 小时", value: "3 成功", sub: "0 失败 · 0 中断", tone: "neutral" as const },
      { label: "嵌入式恢复验证", value: "3 / 3", sub: "PG 18 全部通过", tone: "signal" as const },
      { label: "暂存占用", value: "70.7 MiB", sub: "配额上限 20 GiB", tone: "neutral" as const },
    ],
    dbCols: ["数据库", "定时计划", "最近备份", "验证状态", "操作"],
    verified: "已验证",
    backupNow: "立即备份",
    justNow: "刚刚",
    stages: {
      dump: "pg_dump 导出中…",
      encrypt: "age 后量子加密…",
      upload: "上传 Silo & 校验…",
      verify: "PG 18 恢复验证…",
      done: "已完成 · 已验证",
    },
    detailDest: "远端目标",
    detailCipher: "加密公钥",
    detailHb: "心跳监控",
    backupsTitle: "最近备份记录",
    backupsFilter: "仅显示已验证 (3)",
    downloadAge: "密文 .age",
    kitBtn: "恢复套件",
    kitTitle: "离线恢复套件 manifest.json + restore.sh（不依赖本实例）",
    storageTitle: "S3 兼容存储目的地",
    testBtn: "测试连通",
    testing: "探活中…",
    testOk: "写入 / 读取 / 删除 探活通过 · 24 ms",
    retention1: "保留 14 份 · 30 天",
    retention2: "保留 30 份 · 90 天",
    pqcCardTitle: "当前激活的 age 公钥（实例不存私钥）",
    pqcCardNote: "新备份默认采用 ML-KEM-768 + X25519 混合后量子加密；历史 X25519 密文保持 100% 兼容。",
    whTitle: "Webhook 告警目标（URL 静态加密并脱敏展示）",
    sendTest: "发送测试",
    sending: "投递中…",
    whOk: "测试事件已送达 · HTTP 200 OK · 31 ms",
    hbTitle: "死人开关心跳（Dead-man's switch）",
    hbDesc: "仅当备份与上传真正成功时才发送 ping；实例宕机或网络中断时，外部监控平台在宽限期后立即告警。",
    hbLast: "上次成功 ping：12 分钟前",
  },
  en: {
    nav: {
      overview: "Overview",
      backups: "Backups",
      storage: "Storage",
      notifications: "Notifications",
    },
    pqcPill: "ML-KEM-768 + X25519",
    hint: "Interactive preview · try clicking Back up, Recovery kit, Test, or Send test",
    kpi: [
      { label: "Protected DBs", value: "3 / 3", sub: "100% within SLA", tone: "ok" as const },
      { label: "Last 24 hours", value: "3 ok", sub: "0 failed · 0 interrupted", tone: "neutral" as const },
      { label: "Restore verification", value: "3 / 3", sub: "PG 18 all passed", tone: "signal" as const },
      { label: "Staging usage", value: "70.7 MiB", sub: "20 GiB cap", tone: "neutral" as const },
    ],
    dbCols: ["Database", "Schedule", "Last backup", "Verification", "Action"],
    verified: "verified",
    backupNow: "Back up",
    justNow: "just now",
    stages: {
      dump: "pg_dump streaming…",
      encrypt: "age PQC encrypting…",
      upload: "uploading & verifying…",
      verify: "PG 18 restore check…",
      done: "done · verified",
    },
    detailDest: "Destination",
    detailCipher: "Recipient",
    detailHb: "Heartbeat",
    backupsTitle: "Recent backups",
    backupsFilter: "Verified only (3)",
    downloadAge: "Ciphertext .age",
    kitBtn: "Recovery kit",
    kitTitle: "Standalone recovery kit: manifest.json + restore.sh (no SupaCove needed)",
    storageTitle: "S3-compatible destinations",
    testBtn: "Test",
    testing: "Probing…",
    testOk: "Write / read / delete probe passed · 24 ms",
    retention1: "Keep 14 · 30 days",
    retention2: "Keep 30 · 90 days",
    pqcCardTitle: "Active age recipient (private key stays offline)",
    pqcCardNote: "New backups default to ML-KEM-768 + X25519 hybrid PQC; legacy X25519 archives stay 100% restorable.",
    whTitle: "Webhook targets (URLs encrypted at rest and masked)",
    sendTest: "Send test",
    sending: "Sending…",
    whOk: "Test event delivered · HTTP 200 OK · 31 ms",
    hbTitle: "Dead-man's switch heartbeats",
    hbDesc: "Pings only fire after dump, encryption and upload succeed; if the host goes dark, your monitor alerts after grace.",
    hbLast: "Last successful ping: 12m ago",
  },
} as const;

/** Interactive HTML/CSS/React recreation of the embedded SupaCove web console. */
export function ConsolePreview({
  lang,
  tabs,
}: {
  lang: Lang;
  tabs: readonly ConsoleTab[];
}) {
  const [active, setActive] = useState(0);
  const [selectedDb, setSelectedDb] = useState<string>("saas-prod");
  const [runState, setRunState] = useState<Record<string, BackupStage>>({});
  const [kitOpen, setKitOpen] = useState<string | null>("saas-prod");
  const [destTested, setDestTested] = useState<Record<string, "idle" | "busy" | "ok">>({});
  const [hookTested, setHookTested] = useState<Record<string, "idle" | "busy" | "ok">>({});
  const timersRef = useRef<number[]>([]);

  useEffect(() => {
    const timers = timersRef.current;
    return () => {
      for (const id of timers) window.clearTimeout(id);
    };
  }, []);

  const current = tabs[active] ?? tabs[0];
  const c = COPY[lang] ?? COPY.en;

  function schedule(fn: () => void, ms: number) {
    const id = window.setTimeout(fn, ms);
    timersRef.current.push(id);
  }

  function triggerBackup(dbId: string) {
    const cur = runState[dbId];
    if (cur && cur !== "idle" && cur !== "done") return;
    setSelectedDb(dbId);
    setRunState((s) => ({ ...s, [dbId]: "dump" }));
    schedule(() => setRunState((s) => ({ ...s, [dbId]: "encrypt" })), 520);
    schedule(() => setRunState((s) => ({ ...s, [dbId]: "upload" })), 1040);
    schedule(() => setRunState((s) => ({ ...s, [dbId]: "verify" })), 1560);
    schedule(() => setRunState((s) => ({ ...s, [dbId]: "done" })), 2150);
  }

  function triggerDestTest(id: string) {
    setDestTested((s) => ({ ...s, [id]: "busy" }));
    schedule(() => setDestTested((s) => ({ ...s, [id]: "ok" })), 480);
  }

  function triggerHookTest(id: string) {
    setHookTested((s) => ({ ...s, [id]: "busy" }));
    schedule(() => setHookTested((s) => ({ ...s, [id]: "ok" })), 460);
  }

  const activeDb = DEMO_DBS.find((d) => d.id === selectedDb) ?? DEMO_DBS[0];
  const extraSuccess = Object.values(runState).filter((s) => s === "done").length;

  return (
    <div className="cp-wrap lp-reveal">
      <div className="cp-head-controls">
        <div className="cp-tabs" role="tablist">
          {tabs.map((tab, i) => (
            <button
              key={tab.id}
              type="button"
              role="tab"
              aria-selected={i === active}
              className="cp-tab"
              data-active={i === active || undefined}
              onClick={() => setActive(i)}
            >
              <span className="cp-tab-num">0{i + 1}</span>
              <span>{tab.label}</span>
            </button>
          ))}
        </div>
        <span className="cp-hint">{c.hint}</span>
      </div>

      <figure className="sb-shot cp-stage">
        <div className="sb-shot-frame cp-browser">
          <div className="sb-shot-bar">
            <span className="sb-shot-dots" aria-hidden>
              <i />
              <i />
              <i />
            </span>
            <span className="sb-shot-url">{current.url}</span>
            <span className="cp-browser-pill">
              <KeyRound size={12} aria-hidden />
              {c.pqcPill}
            </span>
          </div>

          <div className="cp-app">
            <div className="cp-topbar">
              <div className="cp-brand">
                <Mark size={18} />
                <b>SupaCove</b>
                <span className="cp-ver">v0.3.0</span>
              </div>
              <nav className="cp-nav" aria-label="Console preview navigation">
                {tabs.map((tab, i) => (
                  <button
                    key={tab.id}
                    type="button"
                    className="cp-nav-btn"
                    data-active={i === active || undefined}
                    onClick={() => setActive(i)}
                  >
                    {c.nav[tab.id]}
                  </button>
                ))}
              </nav>
              <div className="cp-user">
                <span className="cp-dot-live" aria-hidden />
                <span>admin</span>
              </div>
            </div>

            {current.id === "overview" && (
              <div className="cp-body">
                <div className="cp-kpis">
                  {c.kpi.map((k, idx) => {
                    const value =
                      idx === 1 && extraSuccess > 0
                        ? lang === "zh"
                          ? `${3 + extraSuccess} 成功`
                          : `${3 + extraSuccess} ok`
                        : k.value;
                    return (
                      <div key={k.label} className="cp-kpi" data-tone={k.tone}>
                        <span className="cp-kpi-label">{k.label}</span>
                        <strong className="cp-kpi-val">{value}</strong>
                        <span className="cp-kpi-sub">{k.sub}</span>
                      </div>
                    );
                  })}
                </div>

                <div className="cp-panel">
                  <div className="cp-table-head">
                    {c.dbCols.map((col) => (
                      <span key={col}>{col}</span>
                    ))}
                  </div>
                  <div className="cp-rows">
                    {DEMO_DBS.map((db) => {
                      const stage = runState[db.id] ?? "idle";
                      const running = stage !== "idle" && stage !== "done";
                      const isSel = db.id === activeDb.id;
                      return (
                        <div
                          key={db.id}
                          className="cp-row"
                          data-selected={isSel || undefined}
                          onClick={() => setSelectedDb(db.id)}
                        >
                          <div className="cp-cell-main">
                            <span className="cp-status-dot" aria-hidden />
                            <b>{db.name}</b>
                            <span className="cp-chip">{db.platform}</span>
                            <span className="cp-chip cp-chip-soft">{db.pg}</span>
                          </div>
                          <div className="cp-mono">{db.cron}</div>
                          <div className="cp-mono cp-muted">
                            {stage === "done" ? c.justNow : db.ago[lang]} · {db.size}
                          </div>
                          <div>
                            {running ? (
                              <span className="cp-badge cp-badge-run">{c.stages[stage]}</span>
                            ) : (
                              <span className="cp-badge cp-badge-ok">
                                <ShieldCheck size={12} aria-hidden />
                                {stage === "done" ? c.stages.done : c.verified}
                              </span>
                            )}
                          </div>
                          <div className="cp-cell-act">
                            <button
                              type="button"
                              className="cp-act-btn"
                              disabled={running}
                              onClick={(e) => {
                                e.stopPropagation();
                                triggerBackup(db.id);
                              }}
                            >
                              <Play size={11} aria-hidden />
                              {c.backupNow}
                            </button>
                          </div>
                        </div>
                      );
                    })}
                  </div>

                  <div className="cp-detail-bar">
                    <span>
                      <em>{c.detailDest}</em>
                      <code>{activeDb.dest}</code>
                    </span>
                    <span>
                      <em>{c.detailCipher}</em>
                      <code>age1pq19x7k…4m2q</code>
                    </span>
                    <span>
                      <em>{c.detailHb}</em>
                      <code>{activeDb.hb}</code>
                    </span>
                  </div>
                </div>
              </div>
            )}

            {current.id === "backups" && (
              <div className="cp-body">
                <div className="cp-subhead">
                  <strong>{c.backupsTitle}</strong>
                  <span className="cp-badge cp-badge-ok">
                    <CheckCircle2 size={12} aria-hidden />
                    {c.backupsFilter}
                  </span>
                </div>
                <div className="cp-panel">
                  <div className="cp-rows">
                    {DEMO_DBS.map((db, idx) => {
                      const open = kitOpen === db.id;
                      const backupId = `bk_20261210_0${idx + 1}a9`;
                      return (
                        <div key={db.id} className="cp-backup-group">
                          <div className="cp-row cp-row-backup">
                            <div className="cp-cell-main">
                              <span className="cp-status-dot" aria-hidden />
                              <b>{db.name}</b>
                              <span className="cp-mono cp-muted">{backupId}</span>
                            </div>
                            <div className="cp-mono cp-muted">{db.size}</div>
                            <div>
                              <span className="cp-chip cp-chip-pqc">ML-KEM-768</span>
                            </div>
                            <div>
                              <span className="cp-badge cp-badge-ok">
                                <ShieldCheck size={12} aria-hidden />
                                {c.verified} · PG 18
                              </span>
                            </div>
                            <div className="cp-cell-act">
                              <span className="cp-ghost-pill">
                                <Download size={11} aria-hidden />
                                {c.downloadAge}
                              </span>
                              <button
                                type="button"
                                className="cp-act-btn"
                                data-active={open || undefined}
                                onClick={() => setKitOpen(open ? null : db.id)}
                              >
                                <Terminal size={11} aria-hidden />
                                {c.kitBtn}
                              </button>
                            </div>
                          </div>
                          {open && (
                            <div className="cp-kit-drawer">
                              <div className="cp-kit-title">{c.kitTitle}</div>
                              <pre className="cp-kit-code">
                                <code>{`# manifest.json → algorithm: "hybrid" (age >= 1.3.0), sha256 verified
tar -xzf ${db.name}-recovery-kit.tar.gz && cd ${db.name}-recovery-kit
sh restore.sh --target "$TARGET_POSTGRES_URL" --identity ~/identity.txt`}</code>
                              </pre>
                            </div>
                          )}
                        </div>
                      );
                    })}
                  </div>
                </div>
              </div>
            )}

            {current.id === "storage" && (
              <div className="cp-body">
                <div className="cp-subhead">
                  <strong>{c.storageTitle}</strong>
                </div>
                <div className="cp-card-grid">
                  {[
                    {
                      id: "silo",
                      name: "pgsty-silo-offsite",
                      kind: "PGSTY Silo · S3",
                      bucket: "supacove-backups/prod/",
                      endpoint: "https://silo.internal:9000",
                      keep: c.retention1,
                      dbs: ["saas-prod", "analytics-dw"],
                    },
                    {
                      id: "r2",
                      name: "cf-r2-archive",
                      kind: "Cloudflare R2",
                      bucket: "offsite-pg-vault/staging/",
                      endpoint: "https://<acct>.r2.cloudflarestorage.com",
                      keep: c.retention2,
                      dbs: ["staging-app"],
                    },
                  ].map((d) => {
                    const st = destTested[d.id] ?? "idle";
                    return (
                      <div key={d.id} className="cp-dest-card">
                        <div className="cp-dest-top">
                          <div className="cp-cell-main">
                            <HardDrive size={14} className="cp-icon-sig" aria-hidden />
                            <b>{d.name}</b>
                            <span className="cp-chip">{d.kind}</span>
                          </div>
                          <button
                            type="button"
                            className="cp-act-btn"
                            disabled={st === "busy"}
                            onClick={() => triggerDestTest(d.id)}
                          >
                            <PlugZap size={11} aria-hidden />
                            {st === "busy" ? c.testing : c.testBtn}
                          </button>
                        </div>
                        <div className="cp-dest-meta">
                          <code>{d.bucket}</code>
                          <span className="cp-muted">{d.endpoint}</span>
                        </div>
                        <div className="cp-dest-foot">
                          <span className="cp-muted">{d.keep}</span>
                          <span className="cp-dest-dbs">
                            {d.dbs.map((n) => (
                              <span key={n} className="cp-chip cp-chip-soft">
                                {n}
                              </span>
                            ))}
                          </span>
                        </div>
                        {st === "ok" && (
                          <div className="cp-inline-ok">
                            <CheckCircle2 size={13} aria-hidden />
                            {c.testOk}
                          </div>
                        )}
                      </div>
                    );
                  })}
                </div>

                <div className="cp-pqc-banner">
                  <div className="cp-cell-main">
                    <KeyRound size={15} className="cp-icon-sig" aria-hidden />
                    <b>{c.pqcCardTitle}</b>
                  </div>
                  <code className="cp-pqc-key">
                    age1pq19x7k8v2q4p0w5r6t3y8u1i9o2p7a4s6d8f0g2h4j6k8l0z2x4c6v8b0n2m4q
                  </code>
                  <p>{c.pqcCardNote}</p>
                </div>
              </div>
            )}

            {current.id === "notifications" && (
              <div className="cp-body">
                <div className="cp-subhead">
                  <strong>{c.whTitle}</strong>
                </div>
                <div className="cp-panel">
                  <div className="cp-rows">
                    {[
                      {
                        id: "ops",
                        name: "ops-alerts",
                        url: "https://hooks.slack.com/***",
                        events: ["backup_failed", "verification_failed"],
                      },
                      {
                        id: "sla",
                        name: "sla-expiry-watch",
                        url: "https://discord.com/***",
                        events: ["backup_expired"],
                      },
                    ].map((h) => {
                      const st = hookTested[h.id] ?? "idle";
                      return (
                        <div key={h.id} className="cp-backup-group">
                          <div className="cp-row cp-row-hook">
                            <div className="cp-cell-main">
                              <b>{h.name}</b>
                            </div>
                            <div className="cp-dest-dbs">
                              {h.events.map((ev) => (
                                <span key={ev} className="cp-chip cp-mono">
                                  {ev}
                                </span>
                              ))}
                            </div>
                            <div className="cp-mono cp-muted">{h.url}</div>
                            <div className="cp-cell-act">
                              <button
                                type="button"
                                className="cp-act-btn"
                                disabled={st === "busy"}
                                onClick={() => triggerHookTest(h.id)}
                              >
                                <Send size={11} aria-hidden />
                                {st === "busy" ? c.sending : c.sendTest}
                              </button>
                            </div>
                          </div>
                          {st === "ok" && (
                            <div className="cp-inline-ok cp-inline-ok-row">
                              <CheckCircle2 size={13} aria-hidden />
                              {c.whOk}
                            </div>
                          )}
                        </div>
                      );
                    })}
                  </div>
                </div>

                <div className="cp-pqc-banner">
                  <div className="cp-dest-top">
                    <div className="cp-cell-main">
                      <HeartPulse size={15} className="cp-icon-sig" aria-hidden />
                      <b>{c.hbTitle}</b>
                    </div>
                    <span className="cp-badge cp-badge-ok">{c.hbLast}</span>
                  </div>
                  <p>{c.hbDesc}</p>
                </div>
              </div>
            )}
          </div>
        </div>
        <figcaption className="sb-shot-cap">{current.caption}</figcaption>
      </figure>
    </div>
  );
}
