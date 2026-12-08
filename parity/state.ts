import {
  ancestors, applyOps, byId, candidateNodes, children, descendants, embedText, emptyState, live, members,
  nodeText, noiseOnly, opEvidence, ownerNodeOf, recomputeDepth, related, rootOf, sha256Hex, validateState,
} from '../reference/cracker/packages/knowledge-tree/core.ts';
import { forgetExchanges } from '../reference/cracker/packages/knowledge-tree/forget.ts';
import { Op, type Fact, type Node, type Snapshot } from '../reference/cracker/packages/knowledge-tree/schema.ts';
import { ZodError } from 'zod';

const id = (n: number) => `00000000-0000-4000-8000-${n.toString(16).padStart(12, '0')}`;
const [a, b, c, p, r, d, tomb, tomb2, x, y, z, msg, f1, f2] =
  [1, 2, 3, 4, 5, 6, 7, 8, 100, 101, 102, 103, 20, 21].map(id);
const evidence = (user_message_id = x, message_id = msg, quote = '근거 <&>') => ({ user_message_id, message_id, quote });
const fact = (text = '결과\u2028본문', es = [evidence()]): Fact => ({ text, evidence: es });
const node = (id: string, partial: Partial<Node> = {}): Node => ({
  id, parent_id: null, kind: 'topic', title: `주제 ${id.slice(-2)}`, aliases: [], summary: [], entities: [], owners: [], mentions: [],
  status: 'active', merged_into: null, depth: 0, revision: 0, embedded_sha256: null, created_sequence: 0, updated_sequence: 0, ...partial,
});
const snapshot = (partial: Partial<Snapshot> = {}): Snapshot => ({ ...emptyState(), ...partial });
const run = (fn: () => unknown) => {
  try { return { want: fn() }; }
  catch (e) {
    if (e instanceof ZodError) return { schemaError: true };
    return { error: (e as Error).message, code: (e as { code?: string }).code };
  }
};
const owners = Array.from({ length: 12 }, (_, i) => id(500 + i));
const seq = Object.fromEntries(owners.map((o, i) => [o, i + 1]));
const split = snapshot({ nodes: [node(a, { owners: owners.slice().reverse(), mentions: [x] }), node(b, { owners: [x] })], processed: [...owners, x], sequence: { ...seq, [x]: 13 }, entities: Object.fromEntries(owners.map((o, i) => [o, ['common', `e${i}`]])) });
const initial = snapshot({ nodes: [node(a, { owners: [x], summary: [fact()], mentions: [y] }), node(b, { owners: [y], summary: [fact(), fact('other')] }), node(c, { parent_id: a, depth: 1 }), node(r, { kind: 'rule' }), node(d)], processed: [x, y], sequence: { [x]: 7, [y]: 8 }, entities: { [x]: ['기존'], [y]: [] } });
const addLink = (from: string, to: string, kind = 'reference', es = [evidence()], confidence = 0.7) => ({ op: 'add_link', from, to, kind, evidence: es, confidence });
const create = (nid = a, partial = {}) => ({ op: 'create_node', id: nid, kind: 'topic', title: ' 핵심 ', ...partial });
const attach = (nid = a, exchange = z, partial = {}) => ({ op: 'attach', node_id: nid, user_message_id: exchange, ...partial });
const setSummary = (nid = a, facts = [fact()]) => ({ op: 'set_summary', node_id: nid, facts });
const parts = [{ id: f1, title: '첫째', kind: 'topic', owners: owners.slice(0, 6).reverse(), facts: [fact('첫째 근거', [evidence(owners[0])])] }, { id: f2, title: '둘째', kind: 'event', owners: owners.slice(6) }];

