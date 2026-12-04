'use strict';
const $ = (id) => document.getElementById(id);
const apiBase = '/v0/management/plugins/cpa-combo-access';
const hostedPageSuffix = '/api/v1/plugin-host/v0/resource/plugins/cpa-combo-access/settings';
const pageURL = new URL(location.href); // Oh My CPA rewrites direct location.pathname access.
const ohMyCPA = pageURL.pathname.endsWith(hostedPageSuffix);
let token = '', usingPanelSession = false, state, keys = [], modelsByID = new Map(), modelOptions = [], draft = null, keyDraft = null, busy = false;
let matches = [], activeOption = -1;
let pointerDrag = null, keyboardDrag = null, renderingCandidates = false;
const maxCandidates = 20;

const themeTokens = {
  // Management Center and Oh My CPA expose different CSS variables on their roots.
  canvas: ['bg-secondary', 'bg'], panel: ['bg-primary', 'surface'], popup: ['floating-surface', 'elevated'],
  ink: ['text-primary', 'fg'], muted: ['text-secondary', 'muted'], stroke: ['border-color', 'border'],
  accent: ['primary-color', 'accent'], active: ['primary-10', 'selected-inset'], hover: ['bg-hover', 'hover'],
  primary: ['primary-solid', 'primary'], 'primary-hover': ['primary-solid-hover', 'primary-hover'],
  'primary-ink': ['primary-contrast', 'primary-on'], danger: ['danger-color', 'danger'],
};

function followDashboardTheme() {
  const hosts = [];
  // Oh My CPA nests the plugin inside a same-origin shell that relays light/dark
  // but doesn't carry the console's palette. Read the closest themed ancestor.
  try {
    for (let frame = window; frame !== frame.parent;) {
      frame = frame.parent;
      hosts.push({ frame, root: frame.document.documentElement });
    }
  } catch { /* Cross-origin parents cannot supply theme tokens. */ }
  if (!hosts.length) return; // A standalone page follows the browser's color scheme.

  const local = document.documentElement;
  function sync() {
    let mode, palette, column;
    for (const { frame, root } of hosts) {
      const style = frame.getComputedStyle(root);
      const theme = root.dataset.themeMode || root.dataset.theme;
      const dashboardMode = theme === 'dark' ? 'dark' : ['light', 'white'].includes(theme) ? 'light' : undefined;
      if (style.getPropertyValue('--bg-primary').trim() && style.getPropertyValue('--text-primary').trim()) {
        // Management Center removes data-theme for its default light palette.
        mode = dashboardMode || 'light'; palette = style; column = 0; break;
      }
      if (style.getPropertyValue('--surface').trim() && style.getPropertyValue('--fg').trim()) {
        mode = dashboardMode || mode; palette = style; column = 1; break;
      }
      mode ||= dashboardMode;
    }
    if (mode) local.dataset.theme = mode;
    else delete local.dataset.theme;
    for (const [name, sources] of Object.entries(themeTokens)) {
      const value = palette?.getPropertyValue(`--${sources[column]}`).trim();
      if (value && CSS.supports('color', value)) local.style.setProperty(`--${name}`, value);
      else local.style.removeProperty(`--${name}`);
    }
  }

  const observer = new MutationObserver(sync);
  function observe() {
    for (const { root } of hosts) {
      observer.observe(root, { attributes: true, attributeFilter: ['data-theme', 'data-theme-mode', 'style'] });
    }
    sync();
  }
  // Observations attach to parent documents, so detach when this iframe goes away.
  window.addEventListener('pagehide', () => observer.disconnect());
  window.addEventListener('pageshow', event => { if (event.persisted) observe(); });
  observe();
}

followDashboardTheme();

function show(message, error = false) {
  $('message').hidden = !message;
  $('message').textContent = message;
  $('message').classList.toggle('error', error);
}

function disconnect() {
  token = ''; usingPanelSession = false;
  $('workspace').hidden = true; $('connect').hidden = ohMyCPA;
}

