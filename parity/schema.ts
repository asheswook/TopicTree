import {
  ApplyRequest, Op, Ops, queueBackoffMs,
  AUX_TIMEOUT_MS, CANDIDATE_LIMIT, CLEF_CONFIDENCE, CLEF_TIMEOUT_MS,
  KNOWLEDGE_EMBEDDING_DIMENSIONS, QUEUE_LEASE_MS, QUEUE_MAX_ATTEMPTS, SEARCH_LIMIT, SUMMARY_MAX_FACTS,
} from '../reference/cracker/packages/knowledge-tree/schema.ts';

type SchemaCase = { name: string; schema: 'op' | 'ops' | 'apply'; input: string; output: string | null };

export function schemaGoldens() {
  return { schema: schemaGolden() };
}

function schemaGolden() {
  const a = '00000000-0000-4000-8000-000000000001';
  const b = '00000000-0000-4000-8000-000000000002';
  const c = '00000000-0000-4000-8000-000000000003';
  const evidence = { quote: 'source <>&\u2028\u2029', message_id: b, user_message_id: a };
  const fact = { evidence: [evidence], text: 'fact' };
  const part = { owners: [a], kind: 'rule', title: 'Part', id: b };
  const create = { title: 'New node', kind: 'event', id: a, op: 'create_node' };
  const attach = { user_message_id: b, op: 'attach', node_id: a };
  const patch = { node_id: a, op: 'patch_summary' };
  const setSummary = { facts: [fact], node_id: a, op: 'set_summary' };
  const merge = { into: b, from: a, op: 'merge' };
  const split = { parts: [part, { ...part, id: c, facts: [fact], aliases: ['Alias'] }], node_id: a, op: 'split' };
  const parent = { title: 'Parent', member_ids: [a, b], id: c, op: 'create_parent' };
  const link = { confidence: 0.625, evidence: [evidence], kind: 'part_of', to: b, from: a, op: 'add_link' };
  const status = { status: 'archived', node_id: a, op: 'set_status' };
  const kind = { kind: 'topic', node_id: a, op: 'set_kind' };
  const reparent = { parent_id: null, node_id: a, op: 'set_parent' };
  const rename = { title: 'Renamed', node_id: a, op: 'set_title' };
  const drop = { node_id: a, op: 'drop_node' };
  const req = { ops: [create, attach], user_message_id: b };

  const cases: SchemaCase[] = [];
  const raw = (name: string, input: string, schema: SchemaCase['schema'] = 'op') => {
    const parsed = { op: Op, ops: Ops, apply: ApplyRequest }[schema].safeParse(JSON.parse(input));
    cases.push({ name, schema, input, output: parsed.success ? JSON.stringify(parsed.data) : null });
  };
  const add = (name: string, value: unknown, schema?: SchemaCase['schema']) => raw(name, JSON.stringify(value), schema);

  add('create defaults', create);
  add('create explicit fields', { ...create, parent_id: b, aliases: [''], entities: ['service'] });
  add('attach defaults', attach);
  add('attach explicit fields', { ...attach, noise: true, mentions: [c], entities: ['target'] });
  add('patch defaults', patch);
  raw('patch numeric forms', `{"op":"patch_summary","node_id":"${a}","remove":[1e0,-0,9007199254740991]}`);
  add('set summary', setSummary);
  add('merge absent summary', merge);
  add('merge empty summary', { ...merge, summary: [] });
  add('split nested defaults and ordering', split);
  add('create parent defaults', parent);
  add('link', link);
  raw('link negative zero', JSON.stringify(link).replace('0.625', '-0'));
  add('set status', status);
  add('set kind', kind);
  add('set parent null', reparent);
  add('set parent ID', { ...reparent, parent_id: b });
  add('set title defaults', rename);
  add('drop', drop);
  add('title at UTF-16 max', { ...create, title: '🎉'.repeat(150) });
  add('title above UTF-16 max', { ...create, title: '🎉'.repeat(150) + 'a' });
  add('escaped surrogates', { ...rename, title: '\ud800\\ud800🎉\udfff' });
  add('UUID nil', { ...drop, node_id: '00000000-0000-0000-0000-000000000000' });
  add('UUID max lowercase', { ...drop, node_id: 'ffffffff-ffff-ffff-ffff-ffffffffffff' });
  add('UUID max uppercase', { ...drop, node_id: 'FFFFFFFF-FFFF-FFFF-FFFF-FFFFFFFFFFFF' });
  add('UUID uppercase variant', { ...drop, node_id: 'DEADBEEF-0000-8000-B000-000000000000' });
  add('UUID invalid variant', { ...drop, node_id: '00000000-0000-4000-7000-000000000000' });
  add('UUID invalid version', { ...drop, node_id: '00000000-0000-9000-8000-000000000000' });
  add('UUID trailing newline', { ...drop, node_id: a + '\n' });
  add('unknown operation', { ...drop, op: 'DROP_NODE' });
  add('missing discriminator', { node_id: a });
  add('unexpected key', { ...drop, nodeId: a });
  add('Zod skips prototype key', { ...drop, ['__proto__']: 0 });
  add('nested fact unexpected key', { ...setSummary, facts: [{ ...fact, extra: 0 }] });
  add('nested evidence unexpected key', { ...link, evidence: [{ ...evidence, extra: 0 }] });
  add('nested split unexpected key', { ...split, parts: [{ ...part, extra: 0 }, part] });
  add('explicit null array', { ...create, aliases: null });
  add('explicit null optional summary', { ...merge, summary: null });
  add('explicit null boolean', { ...attach, noise: null });
  add('missing required parent', { ...reparent, parent_id: undefined });
  add('missing required facts', { ...setSummary, facts: undefined });
  add('missing required confidence', { ...link, confidence: undefined });
  add('invalid link kind', { ...link, kind: 'topic' });
  add('invalid node kind', { ...kind, kind: 'branch' });
  add('invalid settable status', { ...status, status: 'merged' });
  add('invalid confidence', { ...link, confidence: 1.001 });
  add('invalid noise type', { ...attach, noise: 0 });
  add('fractional remove', { ...patch, remove: [1.5] });
  add('negative remove', { ...patch, remove: [-1] });
  add('unsafe remove', { ...patch, remove: [9007199254740992] });
  add('too many summary facts', { ...patch, facts: Array(25).fill(fact) });
  add('too many removes', { ...patch, remove: Array(25).fill(0) });
  add('too many aliases', { ...create, aliases: Array(33).fill('alias') });
  add('too many entities', { ...create, entities: Array(41).fill('entity') });
  add('too many mentions', { ...attach, mentions: Array(17).fill(c) });
  add('too few parts', { ...split, parts: [part] });
  add('too many parts', { ...split, parts: Array(4).fill(part) });
  add('part missing owners', { ...split, parts: [{ ...part, owners: [] }, part] });
  add('too few members', { ...parent, member_ids: [a] });
  add('too many members', { ...parent, member_ids: Array(9).fill(a) });
  add('empty evidence', { ...link, evidence: [] });
  add('too much evidence', { ...link, evidence: Array(5).fill(evidence) });
  add('empty quote', { ...link, evidence: [{ ...evidence, quote: '' }] });
  add('long quote', { ...link, evidence: [{ ...evidence, quote: '🎉'.repeat(501) }] });
  add('long fact', { ...setSummary, facts: [{ ...fact, text: '🎉'.repeat(251) }] });
  add('empty title', { ...rename, title: '' });
  add('Korean title and aliases', { ...create, title: '지식 트리', aliases: ['트리', '나무 구조'], entities: ['한국어'] });
  add('quote at UTF-16 max', { ...link, evidence: [{ ...evidence, quote: '🎉'.repeat(500) }] });
  add('fact at UTF-16 max', { ...setSummary, facts: [{ ...fact, text: '가'.repeat(500) }] });
  add('alias above UTF-16 max', { ...rename, aliases: ['a'.repeat(301)] });
  add('entity above UTF-16 max', { ...create, entities: ['a'.repeat(201)] });
  add('owner not UUID', { ...split, parts: [{ ...part, owners: ['x'] }, part] });
  add('numeric string confidence', { ...link, confidence: '0.5' });
  add('remove as string', { ...patch, remove: ['0'] });
  add('kind on set_parent', { ...reparent, kind: 'topic' });
  add('create parent explicit rule kind', { ...parent, kind: 'rule' });
  add('op not a string', { ...drop, op: 1 });
  add('op null', { ...drop, op: null });

  add('all operations', [create, attach, patch, setSummary, merge, split, parent, link, status, kind, reparent, rename, drop], 'ops');
  add('empty batch', [], 'ops');
  add('maximum batch', Array(64).fill(drop), 'ops');
  add('too large batch', Array(65).fill(drop), 'ops');
  add('batch invalid member', [drop, { ...drop, extra: true }], 'ops');
  add('batch object', drop, 'ops');
  add('batch null', null, 'ops');
  add('apply defaults', req, 'apply');
  add('apply expected', { ...req, expected: { [a]: 0, [c]: 10 } }, 'apply');
  add('apply invalid expected key', { ...req, expected: { bad: 0 } }, 'apply');
  add('apply Zod skips expected prototype key', { ...req, expected: { ['__proto__']: 0 } }, 'apply');
  add('apply invalid expected revision', { ...req, expected: { [a]: -1 } }, 'apply');
  add('apply null expected', { ...req, expected: null }, 'apply');
  add('apply invalid ID', { ...req, user_message_id: null }, 'apply');
  add('apply unknown property', { ...req, extra: true }, 'apply');

  return {
    constants: {
      KNOWLEDGE_EMBEDDING_DIMENSIONS, SUMMARY_MAX_FACTS, SEARCH_LIMIT, CANDIDATE_LIMIT,
      CLEF_CONFIDENCE, CLEF_TIMEOUT_MS, AUX_TIMEOUT_MS, QUEUE_LEASE_MS, QUEUE_MAX_ATTEMPTS,
    },
    backoff: [-1, 0, 1, 2, 3, 4, 5, 6, 7, 8, 100].map(attempts => ({ attempts, ms: queueBackoffMs(attempts) })),
    cases,
  };
}
