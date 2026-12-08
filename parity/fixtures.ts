// Every golden file, keyed by the Go package (under internal/) whose
// testdata/ directory receives it.
import { bm25Goldens, stringGoldens } from './strings.ts';
import { schemaGoldens } from './schema.ts';
import { rulesFixtures } from './rules.ts';
import { clefGoldens, deliveryGoldens } from './delivery.ts';
import { stateFixtures } from './state.ts';

export const goldens = {
  jsstr: stringGoldens(),
  'tree/bm25': bm25Goldens(),
  tree: { ...schemaGoldens(), rules: rulesFixtures(), state: await stateFixtures() },
  deliver: deliveryGoldens(),
  clef: await clefGoldens(),
};
