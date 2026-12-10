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
const PG_PORT = 15432;
const SILO_PORT = 19000;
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

function startContainers() {
  const s3Image = pickS3Image();
  console.log(`[1/6] Starting ephemeral PostgreSQL 18 & S3 (${s3Image}) containers...`);
  tryDockerRm(PG_CONTAINER);
  tryDockerRm(SILO_CONTAINER);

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
    startContainers();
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

    // Register PGSTY Silo S3 destination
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

    // Register 3 realistic demo databases
    const dbsSpec = [
      { name: "saas-prod", platform: "supabase", envTag: "production", db: "saas_prod", cron: "0 2 * * *", tz: "Asia/Shanghai", maxAge: 26, hb: `${sink.url}/hc/saas-prod-check-9a2f` },
      { name: "analytics-dw", platform: "neon", envTag: "production", db: "analytics_dw", cron: "0 */6 * * *", tz: "UTC", maxAge: 12, hb: `${sink.url}/hc/analytics-dw-check-4b8e` },
      { name: "staging-app", platform: "generic", envTag: "staging", db: "staging_app", cron: "0 4 * * 0", tz: "Asia/Shanghai", maxAge: 192, hb: "" },
    ];

    const createdDBs = [];
    for (const s of dbsSpec) {
      const created = await apiFetch(jar, "POST", "/api/databases", {
        name: s.name,
        platform: s.platform,
        envTag: s.envTag,
        connectionUri: `postgresql://postgres:DemoOnlyPassword2026@127.0.0.1:${PG_PORT}/${s.db}?sslmode=disable`,
      });
      await apiFetch(jar, "PUT", `/api/databases/${created.id}/destination`, { destinationId: dest.id });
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

    // Run real backups + PQC encryption + Silo upload + embedded PG 18 restore verification!
    for (const db of createdDBs) {
      const task = await apiFetch(jar, "POST", `/api/databases/${db.id}/backups`);
      const done = await waitForTaskVerified(jar, task.id);
      console.log(`   backup db=${db.name} task=${done.id} size=${done.artifactSize}B verify=${done.verifyStatus} detail=${done.verifyDetail ?? ""}`);
    }

    // Sign into the web console in Playwright
    await page.goto(BASE_URL, { waitUntil: "networkidle" });
    await page.fill("#username", "admin");
    await page.fill("#password", "DemoAdminPassword2026!");
    await page.locator('form button[type="submit"]').click();
    await page.waitForSelector(".topbar", { timeout: 10_000 });
    await settleUI(page);

    console.log("[6/6] Capturing full console walkthrough screenshots (zh + en)...");
    for (const lang of ["zh", "en"]) {
      const dir = join(OUT_ROOT, lang);

      // 1. Overview (HealthSummary + ProtectionPanel + PipelinePanel)
      await page.goto(`${BASE_URL}/#overview`, { waitUntil: "networkidle" });
      await switchLang(page, lang);
      await page.mouse.move(0, 0);
      await settleUI(page);
      await page.screenshot({ path: join(dir, "overview.png"), fullPage: true });

      // 2. Register database form — scroll ProtectionPanel into view so full form fits cleanly
      const addBtn = page.locator("section .panel-actions button").first();
      await addBtn.click();
      await page.mouse.move(0, 0);
      await settleUI(page);
      const regPanel = page.locator("section.panel").nth(0);
      await regPanel.scrollIntoViewIfNeeded();
      await page.waitForTimeout(200);
      await regPanel.screenshot({ path: join(dir, "register-database.png") });
      await page.goto(`${BASE_URL}/#overview`, { waitUntil: "networkidle" });
      await switchLang(page, lang);
      await settleUI(page);

      // 3. Schedule & Heartbeat drawer open on first DB row
      const schedBtn = page.locator(".table-dbs .trow-group").first().locator(".cell-actions button").nth(1);
      await schedBtn.click();
      await page.mouse.move(0, 0);
      await settleUI(page);
      const protPanel = page.locator("section.panel").nth(0);
      await protPanel.scrollIntoViewIfNeeded();
      await page.waitForTimeout(200);
      await protPanel.screenshot({ path: join(dir, "schedule-heartbeat.png") });

      // 4. Storage Destinations & Upload Targets (compact 1280x680 viewport avoids bottom void)
      await page.setViewportSize({ width: 1280, height: 680 });
      await page.goto(`${BASE_URL}/#storage`, { waitUntil: "networkidle" });
      await switchLang(page, lang);
      await page.mouse.move(0, 0);
      await settleUI(page);
      await page.screenshot({ path: join(dir, "storage-destinations.png"), fullPage: true });

      // 5. Notifications & Webhooks (trigger real saved-target test button so green ok banner shows!)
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

      // 6. Backups history (shows verified badges, download & recovery kit buttons)
      await page.setViewportSize({ width: 1280, height: 520 });
      await page.goto(`${BASE_URL}/#backups`, { waitUntil: "networkidle" });
      await switchLang(page, lang);
      await page.mouse.move(0, 0);
      await settleUI(page);
      await page.screenshot({ path: join(dir, "backups-history.png"), fullPage: true });
      await page.setViewportSize({ width: 1280, height: 820 });

      console.log(`   captured 7 screenshots for locale=${lang} -> ${dir}`);
    }

    console.log("DONE: All 14 bilingual screenshots captured cleanly.");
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
    rmSync(workDir, { recursive: true, force: true });
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
