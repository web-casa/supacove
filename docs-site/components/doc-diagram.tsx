import {
  Activity,
  AlertTriangle,
  ArrowRight,
  Bell,
  Box,
  CheckCircle2,
  Cpu,
  Database,
  FileArchive,
  HardDrive,
  HeartPulse,
  KeyRound,
  Lock,
  Server,
  ShieldCheck,
  Sliders,
  Terminal,
} from "lucide-react";

export type DiagramKind =
  | "pipeline"
  | "runtime-modes"
  | "state-machine"
  | "deadman-switch"
  | "standalone-restore"
  | "env-map"
  | "monitoring-flow";

type Lang = "zh" | "en";

/** Native HTML/SVG technical diagrams for documentation pages (zero raster blur, light/dark native). */
export function DocDiagram({
  kind,
  lang = "zh",
  caption,
}: {
  kind: DiagramKind;
  lang?: Lang;
  caption?: string;
}) {
  const isZh = lang === "zh";

  return (
    <figure className="sb-diag">
      <div className="sb-diag-card">
        {kind === "pipeline" && <PipelineDiagram isZh={isZh} />}
        {kind === "runtime-modes" && <RuntimeModesDiagram isZh={isZh} />}
        {kind === "state-machine" && <StateMachineDiagram isZh={isZh} />}
        {kind === "deadman-switch" && <DeadmanSwitchDiagram isZh={isZh} />}
        {kind === "standalone-restore" && <StandaloneRestoreDiagram isZh={isZh} />}
        {kind === "env-map" && <EnvMapDiagram isZh={isZh} />}
        {kind === "monitoring-flow" && <MonitoringFlowDiagram isZh={isZh} />}
      </div>
      {caption ? <figcaption className="sb-shot-cap">{caption}</figcaption> : null}
    </figure>
  );
}

function PipelineDiagram({ isZh }: { isZh: boolean }) {
  const steps = isZh
    ? [
        { num: "01", title: "导出", sub: "pg_dump --format=custom", detail: "匹配源库大版本（PG 14–19）", icon: Database },
        { num: "02", title: "流式加密", sub: "ML-KEM-768 + X25519", detail: "内存中加密，落盘即密文", icon: Lock },
        { num: "03", title: "原子暂存", sub: ".inprogress → .age", detail: "写完重命名，崩溃可收敛", icon: HardDrive },
        { num: "04", title: "远端上传", sub: "S3 / Silo / R2 / B2", detail: "分片上传 + 读回 SHA-256 校验", icon: Server },
      ]
    : [
        { num: "01", title: "Dump", sub: "pg_dump --format=custom", detail: "Matches server major (PG 14–19)", icon: Database },
        { num: "02", title: "Stream encrypt", sub: "ML-KEM-768 + X25519", detail: "Encrypted in flight; ciphertext on disk", icon: Lock },
        { num: "03", title: "Atomic stage", sub: ".inprogress → .age", detail: "Atomic rename; crash-convergent", icon: HardDrive },
        { num: "04", title: "Remote upload", sub: "S3 / Silo / R2 / B2", detail: "Multipart upload + readback hash", icon: Server },
      ];

  const after = isZh
    ? [
        { num: "05", badge: "可选 · 独立状态", title: "嵌入式 PG 18 恢复验证", desc: "拉起临时 PostgreSQL 18 实例真实解密并 pg_restore，输出 verified / failed / unsupported，绝不覆盖备份结果。" },
        { num: "06", badge: "异步可靠投递", title: "Outbox Webhook 与心跳 Ping", desc: "失败与验证告警经 Outbox 持久重试；仅在备份链完整成功时向外部死人开关发送心跳。" },
      ]
    : [
        { num: "05", badge: "Optional · Independent", title: "Embedded PG 18 restore verify", desc: "Spins up a scratch PostgreSQL 18 instance to decrypt and pg_restore, reporting verified / failed / unsupported without mutating task state." },
        { num: "06", badge: "Async reliable", title: "Outbox webhooks & heartbeat ping", desc: "Failure and verification alerts retry via durable outbox; dead-man's switch pings only fire on real success." },
      ];

  return (
    <div className="sb-diag-inner">
      <div className="sb-diag-kicker">
        <span>{isZh ? "核心备份流水线" : "CORE BACKUP PIPELINE"}</span>
        <code>{isZh ? "任一主链路失败即落为 failed · 绝不伪装成功" : "Any core step error → failed · never faked"}</code>
      </div>
      <div className="sb-diag-flow4">
        {steps.map((s, idx) => {
          const Icon = s.icon;
          return (
            <div key={s.num} className="sb-diag-step-wrap">
              <div className="sb-diag-node">
                <div className="sb-diag-node-top">
                  <span className="sb-diag-num">{s.num}</span>
                  <Icon size={15} className="sb-diag-ico" aria-hidden />
                </div>
                <strong>{s.title}</strong>
                <code>{s.sub}</code>
                <p>{s.detail}</p>
              </div>
              {idx < steps.length - 1 && <ArrowRight size={15} className="sb-diag-arrow" aria-hidden />}
            </div>
          );
        })}
      </div>
      <div className="sb-diag-branch2">
        {after.map((a) => (
          <div key={a.num} className="sb-diag-subcard">
            <div className="sb-diag-node-top">
              <span className="sb-diag-num">{a.num}</span>
              <span className="sb-diag-pill">{a.badge}</span>
            </div>
            <strong>{a.title}</strong>
            <p>{a.desc}</p>
          </div>
        ))}
      </div>
    </div>
  );
}

