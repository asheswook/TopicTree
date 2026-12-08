// fncall goldens: the JSON schema of every tool (z.toJSONSchema), zod's
// verdict and message for a corpus of arguments, and askTree round sequences.
import { z } from 'zod';
import { Attach, LinkConfirm, MergeSummary, ParentConfirm, Patch, Rewrite, Same, SplitConfirm } from '../reference/cracker/services/daemon/knowledge-tree-growth.ts';
import { askTree, TreeValidationExhausted } from '../reference/cracker/services/daemon/knowledge-tree-llm.ts';
import { TreeSelection } from '../reference/cracker/packages/knowledge-tree/schema.ts';

const schemas: Record<string, z.ZodType> = {
  tree_attach: Attach, tree_summary_patch: Patch, tree_ancestor_summary: Rewrite, tree_same_topic: Same,
  tree_merge_summary: MergeSummary, tree_split_confirm: SplitConfirm, tree_parent_theme: ParentConfirm,
  tree_link_confirm: LinkConfirm, tree_select: TreeSelection,
};

const fact = (text = '사실', quote = '근거') => ({ text, evidence: [{ message_id: 'm', quote }] });
// Raw argument texts per tool; each is JSON.parse'd and validated.
const corpus: Record<string, string[]> = {
  tree_attach: [
    '{"action":"create","owner_id":null,"parent_id":null,"title":"t","kind":"topic","aliases":[],"entities":[],"mentions":[],"rationale":""}',
    '{"action":"merge","owner_id":3,"title":"' + 'x'.repeat(161) + '","kind":"topic","aliases":[],"entities":[],"mentions":[],"rationale":"","extra":true}',
    '{"zz":1,"action":"attach","owner_id":"a","parent_id":"b","title":"t","kind":"note","aliases":["' + 'a'.repeat(81) + '",1,null,"","","","",""],"entities":"x","mentions":[],"rationale":"","yy":2,"1":0,"0":0}',
    '[]', 'null', '"text"', '{', '{"a":}', '', 'tru', '{"a":1,}', '[1,2', '"\\x"', '{"action":"create"} x', '{"a" 1}',
  ],
  tree_summary_patch: [
    JSON.stringify({ remove_fact_indexes: [0, 1], facts: [fact()], add_aliases: [], rationale: '' }),
    '{"remove_fact_indexes":[1.5,-1,1e300,9007199254740992,-9007199254740992],"facts":[{"text":"","evidence":[]},{"text":"x","evidence":[{"message_id":1,"quote":"q","k":2}],"x":1},{"text":"x","evidence":[{"message_id":"m","quote":""},{"message_id":"m","quote":"q"},{"message_id":"m","quote":"q"}]},{}],"add_aliases":[],"rationale":"' + 'r'.repeat(301) + '"}',
    '{"remove_fact_indexes":[1e999],"facts":[],"add_aliases":[],"rationale":""}',
    '{"remove_fact_indexes":[0,1,2,3,4,5,6,7,8,9,10,11,12.5],"facts":[],"add_aliases":[],"rationale":""}',
    '{"remove_fact_indexes":"x","facts":{},"add_aliases":null,"rationale":5}',
  ],
  tree_ancestor_summary: [JSON.stringify({ facts: [], rationale: '' }), JSON.stringify({ facts: Array(9).fill(fact()), rationale: '😀'.repeat(151) })],
  tree_same_topic: ['{"same_topic":true,"rationale":"x"}', '{"same_topic":"yes"}', '{"same_topic":null,"rationale":null,"__proto__":1}'],
  tree_merge_summary: [JSON.stringify({ title: '', aliases: Array(7).fill('a'), facts: [] })],
  tree_split_confirm: [
    JSON.stringify({ split: true, rationale: '', parts: [{ cluster: 0, title: 'a', kind: 'topic', aliases: [], facts: [] }] }),
    JSON.stringify({ split: true, rationale: '', parts: [{ cluster: -1, title: 'a', kind: 'x', aliases: [], facts: [] }, {}, {}, {}] }),
  ],
  tree_parent_theme: [JSON.stringify({ share_parent: false, title: '', aliases: [], facts: Array(6).fill(fact()), rationale: '' })],
  tree_link_confirm: ['{"decisions":[{"index":0,"link":true},{"index":-0.5,"link":1}]}', '{"decisions":[]}'],
  tree_select: ['{"node_ids":["a"],"confidence":0.5,"rationale":""}', '{"node_ids":["a","b","c","d"],"confidence":1.5,"rationale":""}', '{"node_ids":[],"confidence":-1e-9,"rationale":""}'],
};

