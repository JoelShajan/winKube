const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { pathToFileURL } = require('node:url');
const { chromium } = require('playwright-core');

async function check() {
  const root = path.resolve(__dirname, '../..');
  const site = process.argv[2] || path.join(root, 'website');
  const read = (name) => fs.readFileSync(path.join(root, name), 'utf8').replaceAll('\r', '');
  // The release build can be newer than the published downloads. Keep site
  // links on the last verified release until GitHub serves its replacement.
  const guide = read('README.md');
  const version = guide.match(/\[Download v(\d+\.\d+\.\d+)\]/)[1];
  const release = `https://github.com/JoelShajan/winKube/releases/tag/v${version}`;
  assert.ok(guide.includes(`[Download v${version}](${release})`));
  assert.ok(fs.existsSync(path.join(root, 'packaging/releases', `${version}.md`)));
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
    assert.equal(await page.locator('.version').getAttribute('href'), release);
    const url = await page.locator('.primary').getAttribute('href');
    assert.equal(url, `https://github.com/JoelShajan/winKube/releases/download/v${version}/winKube-${version}-windows-x64-setup.exe`);
    assert.ok(guide.includes(url));
    for (const link of await page.locator('a[href$="-setup.exe"]').all()) {
      assert.equal(await link.getAttribute('href'), url);
    }
    const zip = await page.locator('.meta a[href$=".zip"]').getAttribute('href');
    assert.equal(zip, url.replace('-setup.exe', '.zip'));
    assert.ok(guide.includes(`winKube-${version}-windows-x64.zip`));
    const manifest = url.replace(/winKube-[^/]+-setup\.exe$/, 'SHA256SUMS');
    assert.equal(await page.locator('a[href$="/SHA256SUMS"]').getAttribute('href'), manifest);
    assert.ok(guide.includes(manifest));
    assert.equal(await page.locator('a[href$="/conformance.md"]').getAttribute('href'),
      'https://github.com/JoelShajan/winKube/blob/main/conformance.md');
    const requirements = page.locator('#requirements');
    assert.equal(await page.locator('.meta a[href="#requirements"]').count(), 1);
    assert.equal(await requirements.getByRole('heading', { name: 'Requirements' }).count(), 1);
    assert.equal(await requirements.locator('dt').count(), 5);
    assert.equal(await requirements.locator('a[href$="#control-plane-exercise"]').count(), 1);
    const notes = await requirements.innerText();
    for (const item of ['Windows 11 x64', '1 GiB', '16443', '12379', '12380', 'Docker Desktop', 'CRI v1']) {
      assert.ok(notes.includes(item) && guide.includes(item), `Check requirements for ${item}`);
    }
    const diagram = page.locator('.blueprint');
    for (const width of [1440, 1024, 821, 768, 390, 320]) {
      await page.setViewportSize({ width, height: 850 });
      assert.equal(await page.evaluate(() => document.body.scrollWidth), width);
      assert.ok(await requirements.evaluate(el => el.scrollWidth <= el.clientWidth));
      for (const mode of ['docker', 'api', 'linux', 'cri', 'linux', 'docker']) {
        await diagram.locator(`label:has(input[value="${mode}"])`).click();
        assert.equal(await diagram.locator('.component:visible').count(), mode === 'api' ? 5 : 6);
        assert.equal(await diagram.locator('.runtime').isVisible(), mode !== 'api');
        assert.equal(await diagram.locator(`figcaption .${mode}-only`).isVisible(), true);
        assert.equal(await diagram.locator('.local-worker').isVisible(), ['docker', 'cri'].includes(mode));
        assert.equal(await diagram.locator('.worker .linux-only').isVisible(), mode === 'linux');
        assert.ok(await diagram.evaluate(el => el.scrollWidth <= el.clientWidth));
        if (mode === 'linux') {
          assert.match(await diagram.locator('.runtime').innerText(), /kubelet/);
          assert.match(await diagram.locator('.boundary').innerText(), /SSH/);
          assert.equal(await diagram.locator('figcaption a:visible').getAttribute('href'),
            'https://github.com/JoelShajan/winKube/blob/main/docs/linux/README.md');
        }
        if (mode !== 'api') assert.equal(await diagram.locator(`.runtime strong.${mode}-only`).isVisible(), true);
      }
      assert.ok(await page.evaluate(() => [...document.images].every(i => i.naturalWidth > 0)));
      assert.ok(await page.evaluate(() => [...document.querySelectorAll('a[href^="#"]')]
        .every(a => document.getElementById(a.hash.slice(1)))));
    }
    const demo = page.locator('.window');
    const powerShell = demo.getByRole('button', { name: 'PowerShell' });
    const processes = demo.getByRole('button', { name: 'Processes' });
    const toggle = demo.locator('.toggle');
    const rows = demo.locator('tbody tr:visible');
    assert.equal(await rows.count(), 4);
    await powerShell.click();
    assert.equal(await rows.count(), 0);
    assert.match(await demo.locator('#shell').innerText(), /kube-system/);
    await toggle.click();
    assert.equal(await toggle.innerText(), 'Start lab');
    assert.match(await demo.locator('#shell').innerText(), /Stopped/);
    await processes.click();
    assert.equal(await rows.count(), 0);
    await toggle.click();
    assert.equal(await rows.count(), 4);
    assert.equal(await demo.locator('.state').innerText(), 'API ready');
    const panels = page.locator('.panel');
    assert.equal(await panels.count(), 1);
    assert.equal(await panels.locator('code').innerText(), 'winkube up');
    for (const panel of await panels.all()) {
      const text = await panel.locator('code').textContent();
      assert.ok(guide.includes(text), 'README and website commands differ');
      await panel.locator('button').click();
      assert.equal(await page.evaluate(() => window.lastCopy), text);
    }
    assert.deepEqual(errors, []);
    console.log('Checked layout, links, local assets, process demo and copy actions.');
  } finally {
    await browser.close();
  }
}
check().catch(error => {
  console.error(error);
  process.exitCode = 1;
});
