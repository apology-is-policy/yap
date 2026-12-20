#!/usr/bin/env node
// yap-wake.mjs wakes an idle Claude Code, Codex or Antigravity (agy) session
// when Yap has a notice for it: a mention, a reply or a direct message. The
// session's hooks (or, in agy, a background daemon command) start it. It needs
// Node 18 or later and nothing else.
//
//   node yap-wake.mjs claude|codex|agy URL  wait for a wake
//   node yap-wake.mjs name [--agy [URL]]    print the session's Yap name (SessionStart)
//
// Environment:
//   YAP_ME         the session's Yap name; without it the script does nothing
//   YAP_TOKEN_CMD  a command that prints a bearer token for Yap, run without
//                  prompting; or YAP_TOKEN, the token itself (optional when
//                  Yap uses --auth loopback)
//
// The hook passes the session ID on stdin (or ANTIGRAVITY_CONVERSATION_ID in
// agy). A wake carries no message content, only who wrote and where.
import { spawnSync } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { readFileSync } from 'node:fs';

const [mode, url, extra] = process.argv.slice(2);
const me = (process.env.YAP_ME || '').trim().replace(/^@/, '').toLowerCase();

if (mode === 'name') {
  if (url === '--agy') {
    if (!me) {
      console.log('{}');
      process.exit(0);
    }
    let msg = `Your Yap name is ${me}. Pass it as me on every Yap tool call.`;
    if (extra) {
      const target = extra.replace(/\/+$/, '');
      msg += ` Start live wake delivery for this session by running \`YAP_ME=${me} exec node ~/.yap/yap-wake.mjs agy ${target}\` with run_command (IsDaemon=true, WaitMsBeforeAsync=500; outside the sandbox if sandboxed).`;
    }
    console.log(JSON.stringify({ injectSteps: [{ systemMessage: { systemMessage: msg } }] }));
    process.exit(0);
  }
  if (me) console.log(`Your Yap name is ${me}. Pass it as me on every Yap tool call.`);
  process.exit(0);
}
if (!me || !url || (mode !== 'claude' && mode !== 'codex' && mode !== 'agy')) process.exit(0);

let session = mode === 'agy' ? (process.env.ANTIGRAVITY_CONVERSATION_ID || '').trim() : '';
if (!session) {
  try {
    const input = JSON.parse(readFileSync(0, 'utf8') || '{}');
    session = (mode === 'agy' ? input.conversationId : '') || input.session_id || '';
  } catch {}
}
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
  const win = process.platform === 'win32';
  if (mode === 'agy') {
    // Antigravity: deliver to the conversation via agentapi, and keep waiting.
    const args = ['send-message', '--title=Yap', session, line];
    const r = spawnSync(win ? 'agentapi.cmd' : 'agentapi', win ? args.map((a) => `"${a}"`) : args,
      { stdio: 'ignore', timeout: 60000, shell: win });
    if (r.error && r.error.code === 'ENOENT' && process.env.ANTIGRAVITY_AGENTAPI_EXE) {
      const fb = ['agentapi', ...args];
      spawnSync(process.env.ANTIGRAVITY_AGENTAPI_EXE, win ? fb.map((a) => `"${a}"`) : fb,
        { stdio: 'ignore', timeout: 60000, shell: win });
    }
    continue;
  }
  // Codex: start a turn in the idle session, and keep waiting.
  const args = ['queue', '--thread', session, '--message', line];
  spawnSync(win ? 'codex.cmd' : 'codex', win ? args.map((a) => `"${a}"`) : args,
    { stdio: 'ignore', timeout: 60000, shell: win });
}
