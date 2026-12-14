// Accounts: sign-in, members, per-user isolation, key handling, browser-data import.
import { chromium } from 'playwright';
import { BASE, ADMIN, freshUser, signIn, checker, accept } from './helpers.mjs';

const OUT = process.argv[2];
const { check } = checker();
const browser = await chromium.launch();
const errors = [];
const watch = (page) => {
  page.on('pageerror', (e) => errors.push(String(e)));
  page.on('console', (m) => { if (m.type() === 'error' && !/401|400 \(Bad Request\)/.test(m.text())) errors.push(m.text()); });
};

// ---- sign-in page
const ctx = await browser.newContext({ viewport: { width: 1280, height: 860 } });
const page = await ctx.newPage();
watch(page);
await page.goto(BASE);
await page.waitForSelector('#login-view:not([hidden])');
check('signed-out visitors see the sign-in page', await page.isVisible('#login-form'));
check('header hidden on sign-in page', !(await page.isVisible('.topbar')));
check('no first-run setup once accounts exist', (await page.textContent('#login-title')) === 'Sign In to LingoLens' && !(await page.isVisible('#setup-confirm')));
await page.screenshot({ path: `${OUT}/a-login.png` });
await page.click('#login-submit');
check('empty form explains what to enter', (await page.textContent('#login-error')).includes('Enter your email'));
await page.fill('#login-email', ADMIN.email);
await page.fill('#login-password', 'wrong password');
await page.click('#login-submit');
await page.waitForFunction(() => document.querySelector('#login-error').textContent.length > 0);
check('wrong password is rejected', (await page.textContent('#login-error')).includes('incorrect'));
await page.click('#login-lang [data-lang="zh"]');
check('sign-in page switches to Chinese', (await page.textContent('#login-view h1')) === '登录 LingoLens');
await page.screenshot({ path: `${OUT}/a-login-zh.png` });
await page.click('#login-lang [data-lang="en"]');

// ---- admin creates a member from Settings
await page.fill('#login-password', ADMIN.password);
await page.click('#login-submit');
await page.waitForSelector('#library-view:not([hidden])');
check('admin signs in', true);
await page.click('#btn-account'); await page.click('#acct-settings');
await page.waitForSelector('#settings-view:not([hidden])');
check('admin sees Members', await page.isVisible('#members-section'));
const memberEmail = `member${Date.now()}@example.com`;
await page.fill('#m-email', memberEmail);
await page.fill('#m-name', 'Mei');
const tempPw = await page.inputValue('#m-password');
check('a temporary password is suggested', tempPw.length >= 12);
await page.click('#member-form button[type="submit"]');
await page.waitForFunction((e) => document.querySelector('#member-list').textContent.includes(e), memberEmail);
check('new member listed', true);
check('creation message shows the temporary password', (await page.textContent('#m-status')).includes(tempPw));
await page.screenshot({ path: `${OUT}/a-settings-admin.png`, fullPage: true });

// ---- an admin's text isn't visible to the member
await page.evaluate(() => fetch('/api/books', {
  method: 'POST', headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify({ title: 'Admin private notes', content: 'Only the admin should see this.' }),
}));
await page.click('#btn-logout');
await page.waitForSelector('#login-view:not([hidden])');
check('sign out returns to sign-in page', true);
await page.reload();
await page.waitForSelector('#login-view:not([hidden])');
check('signed out stays signed out after reload', await page.isVisible('#login-form'));

await page.fill('#login-email', memberEmail);
await page.fill('#login-password', tempPw);
await page.click('#login-submit');
await page.waitForSelector('#library-view:not([hidden])');
check('member signs in with the temporary password', true);
check('member starts with an empty shelf', await page.isVisible('#shelf-empty'));
check('member is asked to choose a model', (await page.textContent('#banner-text')).includes('AI model'));
await page.click('#banner-action');
await page.waitForSelector('#settings-view:not([hidden])');
check('banner opens Settings', true);
check('member does not see Members', !(await page.isVisible('#members-section')));

