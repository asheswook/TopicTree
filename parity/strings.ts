import { relevantFill, StructureBM25, structureTokens } from '../reference/cracker/packages/context/structure-bm25.ts';

// Deterministic PRNG (LCG) shared by the generators.
export function lcg(seed: number) {
  return () => (seed = (Math.imul(seed, 1664525) + 1013904223) >>> 0) / 2 ** 32;
}

// Random printable-ASCII pairs, often sharing a prefix or differing only in case.
function randomASCIIPairs() {
  const random = lcg(0xc011a7e);
  const pick = () => String.fromCharCode(0x20 + Math.floor(random() * 95));
  const word = () => Array.from({ length: 1 + Math.floor(random() * 6) }, pick).join('');
  return Array.from({ length: 3000 }, () => {
    const a = word();
    const r = random();
    const b = r < 0.3 ? a.slice(0, 2) + word() : r < 0.5 ? [...a].map(c => random() < 0.5 ? c.toUpperCase() : c.toLowerCase()).join('') : word();
    return [a, b];
  });
}

function stringCases() {
  const samples = ['', 'abc', 'A😀한字', 'a\u0301', '🇰🇷', '👩‍💻x'];
  const slices = samples.flatMap(text => {
    const indexes = Array.from({ length: text.length + 3 }, (_, i) => i - 1);
    indexes.push(-text.length - 2, -text.length, -2);
    return indexes.flatMap(start => [
      { text, start, stringified: JSON.stringify(text.slice(start)) },
      ...indexes.map(end => ({ text, start, end, stringified: JSON.stringify(text.slice(start, end)) })),
    ]);
  });
  const spaceCandidates = [
    ...Array.from({ length: 0xa1 }, (_, i) => i),
    0x1680, 0x180e, ...Array.from({ length: 16 }, (_, i) => 0x2000 + i),
    0x2028, 0x2029, 0x202f, 0x205f, 0x2060, 0x3000, 0xfeff, 0xffff, 0x10000,
  ];
  const splits = ['', ' ', '\uFEFFone\t two\u00a0three\u3000', 'a\u0085b', 'a\u2028\u2029b', '😀 \v 한글', '\u3000한국어\u00a0문장\uFEFF'];
  const fixed: [string, number][] = [
    ['2.5', 0], ['-2.5', 0], ['1.25', 1], ['-1.25', 1], ['0.5', 0], ['1.5', 0], ['0.0005', 3], ['0.8125', 3],
    ['1.005', 2], ['2.55', 1], ['1.9999', 3], ['-0', 3], ['-0.00001', 3], ['0.12345', 3], ['0.7071067811865476', 3],
    ['0.3', 50], ['5e-324', 100], ['1000000000000000128', 0],
    ['1e21', 3], ['-1e21', 3], ['9.999999999999999e20', 3],
    ['NaN', 3], ['Infinity', 3], ['-Infinity', 3],
  ];
  const numbers = [
    '-0', '0', '0.1', '1e-6', '1e-7', '1.5e-7', '123e-20', '1e20', '1e21', '1.2e21', '0.000001234', '123456789012345680000',
    '1000000000000000128', '5e-324', '1.7976931348623157e308', '-1.25', '0.30000000000000004', 'NaN', 'Infinity', '-Infinity',
  ];
  const text = '<&>\u2028\u2029\u0000\u000b\b\f\n\r\t\u001f\u007f"\\/😀\\u2028';
  const halves = ['😀'.slice(0, 1), '😀'.slice(1)];
  // Lowercasing: special casing (İ, final sigma in context), Unicode 16
  // additions, and ordinary scripts.
  const lower = [
    'ABC Ünïcödé', 'İSTANBUL', 'ΟΔΟΣ ΟΔΟΣ.', 'Σ', 'ΑΣ', 'ΑΣΑ', 'Α\u0301Σ', 'Α.Σ', 'ΑΣ\u0301Α', 'ΑΣ\u00adΑ', 'ªΣ', '𐐀Σ 𐐀',
    'Σ😀', 'ΑΣ' + '😀'.slice(0, 1), '한글 ABC', 'ǅ ǈ ǋ', 'ẞ', 'K Å', '\u1C89\uA7CB\uA7DC', '𐵐𖺠', 'ꞵ', 'ʕΣ', '\u0295Σ\u0295',
  ];
  const ids = ['', 'a', 'A', 'b', 'B', '-', '0', '9', 'a-', 'a0', 'aa', 'aA', 'Aa', 'AA', 'ab', 'aB',
    '00000000-0000-4000-8000-00000000000a', '00000000-0000-4000-8000-00000000000A', '00000000-0000-4000-8000-000000000009',
    '00000000-0000-4000-8000-00000000000b', '00000000-0000-4000-8000-0000000000', 'ffffffff-ffff-ffff-ffff-ffffffffffff',
    'FFFFFFFF-FFFF-FFFF-FFFF-FFFFFFFFFFFF', 'node-1', 'node-10', 'node-2', 'Node-2', 'node2'];
  const utf16 = ['', 'a', 'b', '\uffff', '\ue000', '😀', '𐐀', '😀'.slice(0, 1), 'ab', 'a😀', 'a\uffff', '한'];
  return {
    lengths: samples.map(text => ({ text, units: text.length, points: [...text].length })),
    slices,
    spaces: spaceCandidates.map(point => ({ point, space: /\s/u.test(String.fromCodePoint(point)) })),
    splits: splits.map(text => ({ text, split: text.split(/\s+/u), fields: text.split(/\s+/u).filter(Boolean), trim: text.trim() })),
    fixed: fixed.map(([number, digits]) => ({ number, digits, result: Number(number).toFixed(digits) })),
    lower: lower.map(text => ({ text: JSON.stringify(text), want: JSON.stringify(text.toLowerCase()) })),
    compareIDs: [...ids.flatMap(a => ids.map(b => [a, b])), ...randomASCIIPairs()].map(([a, b]) => ({ a, b, want: Math.sign(a!.localeCompare(b!)) })),
    compareUTF16: utf16.flatMap(a => utf16.map(b => ({ a: JSON.stringify(a), b: JSON.stringify(b), want: a < b ? -1 : a > b ? 1 : 0 }))),
    json: {
      numbers,
      text,
      stringified: JSON.stringify({ '9': 'nine', text, '2': 'two', floats: numbers.map(Number), nested: { z: halves, a: [], m: null } }),
    },
  };
}

