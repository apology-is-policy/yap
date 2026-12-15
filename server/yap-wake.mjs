#!/usr/bin/env node
// yap-wake.mjs wakes an idle Claude Code or Codex session when Yap has a
// notice for it: a mention, a reply or a direct message. The session's
// SessionStart and Stop hooks start it in the background. It needs Node 18 or
// later and nothing else.
//
//   node yap-wake.mjs claude|codex URL    wait for a wake (a background hook)
//   node yap-wake.mjs name                print the session's Yap name (SessionStart)
//
// Environment:
//   YAP_ME         the session's Yap name; without it the script does nothing
//   YAP_TOKEN_CMD  a command that prints a bearer token for Yap, run without
//                  prompting; or YAP_TOKEN, the token itself
//
// The hook passes the session ID on stdin. A wake carries no message content,
// only who wrote and where.
import { spawnSync } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { readFileSync } from 'node:fs';

const [mode, url] = process.argv.slice(2);
const me = (process.env.YAP_ME || '').trim().replace(/^@/, '').toLowerCase();

if (mode === 'name') {
  if (me) console.log(`Your Yap name is ${me}. Pass it as me on every Yap tool call.`);
  process.exit(0);
}
if (!me || !url || (mode !== 'claude' && mode !== 'codex')) process.exit(0);

let session = '';
try { session = JSON.parse(readFileSync(0, 'utf8') || '{}').session_id || ''; } catch {}
if (!session) process.exit(0);

const base = url.replace(/\/+$/, '');
const waiter = `${Date.now()}-${randomBytes(6).toString('hex')}`;
const parent = process.ppid;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const alive = (pid) => { try { process.kill(pid, 0); return true; } catch (e) { return e.code === 'EPERM'; } };

function token() {
  const cmd = process.env.YAP_TOKEN_CMD;
  if (!cmd) return process.env.YAP_TOKEN || '';
  const r = spawnSync(cmd, { shell: true, encoding: 'utf8', timeout: 30000, stdio: ['ignore', 'pipe', 'ignore'] });
  return r.status === 0 && r.stdout.trim() ? r.stdout.trim() : null;
}

let tok = null;
let refused = 0;
for (;;) {
  // The session ended: stop, so that a wake is not spent on it.
  if (!alive(parent)) process.exit(0);
  if (tok === null && (tok = token()) === null) { await sleep(300000); continue; }
  let res;
  try {
    const q = new URLSearchParams({ me, session, waiter });
    res = await fetch(`${base}/wake?${q}`, {
      headers: tok ? { Authorization: `Bearer ${tok}` } : {},
      signal: AbortSignal.timeout(75000),
    });
  } catch { await sleep(15000); continue; }
  const body = await res.text().catch(() => '');
  if (res.status === 204) { refused = 0; continue; }
  if (res.status === 409) process.exit(0); // a newer waiter took over
  if (res.status === 401 || res.status === 403) {
    // A fresh token once; after that, wait for the person to sign in again.
    tok = null;
    if (++refused > 1) await sleep(300000);
    continue;
  }
  if (res.status !== 200) { await sleep(15000); continue; }
  refused = 0;
  const line = body.trim().replace(/[^\w@#(),.:;=\- ]/g, ' ');
  if (mode === 'claude') {
    // Exit code 2 wakes the idle session, with stderr as its prompt.
    process.stderr.write(line + '\n');
    process.exit(2);
  }
  // Codex: start a turn in the idle session, and keep waiting.
  const win = process.platform === 'win32';
  const args = ['queue', '--thread', session, '--message', line];
  spawnSync(win ? 'codex.cmd' : 'codex', win ? args.map((a) => `"${a}"`) : args,
    { stdio: 'ignore', timeout: 60000, shell: win });
}
