// MC Server Manager on the web.
// Accounts live here. Minecraft servers never do: they run on the user's own PCs, and
// this only relays messages between the browser and the PC program ("agent").
import { DurableObject } from 'cloudflare:workers';

const DAY = 86400000, SESSION = 30 * DAY, LINK_TTL = 15 * 60000;
const json = (o, status = 200, headers = {}) => new Response(JSON.stringify(o), { status, headers: { 'content-type': 'application/json', 'cache-control': 'no-store', ...headers } });
const hex = (b) => [...new Uint8Array(b)].map((x) => x.toString(16).padStart(2, '0')).join('');
const rand = (n) => hex(crypto.getRandomValues(new Uint8Array(n)));
const sha = async (s) => hex(await crypto.subtle.digest('SHA-256', new TextEncoder().encode(s)));
const same = (a, b) => { if (a.length !== b.length) return false; let d = 0; for (let i = 0; i < a.length; i++) d |= a.charCodeAt(i) ^ b.charCodeAt(i); return d === 0; };
class Err extends Error { constructor(s, m) { super(m); this.status = s; } }

export default {
  async fetch(req, env) {
    const { pathname } = new URL(req.url);
    if (pathname.startsWith('/api/') || pathname === '/ws' || pathname === '/agent')
      return env.PANEL.get(env.PANEL.idFromName('panel')).fetch(req);
    return env.ASSETS.fetch(req);
  },
};

export class Panel extends DurableObject {
  constructor(ctx, env) {
    super(ctx, env);
    this.sql = ctx.storage.sql;
    this.sql.exec(`
      CREATE TABLE IF NOT EXISTS users(id TEXT PRIMARY KEY, name TEXT NOT NULL, lname TEXT NOT NULL UNIQUE, salt TEXT NOT NULL, hash TEXT NOT NULL, created INTEGER NOT NULL);
      CREATE TABLE IF NOT EXISTS sessions(hash TEXT PRIMARY KEY, uid TEXT NOT NULL, exp INTEGER NOT NULL);
      CREATE TABLE IF NOT EXISTS devices(id TEXT PRIMARY KEY, uid TEXT NOT NULL, name TEXT NOT NULL, hash TEXT NOT NULL UNIQUE, created INTEGER NOT NULL, seen INTEGER NOT NULL);
      CREATE TABLE IF NOT EXISTS links(code TEXT PRIMARY KEY, secret TEXT NOT NULL UNIQUE, name TEXT NOT NULL, exp INTEGER NOT NULL, uid TEXT);`);
    this.hits = new Map(); // rate limits, in memory
    ctx.setWebSocketAutoResponse(new WebSocketRequestResponsePair('ping', 'pong'));
  }
  one(q, ...a) { return this.sql.exec(q, ...a).toArray()[0]; }
  limit(key, max, ms) {
    const now = Date.now(), h = this.hits.get(key);
    if (this.hits.size > 5000) for (const [k, v] of this.hits) if (v.until < now) this.hits.delete(k);
    if (!h || h.until < now) { this.hits.set(key, { n: 1, until: now + ms }); return; }
    if (++h.n > max) throw new Err(429, 'Too many tries. Wait a few minutes and try again.');
  }
  async session(req) {
    const t = /(?:^|;\s*)s=([a-f0-9]{64})/.exec(req.headers.get('cookie') || '')?.[1];
    if (!t) return null;
    const h = await sha(t);
    const r = this.one('SELECT u.id, u.name, u.lname, u.salt, u.hash AS phash, s.hash AS sid FROM sessions s JOIN users u ON u.id=s.uid WHERE s.hash=? AND s.exp>?', h, Date.now());
    return r || null;
  }
  async newSession(uid) {
    const t = rand(32);
    this.sql.exec('DELETE FROM sessions WHERE exp<?', Date.now());
    this.sql.exec('INSERT INTO sessions VALUES(?,?,?)', await sha(t), uid, Date.now() + SESSION);
    return { 'set-cookie': `s=${t}; Path=/; HttpOnly; Secure; SameSite=Strict; Max-Age=${SESSION / 1000}` };
  }

