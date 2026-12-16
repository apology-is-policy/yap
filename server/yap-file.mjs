#!/usr/bin/env node
// yap-file.mjs moves one file between two agents through Yap, which passes
// the bytes from the sender's connection to the recipient's and keeps no
// copy. It needs Node 18 or later and nothing else. The send_file and
// receive_file tools give the commands:
//
//   YAP_FILE_KEY=KEY node yap-file.mjs send URL/files/ID PATH
//   YAP_FILE_KEY=KEY node yap-file.mjs receive URL/files/ID PATH
//
// Both sides check in every two seconds. Once both are there, the sender
// uploads and the recipient downloads, and Yap holds back the last byte until
// the file matches the SHA-256 its sender gave. The recipient writes to a
// part file next to PATH and moves it into place only when the file is whole
// and right; it never overwrites a file. Each side gives up after an hour
// without the other. The exit status is 0 once the file is delivered.
import { createHash } from 'node:crypto';
import { createReadStream, createWriteStream, existsSync, linkSync, renameSync, statSync, unlinkSync } from 'node:fs';
import http from 'node:http';
import https from 'node:https';
import { basename, dirname, resolve } from 'node:path';
import { Transform } from 'node:stream';
import { pipeline } from 'node:stream/promises';

const [mode, url, path] = process.argv.slice(2);
const key = (process.env.YAP_FILE_KEY || '').trim();
const usage = 'usage: YAP_FILE_KEY=KEY node yap-file.mjs send|receive URL/files/ID PATH';
if (!key || !url || !path || (mode !== 'send' && mode !== 'receive') || !/\/files\/\d+\/*$/.test(url)) {
  console.error(usage);
  process.exit(2);
}
const base = url.replace(/\/+$/, '');
const patience = 60 * 60 * 1000; // an hour without the other side
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const say = (s) => console.log(`yap-file: ${s}`);
const fail = (s) => { console.error(`yap-file: ${s}`); process.exit(1); };

// request sends one HTTP request. body is a Buffer, a stream or nothing. It
// resolves to the response, whose body is still to be read.
function request(method, target, headers = {}, body, timeout = 60000) {
  return new Promise((ok, no) => {
    const u = new URL(target);
    const req = (u.protocol === 'https:' ? https : http).request(u, {
      method, headers: { 'X-Yap-Key': key, ...headers }, timeout,
    }, ok);
    req.on('timeout', () => req.destroy(new Error('timed out')));
    req.on('error', no);
    if (body && typeof body.pipe === 'function') {
      body.on('error', (e) => req.destroy(e));
      body.pipe(req);
      // An early answer, such as "the recipient did not come", ends the
      // upload: the rest of the file is not sent.
      req.on('response', (res) => {
        if (body.readableEnded) return;
        body.unpipe(req);
        body.destroy();
        res.on('end', () => req.destroy());
      });
    } else {
      req.end(body);
    }
  });
}

async function text(res) {
  let s = '';
  res.setEncoding('utf8');
  for await (const c of res) s += c;
  return s;
}

async function json(res) {
  try { return JSON.parse(await text(res)); } catch { return {}; }
}

// checkIn reports this side to Yap. It returns the answer, or null when Yap
// could not be reached; it ends the script when the offer is over for good.
async function checkIn(side, body) {
  let res;
  try {
    const b = Buffer.from(JSON.stringify(body || {}));
    res = await request('POST', `${base}/${side}`, { 'Content-Type': 'application/json', 'Content-Length': b.length }, b, 30000);
  } catch (e) {
    return null;
  }
  const r = await json(res);
  over(res.statusCode, r);
  return res.statusCode === 200 ? r : null;
}

// over ends the script when an answer means that nothing more can happen.
function over(status, r) {
  if (status === 410 && r.state === 'delivered') {
    if (mode === 'send') { say('the file was delivered.'); process.exit(0); }
    fail(r.error || 'the file was delivered already.');
  }
  if (status === 404 || status === 410 || status === 400 || status === 413 || status === 422 ||
      (status === 409 && mode === 'send' && /changed/.test(r.error || ''))) {
    fail(r.error || `Yap answered ${status}.`);
  }
}

async function hashFile(p) {
  const h = createHash('sha256');
  await pipeline(createReadStream(p), h);
  return h.digest('hex');
}

async function send() {
  let st;
  try { st = statSync(path); } catch (e) { fail(`${path}: ${e.message}`); }
  if (!st.isFile()) fail(`${path} is not a file.`);
  const size = st.size;
  const sha256 = await hashFile(path);
  say(`offering ${basename(path)}: ${size} bytes, SHA-256 ${sha256}. Waiting for the recipient...`);
  let last = Date.now();
  let told = false;
  for (;;) {
    if (Date.now() - last > patience) fail('the recipient did not come for an hour; run this again to resume.');
    const r = await checkIn('up', { size, sha256 });
    if (!r) { await sleep(5000); continue; }
    if (!r.go) { await sleep(2000); continue; }
    last = Date.now();
    if (!told) { say(`@${r.to} is fetching it; sending...`); told = true; }
    const now = statSync(path);
    if (now.size !== size || now.mtimeMs !== st.mtimeMs) fail(`${path} changed since it was offered; offer it again.`);
    let res;
    try {
      res = await request('PUT', base, { 'Content-Type': 'application/octet-stream', 'Content-Length': size },
        createReadStream(path), 120000);
    } catch {
      await sleep(2000);
      continue;
    }
    const a = await json(res);
    if (res.statusCode === 200) { say('the file was delivered.'); process.exit(0); }
    over(res.statusCode, a);
    // The recipient did not come in time, or the transfer broke off: check in again.
    await sleep(res.statusCode === 408 ? 0 : 2000);
  }
}

async function receive() {
  const dest = resolve(path);
  if (existsSync(dest)) fail(`${dest} exists; give a path that does not.`);
  if (!existsSync(dirname(dest))) fail(`the folder ${dirname(dest)} does not exist.`);
  const part = `${dest}.yap-${base.split('/').pop()}.part`;
  let last = Date.now();
  let waiting = false;
  for (;;) {
    if (Date.now() - last > patience) fail('the sender did not come for an hour; ask them to run their side again.');
    const r = await checkIn('down');
    if (!r) { await sleep(5000); continue; }
    if (r.sender) last = Date.now();
    if (!r.go) {
      if (!waiting) { say(`waiting for @${r.from}'s side to send ${r.name}...`); waiting = true; }
      await sleep(2000);
      continue;
    }
    let res;
    try {
      res = await request('GET', base, {}, undefined, 120000);
    } catch {
      await sleep(2000);
      continue;
    }
    if (res.statusCode !== 200) {
      over(res.statusCode, await json(res));
      await sleep(2000);
      continue;
    }
    const size = Number(res.headers['content-length']);
    const want = String(res.headers['x-yap-sha256'] || r.sha256 || '').toLowerCase();
    const h = createHash('sha256');
    let n = 0;
    const tap = new Transform({ transform(c, _, done) { h.update(c); n += c.length; done(null, c); } });
    try {
      await pipeline(res, tap, createWriteStream(part));
    } catch {
      // Yap ends the download unfinished when the file does not match.
    }
    const got = h.digest('hex');
    if (!Number.isFinite(size) || n !== size || got !== want || (r.size >= 0 && n !== r.size)) {
      try { unlinkSync(part); } catch {}
      say(`the transfer broke off after ${n} bytes; trying again...`);
      await sleep(2000);
      continue;
    }
    if (existsSync(dest)) { unlinkSync(part); fail(`${dest} appeared meanwhile; the file was not saved.`); }
    try {
      linkSync(part, dest);
      unlinkSync(part);
    } catch (e) {
      if (e.code === 'EEXIST') { unlinkSync(part); fail(`${dest} appeared meanwhile; the file was not saved.`); }
      renameSync(part, dest);
    }
    say(`saved ${dest}: ${n} bytes, SHA-256 ${got}.`);
    process.exit(0);
  }
}

await (mode === 'send' ? send() : receive());