function RuntimeModesDiagram({ isZh }: { isZh: boolean }) {
  const cards = isZh
    ? [
        {
          icon: Box,
          tag: "推荐 · 生产开箱即用",
          title: "单容器 Docker 镜像",
          image: "ghcr.io/web-casa/supacove:0.3.0",
          items: [
            "supacove 单二进制 + 内嵌双语 Web UI",
            "内置 PostgreSQL 14–19 全套客户端（自动匹配源库大版本）",
            "内置 PostgreSQL 18 服务端（按需开启嵌入式恢复验证）",
            "非 root UID 10001 运行，只需持久化 /app/data 卷",
          ],
        },
        {
          icon: Cpu,
          tag: "轻量 · 无 Docker 宿主机",
          title: "独立预编译二进制",
          image: "linux/darwin · amd64 / arm64",
          items: [
            "单个静态 Go 1.27.5 二进制（同样内嵌完整 Web UI）",
            "无 CGO 依赖（纯 Go SQLite），解压即用",
            "导出时调用宿主机 PATH 或 SB_PG_CLIENT_DIR 中的 pg_dump",
            "适合直接接入 systemd / launchd 托管的服务器",
          ],
        },
      ]
    : [
        {
          icon: Box,
          tag: "Recommended · Batteries included",
          title: "Single-container Docker image",
          image: "ghcr.io/web-casa/supacove:0.3.0",
          items: [
            "supacove single binary + embedded bilingual web UI",
            "Bundled PostgreSQL 14–19 clients (auto-matched to source major)",
            "Bundled PostgreSQL 18 server for optional embedded restore verify",
            "Runs non-root (UID 10001); persist only /app/data",
          ],
        },
        {
          icon: Cpu,
          tag: "Minimal · Bare-metal hosts",
          title: "Standalone binary archive",
          image: "linux/darwin · amd64 / arm64",
          items: [
            "Single static Go 1.27.5 binary with embedded web UI",
            "Zero CGO dependency (pure-Go SQLite), unpack and run",
            "Uses host pg_dump from PATH or SB_PG_CLIENT_DIR",
            "Ideal for systemd or launchd managed servers without Docker",
          ],
        },
      ];

  return (
    <div className="sb-diag-inner">
      <div className="sb-diag-kicker">
        <span>{isZh ? "两种官方交付形态" : "TWO DISTRIBUTION MODES"}</span>
        <code>{isZh ? "相同控制平面 · 相同数据目录结构" : "Same control plane · same /app/data layout"}</code>
      </div>
      <div className="sb-diag-grid2">
        {cards.map((c) => {
          const Icon = c.icon;
          return (
            <div key={c.title} className="sb-diag-card-col">
              <div className="sb-diag-node-top">
                <Icon size={16} className="sb-diag-ico" aria-hidden />
                <span className="sb-diag-pill">{c.tag}</span>
              </div>
              <strong>{c.title}</strong>
              <code className="sb-diag-code-line">{c.image}</code>
              <ul className="sb-diag-list">
                {c.items.map((it) => (
                  <li key={it}>
                    <CheckCircle2 size={13} className="sb-diag-ok-ico" aria-hidden />
                    <span>{it}</span>
                  </li>
                ))}
              </ul>
            </div>
          );
        })}
      </div>
    </div>
  );
}