async function api(path, body) {
  const credential = token;
  if (usingPanelSession && panelSessionKey() !== credential) {
    disconnect();
    throw new Error('Your Management Center session ended. Sign in again to continue.');
  }
  const response = await fetch(path, { method: body ? 'PUT' : 'GET', cache: 'no-store', credentials: 'same-origin',
    // The Oh My CPA host uses its dashboard session and sends its own CPA key.
    headers: { ...(!ohMyCPA && { Authorization: `Bearer ${credential}` }), ...(body && { 'Content-Type': 'application/json' }) },
    body: body ? JSON.stringify(body) : undefined });
  if (token !== credential || response.status === 401 || response.status === 403) {
    disconnect();
    throw new Error(ohMyCPA ? 'Sign in to Oh My CPA again, then reopen Combo Access.' : 'Management access was rejected. Connect again to continue.');
  }
  const data = await response.json();
  if (!response.ok) throw new Error(data.error || `Request failed (${response.status}).`);
  return data;
}

function node(tag, text, className) {
  const el = document.createElement(tag);
  if (className) el.className = className;
  if (text != null) el.textContent = text;
  return el;
}
function button(label, fn, disabled = false) {
  const el = node('button', label); el.type = 'button'; el.disabled = disabled; el.addEventListener('click', fn); return el;
}
function sorted(values) { return [...values].sort((a, b) => a.localeCompare(b)); }
function hex(buffer) { return Array.from(new Uint8Array(buffer), n => n.toString(16).padStart(2, '0')).join(''); }
async function sha256Hex(value) {
  const bytes = new TextEncoder().encode(value);
  const subtle = globalThis.crypto?.subtle;
  return subtle ? hex(await subtle.digest('SHA-256', bytes)) : sha256FallbackHex(bytes);
}

// Plain HTTP on a non-loopback host has no SubtleCrypto. Hash locally anyway;
// this does not provide transport encryption. Adapted from Key Model Access
// v0.2.2 (MIT, Copyright (c) 2026 Supra4E8C; see THIRD_PARTY_NOTICES.md).
/*! MIT notice: Key Model Access, Copyright (c) 2026 Supra4E8C.
 * Permission is hereby granted, free of charge, to any person obtaining a copy
 * of this software and associated documentation files (the "Software"), to deal
 * in the Software without restriction, including without limitation the rights
 * to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
 * copies of the Software, and to permit persons to whom the Software is
 * furnished to do so, subject to the following conditions:
 * The above copyright notice and this permission notice shall be included in all
 * copies or substantial portions of the Software.
 * THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
 * IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
 * FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
 * AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
 * LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
 * OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
 * SOFTWARE.
 */
function sha256FallbackHex(bytes) {
  const constants = [
    0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
    0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
    0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
    0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
    0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
    0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
    0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
    0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2
  ];
  const stateWords = [0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a, 0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19];
  const paddedLength = Math.ceil((bytes.length + 9) / 64) * 64;
  const padded = new Uint8Array(paddedLength);
  padded.set(bytes);
  padded[bytes.length] = 0x80;
  const bitLength = bytes.length * 8;
  const view = new DataView(padded.buffer);
  view.setUint32(paddedLength - 8, Math.floor(bitLength / 0x100000000));
  view.setUint32(paddedLength - 4, bitLength >>> 0);
  const words = new Uint32Array(64);
  const rotateRight = (word, count) => (word >>> count) | (word << (32 - count));
  for (let offset = 0; offset < paddedLength; offset += 64) {
    for (let i = 0; i < 16; i++) words[i] = view.getUint32(offset + i * 4);
    for (let i = 16; i < 64; i++) {
      const left = words[i - 15], right = words[i - 2];
      const sigma0 = rotateRight(left, 7) ^ rotateRight(left, 18) ^ (left >>> 3);
      const sigma1 = rotateRight(right, 17) ^ rotateRight(right, 19) ^ (right >>> 10);
      words[i] = (words[i - 16] + sigma0 + words[i - 7] + sigma1) >>> 0;
    }
    let [a, b, c, d, e, f, g, h] = stateWords;
    for (let i = 0; i < 64; i++) {
      const sum1 = rotateRight(e, 6) ^ rotateRight(e, 11) ^ rotateRight(e, 25);
      const choose = (e & f) ^ (~e & g);
      const temp1 = (h + sum1 + choose + constants[i] + words[i]) >>> 0;
      const sum0 = rotateRight(a, 2) ^ rotateRight(a, 13) ^ rotateRight(a, 22);
      const majority = (a & b) ^ (a & c) ^ (b & c);
      h = g; g = f; f = e; e = (d + temp1) >>> 0; d = c; c = b; b = a; a = (temp1 + sum0 + majority) >>> 0;
    }
    [a, b, c, d, e, f, g, h].forEach((word, i) => { stateWords[i] = (stateWords[i] + word) >>> 0; });
  }
  return stateWords.map(word => word.toString(16).padStart(8, '0')).join('');
}

