const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { pathToFileURL } = require('node:url');
const { chromium } = require('playwright-core');

async function check() {
  const root = path.resolve(__dirname, '../..');
  const site = process.argv[2] || path.join(root, 'website');
  const read = (name) => fs.readFileSync(path.join(root, name), 'utf8').replaceAll('\r', '');
  const version = read('Cargo.toml').match(/^version = "([^"]+)"/m)[1];
  const guide = read('README.md');
  const browser = await chromium.launch({ channel: 'msedge', headless: true });
  try {
    const page = await browser.newPage();
    const errors = [];
    page.on('pageerror', e => errors.push(String(e)));
    page.on('request', request => {
      if (!request.url().startsWith('file:')) errors.push(request.url());
    });
    // Exercise the copy code without changing the computer's clipboard.
    await page.addInitScript(() => {
      Object.defineProperty(navigator, 'clipboard', {
        value: { writeText: async text => { window.lastCopy = text; } }
      });
    });
    await page.goto(pathToFileURL(path.join(site, 'index.html')).href);
    const preview = await page.locator('meta[property="og:image"]').getAttribute('content');
    const canonical = await page.locator('link[rel="canonical"]').getAttribute('href');
    assert.equal(preview, new URL('share.png', canonical).href);
    assert.equal(await page.locator('meta[property="og:url"]').getAttribute('content'), canonical);
    const image = fs.readFileSync(path.join(site, 'share.png'));
    assert.equal(image.readUInt32BE(16), 1280);
    assert.equal(image.readUInt32BE(20), 640);
    const url = await page.locator('.primary').getAttribute('href');
    assert.equal(url, `https://github.com/JoelShajan/winKube/releases/download/v${version}/winKube-${version}-windows-x64.zip`);
    assert.ok(guide.includes(`winKube-${version}-windows-x64.zip`));
    for (const width of [1440, 1024, 821, 768, 390, 320]) {
      await page.setViewportSize({ width, height: 850 });
      assert.equal(await page.evaluate(() => document.body.scrollWidth), width);
      assert.ok(await page.evaluate(() => [...document.images].every(i => i.naturalWidth > 0)));
      assert.ok(await page.evaluate(() => [...document.querySelectorAll('a[href^="#"]')]
        .every(a => document.getElementById(a.hash.slice(1)))));
    }
    const panels = page.locator('.panel');
    assert.equal(await panels.count(), 5);
    for (const panel of await panels.all()) {
      const text = await panel.locator('code').textContent();
      assert.ok(guide.includes(text), 'README and website commands differ');
      await panel.locator('button').click();
      assert.equal(await page.evaluate(() => window.lastCopy), text);
    }
    assert.deepEqual(errors, []);
    console.log('Checked layout, links, local assets and all copy actions.');
  } finally {
    await browser.close();
  }
}
check().catch(error => {
  console.error(error);
  process.exitCode = 1;
});
