const fs = require('fs');
const path = require('path');
const crypto = require('crypto');
const ROOT = path.resolve(__dirname, '..');
process.chdir(ROOT);
const BASE = process.env.FB_K3S_BASE_URL?.trim().replace(/\/+$/, '');
if (!BASE) {
  console.error('请通过 FB_K3S_BASE_URL 指定测试端点');
  process.exit(2);
}
const { chromium } = require(path.join(ROOT, '.runtime/playwright/node_modules/playwright'));
const cred = JSON.parse(fs.readFileSync('.runtime/k3s/credentials.json', 'utf8'));
fs.mkdirSync('output/playwright', { recursive: true });

async function api(page, url, options = {}) {
  return page.evaluate(async (input) => {
    const response = await fetch(input.url, { credentials: 'include', ...input.options,
      headers: { 'X-Requested-With': 'XMLHttpRequest', ...(input.options.headers || {}) } });
    return { status: response.status, text: await response.text() };
  }, { url, options });
}

async function oidcLogin(page, username, password) {
  await page.goto(BASE + '/', { waitUntil: 'networkidle' });
  await page.waitForSelector('button.provider-button', { timeout: 15000 });
  await page.locator('button.provider-button').first().click();
  await page.waitForSelector('#ak-identifier-input', { timeout: 15000 });
  await page.locator('#ak-identifier-input').fill(username);
  await page.getByRole('button', { name: /Log in|登录/ }).click();
  await page.waitForSelector('#ak-stage-password-input', { timeout: 15000 });
  await page.locator('#ak-stage-password-input').fill(password);
  await page.getByRole('button', { name: /继续|Continue/ }).click();
  await page.waitForURL(BASE + '/files**', { timeout: 25000 });
  await page.waitForLoadState('networkidle');
}

async function localLogin(page, username, password) {
  await page.goto(BASE + '/', { waitUntil: 'networkidle' });
  await page.getByPlaceholder(/账号/).fill(username);
  await page.getByPlaceholder(/请输入密码/).fill(password);
  await page.getByRole('button', { name: '进入工作台' }).click();
  await page.waitForURL(BASE + '/files**', { timeout: 15000 });
}

(async () => {
  const evidence = { started_at: new Date().toISOString(), checks: {}, screenshots: [], test_paths: [] };
  const browser = await chromium.launch({ channel: 'chrome', headless: true });
  const user = cred.test_users[0];
  const unique = 'browser-' + crypto.randomBytes(6).toString('hex') + '.txt';
  const content = '浏览器测试 ' + unique + '\n' + crypto.randomBytes(32).toString('hex');
  const page = await browser.newPage({ viewport: { width: 1440, height: 1000 } });
  try {
    await oidcLogin(page, user.username, user.password);
    const me = JSON.parse((await api(page, '/api/v1/auth/me')).text);
    if (!me.user || me.user.source !== 'oidc' || me.user.uid !== user.uid) throw new Error('OIDC 身份映射不一致');
    evidence.checks.oidc_login = { pass: true, uid: me.user.uid, gid: me.user.gid };
    await page.screenshot({ path: 'output/playwright/k3s-oidc-files.png', fullPage: true });
    evidence.screenshots.push('output/playwright/k3s-oidc-files.png');
    await page.locator('input[type=file]').first().setInputFiles({ name: unique, mimeType: 'text/plain', buffer: Buffer.from(content) });
    evidence.test_paths.push('/home/' + me.user.username + '/' + unique);
    let statResult = null;
    let preview = null;
    const deadline = Date.now() + 45000;
    while (Date.now() < deadline) {
      statResult = await api(page, '/api/v1/fs/stat?path=' + encodeURIComponent(evidence.test_paths[0]));
      if (statResult.status === 200) {
        preview = await api(page, '/api/v1/fs/content?path=' + encodeURIComponent(evidence.test_paths[0]));
        if (preview.status === 200 && preview.text.includes(unique)) break;
      }
      await page.waitForTimeout(500);
    }
    const stat = statResult && statResult.status === 200 ? JSON.parse(statResult.text) : {};
    if (stat.size !== Buffer.byteLength(content) || !preview || preview.status !== 200 || !preview.text.includes(unique)) throw new Error('上传或预览不一致 size=' + String(stat.size) + ' expected=' + String(Buffer.byteLength(content)) + ' preview_status=' + String(preview && preview.status));
    evidence.checks.browser_upload = { pass: true };
    evidence.checks.browser_preview = { pass: true };
    await page.screenshot({ path: 'output/playwright/k3s-browser-upload.png', fullPage: true });
    evidence.screenshots.push('output/playwright/k3s-browser-upload.png');

    const shareResult = await api(page, '/api/v1/shares', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ path: evidence.test_paths[0], mode: 'read_only' }) });
    if (shareResult.status !== 201) throw new Error('公开分享创建失败 ' + shareResult.status);
    const share = JSON.parse(shareResult.text);
    const anonymous = await browser.newPage();
    await anonymous.goto(share.url, { waitUntil: 'networkidle' });
    const download = await api(anonymous, '/api/v1/s/' + share.token + '/download?path=%2F');
    if (download.status !== 200 || download.text !== content) throw new Error('匿名分享下载不一致 status=' + String(download.status) + ' body=' + download.text.slice(0, 200));
    await anonymous.screenshot({ path: 'output/playwright/k3s-public-share.png', fullPage: true });
    evidence.screenshots.push('output/playwright/k3s-public-share.png');
    evidence.checks.public_share = { pass: true };
    await api(page, '/api/v1/shares/' + share.id, { method: 'DELETE' });
    await anonymous.close();

    await page.setViewportSize({ width: 390, height: 844 });
    await page.reload({ waitUntil: 'networkidle' });
    await page.screenshot({ path: 'output/playwright/k3s-narrow.png', fullPage: true });
    evidence.screenshots.push('output/playwright/k3s-narrow.png');
    evidence.checks.narrow_layout = { pass: await page.locator('body').isVisible() };

    const admin = await browser.newPage({ viewport: { width: 1440, height: 1000 } });
    await localLogin(admin, cred.admin.username, cred.admin.password);
    await admin.goto(BASE + '/admin', { waitUntil: 'networkidle' });
    await admin.getByRole('button', { name: '数据归集' }).click();
    await admin.getByRole('button', { name: '新建归集任务' }).waitFor({ timeout: 10000 });
    await admin.screenshot({ path: 'output/playwright/k3s-admin-data-exchange.png', fullPage: true });
    evidence.screenshots.push('output/playwright/k3s-admin-data-exchange.png');
    evidence.checks.admin_data_exchange = { pass: true };
    await admin.close();
    evidence.passed = Object.values(evidence.checks).every((item) => item.pass === true);
  } catch (error) {
    evidence.passed = false;
    evidence.error = String(error && error.message || error).replaceAll(user.password, '[redacted]').replaceAll(cred.admin.password, '[redacted]');
  } finally {
    try {
      if (evidence.test_paths[0]) {
        const trash = await api(page, '/api/v1/trash?page_size=1000');
        const ids = trash.status === 200 ? JSON.parse(trash.text).items.filter((item) => item.path === evidence.test_paths[0]).map((item) => item.id) : [];
        if (ids.length) await api(page, '/api/v1/trash', { method: 'DELETE', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ ids }) });
      }
    } catch (_) {}
    evidence.finished_at = new Date().toISOString();
    fs.writeFileSync('.runtime/k3s/browser-evidence.json', JSON.stringify(evidence, null, 2));
    console.log(JSON.stringify(evidence, null, 2));
    await browser.close();
  }
  if (!evidence.passed) process.exitCode = 1;
})();