// Read CPA Management Center's own name storage without changing it. The
// encoding is reversible obfuscation, not encryption (see third-party notice).
function readPanelStorage(key, requireCurrentEncoding = false) {
  try {
    let raw = localStorage.getItem(key);
    if (raw === null || (requireCurrentEncoding && !raw.startsWith('enc::v2::'))) return null;
    const legacy = raw.startsWith('enc::v1::');
    if (legacy || raw.startsWith('enc::v2::')) {
      const salt = `cli-proxy-api-webui::secure-storage|${location.host}${legacy ? '|' + navigator.userAgent : ''}`;
      const bytes = new TextEncoder().encode(salt);
      raw = new TextDecoder().decode(Uint8Array.from(atob(raw.slice(9)), (char, i) => char.charCodeAt(0) ^ bytes[i % bytes.length]));
    }
    return JSON.parse(raw);
  } catch { return null; }
}

function panelSessionKey() {
  try {
    if (localStorage.getItem('isLoggedIn') !== 'true') return '';
    const session = readPanelStorage('cli-proxy-auth', true)?.state;
    if (session?.rememberPassword !== true || typeof session.apiBase !== 'string' ||
        new URL(session.apiBase).origin !== location.origin || typeof session.managementKey !== 'string') return '';
    return session.managementKey.trim();
  } catch { return ''; }
}

function panelKeyNameStores() {
  const bases = new Set();
  const active = readPanelStorage('cli-proxy-auth')?.state?.apiBase;
  if (typeof active === 'string') {
    try { if (new URL(active).origin === location.origin) bases.add(active); } catch { /* Use the current origin. */ }
  }
  bases.add(location.origin);
  return [...bases].flatMap(base => {
    const names = readPanelStorage('api-key-names:v1:' + base);
    return names && typeof names === 'object' && !Array.isArray(names) ? [{ base, names }] : [];
  });
}

function clientKeyScope(key) { return sha256Hex('cli-proxy-api:caller-scope:v1\0' + key); }

function keyLabel(name, key, index) {
  const mask = key.length > 8 ? ' · ••••' + key.slice(-4) : '';
  return `${name || `Key ${index + 1}`}${mask}`;
}

async function readOhMyCPAKeys() {
  if (!ohMyCPA) return null;
  const url = new URL(pageURL);
  url.pathname = url.pathname.slice(0, -hostedPageSuffix.length) + '/api/v1/management/api-keys';
  url.search = '?include_keys=true';
  url.hash = '';
  try {
    const response = await fetch(url, { credentials: 'same-origin', cache: 'no-store', redirect: 'error', signal: AbortSignal.timeout(5000) });
    if (!response.ok) return null;
    const { keys: rows } = await response.json();
    if (!Array.isArray(rows)) return null;
    const encoder = new TextEncoder();
    try {
      // The host can return masks instead of full keys. Never hash those as identities.
      if (!rows.every(row => typeof row?.key === 'string' && row.key && row.key === row.key.trim() &&
        !row.key.includes('••••••••') && encoder.encode(row.key).length === row.length)) return null;
      return await Promise.all(rows.map(async ({key, alias}, i) => {
        const name = typeof alias === 'string' ? alias.trim() : '';
        return { scope: await clientKeyScope(key), label: keyLabel(name, key, i) };
      }));
    } finally { rows.fill(null); }
  } catch { return null; }
}

async function readCPAKeys(includeNames = true) {
  const result = await api('/v0/management/api-keys');
  const raw = result['api-keys'] || [];
  const stores = includeNames ? panelKeyNameStores() : [];
  try {
    return await Promise.all(raw.map(async (value, i) => {
      const key = value.trim();
      const scope = await clientKeyScope(key);
      let name = '';
      for (const { base, names } of stores) {
        const fingerprint = await sha256Hex(JSON.stringify(['api-key-name', base, key]));
        const saved = names[fingerprint];
        if (typeof saved === 'string' && saved.trim()) { name = saved.trim(); break; }
      }
      return { scope, label: keyLabel(name, key, i) };
    }));
  } finally { raw.fill(''); }
}

