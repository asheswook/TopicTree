// Writes the parity goldens into each Go package's testdata/ directory.
// Run from anywhere: `bun parity/gen.ts`. The output is deterministic.
import { mkdir, mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const here = (path: string) => fileURLToPath(new URL(path, import.meta.url));
// The read-only reference imports bare 'zod' and two modules that are not
// vendored; resolve them to this harness's dependency and stubs.
const zod = fileURLToPath(import.meta.resolve('zod'));
const build = await Bun.build({
  entrypoints: [here('./fixtures.ts')], target: 'bun',
  plugins: [{ name: 'parity', setup(build) {
    build.onResolve({ filter: /^zod$/ }, () => ({ path: zod }));
    build.onResolve({ filter: /^\.\.\/protocol$/ }, () => ({ path: here('./stubs/protocol.ts') }));
    build.onResolve({ filter: /recall-types\.ts$/ }, () => ({ path: here('./stubs/recall-types.ts') }));
    // The growth LLM schemas are module-private upstream; export them for the schema goldens.
    build.onLoad({ filter: /knowledge-tree-growth\.ts$/ }, async args => ({
      loader: 'ts',
      contents: `${await Bun.file(args.path).text()}\nexport { Attach, Patch, Rewrite, Same, MergeSummary, SplitConfirm, ParentConfirm, LinkConfirm };\n`,
    }));
  } }],
});
if (!build.success) throw new AggregateError(build.logs, 'bundle failed');
const temp = await mkdtemp(join(tmpdir(), 'knowledge-tree-parity-'));
try {
  const bundle = join(temp, 'fixtures.mjs');
  await Bun.write(bundle, build.outputs[0]);
  const { goldens } = await import(pathToFileURL(bundle).href) as { goldens: Record<string, Record<string, unknown>> };
  for (const [pkg, files] of Object.entries(goldens)) {
    const dir = here(`../internal/${pkg}/testdata/`);
    await mkdir(dir, { recursive: true });
    for (const [name, value] of Object.entries(files)) {
      await Bun.write(join(dir, `${name}.json`), JSON.stringify(value, null, 1) + '\n');
    }
  }
} finally {
  await rm(temp, { recursive: true, force: true });
}