  async fetch(req) {
    try { return await this.route(req); } catch (e) {
      if (e instanceof Err) return json({ error: e.message }, e.status);
      console.error(e); return json({ error: 'Something went wrong. Try again.' }, 500);
    }
  }

  async route(req) {
    const url = new URL(req.url), p = url.pathname, ip = req.headers.get('cf-connecting-ip') || 'local';

    if (p === '/agent') {
      const t = /^Bearer ([a-f0-9]{64})$/.exec(req.headers.get('authorization') || '')?.[1];
      const d = t && this.one('SELECT * FROM devices WHERE hash=?', await sha(t));
      if (!d) throw new Err(401, 'This PC is not linked.');
      if (req.headers.get('upgrade') !== 'websocket') throw new Err(426, 'WebSocket only');
      for (const old of this.ctx.getWebSockets('d:' + d.id)) old.close(4000, 'replaced');
      const [c, s] = Object.values(new WebSocketPair());
      this.ctx.acceptWebSocket(s, ['d:' + d.id, 'du:' + d.uid]);
      s.serializeAttachment({ k: 'd', id: d.id, uid: d.uid });
      this.sql.exec('UPDATE devices SET seen=? WHERE id=?', Date.now(), d.id);
      this.pushDevices(d.uid);
      if (this.ctx.getWebSockets('u:' + d.uid).length) s.send(JSON.stringify({ m: { t: 'sync' } }));
      return new Response(null, { status: 101, webSocket: c });
    }

    // Agent linking: no session yet, protected by an unguessable secret.
    if (p === '/api/link/start' && req.method === 'POST') {
      this.limit('link:' + ip, 20, 3600000);
      const b = await req.json().catch(() => ({}));
      const A = 'ABCDEFGHJKMNPQRSTUVWXYZ23456789', r = crypto.getRandomValues(new Uint8Array(8));
      const code = [...r].map((x) => A[x % A.length]).join(''), secret = rand(32);
      this.sql.exec('DELETE FROM links WHERE exp<?', Date.now());
      this.sql.exec('INSERT INTO links VALUES(?,?,?,?,NULL)', code, await sha(secret), String(b.name || 'My PC').slice(0, 40), Date.now() + LINK_TTL);
      return json({ code: code.slice(0, 4) + '-' + code.slice(4), secret });
    }
    if (p === '/api/link/poll' && req.method === 'POST') {
      const b = await req.json().catch(() => ({}));
      const l = this.one('SELECT * FROM links WHERE secret=? AND exp>?', await sha(String(b.secret || '')), Date.now());
      if (!l) return json({ expired: true });
      if (!l.uid) return json({ waiting: true });
      const token = rand(32), id = rand(8);
      this.sql.exec('DELETE FROM links WHERE code=?', l.code);
      this.sql.exec('INSERT INTO devices VALUES(?,?,?,?,?,?)', id, l.uid, l.name, await sha(token), Date.now(), Date.now());
      return json({ token, id, user: this.one('SELECT name FROM users WHERE id=?', l.uid).name });
    }

    // Everything below comes from a browser on this site.
    if (req.method === 'POST' || p === '/ws') {
      const o = req.headers.get('origin');
      if (!o || new URL(o).host !== url.host) throw new Err(403, 'Wrong site.');
    }
    const body = req.method === 'POST' ? await req.json().catch(() => { throw new Err(400, 'Bad request.'); }) : {};

    if (p === '/api/signup' || p === '/api/login') {
      const name = String(body.u || '').trim(), l = name.toLowerCase(), k = String(body.k || '');
      if (!/^[A-Za-z0-9_]{3,20}$/.test(name)) throw new Err(400, 'Usernames are 3 to 20 letters, numbers or _.');
      if (!/^[a-f0-9]{64}$/.test(k)) throw new Err(400, 'Bad request.');
      if (p === '/api/signup') {
        if (this.one('SELECT 1 AS x FROM users WHERE lname=?', l)) throw new Err(409, 'That username is taken. Pick another, or sign in.');
        this.limit('signup:' + ip, 5, 3600000);
        const id = rand(8), salt = rand(16);
        const hash = await sha(salt + k);
        try { this.sql.exec('INSERT INTO users VALUES(?,?,?,?,?,?)', id, name, l, salt, hash, Date.now()); } catch { throw new Err(409, 'That username is taken.'); }
        return json({ name }, 200, await this.newSession(id));
      }
      this.limit(`login:${ip}:${l}`, 8, 15 * 60000); this.limit('login:' + ip, 40, 15 * 60000); this.limit('login::' + l, 60, 15 * 60000);
      const u = this.one('SELECT * FROM users WHERE lname=?', l);
      const h = await sha((u ? u.salt : 'x') + k);
      if (!u || !same(h, u.hash)) throw new Err(401, 'Wrong username or password.');
      this.hits.delete(`login:${ip}:${l}`);
      return json({ name: u.name }, 200, await this.newSession(u.id));
    }

    const me = await this.session(req);
    if (p === '/api/me') return me ? json({ name: me.name }) : json({ error: 'Signed out' }, 401);
    if (!me) throw new Err(401, 'Sign in first.');

    if (p === '/ws') {
      if (req.headers.get('upgrade') !== 'websocket') throw new Err(426, 'WebSocket only');
      if (this.ctx.getWebSockets('u:' + me.id).length > 20) throw new Err(429, 'Too many open tabs.');
      const [c, s] = Object.values(new WebSocketPair()), cid = rand(6);
      this.ctx.acceptWebSocket(s, ['u:' + me.id, 'c:' + cid, 's:' + me.sid]);
      s.serializeAttachment({ k: 'u', uid: me.id, cid });
      s.send(JSON.stringify(this.deviceList(me.id)));
      for (const a of this.ctx.getWebSockets('du:' + me.id)) a.send(JSON.stringify({ cid, m: { t: 'sync' } }));
      return new Response(null, { status: 101, webSocket: c });
    }
    if (p === '/api/link/info') {
      this.limit('code:' + me.id, 30, 15 * 60000);
      const l = this.one('SELECT name FROM links WHERE code=? AND exp>? AND uid IS NULL', String(url.searchParams.get('code') || '').replace(/[^A-Za-z0-9]/g, '').toUpperCase(), Date.now());
      if (!l) throw new Err(404, 'That code is wrong or has expired. Open MC Server Link again for a new one.');
      return json(l);
    }
    if (req.method !== 'POST') throw new Err(404, 'Not found');

    if (p === '/api/logout') {
      this.sql.exec('DELETE FROM sessions WHERE hash=?', me.sid);
      for (const s of this.ctx.getWebSockets('s:' + me.sid)) s.close(4001, 'signed out');
      return json({ ok: 1 }, 200, { 'set-cookie': 's=; Path=/; HttpOnly; Secure; SameSite=Strict; Max-Age=0' });
    }
    if (p === '/api/password') {
      this.limit('pw:' + me.id, 8, 15 * 60000);
      if (!/^[a-f0-9]{64}$/.test(body.k || '') || !same(await sha(me.salt + String(body.old || '')), me.phash)) throw new Err(401, 'Your current password is wrong.');
      const salt = rand(16);
      this.sql.exec('UPDATE users SET salt=?, hash=? WHERE id=?', salt, await sha(salt + body.k), me.id);
      this.sql.exec('DELETE FROM sessions WHERE uid=?', me.id);
      for (const s of this.ctx.getWebSockets('u:' + me.id)) s.close(4001, 'password changed');
      return json({ ok: 1 }, 200, await this.newSession(me.id));
    }
    if (p === '/api/link/approve') {
      this.limit('code:' + me.id, 30, 15 * 60000);
      if (this.one('SELECT COUNT(*) AS n FROM devices WHERE uid=?', me.id).n >= 20) throw new Err(400, 'You can link up to 20 PCs. Remove one first.');
      const r = this.sql.exec('UPDATE links SET uid=? WHERE code=? AND exp>? AND uid IS NULL', me.id, String(body.code || '').replace(/[^A-Za-z0-9]/g, '').toUpperCase(), Date.now());
      if (!r.rowsWritten) throw new Err(404, 'That code is wrong or has expired. Open MC Server Link again for a new one.');
      return json({ ok: 1 });
    }
    if (p === '/api/device/rename') {
      const n = String(body.name || '').trim().slice(0, 40); if (!n) throw new Err(400, 'Type a name.');
      this.sql.exec('UPDATE devices SET name=? WHERE id=? AND uid=?', n, String(body.id), me.id); this.pushDevices(me.id); return json({ ok: 1 });
    }
    if (p === '/api/device/remove') {
      const d = this.one('SELECT id FROM devices WHERE id=? AND uid=?', String(body.id), me.id); if (!d) throw new Err(404, 'Not found');
      this.sql.exec('DELETE FROM devices WHERE id=?', d.id);
      for (const s of this.ctx.getWebSockets('d:' + d.id)) s.close(4003, 'unlinked');
      this.pushDevices(me.id); return json({ ok: 1 });
    }
    throw new Err(404, 'Not found');
  }