async function action(fn) {
  if (busy) return;
  busy = true;
  $('workspace').inert = true;
  $('connect').inert = true;
  show('');
  try { await fn(); } catch (error) { show(error.message, true); }
  finally { busy = false; $('workspace').inert = false; $('connect').inert = false; }
}
async function load() {
  const selected = $('key').value;
  const credential = token;
  const [settings, keyList, catalog] = await Promise.all([
    api(apiBase + '/settings'), readOhMyCPAKeys().then(keys => keys ?? readCPAKeys()), api(apiBase + '/models'),
  ]);
  if (token !== credential) return;
  state = settings; keys = keyList;
  modelsByID = new Map();
  for (const target of catalog.models) {
    if (!modelsByID.has(target.model)) modelsByID.set(target.model, []);
    modelsByID.get(target.model).push(target.provider);
  }
  modelOptions = catalog.models.map(target => ({
    target, search: `${target.model} ${target.provider} ${providerLabel(target.provider, target.model)}`.toLowerCase(),
  }));
  $('key').replaceChildren(...keys.map(({scope,label}) => new Option(label, scope)));
  if (keys.some(k => k.scope === selected)) $('key').value = selected;
  selectCombo(state.combos.find(c => c.id === draft?.id) || state.combos[0]);
  selectKey();
  $('connect').hidden = true; $('workspace').hidden = false;
}
async function save(next) { state = await api(apiBase + '/settings', next); }

function selectTab(name) {
  finishPointerDrag(false); keyboardDrag = null;
  if (draft) renderCandidates();
  closeModelPicker();
  for (const id of ['combos', 'access']) {
    $(id).hidden = id !== name;
    $('tab-' + id).setAttribute('aria-pressed', String(id === name));
  }
}
function selectCombo(combo) {
  finishPointerDrag(false); keyboardDrag = null;
  closeModelPicker();
  draft = combo ? { ...combo, models: [...combo.models] } : null;
  $('combo-editor').hidden = !draft; $('empty-combo').hidden = !!draft;
  $('confirm-delete').hidden = true;
  $('combo-list').replaceChildren(...state.combos.map(c => {
    const item = node('li'); const b = button(c.name, () => selectCombo(c));
    b.append(node('small', `${c.enabled ? 'Enabled' : 'Disabled'} · ${c.models.length} ${c.models.length === 1 ? 'entry' : 'entries'}`));
    if (c.id === draft?.id) b.setAttribute('aria-current', 'true');
    item.append(b); return item;
  }));
  if (!draft) return;
  const exists = state.combos.some(c => c.id === draft.id);
  $('combo-title').textContent = exists ? 'Edit combo' : 'New combo';
  $('delete').hidden = !exists; $('name').value = draft.name; $('enabled').checked = draft.enabled;
  $('model').value = ''; renderCandidates();
}
function providerLabel(id, model) {
  const name = providerDisplay(id);
  return modelsByID.get(model)?.some(other => other !== id && providerDisplay(other) === name) ? id : name;
}

function providerDisplay(id) { return id.replace(/^openai-compatible-(?=.)/, ''); }

function modelLabel(target) {
  if (target.combo_id) {
    const child = state.combos.find(c => c.id === target.combo_id);
    return [child?.name || 'Missing combo', child?.enabled ? 'Combo' : 'Combo (unavailable)'];
  }
  return typeof target === 'string' ? [target, 'Auto provider'] : [target.model, providerLabel(target.provider, target.model)];
}

function renderCandidates() {
  $('candidates').hidden = draft.models.length === 0;
  const items = draft.models.map((target, index) => {
    const [name, provider] = modelLabel(target);
    const value = `${name} · ${provider}`;
    const li = node('li'); const row = node('div', null, 'candidate'); const controls = node('div', null, 'buttons');
    const label = node('span', null, 'candidate-label');
    label.append(node('code', name), node('span', provider, target.combo_id ? 'model-provider combo-badge' : 'model-provider'));
    const order = node('span', index + 1, 'model-order'); order.setAttribute('aria-hidden', 'true');
    li.dataset.index = index;
    li.classList.toggle('is-reordering', keyboardDrag?.index === index);
    const handle = node('button', null, 'drag-handle'); handle.type = 'button';
    handle.disabled = draft.models.length < 2;
    handle.setAttribute('aria-label', `Reorder ${value}`);
    handle.setAttribute('aria-describedby', 'reorder-help');
    handle.setAttribute('aria-pressed', String(keyboardDrag?.index === index));
    const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
    svg.setAttribute('viewBox', '0 0 16 20'); svg.setAttribute('aria-hidden', 'true');
    for (const x of [5, 11]) for (const y of [4, 10, 16]) {
      const dot = document.createElementNS(svg.namespaceURI, 'circle');
      dot.setAttribute('cx', x); dot.setAttribute('cy', y); dot.setAttribute('r', '1.5'); dot.setAttribute('fill', 'currentColor');
      svg.append(dot);
    }
    handle.append(svg);
    const remove = button('×', () => {
      keyboardDrag = null;
      draft.models.splice(index, 1); renderCandidates();
      const next = $('candidates').children[Math.min(index, draft.models.length - 1)];
      (next?.querySelector('button:last-child') || $('model')).focus();
      $('model-status').textContent = `Removed ${name} from ${provider}.`;
    });
    remove.setAttribute('aria-label', `Remove ${value}`);
    controls.append(remove); row.append(handle, order, label, controls); li.append(row); return li;
  });
  renderingCandidates = true;
  try { $('candidates').replaceChildren(...items); } finally { renderingCandidates = false; }
}