function StateMachineDiagram({ isZh }: { isZh: boolean }) {
  const mainTrack = isZh
    ? [
        { state: "pending", label: "已入队", note: "按库去重，防重入" },
        { state: "running", label: "导出与加密", note: "pg_dump → age 流式落盘" },
        { state: "uploading", label: "远端提交", note: "S3 分片 + 读回校验" },
        { state: "succeeded", label: "备份成功", note: "触发心跳与可选验证", ok: true },
      ]
    : [
        { state: "pending", label: "Pending", note: "Per-DB dedup prevents overlap" },
        { state: "running", label: "Dump & encrypt", note: "pg_dump → age stream" },
        { state: "uploading", label: "Remote commit", note: "S3 multipart + readback" },
        { state: "succeeded", label: "Succeeded", note: "Triggers heartbeat & verify", ok: true },
      ];

  const sideStates = isZh
    ? [
        { tone: "err", state: "failed", title: "明确失败（8 类 errorClass）", desc: "按 network / auth / permission / client_version / disk / storage_upload / verification / unknown 分类并发送 backup_failed。" },
        { tone: "warn", state: "interrupted", title: "停机中断（启动可续传）", desc: "不误报假失败；若本地密文已提交且记录了远端意图，下次启动自动续传并收敛。" },
        { tone: "sig", state: "verifyStatus", title: "正交验证状态（不改写主结果）", desc: "独立枚举 pending / running / verified / failed / unsupported / skipped，不覆盖 succeeded。" },
      ]
    : [
        { tone: "err", state: "failed", title: "Explicit failure (8 error classes)", desc: "Classified into network / auth / permission / client_version / disk / storage_upload / verification / unknown and fires backup_failed." },
        { tone: "warn", state: "interrupted", title: "Shutdown interrupted (resumable)", desc: "Never emits false failure alerts; resumes remote upload on startup when staged ciphertext and intent are intact." },
        { tone: "sig", state: "verifyStatus", title: "Orthogonal verify status", desc: "Tracks pending / running / verified / failed / unsupported / skipped independently of succeeded." },
      ];

  return (
    <div className="sb-diag-inner">
      <div className="sb-diag-kicker">
        <span>{isZh ? "备份任务状态机" : "BACKUP TASK STATE MACHINE"}</span>
        <code>{isZh ? "主链路状态与恢复验证状态正交解耦" : "Task lifecycle decoupled from restore verification"}</code>
      </div>
      <div className="sb-diag-flow4">
        {mainTrack.map((s, idx) => (
          <div key={s.state} className="sb-diag-step-wrap">
            <div className="sb-diag-node" data-ok={s.ok || undefined}>
              <code className="sb-diag-state">{s.state}</code>
              <strong>{s.label}</strong>
              <p>{s.note}</p>
            </div>
            {idx < mainTrack.length - 1 && <ArrowRight size={15} className="sb-diag-arrow" aria-hidden />}
          </div>
        ))}
      </div>
      <div className="sb-diag-grid3">
        {sideStates.map((s) => (
          <div key={s.state} className="sb-diag-subcard" data-tone={s.tone}>
            <code className="sb-diag-state">{s.state}</code>
            <strong>{s.title}</strong>
            <p>{s.desc}</p>
          </div>
        ))}
      </div>
    </div>
  );
}