export async function stateFixtures() {
  const apply: unknown[] = [], forget: unknown[] = [], validate: unknown[] = [], depth: unknown[] = [];
  const batch = (name: string, state: Snapshot, ops: unknown[], sequence = 20, texts?: Record<string, string>) => {
    const context = { user_message_id: z, sequence, ...(texts ? { texts } : {}) };
    const parsed = ops.map(o => Op.parse(o));
    apply.push({ name, state, ops, context, evidence: opEvidence(parsed), ...run(() => applyOps(state, parsed, { ...context, texts: texts ? new Map(Object.entries(texts)) : undefined })) });
  };
  batch('create attach patch and mention', snapshot({ nodes: [node(b), node(c, { status: 'merged', merged_into: b })] }), [
    create(a, { aliases: ['핵심', '별칭', '별칭'], entities: ['초기', '초기'] }),
    attach(a, z, { mentions: [b, c, a, b], entities: ['초기', '추가', ...Array.from({ length: 9 }, (_, i) => `${i}`)] }),
    { op: 'patch_summary', node_id: a, facts: [fact('새 요약', [evidence(z)])], aliases: ['다른 별칭', '핵심'] },
    { op: 'patch_summary', node_id: a, remove: [0] },
  ], 20, { [msg]: '문장에 근거 <&> 있음' });
  batch('noise does not add mentions or entities', initial, [attach(a, z, { noise: true, mentions: [b], entities: ['ignored'] })]);
  batch('parents reclassification links and drop', initial, [
    { op: 'create_parent', id: p, member_ids: [b, a, b], title: '상위', facts: [fact()] },
    { op: 'set_parent', node_id: c, parent_id: null }, { op: 'set_parent', node_id: c, parent_id: b },
    { op: 'set_title', node_id: b, title: '\uFEFF이름 🪴\u00a0', aliases: ['이름 🪴', '별칭'] },
    { op: 'set_status', node_id: b, status: 'archived' }, setSummary(a, [fact('바뀜')]),
    addLink(r, d, 'governs'), addLink(r, b, 'governs'), addLink(b, a), addLink(a, b, 'reference', [evidence(y)], 0.9),
    { op: 'set_kind', node_id: r, kind: 'event' }, addLink(a, d, 'branch'), { op: 'drop_node', node_id: d },
  ]);
  batch('merge reparent and collapse links', initial, [addLink(a, r), addLink(b, r, 'reference', [evidence(y)]), addLink(a, b), { op: 'merge', from: a, into: b }]);
  batch('merge explicit empty summary and chained tombstone drop', snapshot({ nodes: [node(a), node(b), node(c)] }), [
    { op: 'merge', from: a, into: b }, { op: 'merge', from: b, into: c, summary: [] }, { op: 'drop_node', node_id: c },
  ]);
  batch('partition sorted by processed', split, [{ op: 'split', node_id: a, parts }]);
  batch('retry ignores existing evidence newer than context', initial, [{ op: 'set_title', node_id: b, title: 'older run' }], 1);
  batch('quote can match half of a surrogate pair', initial, [setSummary(a, [fact('quote', [evidence(x, msg, '\ud83e')])])], 20, { [msg]: '🪴' });
  batch('empty batch validates state but has no changes', initial, []);

  batch('node_id_collision', initial, [create()]);
  batch('invalid_parent', initial, [create(p, { parent_id: f1 })]);
  batch('empty_title', initial, [create(p, { title: ' \uFEFF ' })]);
  batch('attach_foreign_exchange', initial, [attach(a, x)]);
  batch('attach_to_nonlive', initial, [attach(f1)]);
  batch('owner_not_exactly_one with detail', initial, [attach(), attach(b)]);
  batch('invalid_fact_index', initial, [{ op: 'patch_summary', node_id: a, remove: [0, 0] }]);
  batch('summary_over_24_facts', initial, [{ op: 'patch_summary', node_id: a, facts: Array.from({ length: 24 }, () => fact()) }]);
  batch('not_live', initial, [setSummary(f1)]);
  batch('self_merge', initial, [{ op: 'merge', from: a, into: a }]);
  batch('merge_not_live', initial, [{ op: 'merge', from: a, into: f1 }]);
  batch('merge_ancestor_relation', initial, [{ op: 'merge', from: a, into: c }]);
  batch('split_not_live', initial, [{ op: 'split', node_id: p, parts }]);
  batch('split_below_threshold', initial, [{ op: 'split', node_id: a, parts }]);
  batch('invalid_split_partition', split, [{ op: 'split', node_id: a, parts: [{ ...parts[0], owners: [owners[6], ...parts[0].owners.slice(1)] }, parts[1]] }]);
  batch('invalid_parent_members', initial, [{ op: 'create_parent', id: p, member_ids: [a, a], title: 'test' }]);
  batch('parent_members_differ', initial, [{ op: 'create_parent', id: p, member_ids: [a, c], title: 'test' }]);
  batch('invalid_link', initial, [addLink(a, a)]);
  batch('governs_needs_rule_source', initial, [addLink(a, b, 'governs')]);
  batch('rule_with_children', initial, [{ op: 'set_kind', node_id: a, kind: 'rule' }]);
  batch('parent_cycle', initial, [{ op: 'set_parent', node_id: a, parent_id: c }]);
  batch('drop_nonempty_node', initial, [{ op: 'drop_node', node_id: a }]);
  batch('invalid_or_future_evidence', initial, [setSummary(a, [fact('future', [evidence(y)])])], 7);
  batch('quote_not_in_source', initial, [setSummary(a)], 20, { [msg]: 'unrelated' });
  batch('removed new evidence still must be quote-checked', initial, [setSummary(a), setSummary(a, [])], 20, {});

  // Ops that reach applyOps without passing Op.parse (stale or hand-built):
  // applyOps re-parses them and throws a ZodError, not a TreeError.
  const stale = (name: string, ops: unknown[]) => {
    const context = { user_message_id: z, sequence: 20 };
    apply.push({ name, state: initial, rawOps: ops, context, ...run(() => applyOps(initial, ops as never, context)) });
  };
  stale('schema: title too long', [{ op: 'set_title', node_id: a, title: '가'.repeat(301) }]);
  stale('schema: invalid node id', [{ op: 'drop_node', node_id: 'not-a-uuid' }]);
  stale('schema: unknown op', [{ op: 'rename', node_id: a }]);
  stale('schema: link confidence out of range', [addLink(a, b, 'reference', [evidence()], 2)]);
  stale('schema: too many aliases', [{ op: 'set_title', node_id: a, title: 'ok', aliases: Array(33).fill('x') }]);
  stale('schema: invalid kind', [{ op: 'set_kind', node_id: a, kind: 'branch' }]);
  stale('schema: empty evidence', [setSummary(a, [{ text: 'x', evidence: [] }])]);
  stale('schema: second op invalid after a valid one', [setSummary(a), { op: 'set_status', node_id: a, status: 'merged' }]);
  stale('schema: defaults applied to bare ops', [{ op: 'create_node', id: p, kind: 'topic', title: '새 노드' }, { op: 'attach', node_id: p, user_message_id: z }, { op: 'create_parent', id: d.replace(/6$/, 'f'), member_ids: [p, b], title: '묶음' }]);

  batch('add_link replaces same key and bumps revision', initial, [addLink(a, b), addLink(b, a, 'reference', [evidence(y)], 0.25), addLink(a, b, 'branch'), addLink(a, b, 'branch', [evidence(y)], 1)]);
  batch('merge into node with governs link and children', snapshot({ ...initial, links: [{ from: r, to: a, kind: 'governs', evidence: [evidence()], confidence: 0.6, revision: 2 }] }), [{ op: 'merge', from: a, into: d }]);
  batch('set_status archive then reactivate', initial, [{ op: 'set_status', node_id: d, status: 'archived' }, { op: 'set_status', node_id: d, status: 'active' }]);
  batch('set_kind rule to event and back to rule', initial, [{ op: 'set_kind', node_id: r, kind: 'event' }, { op: 'set_kind', node_id: r, kind: 'rule' }]);
  batch('create_node under parent and set_parent to root', initial, [create(p, { parent_id: c, aliases: [' 핵심 ', '핵심'] }), { op: 'set_parent', node_id: p, parent_id: null }, { op: 'drop_node', node_id: p }]);
  batch('patch_summary aliases include title and duplicates', initial, [{ op: 'patch_summary', node_id: b, remove: [1, 0], facts: [fact('하나'), fact('둘', [evidence(y)])], aliases: [`주제 ${b.slice(-2)}`, '새', '새'] }]);
  batch('split with empty-entity owners', snapshot({ ...split, entities: {} }), [{ op: 'split', node_id: a, parts }]);
  batch('parent_cycle on self', initial, [{ op: 'set_parent', node_id: a, parent_id: a }]);
  batch('invalid_parent on set_parent to merged', snapshot({ ...initial, nodes: [...initial.nodes, node(tomb, { status: 'merged', merged_into: a })] }), [{ op: 'set_parent', node_id: c, parent_id: tomb }]);
  batch('invalid_split_partition missing owner', split, [{ op: 'split', node_id: a, parts: [{ ...parts[0], owners: parts[0].owners.slice(1) }, parts[1]] }]);
  batch('invalid_split_partition foreign owner', split, [{ op: 'split', node_id: a, parts: [{ ...parts[0], owners: [x, ...parts[0].owners.slice(1)] }, parts[1]] }]);
  batch('node_id_collision with merged tombstone', snapshot({ ...initial, nodes: [...initial.nodes, node(tomb, { status: 'merged', merged_into: a })] }), [create(tomb)]);
  batch('owner_not_exactly_one already processed', snapshot({ ...initial, processed: [x, y, z], sequence: { ...initial.sequence, [z]: 9 }, nodes: initial.nodes.map(n => n.id === d ? { ...n, owners: [z] } : n) }), [attach(a, z)]);
  batch('invalid_or_future_evidence unprocessed exchange', initial, [setSummary(a, [fact('누구', [evidence(f1)])])]);
  batch('quote_not_in_source missing message text', initial, [addLink(a, b)], 20, { [f2]: '근거 <&>' });
  batch('quote found in Korean text', initial, [addLink(a, b, 'reference', [evidence(x, msg, '트리 구조')])], 20, { [msg]: '지식 트리 구조를 설명합니다' });

  const check = (name: string, state: Snapshot, currentSequence?: number) => {
    const result = run(() => validateState(state, { currentSequence }));
    validate.push({ name, state, currentSequence, ...result });
    if ('error' in result && !apply.some(test => (test as { code?: string }).code === result.code)) batch(`final validation: ${name}`, state, []);
  };
  check('valid', initial);
  check('duplicate_node', snapshot({ nodes: [node(a), node(a)] }));
  check('duplicate_processed', snapshot({ processed: [x, x] }));
  check('invalid_merge', snapshot({ nodes: [node(a, { status: 'merged' })] }));
  check('invalid_merge_chain', snapshot({ nodes: [node(a, { status: 'merged', merged_into: b }), node(b, { status: 'merged', merged_into: a })] }));
  check('invalid_merge_target', snapshot({ nodes: [node(a, { status: 'merged', merged_into: b })] }));
  check('invalid_parent detail is node id', snapshot({ nodes: [node(a, { parent_id: b })] }));
  check('future_member', snapshot({ nodes: [node(a, { mentions: [x] })] }));
  check('owner_also_mention', snapshot({ nodes: [node(a, { owners: [x], mentions: [x] })], processed: [x] }));
  check('invalid_or_future_evidence missing sequence', snapshot({ nodes: [node(a, { owners: [x], summary: [fact()] })], processed: [x] }));
  check('invalid_or_future_evidence explicit bound', initial, 6);
  check('depth_mismatch', snapshot({ nodes: [node(a, { depth: 1 })] }));
  check('owner_not_exactly_one no detail', snapshot({ processed: [x] }));
  check('noise_not_processed', snapshot({ noise: [x] }));
  const recompute = (name: string, state: Snapshot) => {
    const out = structuredClone(state);
    depth.push({ name, state, ...run(() => { recomputeDepth(out); return out; }) });
  };
  recompute('wrong depths fixed', snapshot({ nodes: [node(c, { parent_id: b, depth: 99 }), node(a), node(b, { parent_id: a })] }));
  recompute('missing_parent', snapshot({ nodes: [node(a, { parent_id: b })] }));
  batch('missing_parent during depth recompute', snapshot({ nodes: [node(a), node(b, { parent_id: c })] }), [{ op: 'set_parent', node_id: a, parent_id: null }]);
  recompute('parent_cycle', snapshot({ nodes: [node(a, { parent_id: b }), node(b, { parent_id: a })] }));

  const cascade = snapshot({
    nodes: [node(p), node(a, { parent_id: p, depth: 1, owners: [x], summary: [fact()] }), node(b, { parent_id: p, depth: 1, owners: [y], mentions: [x], summary: [fact('shared', [evidence(), evidence(y)])] }), node(c, { parent_id: a, depth: 2, mentions: [x] }), node(tomb2, { status: 'merged', merged_into: tomb }), node(tomb, { status: 'merged', merged_into: a })],
    links: [{ from: b, to: p, kind: 'part_of', evidence: [evidence(), evidence(y)], confidence: 0.5, revision: 3 }],
    processed: [x, y], sequence: { [x]: 7, [y]: 8 }, noise: [x], entities: { [x]: ['x'], [y]: ['y'] },
  });
  const chain = snapshot({
    nodes: [node(p), node(a, { parent_id: p, depth: 1 }), node(b, { parent_id: a, depth: 2, owners: [x] }), node(c, { parent_id: p, depth: 1, owners: [y], summary: [fact('남음', [evidence(y)])] }), node(d, { summary: [fact('링크 근거', [evidence()])] })],
    links: [{ from: c, to: d, kind: 'reference', evidence: [evidence(), evidence(y)], confidence: 0.4, revision: 1 }, { from: b, to: d, kind: 'branch', evidence: [evidence(y)], confidence: 0.9, revision: 2 }],
    processed: [x, y], sequence: { [x]: 1, [y]: 2 }, entities: { [x]: ['가'] },
  });
  const deep = snapshot({ nodes: [node(p), node(a, { parent_id: p, depth: 1 }), node(b, { parent_id: a, depth: 2, owners: [x] })], processed: [x], sequence: { [x]: 1 } });
  for (const [name, state, ids] of [['partial cascade', cascade, [x, x]], ['full cascade', cascade, [x, y]], ['no ids still prunes empty leaves', initial, []], ['unprocessed id', cascade, [z]], ['invalid state after forget', snapshot({ processed: [x] }), []],
    ['empty chain removed bottom-up and link evidence pruned', chain, [x]], ['whole deep branch removed', deep, [x]], ['forget everything', chain, [x, y]]] as const) {
    forget.push({ name, state, ids, ...run(() => forgetExchanges(state, ids)) });
  }
  const helperState = snapshot({ ...cascade, nodes: [...cascade.nodes, node(d, { owners: [z], aliases: ['별칭'], summary: [fact('한'.repeat(3990) + '🪴')] })], processed: [x,y,z], noise: [z] });
  const helpers = await Promise.all([p,a,b,c,d,tomb,f1].map(async target => {
    const n = byId(helperState, target);
    return { target, ancestors: ancestors(helperState,target).map(x => x.id), descendants: descendants(helperState,target).map(x => x.id), children: children(helperState,target).map(x => x.id), root: rootOf(helperState,target), related: related(helperState,target,p), ...(n ? { members: members(helperState,n), noiseOnly: noiseOnly(helperState,n), text: nodeText(n), embed: embedText(n), hash: await sha256Hex(embedText(n)) } : {}) };
  }));
  // Go snapshot dictionaries do not retain insertion order. Compare every other
  // field byte-for-byte, including evidence quotes containing lone surrogates.
  const normalize = (_: string, v: unknown) => {
    if (v && typeof v === 'object' && 'sequence' in v && 'entities' in v && 'processed' in v) {
      const s = v as Snapshot;
      const ordered = (x: Record<string, unknown>) => Object.fromEntries(Object.keys(x).sort().map(k => [k, x[k]]));
      return { ...s, sequence: ordered(s.sequence), entities: ordered(s.entities) };
    }
    return v;
  };
  return JSON.parse(JSON.stringify({ apply, forget, validate, depth, helpers, helperState, parent: p, live: live(helperState).map(x => x.id), candidates: candidateNodes(helperState).map(x => x.id), owners: [x,y,z].map(id => [id,ownerNodeOf(helperState,id)?.id]) }, normalize));
}