function moveCandidate(from, to) {
  if (from !== to) draft.models.splice(to, 0, draft.models.splice(from, 1)[0]);
}

function focusCandidate(index) {
  $('candidates').children[index]?.querySelector('.drag-handle')?.focus({ preventScroll: true });
}

function announcePosition(index, verb = 'Moved') {
  const [model, provider] = modelLabel(draft.models[index]);
  $('model-status').textContent = `${verb} ${model} from ${provider}, position ${index + 1} of ${draft.models.length}.`;
}

function finishPointerDrag(drop) {
  if (!pointerDrag) return;
  const { id, from, to, started } = pointerDrag;
  pointerDrag = null;
  const list = $('candidates');
  if (list.hasPointerCapture(id)) list.releasePointerCapture(id);
  list.children[from]?.classList.remove('is-dragging');
  list.children[to]?.classList.remove('drop-before', 'drop-after');
  if (drop && started && to >= 0 && to !== from) {
    moveCandidate(from, to);
    renderCandidates(); focusCandidate(to); announcePosition(to);
  }
}

function dragDestination(event, list) {
  const bounds = list.getBoundingClientRect();
  if (event.clientX < bounds.left || event.clientX > bounds.right || event.clientY < bounds.top || event.clientY > bounds.bottom) return -1;
  const target = document.elementFromPoint(event.clientX, event.clientY)?.closest('#candidates > li');
  if (target) return Number(target.dataset.index);
  let nearest = -1, distance = Infinity;
  for (const item of list.children) {
    const rect = item.getBoundingClientRect();
    const dx = Math.max(rect.left - event.clientX, 0, event.clientX - rect.right);
    const dy = Math.max(rect.top - event.clientY, 0, event.clientY - rect.bottom);
    const score = dx * dx + dy * dy;
    if (score < distance) { nearest = Number(item.dataset.index); distance = score; }
  }
  return nearest;
}

function trackPointerDrag(event) {
  const drag = pointerDrag;
  if (!drag || drag.id !== event.pointerId) return;
  const list = $('candidates');
  if (!drag.started) {
    if (Math.hypot(event.clientX - drag.x, event.clientY - drag.y) < 5) return;
    drag.started = true;
    list.children[drag.from]?.classList.add('is-dragging');
  }
  const to = dragDestination(event, list);
  if (to === drag.to) return;
  list.children[drag.to]?.classList.remove('drop-before', 'drop-after');
  drag.to = to;
  if (to >= 0 && to !== drag.from) list.children[to]?.classList.add(to < drag.from ? 'drop-before' : 'drop-after');
}

function handleReorderKeys(event) {
  const handle = event.target.closest('.drag-handle');
  if (!handle || handle.disabled || busy || pointerDrag) return;
  const index = Number(handle.closest('li').dataset.index);
  const activating = event.key === ' ' || event.key === 'Enter';
  if (activating) {
    event.preventDefault();
    if (event.repeat) return;
    if (keyboardDrag?.index === index) {
      keyboardDrag = null;
      renderCandidates(); focusCandidate(index); announcePosition(index, 'Placed');
    } else {
      keyboardDrag = { index, original: index };
      renderCandidates(); focusCandidate(index); announcePosition(index, 'Picked up');
    }
    return;
  }
  if (keyboardDrag?.index !== index) return;
  if (event.key === 'Escape') {
    event.preventDefault();
    const { original } = keyboardDrag;
    keyboardDrag = null;
    moveCandidate(index, original);
    renderCandidates(); focusCandidate(original); announcePosition(original, 'Cancelled reorder for');
    return;
  }
  if (!['ArrowLeft', 'ArrowUp', 'ArrowRight', 'ArrowDown'].includes(event.key)) return;
  event.preventDefault();
  const next = index + (event.key === 'ArrowLeft' || event.key === 'ArrowUp' ? -1 : 1);
  if (next < 0 || next >= draft.models.length) return;
  moveCandidate(index, next);
  keyboardDrag.index = next;
  renderCandidates(); focusCandidate(next); announcePosition(next);
}