// ---- model settings: the key is saved but never shown again
const toastSays = (re) => page.waitForFunction((src) => new RegExp(src).test(document.querySelector('#toast-text')?.textContent || ''), re.source);
const rows = () => page.$$eval('#model-list li', (ls) => ls.map((l) => l.querySelector('.model-name').textContent + (l.querySelector('.model-default') ? ' *' : '')));
const firstId = () => page.getAttribute('#model-list li', 'data-id');
check('with no model saved, the form for one is open', await page.isVisible('#settings-form') && (await page.textContent('#settings-form h3')) === 'New Model' && !(await page.isVisible('#s-cancel')));
await page.selectOption('#s-preset', 'deepseek');
await page.fill('#s-key', 'sk-e2e-secret-key');
await page.click('#s-save');
await toastSays(/^Saved “DeepSeek:deepseek-chat”\.$/);
check('saving says so in a toast, and closes the form', !(await page.isVisible('#settings-form')));
check('the model is listed, the default, its key saved', JSON.stringify(await rows()) === JSON.stringify(['DeepSeek:deepseek-chat *'])
  && (await page.textContent('#model-list .model-sub')) === 'DeepSeek · deepseek-chat · key saved', await page.textContent('#model-list .model-sub'));
const me = await page.evaluate(() => fetch('/api/me').then((r) => r.text()));
check('the key never comes back from the server', !me.includes('sk-e2e-secret-key'));
await page.reload();
await page.waitForSelector('#settings-view:not([hidden])');
check('Settings opens on the list, the form closed', await page.isVisible('#model-list') && !(await page.isVisible('#settings-form')));
await page.click(`[data-edit-btn="${await firstId()}"]`);
check('Edit opens the saved model', (await page.inputValue('#s-preset')) === 'deepseek' && (await page.textContent('#settings-form h3')) === 'Edit DeepSeek:deepseek-chat'
  && await page.getAttribute('#model-list li', 'aria-current') === 'true');
check('key field says a key is saved', (await page.inputValue('#s-key')) === '' && (await page.getAttribute('#s-key', 'placeholder')).startsWith('Saved'));
await page.click('#s-key-remove');
await page.waitForFunction(() => document.querySelector('#s-status').textContent === 'Key removed.');
check('key can be removed, the form left open', !(await page.isVisible('#s-key-remove')) && await page.isVisible('#settings-form'));

// ---- OpenRouter: which of a model's providers it uses
check('no provider routing for other providers', !(await page.isVisible('#s-routing')));
await page.selectOption('#s-preset', 'openrouter');
check('OpenRouter offers provider routing', await page.isVisible('#s-routing') && (await page.inputValue('#s-sort')) === '');
await page.fill('#s-model', 'deepseek/deepseek-chat');
await page.fill('#s-order', 'deep$infra');
await page.click('#s-save');
await page.waitForFunction(() => /slug/.test(document.querySelector('#s-status').textContent));
check('a provider that isn\'t a slug is refused, the form left open', await page.isVisible('#settings-form'), await page.textContent('#s-status'));
await page.selectOption('#s-sort', 'price');
await page.fill('#s-order', 'DeepInfra, novita deepinfra');
await page.fill('#s-ignore', 'flaky');
await page.click('#s-save');
await page.waitForSelector('#settings-form', { state: 'detached' });
await page.reload();
await page.waitForSelector('#settings-view:not([hidden])');
await page.click(`[data-edit-btn="${await firstId()}"]`);
const routing = await page.evaluate(() => ['#s-preset', '#s-sort', '#s-order', '#s-ignore'].map((s) => document.querySelector(s)?.value).join('|'));
check('routing saved, tidied, and restored after reload', routing === 'openrouter|price|deepinfra, novita|flaky', routing);
await page.fill('#s-base', 'https://api.example.com/v1');
check('…and offered only with OpenRouter\'s address', !(await page.isVisible('#s-routing')));
await page.click('#s-cancel');
check('Cancel closes the form', !(await page.isVisible('#settings-form')) && await page.isVisible('#s-add'));

