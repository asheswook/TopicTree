import * as core from '../reference/cracker/packages/knowledge-tree/core.ts';
import type { Link, Node, TreeState } from '../reference/cracker/packages/knowledge-tree/schema.ts';
import { lcg } from './strings.ts';

const id = (n: number) => `00000000-0000-4000-8000-${String(n).padStart(12, '0')}`;
const node = (n: number, props: Partial<Node> = {}): Node => ({
  id: id(n), parent_id: null, kind: 'topic', title: 'Trees & Café', aliases: [], summary: [], entities: [],
  owners: [], mentions: [], status: 'active', merged_into: null, depth: 0, revision: n,
  embedded_sha256: null, created_sequence: 1, updated_sequence: 1, ...props,
});
const link = (from: number, to: number): Link => ({
  from: id(from), to: id(to), kind: 'reference', evidence: [], confidence: 0.8, revision: 1,
});

function seededVectors() {
  const random = lcg(0xb277f332);
  const group = (axis: number, size: number) => Array.from({ length: size }, () =>
    Array.from({ length: 4 }, (_, i) => (i === axis ? 1 : 0) + 0.16 * (2 * random() - 1)));
  return [...group(0, 4), ...group(1, 4), ...group(2, 3), ...group(3, 1)];
}

// 1024-dimensional clusters around four random centres (bge-m3 size).
function denseVectors(dims = 1024) {
  const random = lcg(0x5eed1024);
  const centre = () => Array.from({ length: dims }, () => 2 * random() - 1);
  const centres = [centre(), centre(), centre(), centre()];
  return [0, 0, 0, 0, 1, 1, 1, 1, 2, 2, 2, 3, 0, 1].map(k => centres[k]!.map(x => x + 0.9 * (2 * random() - 1)));
}

function denseFixtures(state: TreeState) {
  const vecs = denseVectors();
  const ids = [10, 11, 12, 13, 14, 20, 21, 22, 23, 17, 18, 19, 16, 24].map(id);
  const table = Object.fromEntries(ids.map((x, i) => [x, vecs[i]]));
  const vec: core.Vec = key => table[key];
  const query = vecs[12]!;
  return {
    vectors: vecs, ids, query,
    want: {
      cosine: vecs.map(v => core.cosine(query, v)),
      descend: core.descend(state, query, vec, { top: 8, theta0: 0 }),
      merge: core.mergeCandidates(state, id(10), vec, { strict: 0 }),
      sweep: core.sweepPairs(state, vec, 0),
      parents: core.parentClusters(state, vec, 0),
      cross: core.crossLinkCandidates(state, id(13), ['common', 'Alpha.One'], true, vec, { maxGoverns: 8 }),
      agglomerate: core.agglomerate(vecs, { k: 4 }),
      agglomerateMin: core.agglomerate(vecs, { minSim: 0.2, maxSize: 5 }),
      silhouette: core.silhouette(vecs, core.agglomerate(vecs, { k: 4 })),
      gap: core.clusterGap(vecs, core.agglomerate(vecs, { k: 4 })),
      linkage: core.meanLinkage(vecs, [0, 1, 2, 3, 12]),
      split: core.proposeSplit(vecs),
      splitK4: core.proposeSplit(vecs, { ks: [2, 3, 4], minSize: 2 }),
    },
  };
}

const greetings = ['ㅎㅇ', '하이', '안녕', '안녕하세요', 'hi', 'hello', 'hey', '잘지내', '잘 지내', '잘지내니', '잘 지내냐', '잘지내요', '굿', '굿모닝', '굿나잇', 'ㅇㅋ', 'ㅇㅇ', 'ㄱㄱ', 'ok', 'okay', 'thanks', '감사', '감사합니다', '고마워'];
const noiseTexts = [
  '', ' \uFEFF\u2003 ', '😀😀😀😀😀😀😀😀', '😀😀😀😀😀😀😀😀😀', '12345678', '123456789', '👩‍💻👩‍💻', '가나다라마바사아', '가나다라마바사아자',
  'THANKSㅋㅎ!?…', '안녕하세요????????', '잘\uFEFF지내요????', '잘\u0085지내요????', '잘\u3000지내요????', '잘  지내요????', 'ok please', 'hello there',
  'thanks\u0085????', 'THANKſ????', 'O\u212A~~~~~~~~', 'HeLLo!!!!!!!!', '\u00a0\u00a0hello!!!!!!!!\u3000', '감사합니다ㅋㅋㅋㅋㅋ', '굿모닝~~~~~~~', '안녕하세요 반갑습니다',
  ...greetings.map(g => g + '~'.repeat(9)), ...greetings.map(g => g + ' 그리고 질문'), ...greetings.map(g => g.toUpperCase() + '!?.~ㅋㅎ…'.repeat(2)),
];