function sameTarget(a, b) {
  if (a.combo_id || b.combo_id) return a.combo_id === b.combo_id;
  return typeof a === 'string' ? a === b.model && !b.provider : a.model === b.model && a.provider === b.provider;
}

function comboOptions() {
  // Walk back from the current combo: none of its existing ancestors can be added to it.
  const blocked = new Set([draft.id]);
  const parents = new Map();
  for (const combo of state.combos) {
    for (const target of combo.models) {
      if (!target.combo_id) continue;
      if (!parents.has(target.combo_id)) parents.set(target.combo_id, []);
      parents.get(target.combo_id).push(combo.id);
    }
  }
  for (const id of blocked) for (const parent of parents.get(id) || []) blocked.add(parent);
  return state.combos.filter(c => c.enabled && !blocked.has(c.id))
    .map(c => ({ target: { combo_id: c.id }, search: `${c.name} combo` }));
}

function closeModelPicker() {
  $('model-popup').hidden = true;
  $('model').setAttribute('aria-expanded', 'false');
  setActiveOption(-1);
}

function showModelPicker() {
  if (!draft || busy) return;
  const terms = $('model').value.trim().toLowerCase().split(/\s+/).filter(Boolean);
  const atLimit = draft.models.length >= maxCandidates;
  matches = atLimit ? [] : [...comboOptions(), ...modelOptions].filter(({ target, search }) =>
    terms.every(term => search.includes(term)) && !draft.models.some(item => sameTarget(item, target)));
  $('model-options').replaceChildren(...matches.map(({ target }, index) => {
    const [name, provider] = modelLabel(target);
    const option = node('div', null, 'model-option');
    option.id = `model-option-${index}`;
    option.setAttribute('role', 'option');
    option.setAttribute('aria-selected', 'false');
    option.append(node('code', name), node('span', provider, target.combo_id ? 'model-provider combo-badge' : 'model-provider'));
    return option;
  }));
  $('model-empty').hidden = matches.length > 0;
  $('model-empty').textContent = atLimit ? `A combo can have up to ${maxCandidates} entries.` : 'No matching models or combos. Try a different search.';
  $('model-popup').hidden = false;
  $('model-popup').scrollTop = 0;
  $('model').setAttribute('aria-expanded', 'true');
  setActiveOption(-1);
}

function setActiveOption(index) {
  const options = $('model-options').children;
  options[activeOption]?.setAttribute('aria-selected', 'false');
  activeOption = index;
  const option = options[index];
  if (option) {
    option.setAttribute('aria-selected', 'true');
    $('model').setAttribute('aria-activedescendant', option.id);
    option.scrollIntoView({ block: 'nearest' });
  } else {
    $('model').removeAttribute('aria-activedescendant');
  }
}

function selectModelOption(index) {
  if ($('model-popup').hidden || busy) return;
  const entry = matches[index];
  if (!entry || draft.models.length >= maxCandidates || draft.models.some(item => sameTarget(item, entry.target))) return;
  const [name, provider] = modelLabel(entry.target);
  draft.models.push(entry.target);
  $('model').value = '';
  renderCandidates(); $('model').focus(); closeModelPicker();
  $('model-status').textContent = `Added ${name} from ${provider} at position ${draft.models.length}.`;
  show('');
}

