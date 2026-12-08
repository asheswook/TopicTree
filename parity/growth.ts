// Growth scenario: runs the vendored growExchange over a scripted conversation
// with a fake store, embedder and model, and records every model request, every
// apply request, each GrowthLog and the final tree. internal/growth replays it
// against the real SQLite store and must produce identical requests and tree.
import { growExchange } from '../reference/cracker/services/daemon/knowledge-tree-growth.ts';
import { answerer, fakeEmbed, FakeStore, genId, id, sortedSnapshot, type Message, type Script } from './fakes.ts';

const VOCAB = ['kafka', '파티션', '컨슈머', '부산', '출장', '보고서', '회의', '17층', '예약', '제주', '도쿄', '여행', '김철수', '서버', '배포'];

const user = (i: number) => id(1000 + i), reply = (i: number) => id(2000 + i);
const EXCHANGES: [string, string][] = [
  ['Kafka 클러스터 설정을 어떻게 시작하면 좋을까요?', 'Kafka 클러스터는 브로커 3대와 파티션 설계부터 시작하세요.'],
  ['안녕', '안녕하세요!'],
  ['Kafka 파티션 개수는 몇 개가 적당해요?', '파티션은 컨슈머 수의 배수로 12개 정도가 적당합니다.'],
  ['Kafka 컨슈머 그룹 리밸런싱이 자꾸 일어나요', '컨슈머 그룹의 session.timeout.ms를 늘리세요.'],
  ['부산 출장 일정 정리해줘 김철수 팀장님과 같이 가', '부산 출장은 화요일 출발, 김철수 팀장과 동행합니다.'],
  ['보고서 양식 검토 부탁해', '보고서 양식은 표지와 요약 순서로 바꾸세요.'],
  ['앞으로 회의실은 항상 17층 근처로 예약해줘', '알겠습니다. 회의실은 17층 근처로 예약하겠습니다.'],
  ['내일 3시 회의실 예약해줘, 17층으로', '내일 3시 17층 회의실을 예약했습니다.'],
  ['김철수 팀장님이 Kafka 파티션 늘려달래', '파티션을 24개로 늘리는 계획을 세우겠습니다.'],
  ['보고서 초안 작성 도와줘', '보고서 초안은 목차부터 잡아봅시다.'],
  ['보고서 초안 목차를 다시 봐줘', '보고서 초안 목차: 배경, 목표, 일정.'],
  ['Kafka 브로커 설정 파일 위치 알려줘', 'Kafka 브로커 설정은 server.properties에 있습니다.'],
  ...Array.from({ length: 12 }, (_, k): [string, string] => k % 2 === 0
    ? [`제주 여행 ${k + 1}일차 일정은 어때?`, `제주 ${k + 1}일차: 성산일출봉과 해변 산책.`]
    : [`도쿄 여행 ${k + 1}일차 계획 알려줘`, `도쿄 ${k + 1}일차: 아사쿠사와 시부야 쇼핑.`]),
  ['서버 배포 일정 공유해줘', '서버 배포는 금요일 오후입니다.'],
];

export const MESSAGES: Message[] = EXCHANGES.flatMap(([u, a], i) => [
  { id: user(i), role: 'user' as const, sequence: 10 + 2 * i, text: u, exchange: user(i) },
  { id: reply(i), role: 'assistant' as const, sequence: 11 + 2 * i, text: a, exchange: user(i) },
]);

const j = (v: unknown) => JSON.stringify(v);
const fact = (text: string, message_id: string, quote: string) => ({ text, evidence: [{ message_id, quote }] });
const create = (title: string, opt: { kind?: string; parent?: string; aliases?: string[]; entities?: string[] } = {}) =>
  j({ action: 'create', owner_id: null, parent_id: opt.parent ?? null, title, kind: opt.kind ?? 'topic', aliases: opt.aliases ?? [], entities: opt.entities ?? [], mentions: [], rationale: '새 주제' });
const attach = (owner: string, opt: { aliases?: string[]; entities?: string[]; mentions?: string[] } = {}) =>
  j({ action: 'attach', owner_id: owner, parent_id: null, title: '', kind: 'topic', aliases: opt.aliases ?? [], entities: opt.entities ?? [], mentions: opt.mentions ?? [], rationale: '같은 주제' });
const patch = (facts: unknown[], add_aliases: string[] = [], remove: number[] = []) => j({ remove_fact_indexes: remove, facts, add_aliases, rationale: '갱신' });