function DeadmanSwitchDiagram({ isZh }: { isZh: boolean }) {
  return (
    <div className="sb-diag-inner">
      <div className="sb-diag-kicker">
        <span>{isZh ? "死人开关（DEAD-MAN'S SWITCH）原理" : "DEAD-MAN'S SWITCH LOGIC"}</span>
        <code>{isZh ? "解决“备份服务器自身宕机谁来告警”的盲区" : "Catches silent host death when webhooks cannot fire"}</code>
      </div>
      <div className="sb-diag-grid2">
        <div className="sb-diag-card-col" data-tone="ok">
          <div className="sb-diag-node-top">
            <HeartPulse size={16} className="sb-diag-ok-ico" aria-hidden />
            <span className="sb-diag-pill sb-diag-pill-ok">{isZh ? "正常路径" : "Healthy path"}</span>
          </div>
          <strong>{isZh ? "备份成功 → 主动 Ping → 倒计时重置" : "Backup succeeds → ping → timer resets"}</strong>
          <ol className="sb-diag-steps-inline">
            <li>{isZh ? "Cron 触发导出、age 加密与远端 S3 上传全部成功" : "Cron dump, age encryption and S3 upload all succeed"}</li>
            <li>{isZh ? "SupaCove 向 Healthchecks.io / BetterStack 发送 HTTP Ping" : "SupaCove sends an HTTP ping to Healthchecks.io / BetterStack"}</li>
            <li>{isZh ? "外部平台重置周期倒计时，维持绿色在线状态" : "External monitor resets countdown and stays green"}</li>
          </ol>
        </div>

        <div className="sb-diag-card-col" data-tone="err">
          <div className="sb-diag-node-top">
            <AlertTriangle size={16} className="sb-diag-err-ico" aria-hidden />
            <span className="sb-diag-pill sb-diag-pill-err">{isZh ? "失联 / 宕机路径" : "Outage / silent failure"}</span>
          </div>
          <strong>{isZh ? "无 Ping 到达 → 宽限期超时 → 外部告警" : "No ping arrives → grace expires → external alert"}</strong>
          <ol className="sb-diag-steps-inline">
            <li>{isZh ? "宿主机断电、容器挂死、断网或备份连续失败" : "Host crashes, container dies, network drops, or backups fail"}</li>
            <li>{isZh ? "SupaCove 不发送（也无法发送）成功 Ping" : "SupaCove never emits a success ping"}</li>
            <li>{isZh ? "超过「周期 + 宽限时间」后外部平台直接发出电话/短信/Slack 告警" : "External monitor pages you directly after period + grace"}</li>
          </ol>
        </div>
      </div>
    </div>
  );
}

function StandaloneRestoreDiagram({ isZh }: { isZh: boolean }) {
  const inputs = isZh
    ? [
        { icon: FileArchive, title: "S3 密文文件", code: "backup.dump.age" },
        { icon: KeyRound, title: "离线 age 私钥", code: "AGE-SECRET-KEY-PQ-1…" },
        { icon: Terminal, title: "恢复套件脚本", code: "manifest.json + restore.sh" },
      ]
    : [
        { icon: FileArchive, title: "S3 ciphertext", code: "backup.dump.age" },
        { icon: KeyRound, title: "Offline age key", code: "AGE-SECRET-KEY-PQ-1…" },
        { icon: Terminal, title: "Recovery kit", code: "manifest.json + restore.sh" },
      ];

  return (
    <div className="sb-diag-inner">
      <div className="sb-diag-kicker">
        <span>{isZh ? "零实例依赖 · 独立离线恢复路径" : "STANDALONE RECOVERY · ZERO SUPACOVE DEPENDENCY"}</span>
        <code>{isZh ? "仅需 age >= 1.3.0 + pg_restore" : "Only age >= 1.3.0 + pg_restore required"}</code>
      </div>
      <div className="sb-diag-restore">
        <div className="sb-diag-restore-in">
          {inputs.map((i) => {
            const Icon = i.icon;
            return (
              <div key={i.title} className="sb-diag-mini">
                <Icon size={15} className="sb-diag-ico" aria-hidden />
                <div>
                  <strong>{i.title}</strong>
                  <code>{i.code}</code>
                </div>
              </div>
            );
          })}
        </div>
        <ArrowRight size={18} className="sb-diag-arrow" aria-hidden />
        <div className="sb-diag-node sb-diag-node-accent">
          <div className="sb-diag-node-top">
            <ShieldCheck size={16} className="sb-diag-ico" aria-hidden />
            <span className="sb-diag-pill">{isZh ? "纯 POSIX 校验" : "POSIX gate"}</span>
          </div>
          <strong>{isZh ? "SHA-256 + 算法版本门禁" : "SHA-256 + age version check"}</strong>
          <code>age -d -i identity.txt | pg_restore</code>
          <p>{isZh ? "自动核对密文哈希，检测 hybrid 备份需要 age ≥ 1.3.0，再流式导入目标库。" : "Verifies ciphertext digest, enforces age >= 1.3.0 for hybrid archives, and streams into pg_restore."}</p>
        </div>
        <ArrowRight size={18} className="sb-diag-arrow" aria-hidden />
        <div className="sb-diag-node" data-ok="true">
          <div className="sb-diag-node-top">
            <Database size={16} className="sb-diag-ok-ico" aria-hidden />
            <span className="sb-diag-pill sb-diag-pill-ok">{isZh ? "任意新库" : "Any Postgres"}</span>
          </div>
          <strong>{isZh ? "全新 PostgreSQL 实例" : "Fresh PostgreSQL target"}</strong>
          <code>Supabase / Neon / RDS / Self-hosted</code>
          <p>{isZh ? "跨云、跨平台无锁迁移，即便原平台和 SupaCove 均已不可用。" : "Restore across any cloud or self-hosted Postgres even if both source and SupaCove are gone."}</p>
        </div>
      </div>
    </div>
  );
}

