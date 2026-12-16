#!/usr/bin/env node
'use strict';
const assert = require('node:assert/strict');
const { createHash } = require('node:crypto');
const { chromium } = require(process.env.PLAYWRIGHT_MODULE || 'playwright');
const [origin, management, clientKey, expectedScope] = process.argv.slice(2);
const keySuffix = clientKey.slice(-4);
const dashboard = new URL(origin);
const secure = dashboard.protocol === 'https:';
if (!secure) dashboard.hostname = 'cpa-integration.test';
const panelBase = dashboard.origin + '/';
const label = 'Work laptop';
const fingerprint = createHash('sha256').update(JSON.stringify(['api-key-name', panelBase, clientKey])).digest('hex');

async function verifyManagementCenterTheme(browser) {
  const page = await browser.newPage({ colorScheme: 'dark' });
  try {
    await page.route('**/fixture-management-center', route => route.fulfill({ contentType: 'text/html', body: `
      <style>
        :root { --bg-secondary: #efeadf; --bg-primary: #fbfaf6; --text-primary: #16161a;
          --primary-color: #15507f; --primary-solid: #0e3f66; --primary-contrast: white }
        [data-theme=white] { --bg-secondary: #fff }
        [data-theme=dark] { --bg-secondary: #151412; --bg-primary: #16171b; --text-primary: #eeeef2;
          --primary-color: #5fa8de; --primary-solid: #246ea4 }
      </style>
      <iframe src="/v0/resource/plugins/cpa-combo-access/settings"></iframe>` }));
    await page.goto(origin + '/fixture-management-center');
    const frame = page.frames()[1];
    assert.match(frame?.url() || '', /\/v0\/resource\/plugins\/cpa-combo-access\/settings$/);
    async function check(mode, canvas, card, button) {
      const colors = () => [
        getComputedStyle(document.documentElement).colorScheme,
        getComputedStyle(document.body).backgroundColor,
        getComputedStyle(document.querySelector('#connect')).backgroundColor,
        getComputedStyle(document.querySelector('#login button')).backgroundColor,
      ];
      await frame.locator('#login button').waitFor({ state: 'attached', timeout: 5000 });
      assert.deepEqual(await frame.evaluate(colors), [mode, canvas, card, button]);
    }
    await check('light', 'rgb(239, 234, 223)', 'rgb(251, 250, 246)', 'rgb(14, 63, 102)');
    await page.evaluate(() => { document.documentElement.dataset.theme = 'white'; });
    await check('light', 'rgb(255, 255, 255)', 'rgb(251, 250, 246)', 'rgb(14, 63, 102)');
    await page.evaluate(() => { document.documentElement.dataset.theme = 'dark'; });
    await check('dark', 'rgb(21, 20, 18)', 'rgb(22, 23, 27)', 'rgb(36, 110, 164)');
    await page.evaluate(() => { delete document.documentElement.dataset.theme; });
    await check('light', 'rgb(239, 234, 223)', 'rgb(251, 250, 246)', 'rgb(14, 63, 102)');
    console.log('Chromium: Management Center light, white, and dark palettes follow the parent without reloading.');
  } finally { await page.close(); }
}