export function rulesFixtures() {
  const state: TreeState = {
    ...core.emptyState(),
    nodes: [
      node(11, { kind: 'event', entities: ['common', 'AlphaOne', 'beta two'] }),
      node(10, { entities: ['Common', 'Alpha.One', 'Beta Two'] }),
      node(20, { parent_id: id(10), depth: 1, title: '😀 자료 <&>', aliases: ['첫째', '둘째', '', '넷째', '제외'],
        summary: ['첫 사실', '', '셋째 사실', '제외된 사실'].map(text => ({ text, evidence: [] })),
        entities: ['common', 'AlphaOne'], owners: [id(2)] }),
      node(21, { parent_id: id(20), depth: 2, entities: ['common', 'Alpha.One'], owners: [id(1)] }),
      node(22, { parent_id: id(20), depth: 2, title: '하위 검색', entities: ['common', 'Alpha.One'] }),
      node(23, { parent_id: id(10), depth: 1 }),
      node(12, { status: 'archived', title: 'café study', entities: ['common', 'Alpha.One'] }),
      node(13, { kind: 'rule', title: 'Café Guide', entities: ['common', 'alpha.one', 'beta two'] }),
      node(14, { kind: 'rule', status: 'archived', entities: ['common', 'Alpha.One'] }),
      node(15, { status: 'merged', merged_into: id(10) }),
      node(16, { entities: ['Alpha.One'] }),
      node(17, { kind: 'rule' }),
      node(18, { kind: 'rule' }),
      node(19, { entities: ['common', 'Beta Two'] }),
      node(24, { title: '  ' }),
    ],
    links: [link(20, 12), link(11, 20), link(20, 15), link(20, 22), link(20, 21), link(18, 10)],
    processed: [id(1), id(2)], noise: [id(1)], sequence: { [id(1)]: 1, [id(2)]: 2 },
  };
  const vectors = Object.fromEntries(Object.entries({
    10: [1, 0], 11: [1, 0], 12: [3, Math.sqrt(7)], 13: [1, 0], 14: [1, 0], 15: [1, 0],
    17: [0.95, 0.25], 18: [0.95, 0.25], 19: [0, 1], 20: [0.5, 0.8], 21: [1, 0],
    22: [1, 0], 23: [0.4, 1], 24: [],
  }).map(([n, vector]) => [id(Number(n)), vector]));
  const vec: core.Vec = key => vectors[key];
  const rankingIDs = [id(20), id(99), id(10), id(15), id(21), id(11)];
  const rrfInputs = [
    { keyword: rankingIDs.map(id => ({ id })), dense: [11, 13, 20, 12, 21, 15].map(n => ({ id: id(n) })) },
    { keyword: [{ id: id(21) }], dense: [], limit: 0 },
    { keyword: [...Array.from({length: 48}, (_, i) => ({ id: i % 2 ? id(10) : id(99) })), ...Array.from({length: 24}, () => ({ id: id(11) })), { id: id(13) }], dense: [], limit: -1 },
  ];
  const selectionInputs: { input: Parameters<typeof core.selectNodes>[0]; threshold?: number }[] = [
    { input: { rrf: rankingIDs, clef: { ids: [id(11)], confidence: 0.35 }, aux: [id(10)] } },
    { input: { rrf: rankingIDs, clef: { ids: [id(11)], confidence: 0.349 }, aux: [] } },
    { input: { rrf: rankingIDs, clef: { ids: [], confidence: 1 }, aux: null } },
    { input: { rrf: rankingIDs, clef: { ids: [id(20)], confidence: 0 }, aux: null }, threshold: 0 },
    { input: { rrf: [], clef: null, aux: null } },
  ];
  const clefInputs = [{ ids: rankingIDs }, { ids: [id(20), id(99)], chars: 1 }, { ids: [id(20)], chars: -2 }];
  const descending = [
    { query: [1, 0] }, { query: [1, 0], options: { top: 8, theta0: 0.51 } },
    { query: [1, 0], options: { top: -1 } }, { query: [0, 1], options: { top: 0 } },
    { query: [], options: { top: 12, theta0: 0 } },
  ];
  const clustering = seededVectors();
  const seeded = Object.fromEntries([10, 11, 12, 13, 14, 20, 21, 22, 23, 17, 18, 19].map((n, i) => [id(n), clustering[i]]));
  const seededVec: core.Vec = key => seeded[key];
  const seededInput = { query: clustering[0], nodeID: id(10), entities: ['Alpha.One', 'beta two'] };
  const ties = [[1, 0], [1, 0], [1, 0], [1, 0], [1, 0]];
  const cross = [
    { nodeID: id(10), entities: ['common', 'Alpha.One', 'beta two'], created: true },
    { nodeID: id(10), entities: ['common', 'Alpha.One', 'beta two'], created: false, options: { maxRef: 2 } },
    { nodeID: id(20), entities: ['common', 'Alpha.One', 'beta two'], created: true, options: { maxRef: 0, maxGoverns: 0 } },
    { nodeID: id(13), entities: ['common', 'Alpha.One', 'beta two'], created: true, options: { maxRef: 5, maxGoverns: 2 } },
    { nodeID: id(15), entities: ['common'], created: false },
    { nodeID: id(16), entities: ['Alpha.One'], created: false },
  ];
  const memo: Record<string, number> = {};
  const recentBefore = core.askedRecently(state, memo, 'merge', id(13), id(10));
  core.remember(state, memo, 'merge', id(13), id(10));
  const thetaInputs: [number, number?, number?, number?][] = [[0], [1], [15], [89], [-3], [12, 0.36, 0.7, 9], [12, 0]];
  const scores: [number, number, number][] = [[0.75, 0.3, 0], [0.66, 1, 3], [0.72, 0.8, 10]];
  const mergeChecks: [number, number, number?, number?][] = [[0.8, 0], [0.79, 0], [0.7, 1], [0.699, 4], [0, 0, 0], [0.5, 1, 0.9, 0.5]];

  return {
    state, vectors, clustering,
    seededTree: { vectors: seeded, ...seededInput, want: {
      descend: core.descend(state, seededInput.query, seededVec),
      merge: core.mergeCandidates(state, seededInput.nodeID, seededVec),
      sweep: core.sweepPairs(state, seededVec),
      parents: core.parentClusters(state, seededVec),
      cross: core.crossLinkCandidates(state, seededInput.nodeID, seededInput.entities, true, seededVec),
    } },
    theta: thetaInputs.map(args => ({ args, want: core.theta(...args) })),
    noise: noiseTexts.map(text => ({ text, want: core.isNoise(text) })),
    dense: denseFixtures(state),
    cosine: [[clustering[0], clustering[1]], [clustering[0], clustering[5]], [[1, 3], [1]], [[1], [1, 3]], [[], [1]], [[1, 0], [-1, 0]]].map(([a, b]) => ({ a, b, want: core.cosine(a, b) })),
    norm: ['\uFEFFHeLLo, (Café)·“World”', 'A\u0085.\u2003B', '🇰🇷/트리', 'x--x_y:z;', '지식 트리(Knowledge)', '‘홍길동’ “님”', 'İSTANBUL', 'ΟΔΟΣ.'].map(text => ({ text, want: core.normEntity(text) })),
    shared: [
      { a: ['A', 'Alpha.One', 'Alpha (one)', 'BETA TWO', '한 글', '😀', '😀😀'], b: ['beta two', 'AlphaOne', '한글', '😀😀', 'A', '😀'] },
      { a: ['x'], b: ['X'] },
      { a: ['지식 트리', '서울', '서울', '가', 'İ'], b: ['지식트리', '(서울)', '가', 'i\u0307'] },
    ].map(x => ({ ...x, want: core.sharedEntities(x.a, x.b) })),
    mergeScore: scores.map(args => ({ args, want: core.mergeScore(...args) })),
    mergeCheck: mergeChecks.map(args => ({ args, want: core.isMergeCandidate(...args) })),
    rrf: [[], [[id(11), id(10)], [id(10), id(11)]], [[id(10), id(13), id(13), id(11)], [id(11), id(10)], [], [id(14), id(11)]],
      [['b', 'A', 'a', 'B'], ['B', 'a', 'A', 'b']], [['node-10', 'node-2'], ['node-2', 'node-10']],
      [[id(10).toUpperCase(), id(10)], [id(10), id(10).toUpperCase()]], [['x', 'y', 'z'], ['z', 'y', 'x'], ['y']]].map(lists => ({ lists, want: core.rrf(lists) })),
    keyword: [{ text: 'CAfé\uFEFF검색' }, { text: 'absent', limit: 7 }, { text: '첫째', limit: -2 }, { text: '하위 검색 자료' }, { text: '' }, { text: 'trees', limit: 0 }].map(x => ({ ...x, want: core.keywordRank(state, x.text, x.limit) })),
    structure: [state.processed, [id(1)], [id(99)], []].map(processed => ({ processed, want: core.structureIds({ ...state, processed }) })),
    rrfCandidates: rrfInputs.map(x => ({ ...x, want: core.rrfCandidates(state, x.keyword, x.dense, x.limit) })),
    clefText: [{ id: id(20) }, { id: id(20), chars: 1 }, { id: id(20), chars: 0 }, { id: id(22), chars: 14 }, { id: id(20), chars: 3 }, { id: id(20), chars: 4 }, { id: id(20), chars: 12 }, { id: id(24) }, { id: id(21), chars: -1 }].map(x =>
      ({ ...x, want: JSON.stringify(core.clefCandidateText(state, core.byId(state, x.id)!, x.chars)) })),
    clefCandidates: clefInputs.map(x => ({ ...x, want: JSON.stringify(core.clefCandidates(state, x.ids, x.chars)) })),
    clefOption: [-1, 0, 23, 100].map(index => ({ index, want: core.clefOption(index) })),
    clefChoice: ['context_0', 'context_001', 'uncertain', 'context_8', 'context_999999999999999999999', 'context_-1', 'context_1\n', 'context_１'].map(choice => ({ choice, ids: rankingIDs, want: core.clefChoiceIds(choice, rankingIDs) })),
    selection: selectionInputs.map(x => ({ ...x, want: core.selectNodes(x.input, x.threshold) })),
    descend: descending.map(x => ({ ...x, want: core.descend(state, x.query, vec, x.options) })),
    // Exact cosine ties among ids whose localeCompare order differs from byte order.
    descendTies: (() => {
      // Root beam is 2, so chain children under each root to reach every id.
      const ids = ['node-2', 'Node-2', 'node-10', 'b', 'A', 'a'];
      const tied: TreeState = { ...core.emptyState(), nodes: [
        ...ids.map((x, i) => ({ ...node(90 + i), id: x })),
        ...ids.map((x, i) => ({ ...node(70 + i), id: `${x}/child`, parent_id: x, depth: 1 })),
      ] };
      return { state: tied, want: core.descend(tied, [1, 0], () => [2, 0], { top: 20, theta0: 0 }), sweep: core.sweepPairs(tied, () => [1, 0], 0) };
    })(),
    overlap: [[10, 11], [10, 12], [10, 24], [20, 22]].map(([a, b]) => ({ a: id(a), b: id(b), want: core.titleOverlap(core.byId(state, id(a))!, core.byId(state, id(b))!) })),
    mergeCandidates: [{ id: id(10) }, { id: id(13) }, { id: id(15) }, { id: id(16) }, { id: id(10), strict: 0.99 }].map(x => ({ ...x, want: core.mergeCandidates(state, x.id, vec, { strict: x.strict }) })),
    sweep: [undefined, 0.85, 0].map(threshold => ({ threshold, want: core.sweepPairs(state, vec, threshold) })),
    pair: { a: id(13), b: id(10), kind: 'merge', missing: id(99), want: {
      memo, recentBefore, recentAfter: core.askedRecently(state, memo, 'merge', id(10), id(13)),
      recentGapZero: core.askedRecently(state, memo, 'merge', id(13), id(10), 0),
      otherKind: core.askedRecently(state, memo, 'link', id(10), id(13)),
      key: core.pairKey(id(13), id(10)), revision: core.revisionSum(state, id(13), id(99)),
    } },
    agglomerate: [
      { vecs: clustering, options: { k: 3 } }, { vecs: clustering, options: { minSim: 0.4 } },
      { vecs: ties, options: { k: 1, maxSize: 2 } }, { vecs: [], options: {} },
      { vecs: [[1, 1], [1], [0], [], [-1]], options: { minSim: 0, maxSize: 2 } },
    ].map(x => ({ ...x, want: core.agglomerate(x.vecs, x.options) })),
    linkage: [[0, 1, 2, 3], [0], [0, 99], []].map(idx => ({ idx, want: core.meanLinkage(clustering, idx) })),
    clusterMetrics: [[], [[0, 1, 2, 3]], [[0, 1, 2, 11], [4, 5, 6, 7], [3], []], [[4, 2], [1, 3, 0]]].map(clusters => ({
      clusters, want: { silhouette: core.silhouette(clustering, clusters), gap: core.clusterGap(clustering, clusters) },
    })),
    split: [{}, { ks: [4] }, { ks: [4], minSize: 2 }, { minSilhouette: 1 }, { minGap: 2 }, { ks: [] }].map(options => ({ options, want: core.proposeSplit(clustering, options) })),
    parent: [{}, { minSim: 0 }, { minSim: 0.95, maxSize: 2 }, { maxSize: 1 }].map(options => ({ options, want: core.parentClusters(state, vec, options.minSim, options.maxSize) })),
    link: [[12, 20], [22, 20], [20, 23], [10, 11]].map(([a, b]) => ({ a: id(a), b: id(b), want: core.hasLink(state, id(a), id(b)) })),
    cross: cross.map(x => ({ ...x, want: core.crossLinkCandidates(state, x.nodeID, x.entities, x.created, vec, x.options) })),
  };
}