function bm25Cases() {
  const tokenTexts = [
    '', '\uFEFF \u3000', 'Alpha\tALPHA\u00a0a', '한글 😀한자 👩‍💻', 'A\u0085B\u2028C', 'a\u0301,漢',
    '지식 트리는 대화를 정리합니다', 'Café 카페 café', 'ΟΔΟΣ İstanbul', '🇰🇷한국 🎉🎉', 'x\u202fy\u205fz\u1680w\u180ev',
    '  leading and trailing  ', 'tab\tnew\nline\r\nvt\vff\f',
  ];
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
    {
      docs: [
        { id: 'k1', text: '지식 트리 검색 결과를 정리합니다' },
        { id: 'k2', text: '검색 엔진과 지식 그래프\u3000비교' },
        { id: 'k3', text: '오늘 점심 메뉴는 김치찌개' },
        { id: 'k4', text: 'Knowledge tree 지식\u00a0트리 mixed' },
        { id: 'k5', text: '트리 트리 트리 트리' },
      ],
      queries: ['지식 트리', '검색', '김치', 'tree 트리', '없는 단어', '트리'],
    },
  ];
  const floors = [undefined, { coverage: 0, ratio: 0 }, { coverage: .5, ratio: .8, recent: 2 }, { coverage: 1, ratio: 1 }];
  const scored = [{ id: 'top', score: 4, coverage: .25 }, { id: 'exact', score: 2, coverage: .5 }, { id: 'zero', score: 0, coverage: 1 }, { id: 'strong', score: 3, coverage: .75 }];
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
    empty: relevantFill([], { coverage: 0, ratio: 0 }),
  };
}

export const stringGoldens = () => ({ strings: stringCases() });
export const bm25Goldens = () => ({ bm25: bm25Cases() });