async function verifyOhMyCPALabels(browser) {
  const context = await browser.newContext({ colorScheme: 'light' });
  try {
    const page = await context.newPage();
    const nativePath = '/v0/resource/plugins/cpa-combo-access/settings';
    const base = '/test/omc/api/v1';
    const hostedPath = base + '/plugin-host' + nativePath;
    const otherKey = 'fixture-other-key-with-same-suffix-' + keySuffix;
    const otherScope = createHash('sha256').update('cli-proxy-api:caller-scope:v1\0' + otherKey).digest('hex');
    let rows = [{ key: otherKey, length: otherKey.length, alias: 'Other client' },
                { key: clientKey, length: clientKey.length, alias: 'Oh My CPA label' }];
    let signedIn = true;
    const hostedManagement = '**' + base + '/plugin-host/v0/management/**';
    await page.route(hostedManagement, route => {
      const request = route.request();
      assert.equal(request.headers().authorization, undefined);
      if (!signedIn) return route.fulfill({ status: 401, json: { error: 'authentication required' } });
      return route.continue({
        url: origin + request.url().split(base + '/plugin-host')[1],
        headers: { ...request.headers(), authorization: `Bearer ${management}` },
      });
    });
    await page.route('**' + base + '/plugin-host/v0/resource/**', route => route.continue({
      url: origin + route.request().url().split(base + '/plugin-host')[1],
    }));
    // Emulate the URL adaptation in Oh My CPA's hosted script responses.
    await page.route('**' + base + '/plugin-host' + nativePath.replace('/settings', '/app.js'), async route => {
      const asset = await route.fetch({ url: origin + nativePath.replace('/settings', '/app.js') });
      const source = (await asset.text()).replaceAll('/v0/management/', base + '/plugin-host/v0/management/');
      await route.fulfill({ response: asset, body: source });
    });
    await page.route('**' + base + '/management/api-keys?include_keys=true', route => {
      assert.equal(route.request().headers().authorization, undefined);
      return route.fulfill({ json: { keys: rows } });
    });
    await page.route('**/fixture-oh-my-cpa', route => route.fulfill({ contentType: 'text/html', body: `
      <!doctype html><html data-theme-mode="dark" style="--bg:#131927;--surface:#222839;--fg:#e9eef4;--primary:#d8e7ff;--primary-on:#151922">
      <iframe src="/fixture-plugin-shell"></iframe>` }));
    await page.route('**/fixture-plugin-shell', route => route.fulfill({ contentType: 'text/html', body: `
      <!doctype html><html data-theme="dark"><iframe src="${hostedPath}"></iframe>` }));
    await page.goto(origin + '/fixture-oh-my-cpa');
    const frame = page.frames().find(frame => frame.url() === origin + hostedPath);
    assert.ok(frame, `Expected hosted iframe, got ${page.frames().map(frame => frame.url()).join(', ')}`);
    async function checkTheme(mode, canvas, button) {
      await frame.waitForFunction(({ mode, canvas, button }) =>
        getComputedStyle(document.documentElement).colorScheme === mode &&
        getComputedStyle(document.body).backgroundColor === canvas &&
        getComputedStyle(document.querySelector('#add-combo')).backgroundColor === button, { mode, canvas, button });
    }
    await checkTheme('dark', 'rgb(19, 25, 39)', 'rgb(216, 231, 255)');
    await page.evaluate(() => {
      const root = document.documentElement;
      root.style.setProperty('--bg', '#242030');
      root.style.setProperty('--primary', '#edd8ff');
    });
    await checkTheme('dark', 'rgb(36, 32, 48)', 'rgb(237, 216, 255)');
    await page.evaluate(() => {
      document.documentElement.dataset.themeMode = 'light';
      document.documentElement.style.setProperty('--bg', '#f9f4fc');
    });
    await checkTheme('light', 'rgb(249, 244, 252)', 'rgb(237, 216, 255)');
    // Continue the session/label checks on the hosted resource itself.
    await page.goto(origin + hostedPath);
    await page.getByRole('button', { name: 'Key Access', exact: true }).click();
    assert.equal(await page.getByLabel('Management key').isVisible(), false);
    const select = page.getByLabel('API key', { exact: true });
    const named = name => select.locator('option').filter({ hasText: name });
    assert.equal(await named('Oh My CPA label').getAttribute('value'), expectedScope);
    assert.equal(await named('Other client').getAttribute('value'), otherScope);
    assert.equal(await named('Other client').textContent(), 'Other client · ••••' + keySuffix + ' · Unlimited');
    assert.ok(!(await page.locator('body').textContent()).includes(clientKey));
    assert.ok(!(await page.locator('body').textContent()).includes(otherKey));
    await select.selectOption(expectedScope);
    assert.equal(await page.locator('#combo-summary').textContent(), 'renamed-combo');
    rows[1].alias = 'Renamed in Oh My CPA';
    rows.reverse();
    await page.getByRole('button', { name: 'Reload', exact: true }).click();
    await named('Renamed in Oh My CPA').waitFor({ state: 'attached' });
    assert.equal(await select.inputValue(), expectedScope);
    assert.equal(await page.locator('#combo-summary').textContent(), 'renamed-combo');
    rows = [{ key: '••••••••', length: clientKey.length, alias: 'Masked result' }];
    await page.getByRole('button', { name: 'Reload', exact: true }).click();
    await named('Key 1').waitFor({ state: 'attached' });
    assert.equal(await select.inputValue(), expectedScope);
    assert.equal(await named('Masked result').count(), 0);
    await page.reload();
    await page.getByRole('button', { name: 'Key Access', exact: true }).click();
    assert.equal(await page.getByLabel('Management key').isVisible(), false);
    signedIn = false;
    await page.getByRole('button', { name: 'Reload', exact: true }).click();
    await page.getByText('Sign in to Oh My CPA again, then reopen Combo Access.', { exact: true }).waitFor();
    assert.equal(await page.getByLabel('Management key').isVisible(), false);
    assert.equal(await select.isVisible(), false);
    console.log('Chromium: Oh My CPA nested iframe tracks light/dark and palette changes; session reuse, expiry, and key labels passed.');
  } finally {
    await context.close();
  }
}

