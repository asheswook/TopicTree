import { rawClef } from '../reference/cracker/packages/knowledge-tree/ai.ts';
import { CLEF_UNCERTAIN, clefBody } from '../reference/cracker/packages/knowledge-tree/core.ts';
import { budgeted, orderV3, renderTreePacket, treeDeliveryPacket, utf8Bytes, type DeliveryOptions } from '../reference/cracker/packages/knowledge-tree/deliver.ts';
import type { ClefRequest, Fact, Link, Node, TreeState } from '../reference/cracker/packages/knowledge-tree/schema.ts';

const id = (n: number) => `00000000-0000-4000-8000-${String(n).padStart(12, '0')}`;
const ids = (first: number, last: number) => Array.from({ length: last - first + 1 }, (_, i) => id(first + i));
const evidence = (n: number) => ({ user_message_id: id(n), message_id: id(200 + n), quote: '근거' });
const fact = (text: string, ...numbers: number[]): Fact => ({ text, evidence: numbers.map(evidence) });

function node(n: number, opt: Partial<Node>): Node {
  return {
    id: id(100 + n), parent_id: null, kind: 'topic', title: `주제 ${n}`, aliases: [], summary: [], entities: [],
    owners: [], mentions: [], status: 'active', merged_into: null, depth: 0, revision: 1,
    embedded_sha256: null, created_sequence: 1, updated_sequence: 1, ...opt,
  };
}

function link(from: number, to: number): Link {
  return { from: id(100 + from), to: id(100 + to), kind: 'reference', evidence: [evidence(17)], confidence: 0.7, revision: 1 };
}

