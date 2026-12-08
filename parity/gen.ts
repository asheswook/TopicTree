import { mkdir, mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

// Resolve the read-only reference's bare import to this harness's dependency.
const zod = fileURLToPath(import.meta.resolve('zod'));
const build = await Bun.build({
  entrypoints: [fileURLToPath(new URL('./fixtures.ts', import.meta.url))], target: 'bun',
  plugins: [{ name: 'parity-zod', setup(build) {
    build.onResolve({ filter: /^zod$/ }, () => ({ path: zod }));
  } }],
});
const temp = await mkdtemp(join(tmpdir(), 'knowledge-tree-parity-'));
try {
  const bundle = join(temp, 'fixtures.mjs');
  await Bun.write(bundle, build.outputs[0]);
  const { fixtures } = await import(pathToFileURL(bundle).href);
  const out = new URL('./golden/', import.meta.url);
  await mkdir(out, { recursive: true });
  for (const [name, value] of Object.entries(fixtures)) {
    await Bun.write(new URL(`${name}.json`, out), JSON.stringify(value, null, 2) + '\n');
  }
} finally {
  await rm(temp, { recursive: true, force: true });
}
