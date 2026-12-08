import { generateStrings } from './strings.ts';
import { schemaGolden } from './schema.ts';
import { rulesFixtures } from './rules.ts';
import { deliveryFixtures, clefFixtures } from './delivery.ts';
import { stateFixtures } from './state.ts';

export const fixtures = {
  ...generateStrings(), schema: schemaGolden(), rules: rulesFixtures(),
  delivery: deliveryFixtures(), clef: clefFixtures(), state: await stateFixtures(),
};