export function deliveryGoldens() {
  const root = id(101), child = id(102), archived = id(103), merged = id(107), missing = id(199);
  const processed = ids(1, 36);
  const state: TreeState = {
    nodes: [
      node(1, { title: '검색 <요약>&', owners: ids(1, 5), mentions: [id(20), id(99)], summary: [fact('문서\n"요약"\u2028끝', 99, 31, 1, 2)] }),
      node(2, { parent_id: root, depth: 1, owners: ids(6, 15), summary: [fact('하위 문서', 32)] }),
      node(3, { status: 'archived', owners: [id(16)], summary: [fact(`${'한'.repeat(219)}😀x`, 16), ...Array.from({ length: 12 }, (_, i) => fact(`사실 ${i}`, 16))] }),
      node(4, { owners: ids(17, 19), summary: [fact('링크', 17, 18, 19, 30)] }),
      node(5, { kind: 'rule', owners: ids(20, 28), summary: [fact('규칙 1', 99, 20, 21, 22), fact('규칙 2', 23, 24, 25, 26), fact('규칙 3', 27, 28, 20)] }),
      node(6, { kind: 'rule', status: 'archived', owners: [id(29)], summary: [fact('지난 규칙', 29)] }),
      node(7, { status: 'merged', merged_into: root, summary: [fact('병합됨', 34)] }),
      node(8, { kind: 'event', owners: ids(30, 36) }),
    ],
    links: [link(4, 1), link(3, 4), link(1, 7)],
    processed, sequence: Object.fromEntries(processed.map((x, i) => [x, i + 1])), noise: [], entities: {},
  };
  const docs = new Map(ids(1, 36).map(x => [x, '검색']));
  docs.set(id(2), '\t한글 <&> "인용" \\줄\n다음\u2028단락\u2029😀\0');
  docs.set(id(16), '<'.repeat(7000));
  docs.set(id(20), '긴 규칙 '.repeat(10));
  docs.set(id(22), '');
  docs.delete(id(23));
  docs.set(id(99), '검색'); // Not processed; never deliver it.
  for (let n = 6; n <= 15; n++) docs.set(id(n), `하위 문서 ${n}번: ${'한국어 문장과 😀 이모지 '.repeat(n)}`);

  const utf8 = ['한글', '😀', '\u2028\u2029', '<&>\0', ''].map(text => ({ text, bytes: utf8Bytes(text) }));
  const order = [
    { name: 'bm25 descendants, recency, prior filtering, and both link directions', selected: [archived, root, merged, missing, child], query: '검색', cap: 100 },
    { name: 'short rank cap leaves rules independent', selected: [root], query: '검색', cap: 4 },
    { name: 'no hits, archived selected node', selected: [archived], query: 'absent', cap: 24 },
    { name: 'no selection still adds recency', selected: [], query: '', cap: 24 },
    { name: 'negative cap is a slice end', selected: [], query: '검색', cap: -1 },
  ].map(input => {
    const { ids, rules } = orderV3(state, input.selected, input.query, docs, input.cap);
    return { ...input, want: { ids, rules } }; // Performance timing is deliberately excluded.
  });

  const budgets = [
    { name: 'default', ids: [id(1), id(2)] },
    { name: 'exact UTF-8 limit', ids: [id(1), id(99), id(2)], budget: 12 },
    { name: 'stop at first oversized despite later small item', ids: [id(1), id(16), id(3)], budget: 12 },
    { name: 'missing and empty take zero bytes', ids: [id(22), id(23), id(1)], budget: 0 },
  ].map(input => ({ ...input, want: budgeted(input.ids, docs, input.budget) }));

  type Options = Omit<DeliveryOptions, 'pending' | 'present'> & { pending?: string[]; present?: string[] };
  type PacketCase = { name: string; selected: readonly string[]; query: string; options: Options };
  const base = { selected: [root], query: '검색', options: { message_id: '현재 <요청>&\u2028', selection: 'clef' } } as const;
  const full = treeDeliveryPacket(state, base.selected, base.query, docs, base.options);
  const firstRanked = full.items.findIndex(item => item.lane === 'ranked');
  const partial = utf8Bytes(renderTreePacket({ ...full, items: full.items.slice(0, firstRanked + 1) }));
  const onlyFirstRanked = utf8Bytes(renderTreePacket({ ...full, items: full.items.slice(firstRanked, firstRanked + 1) }));
  const bare = utf8Bytes(renderTreePacket({ ...full, nodes: [], items: [] }));
  const existing = '이미 있는 참조 😀';
  const ruleFull = treeDeliveryPacket(state, [root], '검색', docs, { message_id: id(100), selection: 'rrf' });
  const ruleOnly = utf8Bytes(renderTreePacket({ ...ruleFull, items: ruleFull.items.filter(i => i.lane === 'rule') }));
  const korean = treeDeliveryPacket(state, [child], '하위 문서', docs, { message_id: id(100), selection: 'aux' });
  const koreanFit = utf8Bytes(renderTreePacket({ ...korean, items: korean.items.slice(0, 2) }));
  const packetCases: PacketCase[] = [
    { ...base, name: 'default rule reservation and ranked exchange escaping' },
    { ...base, name: 'exact combined byte limit', options: { ...base.options, combinedMaxBytes: partial + utf8Bytes(existing), existing } },
    { ...base, name: 'one byte under exact limit', options: { ...base.options, combinedMaxBytes: partial - 1 } },
    { ...base, name: 'oversized first rule stops only the rule lane', options: { ...base.options, combinedMaxBytes: onlyFirstRanked } },
    { ...base, name: 'drop all nodes as last resort', options: { ...base.options, combinedMaxBytes: bare } },
    { ...base, name: 'cannot fit bare packet', options: { ...base.options, combinedMaxBytes: bare - 1 } },
    { ...base, name: 'existing payload exhausts budget', options: { ...base.options, combinedMaxBytes: 1, existing } },
    { ...base, name: 'zero combined limit is invalid', options: { ...base.options, combinedMaxBytes: 0 } },
    { ...base, name: 'unsafe combined limit is invalid', options: { ...base.options, combinedMaxBytes: 2 ** 53 } },
    { ...base, name: 'explicit zero rank cap keeps rules', options: { ...base.options, cap: 0 } },
    { ...base, name: 'pending overrides present and overlapping excluded rule is counted again', options: { ...base.options, pending: [id(20), id(22)], present: [id(20), id(21), id(36)] } },
    { name: 'archived and repeated nodes stay, missing and merged disappear, UTF-16 split and fact limit', selected: [archived, missing, merged, archived], query: '', options: { message_id: id(100), selection: 'aux', combinedMaxBytes: 4000 } },
    { name: 'no selection fills recent exchanges', selected: [], query: '', options: { message_id: id(100) } },
    { name: 'rule slot alone fits; ranked lane empty', selected: [root], query: '검색', options: { message_id: id(100), selection: 'rrf', combinedMaxBytes: ruleOnly } },
    { name: 'Korean ranked text trimmed exactly at boundary', selected: [child], query: '하위 문서', options: { message_id: id(100), selection: 'aux', combinedMaxBytes: koreanFit } },
    { name: 'Korean ranked text one byte short', selected: [child], query: '하위 문서', options: { message_id: id(100), selection: 'aux', combinedMaxBytes: koreanFit - 1 } },
    { name: 'existing Korean payload shrinks budget', selected: [root, child], query: '검색 하위', options: { message_id: id(100), combinedMaxBytes: 4000, existing: '기존 참조 '.repeat(200) } },
  ];
  const packets = packetCases.map(input => {
    const { pending, present, ...options } = input.options;
    try {
      const packet = treeDeliveryPacket(state, input.selected, input.query, docs, { ...options, pending: new Set(pending), present: new Set(present) });
      const want = renderTreePacket(packet);
      return { ...input, want, bytes: utf8Bytes(want) };
    } catch (error) {
      if (!(error instanceof Error)) throw error;
      return { ...input, error: error.message };
    }
  });
  return { delivery: { state, docs: Object.fromEntries(docs), utf8, order, budgets, packets } };
}

