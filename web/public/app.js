'use strict';
const $ = (s) => document.querySelector(s), app = $('#app');
const h = (t, a = {}, ...c) => { const e = document.createElement(t); for (const [k, v] of Object.entries(a || {})) { if (k.startsWith('on')) e[k] = v; else if (k === 'cls') e.className = v; else if (v === true) e.setAttribute(k, ''); else if (v !== false && v != null) e.setAttribute(k, v); } e.append(...c.flat().filter((x) => x != null && x !== false)); return e; };
let me = null, ws, retry = 1000, devices = [], state = {}, sel = null, tab = 'console', logs = [], pending = {}, seq = 0, tt, propsData = null, propsFor = '';
const toast = (m, bad) => { const t = $('#toast'); t.textContent = m; t.className = 'on' + (bad ? ' bad' : ''); clearTimeout(tt); tt = setTimeout(() => (t.className = ''), bad ? 6500 : 3200); };
async function api(p, body) {
  let r, d = {};
  try { r = await fetch('/api/' + p, body ? { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(body) } : {}); d = await r.json(); } catch { throw new Error("Can't reach the website. Check your internet."); }
  if (!r.ok) { const e = new Error(d.error || 'Something went wrong.'); e.status = r.status; throw e; } return d;
}
// The password never leaves this browser: only a slow hash of it is sent.
async function key(u, pw) {
  const k = await crypto.subtle.importKey('raw', new TextEncoder().encode(pw), 'PBKDF2', false, ['deriveBits']);
  const b = await crypto.subtle.deriveBits({ name: 'PBKDF2', hash: 'SHA-256', salt: new TextEncoder().encode('mcsm:' + u.trim().toLowerCase()), iterations: 400000 }, k, 256);
  return [...new Uint8Array(b)].map((x) => x.toString(16).padStart(2, '0')).join('');
}
const linkCode = () => new URLSearchParams(location.search).get('link');

function auth(mode) {
  const up = mode === 'up', err = h('div', { cls: 'err', role: 'alert' });
  const u = h('input', { id: 'u', autocomplete: 'username', autocapitalize: 'none', maxlength: 20, required: true });
  const p = h('input', { id: 'p', type: 'password', autocomplete: up ? 'new-password' : 'current-password', required: true });
  const go = h('button', { cls: 'btn red' }, up ? 'Create account' : 'Sign in');
  const f = h('form', { cls: 'glass', onsubmit: async (e) => {
    e.preventDefault(); err.textContent = '';
    if (up && p.value.length < 8) { err.textContent = 'Use at least 8 characters for your password.'; return; }
    go.disabled = true;
    try { me = await api(up ? 'signup' : 'login', { u: u.value, k: await key(u.value, p.value) }); boot(); } catch (x) { err.textContent = x.message; go.disabled = false; }
  } }, h('h1', {}, 'MC Server Manager'), h('p', { cls: 'mute' }, up ? 'Make an account to run your Minecraft servers from any browser.' : linkCode() ? 'Sign in to link your PC.' : 'Run your Minecraft servers from any browser.'),
    h('label', { for: 'u' }, 'Username'), u, h('label', { for: 'p' }, 'Password'), p, up && h('p', { cls: 'mute sm' }, "There's no email reset, so keep this password somewhere safe."), go, err,
    h('button', { cls: 'btn link', type: 'button', onclick: () => auth(up ? 'in' : 'up') }, up ? 'I already have an account' : 'Create an account'));
  app.replaceChildren(h('div', { cls: 'auth' }, f)); u.focus();
}

