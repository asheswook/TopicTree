import {
  priorSources,
  relevantFill,
  StructureBM25,
  StructureCorpusCache,
  structureTokens,
  substantive,
} from '../reference/cracker/packages/context/structure-bm25.ts';

function stringCases() {
  const samples = ['', 'abc', 'A😀한字', 'a\u0301', '🇰🇷', '👩‍💻x'];
  const slices = samples.flatMap(text => {
    const indexes = Array.from({length: text.length + 3}, (_, i) => i - 1);
    indexes.push(-text.length - 2, -text.length, -2);
    return indexes.flatMap(start => [
      { text, start, stringified: JSON.stringify(text.slice(start)) },
      ...indexes.map(end => ({ text, start, end, stringified: JSON.stringify(text.slice(start, end)) })),
    ]);
  });
  const spaceCandidates = [
    ...Array.from({length: 0xa1}, (_, i) => i),
    0x1680, 0x180e, ...Array.from({length: 16}, (_, i) => 0x2000 + i),
    0x2028, 0x2029, 0x202f, 0x205f, 0x2060, 0x3000, 0xfeff, 0xffff, 0x10000,
  ];
  const splits = ['', ' ', '\uFEFFone\t two\u00a0three\u3000', 'a\u0085b', 'a\u2028\u2029b', '😀 \v 한글'];
  const fixed: [string, number][] = [
    ['2.5', 0], ['-2.5', 0], ['1.25', 1], ['-1.25', 1],
    ['1.005', 2], ['2.55', 1], ['1.9999', 3], ['-0', 3], ['-0.00001', 3],
    ['0.3', 50], ['5e-324', 100], ['1000000000000000128', 0],
    ['1e21', 3], ['-1e21', 3], ['9.999999999999999e20', 3],
    ['NaN', 3], ['Infinity', 3], ['-Infinity', 3],
  ];
  const numbers = [
    '-0', '0', '0.1', '1e-6', '1e-7', '1e20', '1e21', '1.2e21',
    '1000000000000000128', '5e-324', '1.7976931348623157e308', 'NaN', 'Infinity', '-Infinity',
  ];
  const text = '<&>\u2028\u2029\u0000\u000b\b\f\n\r\t"\\/😀\\u2028';
  const halves = ['😀'.slice(0, 1), '😀'.slice(1)];
  return {
    lengths: samples.map(text => ({ text, units: text.length, points: [...text].length })),
    slices,
    spaces: spaceCandidates.map(point => ({ point, space: /\s/u.test(String.fromCodePoint(point)) })),
    splits: splits.map(text => ({ text, split: text.split(/\s+/u), fields: text.split(/\s+/u).filter(Boolean), trim: text.trim() })),
    fixed: fixed.map(([number, digits]) => ({ number, digits, result: Number(number).toFixed(digits) })),
    json: {
      numbers,
      text,
      stringified: JSON.stringify({ '9': 'nine', text, '2': 'two', floats: numbers.map(Number), nested: { z: halves, a: [], m: null } }),
    },
  };
}