// Node ids: genId(n) is the n-th crypto.randomUUID() of the run.
const KAFKA = genId(1), CONSUMER = genId(3), BUSAN = genId(4), REPORT = genId(5), RULE = genId(6), EVENT = genId(7), DRAFT = genId(9), BROKER = genId(11), TRAVEL = genId(12);

export const SCRIPT: Script = {
  // ex0: create, patch.
  [`tree_attach:${user(0)}`]: [create('Kafka 클러스터', { aliases: ['kafka 클러스터'], entities: ['Kafka'] })],
  [`tree_summary_patch:${KAFKA}`]: [
    patch([fact('Kafka 클러스터는 브로커 3대로 시작한다', reply(0), '브로커 3대와 파티션 설계부터 시작')]),
    patch([fact('파티션은 12개 정도가 적당하다', reply(2), '12개 정도가 적당합니다')], ['Kafka 파티션', '없는 별칭']),
  ],
  // ex2: attach with a literal alias and an invented one (dropped).
  [`tree_attach:${user(2)}`]: [attach(KAFKA, { aliases: ['파티션 개수', '발명된 별칭'], entities: ['Kafka'] })],
  // ex3: create under a parent; patch and ancestor rewrite.
  [`tree_attach:${user(3)}`]: [create('컨슈머 리밸런싱', { parent: KAFKA, entities: ['Kafka'] })],
  [`tree_summary_patch:${CONSUMER}`]: [patch([fact('리밸런싱은 session.timeout.ms로 완화한다', reply(3), 'session.timeout.ms를 늘리세요')])],
  [`tree_ancestor_summary:${KAFKA}`]: [j({ facts: [
    fact('Kafka 클러스터는 브로커 3대로 시작한다', reply(0), '브로커 3대와 파티션 설계부터 시작'),
    fact('컨슈머 리밸런싱은 타임아웃 조정으로 해결한다', reply(3), 'session.timeout.ms를 늘리세요'),
  ], rationale: '개요' })],
  // ex4: an English title for a Korean exchange is rejected once.
  [`tree_attach:${user(4)}`]: [create('Busan trip', { entities: ['부산', '김철수'] }), create('부산 출장', { entities: ['부산', '김철수'] })],
  // ex5: three invalid answers exhaust validation → fallback create.
  [`tree_attach:${user(5)}`]: [
    attach(genId(999)),
    j({ action: 'merge', owner_id: 3, title: 'x'.repeat(161), kind: 'topic', aliases: [], entities: [], mentions: [], rationale: '', extra: true }),
  ],
  // ex6: a rule with a fact; ex7: an event governed by it.
  [`tree_attach:${user(6)}`]: [create('회의실 예약 규칙', { kind: 'rule', entities: ['17층'] })],
  [`tree_summary_patch:${RULE}`]: [patch([fact('회의실은 17층 근처로 예약한다', user(6), '회의실은 항상 17층 근처로 예약')])],
  [`tree_attach:${user(7)}`]: [create('내일 회의실 예약', { kind: 'event', entities: ['17층'] })],
  [`tree_link_confirm:${EVENT}`]: [j({ decisions: [{ index: 0, link: false }, { index: 1, link: true }] })],
  // ex8: attach with a shared entity → reference link to another branch.
  [`tree_attach:${user(8)}`]: [attach(KAFKA, { entities: ['김철수', 'Kafka'] })],
  [`tree_link_confirm:${KAFKA}`]: [j({ decisions: [{ index: 0, link: true }] })],
  // ex9: a similar node; the model says they differ (memo); ex10 is not asked again.
  [`tree_attach:${user(9)}`]: [create('보고서 초안')],
  [`tree_summary_patch:${DRAFT}`]: [patch([fact('보고서 초안은 목차부터 잡는다', reply(9), '보고서 초안은 목차부터')])],
  [`tree_attach:${user(10)}`]: [attach(DRAFT)],
  // ex11: a duplicate Kafka node is merged with a model summary.
  [`tree_attach:${user(11)}`]: [create('Kafka 브로커 설정', { entities: ['Kafka'] })],
  [`tree_same_topic:${BROKER}|${KAFKA}`]: [j({ same_topic: true, rationale: '같은 Kafka 클러스터' })],
  [`tree_same_topic:${KAFKA}|${BROKER}`]: [j({ same_topic: true, rationale: '같은 Kafka 클러스터' })],
  [`tree_merge_summary:${KAFKA}|${BROKER}`]: [j({ title: 'Kafka 클러스터', aliases: [], facts: [
    fact('Kafka 클러스터는 브로커 3대로 시작한다', reply(0), '브로커 3대와 파티션 설계부터 시작'),
    fact('브로커 설정은 server.properties에 있다', reply(11), 'server.properties에 있습니다'),
  ] })],
  // ex12..ex23: one node grows to 12 owners and is split.
  [`tree_attach:${user(12)}`]: [create('여행 계획')],
  ...Object.fromEntries(Array.from({ length: 11 }, (_, k) => [`tree_attach:${user(13 + k)}`, [attach(TRAVEL)]])),
  [`tree_split_confirm:${TRAVEL}`]: [j({ split: true, rationale: '두 도시', parts: [
    { cluster: 1, title: ' 도쿄 여행 ', kind: 'topic', aliases: ['도쿄'], facts: [] },
    { cluster: 0, title: '제주 여행', kind: 'topic', aliases: [], facts: [fact('제주 1일차는 성산일출봉', reply(12), '성산일출봉과 해변 산책')] },
  ] })],
  // ex24: the 25th exchange runs the periodic sweep.
  [`tree_attach:${user(24)}`]: [create('서버 배포', { entities: ['금요일'] })],
  [`tree_parent_theme:${REPORT}|${DRAFT}`]: [j({ share_parent: true, title: '보고서', aliases: ['보고서'], facts: [fact('보고서 작업 모음', reply(9), '보고서 초안은 목차부터')], rationale: '같은 보고서' })],
  [`tree_parent_theme:${DRAFT}|${REPORT}`]: [j({ share_parent: true, title: '보고서', aliases: ['보고서'], facts: [fact('보고서 작업 모음', reply(9), '보고서 초안은 목차부터')], rationale: '같은 보고서' })],
  // Defaults for every other decision.
  'tree_summary_patch:*': [patch([])],
  'tree_same_topic:*': [j({ same_topic: false, rationale: '다른 주제' })],
  'tree_split_confirm:*': [j({ split: false, rationale: '한 주제', parts: [] })],
  'tree_parent_theme:*': [j({ share_parent: false, title: '', aliases: [], facts: [], rationale: '느슨함' })],
  'tree_link_confirm:*': [j({ decisions: [] })],
};
void [BUSAN];