function connect() {
  ws = new WebSocket(location.origin.replace('http', 'ws') + '/ws');
  const mine = ws;
  ws.onopen = () => { retry = 1000; watch(); };
  ws.onmessage = (e) => { if (e.data !== 'pong') on(JSON.parse(e.data)); };
  ws.onclose = async (e) => {
    if (mine !== ws || !me) return;
    for (const k in pending) { pending[k].no(new Error('The connection dropped. Check whether that went through.')); delete pending[k]; }
    try { await api('me'); } catch (x) { if (x.status === 401) { me = null; return auth('in'); } }
    $('#net') && ($('#net').hidden = false);
    setTimeout(connect, retry); retry = Math.min(retry * 2, 20000);
  };
}
setInterval(() => { if (ws?.readyState === 1) ws.send('ping'); }, 30000);
const tell = (dev, m) => { if (ws?.readyState !== 1) return false; ws.send(JSON.stringify({ to: dev, m })); return true; };
const ask = (dev, m, ms = 60000) => new Promise((ok, no) => { m.id = 'r' + ++seq; if (!tell(dev, m)) return no(new Error('Not connected. Try again in a moment.')); pending[m.id] = { ok, no }; setTimeout(() => { if (pending[m.id]) { delete pending[m.id]; no(new Error('Your PC took too long to answer.')); } }, ms); });
async function act(dev, m, ms) { try { const r = await ask(dev, m, ms); if (r.ok) toast(r.ok); return true; } catch (e) { toast(e.message, 1); return false; } }

function on(m) {
  if (m.t === 'devices') { devices = m.list; for (const d in state) if (!devices.some((x) => x.id === d && x.online)) delete state[d]; if ($('#net')) $('#net').hidden = true; if (linking && devices.some((d) => d.online && !linking.has(d.id))) { linking = null; $('dialog')?.remove(); toast('PC linked'); } render(); }
  else if (m.t === 'state') { state[m.dev] = m; const c = cur(); render(); if (c && c.dev === m.dev && !logs.length) watch(); }
  else if (m.t === 'log' && isSel(m)) { logs = m.lines; drawLog(); }
  else if (m.t === 'lines' && isSel(m)) { logs.push(...m.lines); if (logs.length > 800) logs = logs.slice(-600); drawLog(m.lines); }
  else if (m.t === 'offline') { const p = pending[m.id]; if (p) { delete pending[m.id]; p.no(new Error('That PC is offline.')); } }
  else if (m.id && pending[m.id]) { const p = pending[m.id]; delete pending[m.id]; m.error ? p.no(new Error(m.error)) : p.ok(m); }
}
let linking = null;
const isSel = (m) => sel && sel.dev === m.dev && sel.s === m.s;
const pcName = (id) => devices.find((d) => d.id === id)?.name || 'your PC';
function all() { const l = []; for (const d of devices) for (const s of state[d.id]?.servers || []) l.push({ ...s, dev: d.id }); return l.filter((s) => !s.moved || !l.some((o) => o.sid && o.sid === s.sid && !o.moved)).sort((a, b) => (b.status !== 'stopped') - (a.status !== 'stopped') || a.name.localeCompare(b.name)); }
const cur = () => sel && all().find((s) => s.dev === sel.dev && s.s === sel.s);
const word = (s) => s.busy || { running: 'On', starting: 'Starting', stopping: 'Stopping', stopped: s.moved ? 'Moved to ' + s.moved : 'Off', elsewhere: 'On in another program' }[s.status];
function pick(s) { sel = { dev: s.dev, s: s.s, sid: s.sid }; logs = []; tab = 'console'; propsData = null; render(true); watch(); scrollTo(0, 0); }
function watch(keep) { if (sel) tell(sel.dev, { t: 'watch', s: sel.s, n: keep ? 1 : 0 }); }
setInterval(() => { if (sel && !document.hidden) watch(true); }, 25000);
document.addEventListener('visibilitychange', () => { if (!document.hidden) watch(); });