type Round = { calls?: { name: string; arguments: string }[]; text?: string };
type AskCase = { name: string; tool: string; rounds?: number; check?: string; data: unknown; instruction: string; replies: Round[] };
const askCases: AskCase[] = [
  { name: 'first answer accepted', tool: 'tree_same_topic', data: { a: 1, b: '<&>\u2028' }, instruction: 'Same?', replies: [{ calls: [{ name: 'tree_same_topic', arguments: '{"same_topic":true,"rationale":"x"}' }] }] },
  { name: 'text, two calls, wrong name, then valid', tool: 'tree_same_topic', data: {}, instruction: 'I', replies: [
    { text: 'no' },
    { calls: [{ name: 'tree_same_topic', arguments: '{}' }, { name: 'tree_same_topic', arguments: '{}' }] },
    { calls: [{ name: 'other', arguments: '{}' }] },
  ] },
  { name: 'syntax error then schema error then check error', tool: 'tree_select', check: 'noncandidate', data: { q: '질문' }, instruction: 'Pick', replies: [
    { calls: [{ name: 'tree_select', arguments: '{"node_ids":' }] },
    { calls: [{ name: 'tree_select', arguments: '{"node_ids":["a","b","c","d"],"confidence":2,"rationale":"' + 'é'.repeat(600) + '"}' }] },
    { calls: [{ name: 'tree_select', arguments: '{"node_ids":["zzz"],"confidence":0.5,"rationale":""}' }] },
  ] },
  { name: 'two rounds then exhausted', tool: 'tree_select', rounds: 2, check: 'noncandidate', data: [], instruction: 'Pick', replies: [
    { calls: [{ name: 'tree_select', arguments: '{"node_ids":["zzz"],"confidence":0.5,"rationale":""}' }] },
    { calls: [{ name: 'tree_select', arguments: '{"node_ids":["a"],"confidence":0.5,"rationale":"","x":1}' }] },
  ] },
];

export async function fncallGoldens() {
  const schemaOut = Object.fromEntries(Object.entries(schemas).map(([k, s]) => [k, JSON.stringify(z.toJSONSchema(s))]));
  const validation = Object.entries(corpus).flatMap(([tool, texts]) => texts.map(text => {
    let value: unknown;
    try { value = JSON.parse(text); } catch (e) { return { tool, text, error: (e as Error).message, syntax: true }; }
    const r = schemas[tool]!.safeParse(value);
    return r.success ? { tool, text } : { tool, text, error: r.error.message };
  }));
  const asks = [];
  for (const c of askCases) {
    const requests: unknown[] = [];
    let round = 0;
    const provider = {
      respond: async (input: { role: string; content: string }[], tools: unknown[]) => {
        requests.push({ messages: input, tool: JSON.stringify(tools[0]) });
        const r = c.replies[round++] ?? { text: '' };
        return { output: [...(r.calls ?? []).map(x => ({ type: 'function_call', ...x })), ...(r.text ? [{ type: 'message', content: [] }] : [])] };
      },
    };
    let result: unknown, exhausted: unknown;
    try {
      result = await askTree(provider as never, {
        name: c.tool, schema: schemas[c.tool]!, instruction: c.instruction, data: c.data, ...(c.rounds ? { rounds: c.rounds } : {}),
        ...(c.check ? { check: (v: { node_ids: string[] }) => { if (v.node_ids.some(x => x !== 'a')) throw new Error('noncandidate_selection'); } } : {}),
      } as never, new AbortController().signal);
    } catch (e) {
      if (!(e instanceof TreeValidationExhausted)) throw e;
      exhausted = { name: e.name_, reason: e.reason, message: e.message };
    }
    asks.push({ ...c, requests, result, exhausted });
  }
  return { fncall: { schemas: schemaOut, validation, asks } };
}