function EnvMapDiagram({ isZh }: { isZh: boolean }) {
  const groups = isZh
    ? [
        {
          title: "控制平面与安全",
          icon: Lock,
          vars: ["SB_DATA_DIR", "SB_ADDR", "SB_SECRET_FILE", "SB_PUBLIC_ORIGIN", "SB_TRUSTED_PROXIES", "SB_INSECURE_COOKIE"],
          note: "数据目录、监听地址、主密钥路径、反代 Origin/代理信任与会话 Cookie 策略",
        },
        {
          title: "备份与暂存配额",
          icon: HardDrive,
          vars: ["SB_LOCAL_KEEP", "SB_STAGING_QUOTA_BYTES", "SB_JOB_TIMEOUT", "SB_FAILED_ARTIFACT_TTL_HOURS"],
          note: "本地保留份数、暂存硬配额、单任务超时与失败密文回收宽限",
        },
        {
          title: "嵌入式恢复验证（默认关闭）",
          icon: ShieldCheck,
          vars: ["SB_VERIFY_ENABLED", "SB_VERIFY_IDENTITY_FILE", "SB_VERIFY_PGBIN", "SB_VERIFY_TIMEOUT"],
          note: "开启后指定 0600/0400 私钥文件、内嵌 PG 目录与单次验证超时（如 30m）",
        },
        {
          title: "日志与心跳兜底",
          icon: Sliders,
          vars: ["SB_LOG_LEVEL", "SB_HEARTBEAT_URL"],
          note: "结构化日志级别与服务器级默认心跳 URL（单库未配置时继承）",
        },
      ]
    : [
        {
          title: "Control plane & security",
          icon: Lock,
          vars: ["SB_DATA_DIR", "SB_ADDR", "SB_SECRET_FILE", "SB_PUBLIC_ORIGIN", "SB_TRUSTED_PROXIES", "SB_INSECURE_COOKIE"],
          note: "Data directory, listen address, master key path, reverse-proxy trust and cookie policy",
        },
        {
          title: "Backup & staging quota",
          icon: HardDrive,
          vars: ["SB_LOCAL_KEEP", "SB_STAGING_QUOTA_BYTES", "SB_JOB_TIMEOUT", "SB_FAILED_ARTIFACT_TTL_HOURS"],
          note: "Local artifact retention, staging byte cap, wall-clock job budget and failed-artifact TTL",
        },
        {
          title: "Embedded restore verify (off by default)",
          icon: ShieldCheck,
          vars: ["SB_VERIFY_ENABLED", "SB_VERIFY_IDENTITY_FILE", "SB_VERIFY_PGBIN", "SB_VERIFY_TIMEOUT"],
          note: "Points to 0600/0400 age identity file, embedded PG binaries and per-verify timeout (e.g. 30m)",
        },
        {
          title: "Logging & fallback heartbeat",
          icon: Sliders,
          vars: ["SB_LOG_LEVEL", "SB_HEARTBEAT_URL"],
          note: "Structured log level and server-wide fallback heartbeat URL inherited by databases",
        },
      ];

  return (
    <div className="sb-diag-inner">
      <div className="sb-diag-kicker">
        <span>{isZh ? "环境变量子系统速查" : "ENVIRONMENT VARIABLE MAP"}</span>
        <code>{isZh ? "所有配置均以 SB_ 开头 · 零外部配置文件" : "All flags prefixed with SB_ · zero config files"}</code>
      </div>
      <div className="sb-diag-grid2">
        {groups.map((g) => {
          const Icon = g.icon;
          return (
            <div key={g.title} className="sb-diag-card-col">
              <div className="sb-diag-node-top">
                <Icon size={15} className="sb-diag-ico" aria-hidden />
                <strong>{g.title}</strong>
              </div>
              <div className="sb-diag-chips">
                {g.vars.map((v) => (
                  <code key={v} className="sb-diag-var">
                    {v}
                  </code>
                ))}
              </div>
              <p>{g.note}</p>
            </div>
          );
        })}
      </div>
    </div>
  );
}