function shell() {
  app.replaceChildren(h('div', { cls: 'wrap' }, h('header', {}, h('b', {}, 'MC Server Manager'), h('span', { cls: 'mute sm', id: 'net', hidden: true }, 'Reconnecting'), h('button', { cls: 'btn', onclick: account }, me.name)), h('div', { cls: 'cols', id: 'cols' }, h('aside', { cls: 'side glass', id: 'side' }), h('section', { cls: 'main glass', id: 'main' }))));
}
let mainKey = '';
function render(force) {
  if (!me || !$('#cols')) return;
  if (sel && !cur()) { const n = sel.sid && all().find((s) => s.sid === sel.sid && !s.moved); if (n) { pick(n); return; } if (!state[sel.dev] || true) { sel = null; force = true; } }
  if (sel) sel.sid = cur().sid;
  const list = all(), online = devices.filter((d) => d.online), c = cur();
  const sc = $('.list')?.scrollTop || 0;
  $('#cols').classList.toggle('open', !!c);
  $('#side').replaceChildren(
    h('div', { cls: 'hd' }, h('h3', {}, 'Servers'), online.length ? h('button', { cls: 'btn', onclick: create }, 'New') : null),
    h('div', { cls: 'list' }, list.map((s) => h('button', { cls: 'srv' + (c && c.dev === s.dev && c.s === s.s ? ' on' : ''), onclick: () => pick(s) }, h('i', { cls: 'dot ' + (s.busy ? 'busy' : s.status) }), h('span', {}, h('b', {}, s.name), h('small', {}, word(s) + (devices.length > 1 ? ', on ' + pcName(s.dev) : ''))))), !list.length && h('p', { cls: 'mute sm', style: 'padding:6px 8px' }, online.length ? 'No servers on this PC yet.' : 'Your servers show up when a PC is online.')),
    h('hr'), h('div', { cls: 'hd' }, h('h3', {}, 'PCs'), h('button', { cls: 'btn', onclick: addPC }, 'Link')),
    ...devices.map((d) => h('div', { cls: 'pc' }, h('i', { cls: 'dot ' + (d.online ? 'running' : '') }), h('span', {}, d.name, h('small', {}, d.online ? (state[d.id] ? `Online, ${Math.round(state[d.id].pc.ram / 1024)} GB memory` : 'Online') : 'Offline')), h('button', { cls: 'btn', onclick: () => pcMenu(d) }, 'Edit'))));
  $('.list').scrollTop = sc;
  const M = $('#main');
  if (!c) { mainKey = ''; M.className = 'main glass' + (devices.length ? ' pick' : ''); M.replaceChildren(devices.length ? h('div', { cls: 'empty' }, h('h2', {}, online.length ? 'Pick a server' : 'Your PC is offline'), h('p', { cls: 'mute' }, online.length ? 'Choose one from the list to turn it on or see its console.' : 'Turn the PC on and open MC Server Link. It will show up here by itself.')) : h('div', { cls: 'empty' }, h('h2', {}, 'Link your first PC'), steps(), h('a', { cls: 'btn red', href: 'MC-Server-Link.zip', download: true }, 'Download MC Server Link'), h('p', { cls: 'mute sm' }, 'For Windows 10 and 11.'))); return; }
  const k = [c.dev, c.s, tab].join('|');
  if (force || k !== mainKey) { mainKey = k; M.className = 'main glass'; M.replaceChildren(h('div', { id: 'head' }), h('div', { cls: 'tabs', role: 'tablist' }, [['console', 'Console'], ['players', 'Players'], ['settings', 'Settings']].map(([t, n]) => h('button', { role: 'tab', 'aria-selected': t === tab, cls: t === tab ? 'on' : '', onclick: () => { tab = t; render(true); if (t === 'console') watch(); } }, n))), h('div', { id: 'body' })); body(c); }
  head(c); if (tab === 'players') body(c); if (tab === 'console') { const b = $('#cmd'); if (b) b.disabled = c.status === 'stopped' || c.status === 'elsewhere'; }
}
const steps = () => h('ol', {}, h('li', {}, 'Download MC Server Link on the PC that will run your servers.'), h('li', {}, 'Right-click the zip, choose Extract All, then open MC Server Link.'), h('li', {}, 'This website opens and asks you to link the PC. Press Link.'));
function head(c) {
  const on = c.status !== 'stopped', b = !!c.busy, d = { t: '', s: c.s };
  const others = devices.filter((x) => x.id !== c.dev);
  $('#head').replaceChildren(...[h('button', { cls: 'btn link back', onclick: () => { sel = null; render(true); } }, 'All servers'), h('div', { cls: 'top' }, h('div', {}, h('h2', {}, c.name), h('p', { cls: 'mute' }, `${word(c)}. ${cap(c.type)} ${c.version || ''} on ${pcName(c.dev)}, port ${c.port}.`)),
    h('div', { cls: 'acts' },
      c.status === 'stopped' && !c.moved && h('button', { cls: 'btn red', disabled: b, onclick: () => act(c.dev, { ...d, t: 'start' }, 600000) }, 'Start'),
      ['running', 'starting'].includes(c.status) && h('button', { cls: 'btn red', disabled: b, onclick: () => act(c.dev, { ...d, t: 'stop' }) }, 'Stop'),
      c.status === 'running' && h('button', { cls: 'btn', disabled: b, onclick: () => act(c.dev, { ...d, t: 'restart' }, 200000) }, 'Restart'),
      c.status === 'stopping' && h('button', { cls: 'btn', onclick: () => confirmBox('Force stop ' + c.name + '?', 'Anything since the last save will be lost. Only do this if it is stuck.', 'Force stop', () => act(c.dev, { ...d, t: 'kill' })) }, 'Force stop'),
      c.status !== 'elsewhere' && !c.moved && h('button', { cls: 'btn', disabled: b || c.status === 'starting' || c.status === 'stopping', onclick: () => act(c.dev, { ...d, t: 'backup' }, 1800000) }, 'Back up'),
      c.status !== 'elsewhere' && !c.moved && h('button', { cls: 'btn', disabled: b, onclick: () => move(c, others) }, 'Continue on another PC'),
      c.busy.startsWith('Moving') && h('button', { cls: 'btn', onclick: () => act(c.dev, { ...d, t: 'cancel' }) }, 'Cancel move'))),
    c.status === 'elsewhere' && h('div', { cls: 'note' }, 'This server, or another one on the same port, is on in a different program such as the MC Server Manager app. Stop it there to control it here.'),
    c.moved && h('div', { cls: 'note' }, `This is an old copy. The newest one is on ${c.moved}, so open MC Server Link there. `, h('button', { cls: 'btn link', onclick: () => confirmBox('Use this old copy?', 'You would then have two different versions of this world, and they cannot be joined back together.', 'Start old copy', () => act(c.dev, { ...d, t: 'start', force: true }, 600000)) }, 'Use this copy anyway'))].filter(Boolean));
}
const cap = (s) => (s ? s[0].toUpperCase() + s.slice(1) : 'Minecraft');
function body(c) {
  const B = $('#body');
  if (tab === 'console') {
    const inp = h('input', { id: 'cmd', placeholder: 'Type a command, like: say hello', 'aria-label': 'Command', autocomplete: 'off', autocapitalize: 'none' });
    B.replaceChildren(h('div', { cls: 'con', id: 'con', tabindex: 0 }), h('form', { cls: 'cmd', onsubmit: async (e) => { e.preventDefault(); const v = inp.value; if (!v.trim()) return; inp.value = ''; if (!await act(c.dev, { t: 'cmd', s: c.s, line: v })) inp.value = v; } }, inp, h('button', { cls: 'btn' }, 'Send'))); drawLog();
  } else if (tab === 'players') {
    const cmd = (line) => act(c.dev, { t: 'cmd', s: c.s, line });
    B.replaceChildren(h('p', { cls: 'mute' }, `${c.players.length} of ${c.max} online`), ...c.players.map((p) => h('div', { cls: 'pl' }, h('b', {}, p), h('span', { cls: 'acts' }, h('button', { cls: 'btn', onclick: () => confirmBox('Make ' + p + ' an operator?', 'Operators can use every command on your server.', 'Make operator', () => cmd('op ' + p)) }, 'Make op'), h('button', { cls: 'btn', onclick: () => cmd('kick ' + p) }, 'Kick'), h('button', { cls: 'btn', onclick: () => confirmBox('Ban ' + p + '?', 'They will not be able to join again until you pardon them.', 'Ban', () => cmd('ban ' + p)) }, 'Ban')))));
  } else settings(c, B);
}
function drawLog(add) {
  const el = $('#con'); if (!el) return;
  const stick = el.scrollHeight - el.scrollTop - el.clientHeight < 60;
  const mk = (l) => h('div', { cls: /(\/|\[|\s)(ERROR|FATAL)\]/.test(l) ? 'e' : /WARN\]/.test(l) ? 'w' : l.startsWith('>') ? 'c' : '' }, l || ' ');
  if (add && el.dataset.f) el.append(...add.map(mk)); else { el.replaceChildren(...(logs.length ? logs.map(mk) : [h('div', { cls: 'mute' }, 'The console is empty. Start the server to see it here.')])); el.dataset.f = logs.length ? 1 : ''; }
  while (el.childElementCount > 800) el.firstChild.remove();
  if (stick || !add) el.scrollTop = el.scrollHeight;
}
const F = { motd: ['Server message'], 'max-players': ['Max players', 'n'], difficulty: ['Difficulty', ['peaceful', 'easy', 'normal', 'hard']], gamemode: ['Game mode', ['survival', 'creative', 'adventure', 'spectator']], pvp: ['Players can fight', 'b'], 'white-list': ['Whitelist only', 'b'], 'online-mode': ['Check Minecraft accounts', 'b'], 'allow-flight': ['Allow flying', 'b'], hardcore: ['Hardcore', 'b'], 'enable-command-block': ['Command blocks', 'b'], 'view-distance': ['View distance', 'n'], 'simulation-distance': ['Simulation distance', 'n'], 'spawn-protection': ['Spawn protection', 'n'], 'server-port': ['Port', 'n'] };
async function settings(c, B) {
  const k = c.dev + c.s; B.replaceChildren(h('p', { cls: 'mute' }, 'Loading settings'));
  let r; try { r = await ask(c.dev, { t: 'props', s: c.s }); } catch (e) { if (tab === 'settings') B.replaceChildren(h('p', { cls: 'err' }, e.message)); return; }
  if (tab !== 'settings' || !sel || sel.dev + sel.s !== k) return;
  const ins = {}, ram = h('input', { type: 'number', min: 512, step: 256, value: r.ram, id: 'f-ram' });
  const fields = Object.entries(F).filter(([p]) => p in r.props).map(([p, [n, t]]) => {
    const v = r.props[p]; let i;
    if (Array.isArray(t) || t === 'b') { const o = t === 'b' ? [['true', 'Yes'], ['false', 'No']] : t.map((x) => [x, cap(x)]); i = h('select', { id: 'f-' + p }, o.map(([a, b]) => h('option', { value: a, selected: a === v }, b))); } else i = h('input', { id: 'f-' + p, type: t === 'n' ? 'number' : 'text', value: v });
    ins[p] = i; return h('div', {}, h('label', { for: 'f-' + p }, n), i);
  });
  B.replaceChildren(h('form', { onsubmit: async (e) => { e.preventDefault(); const props = {}; for (const p in ins) if (ins[p].value !== r.props[p]) props[p] = ins[p].value; if (await act(c.dev, { t: 'setprops', s: c.s, props, ram: +ram.value })) Object.assign(r.props, props); } }, h('p', { cls: 'mute sm' }, 'Stop the server before you change these.'), h('div', { cls: 'grid' }, h('div', {}, h('label', { for: 'f-ram' }, 'Memory (MB)'), ram), fields), h('div', { cls: 'row' }, h('button', { cls: 'btn red' }, 'Save settings'))));
}