(async () => {
  const browser = await chromium.launch({ executablePath: process.env.CHROMIUM_PATH,
    args: secure ? [] : ['--host-resolver-rules=MAP cpa-integration.test 127.0.0.1', '--no-proxy-server'] });
  try {
    const context = await browser.newContext({ viewport: { width: 420, height: 800 } });
    const page = await context.newPage();
    const errors = [];
    page.on('pageerror', error => errors.push(error.message));
    await page.goto(dashboard.origin + '/v0/resource/plugins/cpa-combo-access/settings');
    assert.deepEqual(await page.evaluate(() => [window.isSecureContext, typeof crypto.subtle]), [secure, secure ? 'object' : 'undefined']);
    const backdrop = () => page.locator('body').evaluate(body => getComputedStyle(body).backgroundColor);
    await page.emulateMedia({ colorScheme: 'light' });
    assert.equal(await backdrop(), 'rgb(246, 247, 248)');
    await page.emulateMedia({ colorScheme: 'dark' });
    assert.equal(await backdrop(), 'rgb(19, 26, 23)');
    const storage = await page.evaluate(({ panelBase, fingerprint, label, management }) => {
      const salt = new TextEncoder().encode(`cli-proxy-api-webui::secure-storage|${location.host}`);
      const store = (key, value) => {
        const bytes = new TextEncoder().encode(JSON.stringify(value));
        const raw = 'enc::v2::' + btoa(Array.from(bytes, (b, i) => String.fromCharCode(b ^ salt[i % salt.length])).join(''));
        localStorage.setItem(key, raw);
        return raw;
      };
      store('cli-proxy-auth', { state: { apiBase: panelBase, rememberPassword: true, managementKey: management }, version: 0 });
      localStorage.setItem('isLoggedIn', 'true');
      const key = 'api-key-names:v1:' + panelBase;
      return { key, raw: store(key, { [fingerprint]: label }) };
    }, { panelBase, fingerprint, label, management });
    await page.reload();
    await page.getByRole('button', { name: 'New combo', exact: true }).waitFor();
    assert.equal(await page.getByLabel('Management key').isVisible(), false);
    await page.getByRole('button', { name: 'New combo', exact: true }).click();
    const comboName = 'Opus_UI.v2';
    const nameInput = page.getByLabel('Combo name');
    assert.equal(await nameInput.getAttribute('placeholder'), 'Opus');
    await nameInput.fill('Opus Work');
    assert.equal(await nameInput.evaluate(el => el.validity.patternMismatch), true);
    await nameInput.fill('FallBack');
    await page.locator('#name-conflict').getByText(/already registered in CPA by mock-provider/).waitFor();
    assert.equal(await nameInput.getAttribute('aria-invalid'), 'true');
    await nameInput.fill('Renamed-combo');
    await page.locator('#name-conflict').getByText(/Combo Access combo named.*renamed-combo.*already exists/).waitFor();
    await nameInput.fill(comboName);
    assert.equal(await nameInput.evaluate(el => el.validity.valid), true);
    assert.equal(await page.locator('#name-conflict').isVisible(), false);
    const search = page.getByRole('combobox', { name: 'Add model or combo' });
    const options = page.getByRole('listbox', { name: 'Available models and combos' }).getByRole('option');
    const chips = page.locator('#candidates li');
    await search.fill('typo-not-a-model');
    await page.getByText('No matching models or combos. Try a different search.', { exact: true }).waitFor();
    await search.press('Enter');
    assert.equal(await chips.count(), 0);
    await search.fill('shared');
    assert.deepEqual(await options.locator('.model-provider').allTextContents(), ['backup-provider', 'mock-provider']);
    await search.press('Enter');
    assert.equal(await chips.count(), 0);
    await search.fill('MOCK shared');
    await search.press('ArrowDown');
    assert.equal(await search.getAttribute('aria-activedescendant'), await options.first().getAttribute('id'));
    await search.press('Enter');
    await chips.first().waitFor();
    await search.fill('shared');
    assert.deepEqual(await options.locator('.model-provider').allTextContents(), ['backup-provider']);
    await search.press('Escape');
    assert.equal(await search.getAttribute('aria-expanded'), 'false');
    await search.click();
    await options.getByText('backup-provider', { exact: true }).click();
    await page.getByRole('button', { name: 'Remove shared · mock-provider' }).click();
    assert.equal(await chips.count(), 1);
    await search.fill('mock shared');
    await options.getByText('mock-provider', { exact: true }).click();
    const grip = provider => page.getByRole('button', { name: `Reorder shared · ${provider}` });
    const order = () => chips.locator('.model-provider').allTextContents();
    const center = async locator => {
      await locator.scrollIntoViewIfNeeded();
      const b = await locator.boundingBox();
      return { x: Math.round(b.x + b.width / 2), y: Math.round(b.y + b.height / 2) };
    };
    const drag = async (from, to) => {
      const a = await center(grip(from));
      const b = await center(grip(to));
      await page.mouse.move(a.x, a.y);
      await page.mouse.down();
      await page.mouse.move(b.x, b.y, { steps: 8 });
      assert.equal(await page.locator('#candidates .is-dragging').count(), 1);
      await page.mouse.up();
    };
    await drag('mock-provider', 'backup-provider');
    assert.deepEqual(await order(), ['mock-provider', 'backup-provider']);
    await grip('mock-provider').press('Space');
    await grip('mock-provider').press('ArrowDown');
    assert.deepEqual(await order(), ['backup-provider', 'mock-provider']);
    await grip('mock-provider').press('Escape');
    assert.deepEqual(await order(), ['mock-provider', 'backup-provider']);
    const touch = await context.newCDPSession(page);
    const from = await center(grip('backup-provider'));
    const to = await center(grip('mock-provider'));
    await touch.send('Input.dispatchTouchEvent', { type: 'touchStart', touchPoints: [from] });
    await touch.send('Input.dispatchTouchEvent', { type: 'touchMove', touchPoints: [to] });
    await touch.send('Input.dispatchTouchEvent', { type: 'touchEnd', touchPoints: [] });
    await touch.detach();
    assert.deepEqual(await order(), ['backup-provider', 'mock-provider']);
    await search.fill('renamed-combo');
    await options.getByText('renamed-combo', { exact: true }).click();
    assert.deepEqual(await chips.last().locator('.combo-badge').allTextContents(), ['Combo']);
    await search.fill('another-typo');
    await search.press('Escape');
    await page.getByRole('button', { name: 'Save combo' }).click();
    await page.getByText('Combo saved.', { exact: true }).waitFor();
    assert.deepEqual(await chips.locator('code').allTextContents(), ['shared', 'shared', 'renamed-combo']);
    assert.deepEqual(await chips.locator('.model-provider').allTextContents(), ['backup-provider', 'mock-provider', 'Combo']);
    await page.setViewportSize({ width: 1000, height: 800 });
    const sidebarNames = () => page.locator('#combo-list .combo-list-name').allTextContents();
    assert.deepEqual(await sidebarNames(), ['renamed-combo', comboName]);
    await nameInput.fill('Unsaved-draft');
    const sidebarGrip = name => page.getByRole('button', { name: `Reorder combo ${name}`, exact: true });
    const sideFrom = await center(sidebarGrip(comboName));
    const sideTo = await center(sidebarGrip('renamed-combo'));
    await page.mouse.move(sideFrom.x, sideFrom.y);
    await page.mouse.down();
    await page.mouse.move(sideTo.x, sideTo.y, { steps: 8 });
    assert.equal(await page.locator('#combo-list .drop-before').count(), 1);
    await page.mouse.up();
    await page.getByText(`${comboName} moved to position 1 of 2.`, { exact: true }).waitFor();
    assert.deepEqual(await sidebarNames(), [comboName, 'renamed-combo']);
    assert.equal(await nameInput.inputValue(), 'Unsaved-draft');
    await page.reload();
    await nameInput.waitFor();
    assert.deepEqual(await sidebarNames(), [comboName, 'renamed-combo']);
    assert.equal(await nameInput.inputValue(), comboName);
    assert.deepEqual(await chips.locator('.model-provider').allTextContents(), ['backup-provider', 'mock-provider', 'Combo']);
    await page.getByRole('button', { name: 'Move down' }).press('Enter');
    await page.getByText(`${comboName} moved to position 2 of 2.`, { exact: true }).waitFor();
    assert.deepEqual(await sidebarNames(), ['renamed-combo', comboName]);
    const catalogRoute = '**/v0/management/plugins/cpa-combo-access/models';
    const withoutBackup = async route => {
      const response = await route.fetch({ url: origin + new URL(route.request().url()).pathname });
      const { models } = await response.json();
      await route.fulfill({ response, json: { models: models.filter(m => m.provider !== 'openai-compatible-backup-provider') } });
    };
    await page.route(catalogRoute, withoutBackup);
    const reload = page.getByRole('button', { name: 'Reload', exact: true });
    await reload.click();
    const skipped = chips.locator('.candidate-unavailable');
    await skipped.waitFor();
    assert.deepEqual(await chips.locator('code').allTextContents(), ['shared', 'shared', 'renamed-combo']);
    assert.equal(await chips.first().locator('.candidate-unavailable').textContent(), 'Skipped — unavailable');
    assert.equal(await page.getByRole('button', { name: 'Remove shared · backup-provider' }).isEnabled(), true);
    await page.setViewportSize({ width: 1000, height: 800 });
    const chipBoxes = await chips.locator('.candidate').evaluateAll(rows => rows.map(row => {
      const { top, height } = row.getBoundingClientRect();
      return { top, height };
    }));
    assert.ok(chipBoxes.every((box, i) => !i || box.top >= chipBoxes[i-1].top + chipBoxes[i-1].height), JSON.stringify(chipBoxes));
    assert.deepEqual(await chips.locator('.model-order').allTextContents(), ['1', '2', '3']);
    await page.setViewportSize({ width: 375, height: 740 });
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true);
    await search.fill('backup-provider');
    assert.equal(await options.count(), 0);
    await search.press('Escape');
    await page.unroute(catalogRoute, withoutBackup);
    await reload.click();
    await skipped.waitFor({ state: 'hidden' });
    await page.getByRole('button', { name: 'Key Access', exact: true }).click();
    const chooseModels = page.getByRole('button', { name: 'Choose direct models' });
    const chooseCombos = page.getByRole('button', { name: 'Choose combos' });
    const done = page.getByRole('button', { name: 'Done', exact: true });
    assert.equal(await page.locator('#direct-summary').innerText(), 'None');
    await chooseModels.click();
    const shared = page.getByLabel('shared · backup-provider, mock-provider', { exact: true });
    assert.equal(await shared.count(), 1);
    await shared.check();
    await page.locator('#cancel-grants').click();
    assert.equal(await page.locator('#direct-summary').innerText(), 'None');
    assert.equal(await chooseModels.evaluate(button => button === document.activeElement), true);
    const option = page.locator('#key option').filter({ hasText: keySuffix });
    assert.equal(await option.getAttribute('value'), expectedScope);
    assert.equal(await option.textContent(), `${label} · ••••${keySuffix} · Unlimited`);
    assert.match(await page.locator('#key option').nth(1).textContent(), /^Key 2 · ••••/);
    assert.equal(await page.evaluate(key => localStorage.getItem(key), storage.key), storage.raw);
    await page.getByLabel('API key', { exact: true }).selectOption({ label: await option.textContent() });
    const limitPeriod = page.getByRole('combobox', { name: 'Token limit', exact: true });
    assert.equal(await limitPeriod.inputValue(), '');
    await limitPeriod.selectOption('monthly');
    await page.locator('#limit-tokens').fill('0');
    await page.locator('#save-grants').click();
    await page.locator('#limit-error').waitFor();
    const amount = page.locator('#limit-tokens');
    const preview = page.locator('#limit-exact');
    await amount.fill('0.0000001');
    await page.locator('#save-grants').click();
    assert.equal(await amount.getAttribute('aria-invalid'), 'true');
    for (const [input, expected] of [['0.000001', '1 token'], ['1,000', '1,000,000,000 tokens'],
      ['32.500001', '32,500,001 tokens'], ['0.1', '100,000 tokens']]) {
      await amount.fill(input);
      assert.equal(await preview.textContent(), expected);
    }
    await page.locator('#save-grants').click();
    await page.getByText('0 of 100K tokens used', { exact: true }).waitFor();
    assert.equal(await amount.inputValue(), '0.1');
    assert.equal(await option.textContent(), `${label} · ••••${keySuffix} · 0 / 100K`);
    assert.match(await page.locator('#key option').nth(1).textContent(), / · Unlimited$/);
    assert.match(await page.locator('#usage-detail').textContent(), /^100K remaining/);
    await page.locator('#reset-usage').click();
    await page.locator('#usage-cancel').click();
    assert.equal(await page.locator('#usage-confirm').isVisible(), false);
    await limitPeriod.selectOption('');
    await chooseCombos.click();
    const allCombos = page.getByLabel('Select all combos', { exact: true });
    const allModels = page.getByLabel('Select all models', { exact: true });
    assert.equal(await allCombos.evaluate(el => el.indeterminate), true);
    await allCombos.click();
    assert.equal(await allCombos.isChecked(), true);
    await allCombos.click();
    assert.equal(await page.locator('#grant-options input:checked').count(), 0);
    await allCombos.click();
    await done.click();
    await chooseModels.click();
    await allModels.click();
    const allModelCount = await page.locator('#grant-options input:checked').count();
    assert.ok(allModelCount > 1);
    const modelFilter = page.getByLabel('Search direct models');
    await modelFilter.fill('shared');
    const matching = page.getByLabel('Select all matching models', { exact: true });
    await matching.click();
    await modelFilter.clear();
    assert.equal(await allModels.evaluate(el => el.indeterminate), true);
    assert.equal(await page.locator('#grant-options input:checked').count(), allModelCount - 1);
    await allModels.click();
    await done.click();
    await page.getByRole('button', { name: 'Save access', exact: true }).click();
    await page.getByText('Key access saved.', { exact: true }).waitFor();
    assert.match(await option.textContent(), / · Unlimited$/);
    await chooseCombos.click();
    assert.equal(await allCombos.isChecked(), true);
    await page.keyboard.press('Escape');
    await chooseModels.click();
    assert.equal(await allModels.isChecked(), true);
    await allModels.click();
    await done.click();
    await page.getByRole('button', { name: 'Save access', exact: true }).click();
    await page.getByText('Key access saved.', { exact: true }).waitFor();
    assert.ok((await page.locator('#combo-summary').innerText()).includes(comboName));
    assert.equal(await page.locator('#direct-summary').innerText(), 'None');
    await page.getByRole('button', { name: 'Combos', exact: true }).click();
    const savedCombo = page.locator('#combo-list').getByRole('button', { name: new RegExp(`^${comboName}`) });
    await savedCombo.click();
    assert.equal(await nameInput.inputValue(), comboName);
    await page.getByRole('button', { name: 'Delete', exact: true }).click();
    await page.getByRole('button', { name: 'Delete combo', exact: true }).click();
    await page.getByText('Combo deleted.', { exact: true }).waitFor();
    assert.equal(await savedCombo.count(), 0);
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true);
    const sibling = await context.newPage();
    await sibling.goto(dashboard.origin + '/healthz');
    await sibling.evaluate(() => localStorage.removeItem('isLoggedIn'));
    await page.getByLabel('Management key').waitFor();
    assert.equal(await page.getByRole('button', { name: 'New combo', exact: true }).isVisible(), false);
    await sibling.close();
    await page.getByLabel('Management key').fill(management);
    await page.getByRole('button', { name: 'Connect', exact: true }).click();
    await page.getByRole('button', { name: 'New combo', exact: true }).waitFor();
    assert.equal(await page.evaluate(() => localStorage.getItem('isLoggedIn')), null);
    assert.deepEqual(errors, []);
    console.log(`Chromium (${secure ? 'HTTPS' : 'plain HTTP'}): name conflicts, sidebar drag and keyboard reorder, draft and reload persistence, candidate reorder (mouse/touch), saved-session sign-in, and combo/key editing passed.`);
    await verifyManagementCenterTheme(browser);
    await verifyOhMyCPALabels(browser);
  } finally { await browser.close(); }
})().catch(error => { console.error(error); process.exitCode = 1; });
