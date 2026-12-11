#!/usr/bin/env node
// Automated documentation screenshot capture for SupaCove (bilingual zh + en).
//
// Spins up an isolated, sanitized local demo stack:
//   - Ephemeral PostgreSQL 18 container (3 realistic demo databases)
//   - Ephemeral PGSTY Silo container (MinIO-compatible S3 target)
//   - Loopback webhook & heartbeat HTTP sink (zero external traffic)
//   - Real compiled `bin/supacove` with PQC hybrid age key + embedded PG 18 verifier
//
// Drives the real web console via Playwright (1280x820 @ 2x DPR) and captures
// crisp Chinese and English PNG screenshots under docs-site/public/screenshots/.
// Cleans up all temporary containers, processes, and temp directories on exit.
//
// Usage:
//   node scripts/capture-docs-screenshots.mjs

import { execFileSync, spawn } from "node:child_process";
import { createServer } from "node:http";
import { createRequire } from "node:module";
import { chmodSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = dirname(fileURLToPath(import.meta.url));
const ROOT = resolve(__dirname, "..");
const BIN = join(ROOT, "bin", "supacove");
const OUT_ROOT = join(ROOT, "docs-site", "public", "screenshots");

const require = createRequire(import.meta.url);
const { chromium } = require(join(ROOT, "frontend", "node_modules", "playwright"));

const PG_CONTAINER = "sc-docs-shot-pg";
const SILO_CONTAINER = "sc-docs-shot-silo";
const SFTP_CONTAINER = "sc-docs-shot-sftp";
const DAV_CONTAINER = "sc-docs-shot-dav";
const PG_PORT = 15432;
const SILO_PORT = 19000;
const SFTP_PORT = 12222;
const DAV_PORT = 18088;
const APP_PORT = 18080;
const BASE_URL = `http://127.0.0.1:${APP_PORT}`;

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

function run(cmd, args, opts = {}) {
  return execFileSync(cmd, args, { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"], ...opts });
}

function tryDockerRm(name) {
  try {
    execFileSync("docker", ["rm", "-f", name], { stdio: "ignore" });
  } catch {}
}

async function waitForHttp(url, timeoutMs = 30_000) {
  const end = Date.now() + timeoutMs;
  while (Date.now() < end) {
    try {
      const res = await fetch(url);
      if (res.ok) return;
    } catch {}
    await sleep(300);
  }
  throw new Error(`Timed out waiting for ${url}`);
}

async function startSink() {
  const server = createServer((req, res) => {
    req.resume();
    res.writeHead(200, { "Content-Type": "application/json" });
    res.end('{"ok":true}');
  });
  await new Promise((resolveListen) => server.listen(0, "127.0.0.1", resolveListen));
  const { port } = server.address();
  return { server, url: `http://127.0.0.1:${port}` };
}

function pickS3Image() {
  if (process.env.S3_IMAGE) return process.env.S3_IMAGE;
  const candidates = [
    "docker.io/pgsty/silo:RELEASE.2026-11-12T00-00-00Z",
    "pgsty/silo:RELEASE.2026-11-12T00-00-00Z",
    "minio/minio:RELEASE.2025-04-22T22-12-26Z",
    "minio/minio:latest",
  ];
  for (const img of candidates) {
    try {
      run("docker", ["image", "inspect", img]);
      return img;
    } catch {}
  }
  return candidates[0];
}

function startContainers(workDir) {
  const s3Image = pickS3Image();
  console.log(`[1/6] Starting ephemeral PostgreSQL 17, S3 (${s3Image}), SFTP & WebDAV containers...`);
  tryDockerRm(PG_CONTAINER);
  tryDockerRm(SILO_CONTAINER);
  tryDockerRm(SFTP_CONTAINER);
  tryDockerRm(DAV_CONTAINER);

  const sftpDir = join(workDir, "sftpdata");
  const davDir = join(workDir, "davdata");
  mkdirSync(join(sftpDir, "backups"), { recursive: true, mode: 0o777 });
  mkdirSync(davDir, { recursive: true, mode: 0o777 });
  chmodSync(sftpDir, 0o777);
  chmodSync(join(sftpDir, "backups"), 0o777);
  chmodSync(davDir, 0o777);

  run("docker", [
    "run", "-d", "--name", PG_CONTAINER,
    "-p", `127.0.0.1:${PG_PORT}:5432`,
    "-e", "POSTGRES_USER=postgres",
    "-e", "POSTGRES_PASSWORD=DemoOnlyPassword2026",
    "-e", "POSTGRES_DB=postgres",
    "postgres:17-alpine",
  ]);

  run("docker", [
    "run", "-d", "--name", SILO_CONTAINER,
    "-p", `127.0.0.1:${SILO_PORT}:9000`,
    "-e", "MINIO_ROOT_USER=silodemo",
    "-e", "MINIO_ROOT_PASSWORD=SiloDemoPassword2026",
    s3Image,
    "server", "/data",
  ]);

  run("docker", [
    "run", "-d", "--name", SFTP_CONTAINER,
    "-p", `127.0.0.1:${SFTP_PORT}:22`,
    "-v", `${sftpDir}:/data`,
    "rclone/rclone:latest",
    "serve", "sftp", "/data", "--addr", ":22", "--user", "backup", "--pass", "SftpDemoPass2026!",
  ]);

  run("docker", [
    "run", "-d", "--name", DAV_CONTAINER,
    "-p", `127.0.0.1:${DAV_PORT}:8080`,
    "-v", `${davDir}:/data`,
    "rclone/rclone:latest",
    "serve", "webdav", "/data", "--addr", ":8080", "--user", "backup", "--pass", "DavDemoPass2026!", "--baseurl", "/dav",
  ]);
}

async function seedDatabases() {
  console.log("[2/6] Waiting for PostgreSQL 18 & S3 and seeding demo schemas...");
  for (let i = 0; i < 60; i++) {
    try {
      run("docker", ["exec", PG_CONTAINER, "psql", "-h", "127.0.0.1", "-U", "postgres", "-d", "postgres", "-At", "-c", "SELECT 1"]);
      break;
    } catch {
      await sleep(500);
    }
  }
  await waitForHttp(`http://127.0.0.1:${SILO_PORT}/minio/health/live`, 30_000);
  try {
    run("docker", ["exec", SILO_CONTAINER, "mcli", "alias", "set", "local", "http://127.0.0.1:9000", "silodemo", "SiloDemoPassword2026"]);
    run("docker", ["exec", SILO_CONTAINER, "mcli", "mb", "--ignore-existing", "local/supacove-backups"]);
  } catch {
    // Fallback when running MinIO image without bundled mcli: create bucket directory directly or use mc.
    run("docker", ["exec", SILO_CONTAINER, "mkdir", "-p", "/data/supacove-backups"]);
  }

  const seedSQL = [
    ["saas_prod", `
      CREATE TABLE users (id SERIAL PRIMARY KEY, email TEXT UNIQUE NOT NULL, plan TEXT NOT NULL, created_at TIMESTAMPTZ DEFAULT now());
      CREATE TABLE subscriptions (id SERIAL PRIMARY KEY, user_id INT REFERENCES users(id), status TEXT NOT NULL, amount_cents INT NOT NULL);
      CREATE TABLE invoices (id SERIAL PRIMARY KEY, sub_id INT REFERENCES subscriptions(id), paid_at TIMESTAMPTZ DEFAULT now());
      CREATE TABLE audit_logs (id SERIAL PRIMARY KEY, actor TEXT NOT NULL, action TEXT NOT NULL, ts TIMESTAMPTZ DEFAULT now());
      INSERT INTO users (email, plan) SELECT 'user' || g || '@example.com', CASE WHEN g % 3 = 0 THEN 'pro' ELSE 'free' END FROM generate_series(1, 250) g;
      INSERT INTO subscriptions (user_id, status, amount_cents) SELECT id, 'active', 2900 FROM users WHERE plan = 'pro';
      INSERT INTO invoices (sub_id) SELECT id FROM subscriptions;
      INSERT INTO audit_logs (actor, action) SELECT 'system', 'seed_' || g FROM generate_series(1, 80) g;
    `],
    ["analytics_dw", `
      CREATE TABLE events (id BIGSERIAL PRIMARY KEY, name TEXT NOT NULL, props JSONB NOT NULL, occurred_at TIMESTAMPTZ DEFAULT now());
      CREATE TABLE daily_rollups (day DATE PRIMARY KEY, active_users INT NOT NULL, revenue_cents BIGINT NOT NULL);
      INSERT INTO events (name, props) SELECT 'page_view', jsonb_build_object('path', '/docs/' || (g % 12)) FROM generate_series(1, 400) g;
      INSERT INTO daily_rollups (day, active_users, revenue_cents) SELECT current_date - g, 1200 + g * 13, 450000 + g * 900 FROM generate_series(0, 29) g;
    `],
    ["staging_app", `
      CREATE TABLE feature_flags (key TEXT PRIMARY KEY, enabled BOOLEAN NOT NULL, updated_at TIMESTAMPTZ DEFAULT now());
      CREATE TABLE sessions (id UUID PRIMARY KEY DEFAULT gen_random_uuid(), expires_at TIMESTAMPTZ NOT NULL);
      INSERT INTO feature_flags (key, enabled) VALUES ('pqc_hybrid_default', true), ('embedded_verify', true), ('silo_s3_target', true);
      INSERT INTO sessions (expires_at) SELECT now() + INTERVAL '7 days' FROM generate_series(1, 30);
    `],
  ];

  for (const [dbName, sql] of seedSQL) {
    run("docker", ["exec", PG_CONTAINER, "psql", "-U", "postgres", "-c", `CREATE DATABASE ${dbName};`]);
    execFileSync("docker", ["exec", "-i", PG_CONTAINER, "psql", "-U", "postgres", "-d", dbName, "-v", "ON_ERROR_STOP=1"], {
      input: sql,
      stdio: ["pipe", "pipe", "pipe"],
    });
  }
}

function initSupacove(workDir) {
  console.log("[3/6] Initializing SupaCove with PQC hybrid key & embedded PG 18 verifier...");
  const dataDir = join(workDir, "data");
  mkdirSync(dataDir, { recursive: true, mode: 0o700 });
  const env = { ...process.env, SB_DATA_DIR: dataDir };

  const identityOut = run(BIN, ["age", "init"], { env });
  const identityFile = join(workDir, "verify-identity.txt");
  writeFileSync(identityFile, identityOut, { mode: 0o600 });
  chmodSync(identityFile, 0o600);

  const bootOut = run(BIN, ["bootstrap"], { env });
  const token = bootOut
    .split(/\r?\n/)
    .map((l) => l.trim())
    .find((l) => /^[A-Za-z0-9_-]{16,}$/.test(l));
  if (!token) throw new Error(`Could not extract bootstrap token from:\n${bootOut}`);

  const proc = spawn(BIN, ["serve"], {
    env: {
      ...process.env,
      SB_DATA_DIR: dataDir,
      SB_ADDR: `127.0.0.1:${APP_PORT}`,
      SB_INSECURE_COOKIE: "1",
      SB_VERIFY_ENABLED: "1",
      SB_VERIFY_IDENTITY_FILE: identityFile,
      SB_VERIFY_PGBIN: "/usr/lib/postgresql/18/bin",
      SB_VERIFY_TIMEOUT: "5m",
      SB_LOG_LEVEL: "warn",
    },
    stdio: ["ignore", "pipe", "pipe"],
  });
  return { proc, token };
}

async function apiFetch(cookieJar, method, path, body) {
  const headers = { Origin: BASE_URL };
  if (cookieJar.header) headers.Cookie = cookieJar.header;
  if (cookieJar.csrf && method !== "GET") headers["X-CSRF-Token"] = cookieJar.csrf;
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const res = await fetch(`${BASE_URL}${path}`, {
    method,
    headers,
    body: body !== undefined ? JSON.stringify(body) : undefined,
  });
  const setCookies = res.headers.getSetCookie?.() ?? [];
  if (setCookies.length) {
    const map = new Map((cookieJar.header ? cookieJar.header.split("; ") : []).map((kv) => kv.split("=")));
    for (const sc of setCookies) {
      const pair = sc.split(";")[0];
      const idx = pair.indexOf("=");
      if (idx > 0) {
        const k = pair.slice(0, idx);
        const v = pair.slice(idx + 1);
        map.set(k, v);
        if (k.endsWith("sb_csrf")) cookieJar.csrf = v;
      }
    }
    cookieJar.header = [...map.entries()].map(([k, v]) => `${k}=${v}`).join("; ");
  }
  const text = await res.text();
  let json = null;
  try {
    json = text ? JSON.parse(text) : null;
  } catch {}
  if (!res.ok) {
    throw new Error(`${method} ${path} -> ${res.status}: ${text}`);
  }
  return json;
}

async function waitForTaskVerified(jar, taskId) {
  for (let i = 0; i < 90; i++) {
    const t = await apiFetch(jar, "GET", `/api/tasks/${taskId}`);
    if (t.status === "failed") throw new Error(`Backup task ${taskId} failed: ${t.errorMessage}`);
    if (t.status === "succeeded" && ["verified", "unsupported", "failed", "skipped"].includes(t.verifyStatus)) {
      return t;
    }
    await sleep(500);
  }
  throw new Error(`Timed out waiting for task ${taskId} verification`);
}

async function switchLang(page, targetLang) {
  const label = targetLang === "zh" ? "中文" : "EN";
  const btn = page.locator(".lang-switch button", { hasText: label });
  if (await btn.count()) {
    const pressed = await btn.getAttribute("aria-pressed");
    if (pressed !== "true") {
      await btn.click();
      await page.waitForTimeout(350);
    }
  }
}

async function settleUI(page) {
  await page.waitForLoadState("networkidle").catch(() => {});
  await page.waitForTimeout(450);
}

async function main() {
  const workDir = mkdtempSync(join(tmpdir(), "supacove-docs-shots-"));
  let appProc = null;
  let sink = null;
  let browser = null;

  try {
    mkdirSync(join(OUT_ROOT, "zh"), { recursive: true });
    mkdirSync(join(OUT_ROOT, "en"), { recursive: true });

    sink = await startSink();
    startContainers(workDir);
    await seedDatabases();

    const started = initSupacove(workDir);
    appProc = started.proc;
    await waitForHttp(`${BASE_URL}/api/ready`, 20_000);

    console.log("[4/6] Capturing bootstrap screen (zh + en)...");
    browser = await chromium.launch({ headless: true });
    const ctx = await browser.newContext({
      viewport: { width: 1280, height: 820 },
      deviceScaleFactor: 2,
      locale: "zh-CN",
    });
    const page = await ctx.newPage();

    // Capture bootstrap view BEFORE claiming admin
    await page.goto(BASE_URL, { waitUntil: "networkidle" });
    await switchLang(page, "zh");
    await page.getByRole("button", { name: /初始化|Initialize/ }).click();
    await settleUI(page);
    await page.fill("#token", "demo-setup-token-from-logs");
    await page.fill("#username", "admin");
    await page.fill("#password", "••••••••••••••");
    await page.waitForTimeout(200);
    await page.screenshot({ path: join(OUT_ROOT, "zh", "bootstrap.png") });

    await switchLang(page, "en");
    await settleUI(page);
    await page.screenshot({ path: join(OUT_ROOT, "en", "bootstrap.png") });

    console.log("[5/6] Bootstrapping instance & populating real verified backups + PGSTY Silo + webhooks...");
    const jar = { header: "", csrf: "" };
    await apiFetch(jar, "POST", "/api/auth/bootstrap", {
      token: started.token,
      username: "admin",
      password: "DemoAdminPassword2026!",
    });

    // Register PGSTY Silo S3, SFTP (pinned host key), and WebDAV destinations
    const dest = await apiFetch(jar, "POST", "/api/destinations", {
      name: "pgsty-silo-offsite",
      platform: "s3",
      endpoint: `http://127.0.0.1:${SILO_PORT}`,
      region: "us-east-1",
      bucket: "supacove-backups",
      prefix: "prod/",
      accessKey: "silodemo",
      secretKey: "SiloDemoPassword2026",
      verifyReadback: true,
      keepRemote: 14,
      keepDays: 30,
    });
    const probeRes = await apiFetch(jar, "POST", "/api/destinations/probe/sftp", {
      endpoint: `127.0.0.1:${SFTP_PORT}`,
    });
    const sftpDest = await apiFetch(jar, "POST", "/api/destinations", {
      name: "nas-sftp-offsite",
      platform: "sftp",
      endpoint: `127.0.0.1:${SFTP_PORT}`,
      bucket: "/backups",
      prefix: "analytics",
      accessKey: "backup",
      secretKey: "SftpDemoPass2026!",
      authMode: "password",
      hostKey: probeRes.fingerprint,
      insecureSkipHostKey: false,
      verifyReadback: true,
      keepRemote: 10,
      keepDays: 14,
    });
    const davDest = await apiFetch(jar, "POST", "/api/destinations", {
      name: "nextcloud-webdav",
      platform: "webdav",
      endpoint: `http://127.0.0.1:${DAV_PORT}/dav`,
      bucket: "/supacove",
      prefix: "staging",
      accessKey: "backup",
      secretKey: "DavDemoPass2026!",
      authMode: "basic",
      verifyReadback: true,
      keepRemote: 7,
      keepDays: 0,
    });
    const destByIdx = [dest.id, sftpDest.id, davDest.id];

    // Register 3 realistic demo databases
    const dbsSpec = [
      { name: "saas-prod", platform: "supabase", envTag: "production", db: "saas_prod", cron: "0 2 * * *", tz: "Asia/Shanghai", maxAge: 26, hb: `${sink.url}/hc/saas-prod-check-9a2f` },
      { name: "analytics-dw", platform: "neon", envTag: "production", db: "analytics_dw", cron: "0 */6 * * *", tz: "UTC", maxAge: 12, hb: `${sink.url}/hc/analytics-dw-check-4b8e` },
      { name: "staging-app", platform: "generic", envTag: "staging", db: "staging_app", cron: "0 4 * * 0", tz: "Asia/Shanghai", maxAge: 192, hb: "" },
    ];

    const createdDBs = [];
    for (let i = 0; i < dbsSpec.length; i++) {
      const s = dbsSpec[i];
      const created = await apiFetch(jar, "POST", "/api/databases", {
        name: s.name,
        platform: s.platform,
        envTag: s.envTag,
        connectionUri: `postgresql://postgres:DemoOnlyPassword2026@127.0.0.1:${PG_PORT}/${s.db}?sslmode=disable`,
      });
      await apiFetch(jar, "PUT", `/api/databases/${created.id}/destination`, { destinationId: destByIdx[i] ?? dest.id });
      await apiFetch(jar, "PUT", `/api/databases/${created.id}/schedule`, {
        cronExpr: s.cron,
        cronTz: s.tz,
        maxAgeHours: s.maxAge,
        paused: false,
        ...(s.hb ? { heartbeatUrl: s.hb, heartbeatPeriodHours: 24 } : {}),
      });
      createdDBs.push(created);
    }

    // Register 2 webhooks (redacted in UI as http://127.0.0.1:<port>/***)
    await apiFetch(jar, "POST", "/api/webhooks", {
      name: "ops-alerts",
      url: `${sink.url}/hooks/ops/secret-channel-token-01`,
      events: ["backup_failed", "verification_failed"],
    });
    await apiFetch(jar, "POST", "/api/webhooks", {
      name: "sla-expiry-watch",
      url: `${sink.url}/hooks/sla/secret-channel-token-02`,
      events: ["backup_expired"],
    });

    // Configure v0.5.x features on saas-prod (schema/excludeTableData + companion globals + parallel -Fd + custom SQL checks)
    // and register one external verification target so all new v0.5.x UI panels show rich, authentic live data.
    const saasDb = createdDBs.find((d) => d.name === "saas-prod");
    if (saasDb) {
      await apiFetch(jar, "PUT", `/api/databases/${saasDb.id}/backup-options`, {
        includeSchemas: ["public"],
        excludeSchemas: [],
        excludeTableData: ["public.audit_logs"],
        includeGlobals: true,
        dumpJobs: 2,
        restoreJobs: 2,
      });
      await apiFetch(jar, "PUT", `/api/databases/${saasDb.id}/verify-checks`, {
        checks: [
          { name: "users_seeded", sql: "SELECT count(*) >= 250 FROM public.users", expect: "truthy" },
          { name: "audit_logs_excluded", sql: "SELECT 1 FROM public.audit_logs LIMIT 1", expect: "zero_rows" },
        ],
      });
    }
    await apiFetch(jar, "POST", "/api/verify-targets", {
      name: "pg17-verify-sandbox",
      connectionUri: `postgres://postgres:DemoOnlyPassword2026@127.0.0.1:${PG_PORT}/postgres?sslmode=disable`,
      acknowledgeDataCopy: true,
      allowSameHost: true,
    });

    // Run real backups + PQC encryption + Silo upload + embedded PG 19 restore verification!
    for (const db of createdDBs) {
      const task = await apiFetch(jar, "POST", `/api/databases/${db.id}/backups`);
      const done = await waitForTaskVerified(jar, task.id);
      console.log(`   backup db=${db.name} task=${done.id} fmt=${done.archiveFormat ?? "custom"} globals=${done.hasGlobals ?? false} size=${done.artifactSize}B verify=${done.verifyStatus} detail=${done.verifyDetail ?? ""}`);
    }

    // Sign into the web console in Playwright
    await page.goto(BASE_URL, { waitUntil: "networkidle" });
    await page.fill("#username", "admin");
    await page.fill("#password", "DemoAdminPassword2026!");
    await page.locator('form button[type="submit"]').click();
    await page.waitForSelector(".topbar", { timeout: 10_000 });
    await settleUI(page);

    console.log("[6/6] Capturing full 14-shot console walkthrough (zh + en = 28 PNGs)...");
    for (const lang of ["zh", "en"]) {
      const dir = join(OUT_ROOT, lang);

      // 1. Overview (HealthSummary + ProtectionPanel + PipelinePanel)
      await page.setViewportSize({ width: 1280, height: 820 });
      await page.goto(`${BASE_URL}/#overview`, { waitUntil: "networkidle" });
      await switchLang(page, lang);
      await page.mouse.move(0, 0);
      await settleUI(page);
      await page.screenshot({ path: join(dir, "overview.png"), fullPage: true });

      // 2. Health summary close-up (for monitoring.mdx)
      const healthSec = page.locator("section.health").first();
      await healthSec.scrollIntoViewIfNeeded();
      await page.waitForTimeout(150);
      await healthSec.screenshot({ path: join(dir, "health-summary.png") });

      // 3. Register database form (clean default view)
      const addBtn = page.locator("section .panel-actions button").first();
      await addBtn.click();
      await page.mouse.move(0, 0);
      await settleUI(page);
      const regForm = page.locator("form.subpanel").first();
      await regForm.scrollIntoViewIfNeeded();
      await page.waitForTimeout(200);
      await regForm.screenshot({ path: join(dir, "register-database.png") });

      // 4. Supabase-specific registration preflight view (Session Pooler port 5432 + sslmode=require)
      await regForm.locator('input[id="db-name"]').fill("supabase-prod");
      await regForm
        .locator('input[id="db-uri"], textarea[id="db-uri"], input[type="password"], input[placeholder*="postgres"]')
        .first()
        .fill("postgresql://postgres.qrkgdemo:demo-only-pass@aws-0-us-east-2.pooler.supabase.com:5432/postgres?sslmode=require");
      await page.waitForTimeout(250);
      await regForm.screenshot({ path: join(dir, "supabase-register.png") });

      // 5. Connection test failure diagnostic view (for databases.mdx + troubleshooting.mdx)
      await regForm.locator('input[id="db-name"]').fill("unreachable-db");
      await regForm
        .locator('input[id="db-uri"], textarea[id="db-uri"], input[type="password"], input[placeholder*="postgres"]')
        .first()
        .fill("postgresql://postgres:wrongpass@127.0.0.1:59999/postgres?sslmode=disable");
      await regForm.locator('button[type="submit"]').click();
      await regForm.locator(".inline-msg, [role='alert']").first().waitFor({ state: "visible", timeout: 8_000 }).catch(() => {});
      // Ensure sticky topbar never overlaps element screenshots
      await page.evaluate(() => {
        const el = document.querySelector("form.subpanel");
        if (el) window.scrollTo(0, Math.max(0, el.getBoundingClientRect().top + window.scrollY - 88));
      });
      await page.waitForTimeout(250);
      await regForm.screenshot({ path: join(dir, "db-connect-error.png") });

      // Reload cleanly to reset React state (same-hash goto does not unmount open forms)
      await page.reload({ waitUntil: "networkidle" });
      await switchLang(page, lang);
      await settleUI(page);

      // 6. Focused schedule-form shot (the ScheduleForm subpanel itself on saas-prod)
      const schedBtn = page.locator(".table-dbs .trow-group").first().locator(".cell-actions button").nth(1);
      await schedBtn.click();
      await page.locator('input[id^="cron-"]').first().waitFor({ state: "visible", timeout: 8_000 });
      await page.mouse.move(0, 0);
      await settleUI(page);
      const schedForm = page.locator("form.subpanel").first();
      await page.evaluate(() => {
        const el = document.querySelector("form.subpanel");
        if (el) window.scrollTo(0, Math.max(0, el.getBoundingClientRect().top + window.scrollY - 88));
      });
      await page.waitForTimeout(150);
      await schedForm.screenshot({ path: join(dir, "schedule-form.png") });

      // 8. Focused heartbeat configuration shot (open analytics-dw schedule drawer & focus encrypted heartbeat URL)
      await page.reload({ waitUntil: "networkidle" });
      await switchLang(page, lang);
      await settleUI(page);
      const schedBtn2 = page.locator(".table-dbs .trow-group").nth(1).locator(".cell-actions button").nth(1);
      await schedBtn2.click();
      await page.locator('input[id^="hb-"]').first().waitFor({ state: "visible", timeout: 8_000 });
      await settleUI(page);
      const schedForm2 = page.locator("form.subpanel").first();
      const hbInput = schedForm2.locator('input[id^="hb-"]').first();
      await hbInput.focus();
      await page.evaluate(() => {
        const el = document.querySelector("form.subpanel");
        if (el) window.scrollTo(0, Math.max(0, el.getBoundingClientRect().top + window.scrollY - 88));
      });
      await page.waitForTimeout(200);
      await schedForm2.screenshot({ path: join(dir, "heartbeat-config.png") });

      // 8b. Verify Checks & Routing Form (v0.5.x VerifyChecksForm on saas-prod)
      await page.reload({ waitUntil: "networkidle" });
      await switchLang(page, lang);
      await settleUI(page);
      const verifyBtn = page.locator(".table-dbs .trow-group").first().locator(".cell-actions button").nth(2);
      await verifyBtn.click();
      await page.locator("form.subpanel").first().waitFor({ state: "visible", timeout: 8_000 });
      await page.mouse.move(0, 0);
      await settleUI(page);
      await page.evaluate(() => {
        const tb = document.querySelector(".topbar");
        if (tb) tb.style.position = "static";
        const el = document.querySelector("form.subpanel");
        if (el) el.scrollIntoView({ block: "center" });
      });
      await page.waitForTimeout(200);
      await page.locator("form.subpanel").first().screenshot({ path: join(dir, "verify-checks.png") });
      await page.evaluate(() => {
        const tb = document.querySelector(".topbar");
        if (tb) tb.style.position = "";
      });

      // 8c. Backup Options Form (v0.5.x BackupOptionsForm on saas-prod: schemas, excludeTableData, globals, parallel jobs)
      await page.reload({ waitUntil: "networkidle" });
      await switchLang(page, lang);
      await settleUI(page);
      const optsBtn = page.locator(".table-dbs .trow-group").first().locator(".cell-actions button").nth(3);
      await optsBtn.click();
      await page.locator("form.subpanel").first().waitFor({ state: "visible", timeout: 8_000 });
      await page.mouse.move(0, 0);
      await settleUI(page);
      await page.evaluate(() => {
        const tb = document.querySelector(".topbar");
        if (tb) tb.style.position = "static";
        const el = document.querySelector("form.subpanel");
        if (el) el.scrollIntoView({ block: "center" });
      });
      await page.waitForTimeout(200);
      await page.locator("form.subpanel").first().screenshot({ path: join(dir, "backup-options.png") });
      await page.evaluate(() => {
        const tb = document.querySelector(".topbar");
        if (tb) tb.style.position = "";
      });

      // 9. Storage Destinations & live diagnostic test ok banner
      await page.setViewportSize({ width: 1280, height: 960 });
      await page.goto(`${BASE_URL}/#storage`, { waitUntil: "networkidle" });
      await switchLang(page, lang);
      await settleUI(page);
      const testDestBtn = page.locator("section.panel").first().locator(".trow-group .cell-actions button").first();
      if (await testDestBtn.count()) {
        await testDestBtn.click();
        await page.waitForSelector(".trow-extra", { timeout: 6_000 }).catch(() => {});
        await page.waitForTimeout(250);
      }
      await page.evaluate(() => window.scrollTo(0, 0));
      await page.mouse.move(0, 0);
      await page.waitForTimeout(150);
      await page.screenshot({ path: join(dir, "storage-destinations.png"), fullPage: true });

      // 10. Add Storage Destination form (select SFTP and run live Probe host key!)
      await page.setViewportSize({ width: 1280, height: 1120 });
      const addDestBtn = page.locator("section.panel").first().locator(".panel-actions button").first();
      if (await addDestBtn.count()) {
        await addDestBtn.click();
        await settleUI(page);
        const destForm = page.locator("form.subpanel").first();
        await destForm.locator("#dest-platform").selectOption("sftp");
        await destForm.locator("#dest-name").fill("offsite-nas-sftp");
        await destForm.locator("#dest-endpoint").fill(`127.0.0.1:${SFTP_PORT}`);
        await destForm.locator(".input-with-action button").click();
        await destForm.locator(".inline-msg").first().waitFor({ state: "visible", timeout: 6_000 }).catch(() => {});
        await destForm.locator("#dest-access").fill("backup");
        await page.evaluate(() => {
          window.scrollTo(0, 0);
          const tb = document.querySelector(".topbar");
          if (tb) tb.style.position = "static";
        });
        await page.waitForTimeout(200);
        await destForm.screenshot({ path: join(dir, "destination-form.png") });
        await page.evaluate(() => {
          const tb = document.querySelector(".topbar");
          if (tb) tb.style.position = "";
        });
      }
      await page.setViewportSize({ width: 1280, height: 820 });

      // 10b. External Verification Targets panel (v0.5.x VerifyTargetsPanel on #storage)
      await page.setViewportSize({ width: 1280, height: 1120 });
      await page.reload({ waitUntil: "networkidle" });
      await switchLang(page, lang);
      await settleUI(page);
      const vtPanel = page.locator("section.panel").nth(2);
      if (await vtPanel.count()) {
        await page.evaluate(() => {
          const tb = document.querySelector(".topbar");
          if (tb) tb.style.position = "static";
        });
        await vtPanel.scrollIntoViewIfNeeded();
        await page.waitForTimeout(200);
        await vtPanel.screenshot({ path: join(dir, "verify-targets.png") });
        await page.evaluate(() => {
          const tb = document.querySelector(".topbar");
          if (tb) tb.style.position = "";
        });
      }
      await page.setViewportSize({ width: 1280, height: 820 });

      // 11. Notifications & Webhooks (trigger real saved-target test button so green ok banner shows!)
      await page.goto(`${BASE_URL}/#notifications`, { waitUntil: "networkidle" });
      await switchLang(page, lang);
      await settleUI(page);
      const testHookBtn = page.locator(".trow-group .cell-actions button").first();
      if (await testHookBtn.count()) {
        await testHookBtn.click();
        await page.waitForSelector(".trow-extra", { timeout: 5_000 }).catch(() => {});
        await page.waitForTimeout(300);
      }
      await page.mouse.move(0, 0);
      await page.screenshot({ path: join(dir, "notifications-webhooks.png"), fullPage: true });

      // 12. Add Webhook form open (shows event chips + test delivery button)
      const addHookBtn = page.locator("section.panel").first().locator(".panel-actions button").first();
      if (await addHookBtn.count()) {
        await addHookBtn.click();
        await settleUI(page);
        const hookForm = page.locator("form.subpanel").first();
        await hookForm.scrollIntoViewIfNeeded();
        await page.waitForTimeout(200);
        await hookForm.screenshot({ path: join(dir, "webhook-create.png") });
      }

      // 13. Backups history (shows verified badges, download, globals & recovery kit buttons)
      await page.setViewportSize({ width: 1280, height: 540 });
      await page.goto(`${BASE_URL}/#backups`, { waitUntil: "networkidle" });
      await switchLang(page, lang);
      await page.mouse.move(0, 0);
      await settleUI(page);
      await page.screenshot({ path: join(dir, "backups-history.png"), fullPage: true });

      // 13b. Deep Verification Report Drawer (v0.5.x VerifyReportDrawer expanded on saas-prod)
      await page.setViewportSize({ width: 1280, height: 1120 });
      const saasRow = page.locator(".trow-group", { hasText: "saas-prod" }).first();
      const reportToggle = saasRow.locator('button[aria-controls^="verify-report-"]').first();
      if (await reportToggle.count()) {
        await reportToggle.click();
        await saasRow.locator('[id^="verify-report-"]').first().waitFor({ state: "visible", timeout: 8_000 });
        await page.waitForTimeout(500);
        await page.evaluate(() => {
          const tb = document.querySelector(".topbar");
          if (tb) tb.style.position = "static";
        });
        await saasRow.scrollIntoViewIfNeeded();
        await page.waitForTimeout(200);
        await saasRow.screenshot({ path: join(dir, "verify-report-drawer.png") });
        await page.evaluate(() => {
          const tb = document.querySelector(".topbar");
          if (tb) tb.style.position = "";
        });
      }
      await page.setViewportSize({ width: 1280, height: 820 });

      console.log(`   captured 17 healthy screenshots for locale=${lang} -> ${dir}`);
    }

    // 14. Trigger one real failed backup task (drop staging_app DB so pg_dump fails authentically)
    //     to capture genuine error_class + remediation troubleshooting screenshot without tainting healthy shots.
    console.log("   triggering one authentic failed backup for error_class / troubleshooting screenshot...");
    run("docker", ["exec", PG_CONTAINER, "psql", "-U", "postgres", "-c", "DROP DATABASE IF EXISTS staging_app WITH (FORCE);"]);
    const stagingDb = createdDBs.find((d) => d.name === "staging-app");
    if (stagingDb) {
      const failTask = await apiFetch(jar, "POST", `/api/databases/${stagingDb.id}/backups`);
      const deadline = Date.now() + 30_000;
      while (Date.now() < deadline) {
        const res = await apiFetch(jar, "GET", "/api/tasks?limit=20");
        const hit = (res.tasks ?? []).find((t) => t.id === failTask.id);
        if (hit && hit.status === "failed") break;
        await sleep(500);
      }
      for (const lang of ["zh", "en"]) {
        const dir = join(OUT_ROOT, lang);
        await page.setViewportSize({ width: 1280, height: 640 });
        await page.goto(`${BASE_URL}/#backups`, { waitUntil: "networkidle" });
        await switchLang(page, lang);
        await page.mouse.move(0, 0);
        await settleUI(page);
        const backupsPanel = page.locator("section.panel").first();
        await backupsPanel.scrollIntoViewIfNeeded();
        await page.waitForTimeout(200);
        await backupsPanel.screenshot({ path: join(dir, "backup-error-detail.png") });
      }
      console.log("   captured backup-error-detail.png (zh + en)");
    }

    console.log("DONE: All 28 bilingual screenshots (14 zh + 14 en) captured cleanly.");
  } finally {
    if (browser) await browser.close().catch(() => {});
    if (appProc && appProc.exitCode === null) {
      appProc.kill("SIGTERM");
      await sleep(500);
      if (appProc.exitCode === null) appProc.kill("SIGKILL");
    }
    if (sink) sink.server.close();
    tryDockerRm(PG_CONTAINER);
    tryDockerRm(SILO_CONTAINER);
    tryDockerRm(SFTP_CONTAINER);
    tryDockerRm(DAV_CONTAINER);
    try {
      rmSync(workDir, { recursive: true, force: true });
    } catch {
      try {
        execFileSync("docker", ["run", "--rm", "--user", "0:0", "-v", `${workDir}:/clean`, "alpine:latest", "sh", "-c", "rm -rf /clean/*"], { stdio: "ignore" });
        rmSync(workDir, { recursive: true, force: true });
      } catch {}
    }
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