function box(...c) { $('dialog')?.remove(); const d = h('dialog', {}, ...c); d.onclose = () => d.remove(); document.body.append(d); d.showModal(); return d; }
const closeBtn = (n = 'Cancel') => h('button', { cls: 'btn', type: 'button', onclick: () => $('dialog').close() }, n);
function confirmBox(t, p, yes, fn) { box(h('h3', {}, t), h('p', { cls: 'mute', style: 'margin-top:8px' }, p), h('div', { cls: 'row' }, closeBtn(), h('button', { cls: 'btn red', onclick: () => { $('dialog').close(); fn(); } }, yes))); }
function form(title, fields, yes, fn) {
  const err = h('div', { cls: 'err', role: 'alert' }), go = h('button', { cls: 'btn red' }, yes);
  return box(h('form', { onsubmit: async (e) => { e.preventDefault(); err.textContent = ''; go.disabled = true; try { await fn(); $('dialog')?.close(); } catch (x) { err.textContent = x.message; } go.disabled = false; } }, h('h3', {}, title), ...fields, err, h('div', { cls: 'row' }, closeBtn(), go)));
}
function addPC() {
  linking = new Set(devices.filter((d) => d.online).map((d) => d.id)); const i = h('input', { id: 'code', maxlength: 9, autocomplete: 'off', placeholder: 'ABCD-EFGH' });
  form('Link a PC', [h('div', { style: 'margin-top:10px' }, steps()), h('a', { cls: 'btn', href: 'MC-Server-Link.zip', download: true, style: 'margin-top:12px' }, 'Download MC Server Link'), h('label', { for: 'code' }, "Or type the code from the PC's tray icon"), i], 'Link', async () => { const l = await api('link/info?code=' + encodeURIComponent(i.value)); setTimeout(() => approve(i.value, l.name), 0); });
}
function approve(code, name) { linking = new Set(devices.filter((d) => d.online).map((d) => d.id)); form(`Link ${name}?`, [h('p', { cls: 'mute', style: 'margin-top:8px' }, `Only do this if you just opened MC Server Link on that PC. It will be controlled by the account ${me.name}.`)], 'Link', async () => { await api('link/approve', { code }); toast('Linking. This takes a few seconds.'); }); }
function pcMenu(d) {
  const n = h('input', { id: 'pn', value: d.name, maxlength: 40 });
  const b = form(d.name, [h('label', { for: 'pn' }, 'Name'), n], 'Save', () => api('device/rename', { id: d.id, name: n.value }));
  b.querySelector('.row').prepend(h('button', { cls: 'btn', type: 'button', onclick: () => confirmBox('Unlink ' + d.name + '?', 'Its servers and worlds stay on that PC. You just cannot control them from here until you link it again.', 'Unlink', () => api('device/remove', { id: d.id }).catch((e) => toast(e.message, 1))) }, 'Unlink'));
}
function move(c, others) {
  const up = others.filter((d) => d.online);
  if (!up.length) return box(h('h3', {}, 'Continue on another PC'), h('p', { cls: 'mute', style: 'margin:8px 0 12px' }, 'Both PCs need to be on. On the other PC, sign in to this website and link it:'), steps(), h('div', { cls: 'row' }, closeBtn('Close')));
  const to = h('select', { id: 'to' }, up.map((d) => h('option', { value: d.id }, d.name)));
  form('Continue on another PC', [h('p', { cls: 'mute', style: 'margin-top:8px' }, `This turns ${c.name} off, downloads all of it to the other PC, and checks it arrived safely. The copy here is kept.`), h('label', { for: 'to' }, 'Move it to'), to], 'Move server', async () => { const t = pcName(to.value); ask(c.dev, { t: 'move', s: c.s, to: to.value }, 6 * 3600000).then(() => toast(`${c.name} is now on ${t}`), (e) => toast(e.message, 1)); });
}
async function create() {
  const up = devices.filter((d) => d.online && state[d.id]); if (!up.length) return toast('Your PC is still connecting.', 1);
  const pc = h('select', { id: 'c-pc' }, up.map((d) => h('option', { value: d.id }, d.name))), n = h('input', { id: 'c-n', maxlength: 40, required: true, placeholder: 'My server' }), ty = h('select', { id: 'c-t' }, h('option', { value: 'paper' }, 'Paper (faster, runs plugins)'), h('option', { value: 'vanilla' }, 'Vanilla (plain Minecraft)')), v = h('select', { id: 'c-v' }), ram = h('select', { id: 'c-r' }), eula = h('input', { type: 'checkbox', required: true });
  const loadV = async () => { v.replaceChildren(h('option', {}, 'Loading')); try { const r = await ask(pc.value, { t: 'versions', type: ty.value }); v.replaceChildren(...r.list.map((x) => h('option', { value: x }, x))); } catch (e) { v.replaceChildren(h('option', { value: '' }, "Couldn't load versions")); } };
  const loadR = () => { const max = state[pc.value].pc.ram; ram.replaceChildren(...[1024, 2048, 3072, 4096, 6144, 8192, 12288, 16384].filter((x) => x <= max * 0.75).map((x) => h('option', { value: x, selected: x === (max > 7000 ? 4096 : 2048) }, x / 1024 + ' GB'))); };
  ty.onchange = loadV; pc.onchange = () => { loadV(); loadR(); };
  form('New server', [up.length > 1 && h('label', { for: 'c-pc' }, 'Run it on'), up.length > 1 && pc, h('label', { for: 'c-n' }, 'Name'), n, h('label', { for: 'c-t' }, 'Type'), ty, h('label', { for: 'c-v' }, 'Minecraft version'), v, h('label', { for: 'c-r' }, 'Memory'), ram, h('label', { cls: 'chk' }, eula, h('span', {}, 'I accept the ', h('a', { href: 'https://aka.ms/MinecraftEULA', target: '_blank', rel: 'noopener' }, 'Minecraft EULA')))].filter(Boolean), 'Create server', async () => { const r = await ask(pc.value, { t: 'create', name: n.value, type: ty.value, version: v.value, ram: +ram.value, eula: eula.checked }, 600000); toast(r.ok); });
  loadV(); loadR();
}
function account() {
  const a = h('input', { id: 'o', type: 'password', autocomplete: 'current-password', required: true }), b = h('input', { id: 'n', type: 'password', autocomplete: 'new-password', required: true, minlength: 8 });
  const d = form(me.name, [h('label', { for: 'o' }, 'Current password'), a, h('label', { for: 'n' }, 'New password'), b], 'Change password', async () => { await api('password', { old: await key(me.name, a.value), k: await key(me.name, b.value) }); toast('Password changed. Other devices were signed out.'); });
  d.querySelector('.row').prepend(h('button', { cls: 'btn', type: 'button', onclick: async () => { me = null; try { await api('logout', {}); } catch {} location.replace('/'); } }, 'Sign out'));
}
async function boot() {
  devices = []; state = {}; sel = null; shell(); render(); connect();
  const c = linkCode(); if (c) { history.replaceState(null, '', '/'); try { approve(c, (await api('link/info?code=' + encodeURIComponent(c))).name); } catch (e) { toast(e.message, 1); } }
}
for (const t of ['gesturestart', 'gesturechange']) document.addEventListener(t, (e) => e.preventDefault());
document.addEventListener('wheel', (e) => { if (e.ctrlKey) e.preventDefault(); }, { passive: false });
api('me').then((m) => { me = m; boot(); }, (e) => { if (e.status === 401) auth('in'); else { app.replaceChildren(h('div', { cls: 'auth' }, h('div', { cls: 'glass' }, h('h1', {}, "Can't connect"), h('p', { cls: 'mute' }, e.message), h('button', { cls: 'btn red', onclick: () => location.reload() }, 'Try again')))); } });