function bm25Cases() {
  const tokenTexts = ['', '\uFEFF \u3000', 'Alpha\tALPHA\u00a0a', '한글 😀한자 👩‍💻', 'A\u0085B\u2028C', 'a\u0301,漢'];
  const indexes = [
    { docs: [], queries: ['', 'x'] },
    { docs: [{ id: 'empty-a', text: '' }, { id: 'empty-b', text: ' \ufeff ' }], queries: ['', 'x'] },
    {
      docs: [
        { id: 'a', text: 'alpha Alpha alpha 😀한자' },
        { id: 'b', text: 'beta alphabet 한자' },
        { id: 'c', text: 'Gamma beta' },
        { id: 'd', text: 'Gamma beta' },
        { id: 'e', text: '' },
      ],
      queries: ['', 'unseen', 'ALPHA alpha', 'alpha beta unexpected', '😀한자', 'Gamma beta'],
    },
  ];
  const floors = [undefined, { coverage: 0, ratio: 0 }, { coverage: .5, ratio: .8, recent: 2 }, { coverage: 1, ratio: 1 }];
  const scored = [{ id: 'top', score: 4, coverage: .25 }, { id: 'exact', score: 2, coverage: .5 }, { id: 'zero', score: 0, coverage: 1 }, { id: 'strong', score: 3, coverage: .75 }];
  const contents = [
    ['progress', 'content'], ['user', '\ufeff\n\u3000'], ['user', '좋아요!'],
    ['answer', '확인해\n보겠습니다.'], ['answer', '보겠습니다.'], ['answer', '좋아요!'],
    ['answer', '👍\u2029more'], ['answer', '👍 yes'], ['answer', 'I will \nreview it'],
    ['answer', 'LET ME\ufeffinvestigate.'], ['answer', "I'll\u0085look"],
    ['answer', `${'😀'.repeat(173)} 확인할게요`], ['answer', `${'😀'.repeat(171)} 확인할게요`],
  ] as const;
  const source = (message_id: string, exchange_id: string, sequence: number, kind: 'user' | 'answer' | 'progress', content: string, created_at = '2026-01-01T12:00:00.000Z') => ({ message_id, exchange_id, sequence, kind, content, created_at, sha256: '' });
  const corpus = {
    workspace_id: 'w', conversation_id: 'c', version: 'v1',
    child: { id: 'child', sequence: 5 }, current: source('current', 'child', 5, 'user', 'current'),
    exchanges: [{ id: 'a', sequence: 2 }, { id: 'empty', sequence: 4 }, { id: 'b', sequence: 1 }, { id: 'sibling', sequence: 2 }, { id: 'child', sequence: 5 }],
    sources: [
      source('b1', 'b', 2, 'user', 'common'),
      source('a1', 'a', 1, 'answer', 'common', '2026-01-01T13:00:00.000999+01:00'),
      source('s1', 'sibling', 1, 'answer', 'common'),
      source('a2', 'a', 3, 'answer', 'specific'),
      source('too-new', 'a', 2, 'user', 'not-included', '2026-01-01T12:00:00.001Z'),
      source('invalid-date', 'a', 2, 'user', 'not-included', 'invalid'),
      source('future', 'a', 5, 'user', 'not-included'),
      source('not-substantive', 'a', 3, 'answer', '네!'),
    ],
  } as Parameters<typeof priorSources>[0];
  const changed = { ...corpus, sources: [source('a3', 'a', 1, 'user', 'replacement')] };
  const query = 'common specific replacement';
  const cache = new StructureCorpusCache();
  let last: StructureBM25 | undefined;
  return {
    tokens: tokenTexts.map(text => ({ text, expected: structureTokens(text) })),
    loneTokenJSON: JSON.stringify(structureTokens('A\ud83dX \ude00B')),
    indexes: indexes.map(({ docs, queries }) => {
      const idx = new StructureBM25(docs);
      return {
        docs, n: idx.N, avgDL: idx.avgDL, df: Object.fromEntries(idx.DF),
        queries: queries.map(query => ({ query, score: idx.scored(query), rank: idx.rank(query), fills: floors.map(floor => ({ floor, ids: relevantFill(idx.scored(query), floor) })) })),
      };
    }),
    fill: { scored, variants: [...floors, { coverage: .5, ratio: .5 }].map(floor => ({ floor, ids: relevantFill(scored, floor) })) },
    substantive: contents.map(([kind, content]) => {
      const s = source('', '', 0, kind, content);
      return { source: s, expected: substantive(s) };
    }),
    cache: [corpus, changed, { ...changed, version: 'v2' }, { ...changed, workspace_id: 'w2' }, { ...changed, conversation_id: 'c2' }, { ...changed, child: { ...corpus.child, sequence: 2 } }, corpus].map(corpus => {
      const index = cache.index(corpus);
      const hit = index === last;
      last = index;
      return { corpus, query, prior: priorSources(corpus), hit, scored: index.scored(query) };
    }),
  };
}

export function generateStrings() {
  return { strings: stringCases(), bm25: bm25Cases() };
}