function selectKey() {
  const key = $('key').value;
  const saved = Object.hasOwn(state.keys, key) ? state.keys[key] : null;
  keyDraft = key ? { scope: key, combos: new Set(saved?.combos || []), models: new Set(saved?.direct_models || []) } : null;
  $('no-keys').hidden = !!key; $('grant-editor').hidden = !key; $('reset').hidden = !saved; $('confirm-reset').hidden = true;
  $('filter').value = '';
  $('current-policy').textContent = saved ? 'This key is limited to its saved choices.' : 'No saved rules. This key keeps its existing direct-model access and cannot use combos created here.';
  if (keyDraft) renderGrants();
}
function check(title, value, set, sync) {
  const label = node('label', null, 'check'); const field = node('input'); field.type = 'checkbox'; field.checked = set.has(value);
  field.addEventListener('change', () => {
    if (field.checked) set.add(value); else set.delete(value);
    sync();
  });
  label.append(field, node('span', title, 'monospace')); return label;
}
function renderGrantList(listID, allID, choices, selected, emptyText) {
  const all = $(allID);
  const rows = choices.map(([value, title]) => {
    const label = check(title, value, selected, sync);
    return { value, label, field: label.firstElementChild };
  });
  function sync() {
    const count = rows.filter(({ field }) => field.checked).length;
    all.disabled = rows.length === 0;
    all.checked = count > 0 && count === rows.length;
    all.indeterminate = count > 0 && count < rows.length;
  }
  all.onchange = () => {
    for (const { value, field } of rows) {
      field.checked = all.checked;
      if (all.checked) selected.add(value); else selected.delete(value);
    }
    sync();
  };
  sync();
  $(listID).replaceChildren(...(rows.length ? rows.map(({ label }) => label) : [node('p', emptyText, 'muted')]));
}
function renderGrants() {
  if (!keyDraft) return;
  const choices = state.combos.map(c => [c.id, c.enabled ? c.name : `${c.name} (disabled)`]);
  renderGrantList('combo-grants', 'all-combos', choices, keyDraft.combos, 'No combos yet.');
  renderDirect();
}
function renderDirect() {
  const filter = $('filter').value.trim().toLowerCase();
  const label = id => [id, modelsByID.get(id)?.map(provider => providerLabel(provider, id)).join(', ')].filter(Boolean).join(' · ');
  const list = sorted(new Set([...modelsByID.keys(), ...keyDraft.models])).filter(n => label(n).toLowerCase().includes(filter));
  $('all-models-label').textContent = filter ? 'Select all matching models' : 'Select all models';
  renderGrantList('direct-grants', 'all-models', list.map(n => [n, label(n)]), keyDraft.models, 'No matching direct models.');
}

$('login').addEventListener('submit', event => {
  event.preventDefault();
  if (busy) return;
  usingPanelSession = false;
  token = $('password').value.trim(); $('password').value = '';
  action(load);
});
window.addEventListener('storage', event => {
  if (usingPanelSession && [null, 'isLoggedIn', 'cli-proxy-auth'].includes(event.key) && panelSessionKey() !== token) {
    disconnect();
    show('Your Management Center session ended. Sign in again to continue.');
  }
});
$('reload').addEventListener('click', () => action(load));
$('tab-combos').addEventListener('click', () => selectTab('combos'));
$('tab-access').addEventListener('click', () => selectTab('access'));
$('add-combo').addEventListener('click', () => { selectCombo({ id: hex(crypto.getRandomValues(new Uint8Array(16)).buffer), name: '', enabled: true, models: [] }); $('name').focus(); });
$('name').addEventListener('input', () => { draft.name = $('name').value; });
$('enabled').addEventListener('change', () => { draft.enabled = $('enabled').checked; });
const candidateList = $('candidates');
candidateList.addEventListener('pointerdown', event => {
  const handle = event.target.closest('.drag-handle');
  if (!handle || handle.disabled || busy || pointerDrag || !event.isPrimary || event.button !== 0) return;
  event.preventDefault();
  const index = Number(handle.closest('li').dataset.index);
  if (keyboardDrag) {
    candidateList.querySelector('.is-reordering')?.classList.remove('is-reordering');
    candidateList.querySelector('[aria-pressed="true"]')?.setAttribute('aria-pressed', 'false');
    keyboardDrag = null;
  }
  closeModelPicker(); handle.focus({ preventScroll: true });
  candidateList.setPointerCapture(event.pointerId);
  pointerDrag = { id: event.pointerId, from: index, to: -1, x: event.clientX, y: event.clientY, started: false };
});
candidateList.addEventListener('pointermove', trackPointerDrag);
candidateList.addEventListener('pointerup', event => {
  if (pointerDrag?.id !== event.pointerId) return;
  trackPointerDrag(event); finishPointerDrag(true);
});
for (const type of ['pointercancel', 'lostpointercapture']) {
  candidateList.addEventListener(type, event => { if (pointerDrag?.id === event.pointerId) finishPointerDrag(false); });
}
candidateList.addEventListener('keydown', handleReorderKeys);
candidateList.addEventListener('focusout', event => {
  if (keyboardDrag && !renderingCandidates && event.target !== event.relatedTarget) {
    candidateList.querySelector('.is-reordering')?.classList.remove('is-reordering');
    candidateList.querySelector('[aria-pressed="true"]')?.setAttribute('aria-pressed', 'false');
    keyboardDrag = null;
  }
});