function MonitoringFlowDiagram({ isZh }: { isZh: boolean }) {
  const alerts = isZh
    ? [
        { name: "备份新鲜度超限", expr: "time() - supacove_last_success_timestamp > max_age" },
        { name: "存在从未成功备份的库", expr: 'supacove_databases_protection{state="never"} > 0' },
        { name: "Webhook 死信堆积", expr: "supacove_outbox_dead > 0" },
      ]
    : [
        { name: "Backup freshness exceeded", expr: "time() - supacove_last_success_timestamp > max_age" },
        { name: "Database never backed up", expr: 'supacove_databases_protection{state="never"} > 0' },
        { name: "Webhook dead-letters", expr: "supacove_outbox_dead > 0" },
      ];

  return (
    <div className="sb-diag-inner">
      <div className="sb-diag-kicker">
        <span>{isZh ? "PROMETHEUS 监控与告警链路" : "PROMETHEUS OBSERVABILITY PIPELINE"}</span>
        <code>GET /metrics · Session cookie</code>
      </div>
      <div className="sb-diag-flow3">
        <div className="sb-diag-node">
          <div className="sb-diag-node-top">
            <Activity size={15} className="sb-diag-ico" aria-hidden />
            <span className="sb-diag-pill">Exporter</span>
          </div>
          <strong>SupaCove <code>/metrics</code></strong>
          <p>{isZh ? "暴露任务计数、最近成功时间戳、恢复验证状态、暂存容量与 Outbox 投递指标。" : "Exports task counters, last-success timestamps, verify status, staging bytes and outbox metrics."}</p>
        </div>
        <ArrowRight size={15} className="sb-diag-arrow" aria-hidden />
        <div className="sb-diag-node">
          <div className="sb-diag-node-top">
            <Server size={15} className="sb-diag-ico" aria-hidden />
            <span className="sb-diag-pill">Scrape</span>
          </div>
          <strong>Prometheus / VictoriaMetrics</strong>
          <p>{isZh ? "每 30–60 秒定时拉取，无需在 SupaCove 内置时序数据库。" : "Scrapes every 30–60s without adding a TSDB inside SupaCove."}</p>
        </div>
        <ArrowRight size={15} className="sb-diag-arrow" aria-hidden />
        <div className="sb-diag-node" data-ok="true">
          <div className="sb-diag-node-top">
            <Bell size={15} className="sb-diag-ok-ico" aria-hidden />
            <span className="sb-diag-pill sb-diag-pill-ok">Alerting</span>
          </div>
          <strong>Grafana & Alertmanager</strong>
          <p>{isZh ? "可视化备份新鲜度与耗时趋势，配合三条核心规则触发值班告警。" : "Dashboards freshness & duration trends and pages on-call via three core rules."}</p>
        </div>
      </div>
      <div className="sb-diag-alerts">
        {alerts.map((a) => (
          <div key={a.name} className="sb-diag-alert-row">
            <strong>{a.name}</strong>
            <code>{a.expr}</code>
          </div>
        ))}
      </div>
    </div>
  );
}