type Request = { tool: string; system: string; user: string };

/** Runs the scenario; returns the store after growth and the golden. */
export async function runGrowth() {
  const store = new FakeStore(MESSAGES, VOCAB);
  const answer = answerer(SCRIPT);
  const requests: Request[] = [];
  const provider = {
    respond: async (input: { role: string; content: string }[], tools: { name: string }[]) => {
      requests.push({ tool: JSON.stringify(tools[0]), system: input[0]!.content, user: input[1]!.content });
      const tool = tools[0]!.name, text = answer(tool, JSON.parse(input[1]!.content));
      return { output: text === null ? [{ type: 'message', content: [{ type: 'output_text', text: '모르겠습니다' }] }] : [{ type: 'function_call', name: tool, arguments: text }] };
    },
  };
  const client = {
    sources: async (ids: readonly string[]) => ({ exchanges: store.sources(ids) }),
    vectors: async () => ({ vectors: store.vectors() }),
    embedTexts: async (texts: readonly string[]) => ({ vectors: texts.map(t => fakeEmbed(VOCAB, t.slice(0, 8000))), embed_ms: 0 }),
    embed: async (items: readonly { node_id: string; text: string; sha256: string }[]) => store.embed(items),
    apply: async (u: string, ops: never[], expected: Record<string, number>) => store.apply(u, ops, expected),
  };
  let counter = 0;
  const randomUUID = crypto.randomUUID;
  crypto.randomUUID = () => genId(++counter) as ReturnType<typeof crypto.randomUUID>;
  const memo: Record<string, number> = {}, steps: unknown[] = [];
  try {
    for (const [i] of EXCHANGES.entries()) {
      const r0 = requests.length, a0 = store.applies.length;
      const head = MESSAGES.find(m => m.id === user(i))!;
      const log = await growExchange({ client: client as never, provider: provider as never, signal: new AbortController().signal, memo, snapshot: store.read(), user_message_id: head.id, sequence: head.sequence });
      steps.push({ user_message_id: head.id, sequence: head.sequence, log, requests: requests.slice(r0), applies: store.applies.slice(a0) });
    }
  } finally { crypto.randomUUID = randomUUID; }
  const sortedMemo = Object.fromEntries(Object.entries(memo).toSorted(([a], [b]) => (a < b ? -1 : 1)));
  return { store, golden: { workspace: id(9), conversation: id(1), vocab: VOCAB, messages: MESSAGES, script: SCRIPT, steps, memo: sortedMemo, snapshot: sortedSnapshot(store.read()) } };
}

export async function growthGoldens() {
  return { growth: (await runGrowth()).golden };
}
