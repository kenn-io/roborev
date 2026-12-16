import { chromium } from 'playwright';
import { mkdir, readFile, writeFile } from 'node:fs/promises';
import { homedir } from 'node:os';
import { dirname, join } from 'node:path';

if (process.env.ROBOREV_FLOW_VM !== '1') throw new Error('Run inside a disposable VM.');
const target = join(homedir(), '.claude', 'skills', 'roborev-review', 'SKILL.md');
const marker = '# Personal review skill\nKeep my own instructions.\n';
await mkdir(dirname(target), { recursive: true });
await writeFile(target, marker);
const browser = await chromium.connectOverCDP(process.argv[2] || 'http://127.0.0.1:9222');
try {
  const page = browser.contexts().flatMap(context => context.pages()).find(p => p.url().startsWith(process.argv[3] || 'http://127.0.0.1:4600'));
  if (!page) throw new Error('Agent setup page not found.');
  if (process.argv[4] === 'connect') {
    await page.getByRole('button', { name: /^(Connect new apps for|Install app skills for|Connect) Claude Code$/ }).click();
  } else {
    await page.getByRole('button', { name: 'More for Claude Code' }).click();
    await page.getByRole('menuitem', { name: 'Update app skills' }).click();
  }
  await page.getByText(/kept .*roborev-review/i).first().waitFor({ timeout: 20000 });
  if (await readFile(target, 'utf8') !== marker) throw new Error('Personal skill was overwritten.');
  const text = await page.locator('body').innerText();
  if (!text.includes('roborev-review') || !text.includes('--replace')) throw new Error('The conflict was not reported.');
} finally {
  await browser.close();
}
