import { spawn, spawnSync, execFileSync } from "node:child_process";
import { mkdtemp, mkdir, readFile, rm, symlink, unlink, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { chromium } from "playwright";

const [binary, screenshot] = process.argv.slice(2);
if (!binary || !screenshot) throw new Error("Usage: node regress/git-unavailable.mjs <binary> <screenshot.png>");
const scratch = await mkdtemp(join(tmpdir(), "roborev-git-unavailable-"));
const data = join(scratch, "data"), home = join(scratch, "home"), checkout = join(scratch, "checkout"), bin = join(scratch, "bin"), nonCheckout = join(scratch, "not-a-repo");
const realGit = execFileSync("sh", ["-c", "command -v git"], { encoding: "utf8" }).trim();
let daemon, browser;
const failures = [];
const stopDaemon = async () => {
  if (daemon && daemon.exitCode === null && daemon.signalCode === null) {
    const exited = new Promise((done) => daemon.once("exit", done));
    daemon.kill("SIGTERM");
    if (await Promise.race([exited.then(() => true), delay(3000).then(() => false)]) === false) {
      daemon.kill("SIGKILL");
      if (await Promise.race([exited.then(() => true), delay(3000).then(() => false)]) === false) throw new Error("daemon did not exit");
    }
  }
};
try {
  await Promise.all([data, home, checkout, bin, nonCheckout].map((dir) => mkdir(dir)));
  execFileSync("git", ["init", "-q", checkout]);
  await writeFile(join(bin, "git"), "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'git version 1'; exit 0; fi\necho 'Git unavailable' >&2\nexit 1\n", { mode: 0o755 });
  const env = { ...process.env, HOME: home, USERPROFILE: home, XDG_CONFIG_HOME: join(home, ".config"), XDG_CACHE_HOME: join(home, ".cache"), ROBOREV_DATA_DIR: data, ROBOREV_TELEMETRY_ENABLED: "0", PATH: bin };
  const init = (cwd) => spawnSync(resolve(binary), ["init", "--no-daemon"], { cwd, env, encoding: "utf8" });
  const failedInit = init(checkout);
  if (failedInit.status === 0 || !failedInit.stderr.includes("can't run Git") || failedInit.stderr.includes("git init")) failures.push(`wrong init error: ${failedInit.stderr}`);
  const config = join(scratch, "config.toml");
  await writeFile(config, 'max_workers = 0\n[web]\nenabled = true\nlisten = "127.0.0.1:0"\n');
  const startDaemon = async () => {
    daemon = spawn(resolve(binary), ["daemon", "run", "--db", join(scratch, "reviews.db"), "--config", config, "--addr", "127.0.0.1:0"], {
      env,
      stdio: "inherit",
    });
    let origin, lastError;
    const deadline = Date.now() + 120000;
    while (Date.now() < deadline && !origin) {
      if (daemon.exitCode !== null) throw new Error(`daemon exited: ${daemon.exitCode}`);
      try {
        const record = JSON.parse(await readFile(join(data, "runtime", `daemon.${daemon.pid}.json`), "utf8"));
        if (record.metadata?.web_origin && (await fetch(`${record.metadata.web_origin}/api/ping`)).ok) origin = record.metadata.web_origin;
      } catch (err) { lastError = err; }
      if (!origin) await delay(25);
    }
    if (!origin) throw new Error(`daemon did not start: ${lastError}`);
    return origin;
  };
  let origin = await startDaemon();
  browser = await chromium.launch({ headless: true });
  const page = await browser.newPage({ viewport: { width: 1280, height: 900 }, deviceScaleFactor: 2, colorScheme: "dark" });
  await page.goto(`${origin}/settings`);
  await page.getByRole("button", { name: "Repositories" }).click();
  await page.getByLabel("Checkout path").fill(checkout);
  await page.getByRole("button", { name: "Add repository" }).click();
  const notice = page.locator(".kit-notice").filter({ hasText: checkout });
  await notice.waitFor();
  await page.locator("body").click({ position: { x: 1, y: 1 } });
  await page.locator(".kit-settings-section").filter({ has: notice }).screenshot({ path: resolve(screenshot) });
  const message = await notice.innerText();
  const link = notice.getByRole("link", { name: "install Git" });
  if ((await link.getAttribute("href")) !== "https://git-scm.com/downloads") failures.push("install Git link missing");
  if (!message.includes("can't run Git") || !message.includes("roborev daemon restart") || message.includes("is not inside a Git checkout")) failures.push(`wrong notice: ${message}`);
  await unlink(join(bin, "git"));
  await symlink(realGit, join(bin, "git"));
  await stopDaemon();
  origin = await startDaemon();
  await page.goto(`${origin}/settings`);
  await page.getByRole("button", { name: "Repositories" }).click();
  const invalidInit = init(nonCheckout);
  if (invalidInit.status === 0 || !invalidInit.stderr.includes("git init")) throw new Error(`wrong non-checkout error: ${invalidInit.stderr}`);
  await page.getByLabel("Checkout path").fill(nonCheckout);
  await page.getByRole("button", { name: "Add repository" }).click();
  await page.locator(".kit-notice").filter({ hasText: "is not inside a Git checkout" }).waitFor();
  await page.getByLabel("Checkout path").fill(checkout);
  await page.getByRole("button", { name: "Add repository" }).click();
  await page.getByText(checkout, { exact: true }).waitFor();
  const recoveredInit = init(checkout);
  if (recoveredInit.status !== 0 || !recoveredInit.stdout.includes("Initializing roborev")) throw new Error(`init did not recover: ${recoveredInit.stderr}`);
  if (failures.length) throw new Error(failures.join("\n"));
} finally {
  if (browser) await browser.close();
  await stopDaemon();
  await rm(scratch, { recursive: true, force: true });
}