const modelSearch = $('model');
modelSearch.addEventListener('input', showModelPicker);
modelSearch.addEventListener('focus', showModelPicker);
modelSearch.addEventListener('click', () => { if ($('model-popup').hidden) showModelPicker(); });
modelSearch.addEventListener('blur', closeModelPicker);
$('model-options').addEventListener('mousedown', event => { if (event.target.closest('[role="option"]')) event.preventDefault(); });
$('model-options').addEventListener('click', event => {
  const option = event.target.closest('[role="option"]');
  if (option) selectModelOption(Number(option.id.slice('model-option-'.length)));
});
modelSearch.addEventListener('keydown', event => {
  if (event.isComposing) return;
  if (event.key === 'Escape') { closeModelPicker(); return; }
  if (event.key === 'Enter') {
    event.preventDefault();
    if (!$('model-popup').hidden && activeOption >= 0) selectModelOption(activeOption);
    return;
  }
  if ((event.key !== 'ArrowDown' && event.key !== 'ArrowUp') || event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return;
  event.preventDefault();
  if ($('model-popup').hidden) showModelPicker();
  if (matches.length === 0) return;
  const next = event.key === 'ArrowDown' ? Math.min(activeOption + 1, matches.length - 1) : (activeOption < 0 ? matches.length - 1 : Math.max(activeOption - 1, 0));
  setActiveOption(next);
});
$('combo-editor').addEventListener('submit', event => { event.preventDefault(); action(async () => {
  const change = { ...draft, name: draft.name.trim(), models: [...draft.models] };
  await save({ ...state, combos: state.combos.some(c => c.id === change.id) ? state.combos.map(c => c.id === change.id ? change : c) : [...state.combos, change] });
  selectCombo(state.combos.find(c => c.id === change.id)); selectKey(); show('Combo saved.');
}); });
$('delete').addEventListener('click', () => { $('confirm-delete').hidden = false; $('cancel-delete').focus(); });
$('cancel-delete').addEventListener('click', () => { $('confirm-delete').hidden = true; $('delete').focus(); });
$('do-delete').addEventListener('click', () => action(async () => {
  const policies = Object.fromEntries(Object.entries(state.keys).map(([scope, value]) => [scope, { ...value, combos: value.combos.filter(id => id !== draft.id) }]));
  await save({ ...state, keys: policies, combos: state.combos.filter(c => c.id !== draft.id) });
  selectCombo(state.combos[0]); selectKey(); $('add-combo').focus(); show('Combo deleted.');
}));
$('key').addEventListener('change', selectKey);
$('filter').addEventListener('input', renderDirect);
$('save-grants').addEventListener('click', () => action(async () => {
  const available = await readCPAKeys(false);
  if (!available.some(k => k.scope === keyDraft.scope)) throw new Error('This key no longer exists. Reload the page.');
  await save({ ...state, keys: { ...state.keys, [keyDraft.scope]: { combos: [...keyDraft.combos], direct_models: sorted(keyDraft.models) } } });
  selectKey(); show('Key access saved.');
}));
$('reset').addEventListener('click', () => { $('confirm-reset').hidden = false; $('cancel-reset').focus(); });
$('cancel-reset').addEventListener('click', () => { $('confirm-reset').hidden = true; $('reset').focus(); });
$('do-reset').addEventListener('click', () => action(async () => {
  const copy = { ...state.keys }; delete copy[keyDraft.scope];
  await save({ ...state, keys: copy }); selectKey(); show('Saved rules removed.');
}));

if (!ohMyCPA) token = panelSessionKey();
if (ohMyCPA || token) {
  usingPanelSession = !ohMyCPA;
  $('connect').hidden = true;
  action(async () => {
    try { await load(); } finally { if ($('workspace').hidden) disconnect(); }
  });
}