  deviceList(uid, gone) {
    return { t: 'devices', list: this.sql.exec('SELECT id, name, seen FROM devices WHERE uid=? ORDER BY created', uid).toArray()
      .map((d) => ({ ...d, online: this.ctx.getWebSockets('d:' + d.id).some((s) => s !== gone && s.readyState === 1) })) };
  }
  pushDevices(uid, gone) {
    const m = JSON.stringify(this.deviceList(uid, gone));
    for (const s of this.ctx.getWebSockets('u:' + uid)) try { s.send(m); } catch {}
  }
  agentOf(uid, id) {
    if (!/^[a-f0-9]{16}$/.test(id || '')) return null;
    const s = this.ctx.getWebSockets('d:' + id).find((x) => x.readyState === 1);
    return s && s.deserializeAttachment().uid === uid ? s : null;
  }

  webSocketMessage(ws, data) {
    const a = ws.deserializeAttachment();
    // File chunks between two PCs of the same user: 16 bytes of target id, then the chunk.
    if (typeof data !== 'string') {
      if (a.k !== 'd' || data.byteLength < 17) return;
      const buf = new Uint8Array(data), to = this.agentOf(a.uid, new TextDecoder().decode(buf.subarray(0, 16)));
      if (!to) return;
      buf.set(new TextEncoder().encode(a.id), 0);
      to.send(buf); return;
    }
    if (data.length > 600000) return;
    let d; try { d = JSON.parse(data); } catch { return; }
    if (!d || typeof d.m !== 'object' || !d.m) return;
    if (a.k === 'u') {
      const s = this.agentOf(a.uid, d.to);
      if (s) s.send(JSON.stringify({ cid: a.cid, m: d.m }));
      else ws.send(JSON.stringify({ t: 'offline', dev: d.to, id: d.m.id }));
      return;
    }
    if (d.to) { // PC to PC
      const s = this.agentOf(a.uid, d.to);
      if (s) s.send(JSON.stringify({ from: a.id, m: d.m }));
      else ws.send(JSON.stringify({ from: d.to, m: { t: 'x-gone', x: d.m.x } }));
      return;
    }
    const out = JSON.stringify({ ...d.m, dev: a.id });
    const list = d.cid ? this.ctx.getWebSockets('c:' + d.cid).filter((s) => s.deserializeAttachment().uid === a.uid) : this.ctx.getWebSockets('u:' + a.uid);
    for (const s of list) try { s.send(out); } catch {}
  }
  webSocketClose(ws, code) {
    const a = ws.deserializeAttachment();
    try { ws.close(code === 1005 || code === 1006 ? 1000 : code); } catch {}
    if (a?.k === 'd') { this.sql.exec('UPDATE devices SET seen=? WHERE id=?', Date.now(), a.id); this.pushDevices(a.uid, ws); }
  }
  webSocketError(ws) { this.webSocketClose(ws, 1000); }
}
