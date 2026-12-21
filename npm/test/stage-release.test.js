const assert = require('node:assert/strict');
const { execFile } = require('node:child_process');
const fs = require('node:fs/promises');
const os = require('node:os');
const path = require('node:path');
const test = require('node:test');
const { promisify } = require('node:util');

const run = promisify(execFile);
const npmRoot = path.resolve(__dirname, '..');

test('release staging packs the root license into all seven distributions', async (t) => {
  const root = await fs.mkdtemp(path.join(os.tmpdir(), 'caelis-npm-stage-'));
  t.after(() => fs.rm(root, { recursive: true, force: true }));
  const staged = path.join(root, 'npm');
  const canonical = await fs.readFile(path.join(npmRoot, '..', 'LICENSE'));
  await fs.writeFile(path.join(root, 'LICENSE'), canonical);
  await fs.cp(npmRoot, staged, {
    recursive: true,
    filter: (src) => !['runtime', 'LICENSE', 'node_modules'].includes(path.basename(src)) && !src.endsWith('.tgz'),
  });
  const version = '1.2.3';
  const dist = path.join(root, 'dist');
  await fs.mkdir(dist);
  const entries = await fs.readdir(path.join(staged, 'packages'), { withFileTypes: true });
  const platforms = entries.filter((entry) => entry.isDirectory() && entry.name.startsWith('caelis-')).map((entry) => entry.name);
  assert.equal(platforms.length, 6);
  for (const name of platforms) {
    const [, platform, cpu] = name.split('-');
    const arch = cpu === 'x64' ? 'amd64' : cpu;
    const binary = platform === 'windows' ? 'caelis.exe' : 'caelis';
    await fs.writeFile(path.join(root, binary), 'staged binary fixture\n');
    await run('tar', ['-czf', path.join(dist, `caelis_${version}_${platform}_${arch}.tar.gz`), '-C', root, binary]);
  }
  await run(process.execPath, [path.join(staged, 'scripts', 'set-version.mjs'), version]);
  await run(process.execPath, [path.join(staged, 'scripts', 'stage-release.mjs'), version, dist]);
  const packageDirs = [staged, ...platforms.map((name) => path.join(staged, 'packages', name))];
  const npm = process.env.npm_execpath;
  const pack = npm ? (args) => run(process.execPath, [npm, ...args]) : (args) => run('npm', args);
  for (const dir of packageDirs) {
    const { stdout } = await pack(['pack', dir, '--json', '--pack-destination', root]);
    const [{ filename }] = JSON.parse(stdout);
    const { stdout: license } = await run('tar', ['-xOzf', path.join(root, filename), 'package/LICENSE'], { encoding: 'buffer' });
    assert.deepEqual(license, canonical, filename);
  }
});