async function answerCases() {
  const request: ClefRequest = { incoming: '질문', recent_turns: [], candidates: [{ option: 'context_0', text: 'a' }, { option: 'context_7', text: 'b' }] };
  const ctx = (v: unknown) => ({ answers: { context: { type: 'choice', choice: 'context_0', confidence: 0.5, probabilities: { context_0: 0.5, uncertain: 0.5 }, ...v as object } } });
  const answers: [string, unknown][] = [
    ['valid option', ctx({})],
    ['valid uncertain with extra keys', { answers: { context: { type: 'choice', choice: 'uncertain', confidence: 1, probabilities: {}, extra: 1 }, other: 2 }, top: 3 }],
    ['valid confidence bounds', ctx({ confidence: 0, probabilities: { context_7: 1, context_0: 0 } })],
    ['prototype probability key is skipped', JSON.parse('{"answers":{"context":{"type":"choice","choice":"context_7","confidence":0.9,"probabilities":{"__proto__":0.5,"context_7":0.9}}}}')],
    ['unknown choice', ctx({ choice: 'context_1' })],
    ['choice is a node id', ctx({ choice: '00000000-0000-4000-8000-000000000001' })],
    ['unknown probability key', ctx({ probabilities: { context_0: 0.5, context_3: 0.1 } })],
    ['confidence above 1', ctx({ confidence: 1.01 })],
    ['negative confidence', ctx({ confidence: -0.01 })],
    ['probability above 1', ctx({ probabilities: { context_0: 2 } })],
    ['probability not a number', ctx({ probabilities: { context_0: '0.5' } })],
    ['wrong type', ctx({ type: 'score' })],
    ['choice not a string', ctx({ choice: 0 })],
    ['missing confidence', { answers: { context: { type: 'choice', choice: 'uncertain', probabilities: {} } } }],
    ['missing probabilities', { answers: { context: { type: 'choice', choice: 'uncertain', confidence: 0.2 } } }],
    ['probabilities is an array', ctx({ probabilities: [0.5] })],
    ['missing context', { answers: {} }],
    ['answers null', { answers: null }],
    ['not an object', 'context_0'],
    ['null', null],
  ];
  const out = [];
  for (const [name, answer] of answers) {
    try {
      const raw = await rawClef({ clef: async () => answer }, request);
      out.push({ name, answer: JSON.stringify(answer), want: { choice: raw.choice, confidence: raw.confidence, probabilities: raw.probabilities } });
    } catch (error) {
      const e = error as { code?: string; message: string };
      out.push({ name, answer: JSON.stringify(answer), code: e.code, error: e.message });
    }
  }
  return { request, cases: out };
}

export async function clefGoldens() {
  return { body: clefFixtures(), answer: await answerCases(), constants: { uncertain: CLEF_UNCERTAIN } };
}

function clefFixtures() {
  const cases: { name: string; request: ClefRequest }[] = [
    { name: 'empty lists', request: { incoming: '새 질문', recent_turns: [], candidates: [] } },
    {
      name: 'Korean, escaping, and option insertion order',
      request: {
        incoming: '검색 <문서>& "인용" \\원문\u2028구분\u2029😀\n\0',
        recent_turns: [{ role: 'user', text: '이전 질문' }, { role: 'assistant', text: '이전 답변\r\t' }],
        candidates: [{ option: 'context_10', text: '오래된 주제: <한글>' }, { option: 'context_2', text: '상위 주제 ⊂ 둘째' }],
      },
    },
    {
      name: 'UTF-16 truncation cuts one emoji and retains another; incoming is not clipped',
      request: {
        incoming: '가'.repeat(1401),
        recent_turns: [{ role: 'user', text: `${'나'.repeat(1199)}😀x` }, { role: 'assistant', text: `${'다'.repeat(1198)}😀x` }],
        candidates: [{ option: 'context_0', text: `${'라'.repeat(1399)}😀x` }, { option: 'context_1', text: `${'마'.repeat(1398)}😀x` }],
      },
    },
    {
      name: 'single Korean candidate with recent turn',
      request: { incoming: '지식 트리에서 지난번 회의 내용을 찾아줘', recent_turns: [{ role: 'user', text: '회의록 정리' }], candidates: [{ option: 'context_0', text: '회의 · (회의록, 미팅) · ⊂ 업무 · 3월 회의에서 예산 확정' }] },
    },
    {
      name: 'object-key behavior before request schema validation',
      request: {
        incoming: 'question', recent_turns: [],
        candidates: [
          { option: 'context_2', text: 'first' }, { option: '2', text: 'two' }, { option: '1', text: 'one' },
          { option: 'context_2', text: 'updated' }, { option: '__proto__', text: 'only in contexts' },
        ],
      },
    },
  ];
  return cases.map(input => ({ ...input, want: JSON.stringify(clefBody(input.request)) }));
}