// ---- several saved models: named, one the default, deleted
check('the saved model is listed, the default, by its default name', JSON.stringify(await rows()) === JSON.stringify(['OpenRouter:deepseek/deepseek-chat *']), JSON.stringify(await rows()));
const openrouterId = await firstId();
await page.click('#s-add');
check('Add Model opens a new one', (await page.textContent('#settings-form h3')) === 'New Model' && (await page.inputValue('#s-name')) === '' && (await page.inputValue('#s-key')) === '' && !(await page.isVisible('#s-add')));
await page.selectOption('#s-preset', 'deepseek');
check('its name defaults to provider:model', (await page.getAttribute('#s-name', 'placeholder')) === 'DeepSeek:deepseek-chat');
await page.fill('#s-name', 'Daily reading');
await page.fill('#s-key', 'sk-second-key');
await page.click('#s-save');
await page.waitForFunction(() => document.querySelectorAll('#model-list li').length === 2);
await toastSays(/^Saved “Daily reading”\.$/);
check('the new model is saved; the default stays', JSON.stringify(await rows()) === JSON.stringify(['OpenRouter:deepseek/deepseek-chat *', 'Daily reading']), JSON.stringify(await rows()));
check('…and the form closes', !(await page.isVisible('#settings-form')));
const daily = await page.$eval('#model-list li:nth-child(2)', (l) => l.dataset.id);
await page.click(`[data-default="${daily}"]`);
await toastSays(/is now your default/);
check('Make Default moves the default', JSON.stringify(await rows()) === JSON.stringify(['OpenRouter:deepseek/deepseek-chat', 'Daily reading *']), JSON.stringify(await rows()));
await page.screenshot({ path: `${OUT}/a-models.png`, fullPage: true });
await page.click(`[data-delete="${daily}"]`);
await page.waitForSelector('#confirm-dialog');
check('deleting the default says which takes over', /next model becomes the default/.test(await page.textContent('#confirm-dialog')));
check('deleting asks first', await accept(page));
await page.waitForFunction(() => document.querySelectorAll('#model-list li').length === 1);
check('deleting the default makes the one left the default', (await rows())[0].endsWith(' *') && (await firstId()) === openrouterId);
const after = await page.evaluate(() => fetch('/api/me').then((r) => r.text()));
check('a deleted model and its key are gone', !after.includes('Daily reading') && !after.includes('sk-second-key'));

// ---- change password
await page.fill('#pw-current', tempPw);
await page.fill('#pw-new', 'my own password');
await page.click('#password-form button[type="submit"]');
await page.waitForFunction(() => document.querySelector('#pw-status').textContent.length > 0);
check('member changes their password', (await page.textContent('#pw-status')).startsWith('Password updated'));
await page.click('#btn-account');
await page.click('#acct-signout'); // sign out from the header's account menu
await page.waitForSelector('#login-view:not([hidden])');
check('signs out from the account menu', true);
await page.fill('#login-email', memberEmail);
await page.fill('#login-password', 'my own password');
await page.click('#login-submit');
await page.waitForSelector('#library-view:not([hidden])');
check('new password works', true);
await ctx.close();

// ---- texts kept in this browser before accounts are imported on first sign-in
const user = await freshUser(browser);
const legacy = await browser.newContext();
const lp = await legacy.newPage();
watch(lp);
await lp.goto(BASE);
await lp.evaluate(() => {
  localStorage.setItem('lingolens.library', JSON.stringify([
    { id: 'old1', title: 'An Old Saved Text', format: 'text', content: 'Something I pasted before accounts existed.', progress: 0.4, pos: 0.3 },
  ]));
  localStorage.setItem('lingolens.wordbook', JSON.stringify([{ key: 'serendipity', lemma: 'serendipity', zh: '意外发现' }]));
  localStorage.setItem('lingolens.known', JSON.stringify(['apple']));
});
await signIn(lp, user, { model: false });
await lp.waitForSelector('#shelf .book');
const titles = await lp.$$eval('.cover-title', (s) => s.map((x) => x.textContent));
check('browser texts imported into the account', titles.includes('An Old Saved Text'), titles.join(' | '));
check('import keeps reading progress', (await lp.textContent('.book-stat')).includes('40% read'));
check('known words imported', (await lp.evaluate(() => fetch('/api/known').then((r) => r.json()))).includes('apple'));
check('browser copy removed after import', await lp.evaluate(() => localStorage.getItem('lingolens.library') === null && localStorage.getItem('lingolens.wordbook') === null));
await legacy.close();

check('no console/page errors', errors.length === 0, errors.join(' | '));
await browser.close();
