// Retrieval scenarios: the vendored retrieveTree over the tree that the growth
// scenario grew, with a scripted judge (Clef) and auxiliary model. Records the
// Clef request, the auxiliary model's requests, the rendered packet and the
// deterministic part of the timing.
import { retrieveTree } from '../reference/cracker/services/daemon/knowledge-tree-retrieval.ts';
import type { ClefRequest } from '../reference/cracker/packages/knowledge-tree/schema.ts';
import { answerer, FakeStore, id, type Script } from './fakes.ts';
import { MESSAGES, runGrowth } from './growth.ts';

type Judge = { choice: string; confidence: number } | { error: string };
type Case = { name: string; query: string; judge: Judge; aux: 'none' | 'answer' | 'hang'; script?: Script; maxBytes?: number; empty?: boolean };

const cases: Case[] = [
  { name: 'clef confident', query: 'Kafka 파티션 몇 개로 늘릴까?', judge: { choice: 'context_0', confidence: 0.9 }, aux: 'hang' },
  { name: 'clef uncertain, aux decides', query: '보고서 목차 다시 보여줘', judge: { choice: 'uncertain', confidence: 0.8 }, aux: 'answer',
    script: { 'tree_select:보고서 목차 다시 보여줘': ['{"node_ids":["x"],"confidence":0.5,"rationale":""}', '{"node_ids":["{{pick}}"],"confidence":0.7,"rationale":"보고서"}'] } },
  { name: 'clef low confidence, aux times out, rrf fallback', query: '회의실 17층 예약 규칙', judge: { choice: 'context_1', confidence: 0.2 }, aux: 'hang' },
  { name: 'clef fails, no aux, small budget', query: '제주 여행 일정', judge: { error: 'Classifier unavailable' }, aux: 'none', maxBytes: 1500 },
  { name: 'empty tree', query: '아무거나', judge: { choice: 'uncertain', confidence: 0 }, aux: 'none', empty: true },
];

export async function retrievalGoldens() {
  const grown = await runGrowth();
  const vocab = grown.golden.vocab;
  const out = [];
  for (const c of cases) {
    const store = new FakeStore(MESSAGES, vocab);
    if (!c.empty) {
      store.s = structuredClone(grown.store.s);
      store.emb = new Map(grown.store.emb);
    }
    const snapshot = store.read();
    let clefRequest: ClefRequest | undefined;
    const auxRequests: unknown[] = [];
    const client = {
      snapshot: async () => snapshot,
      search: async (text: string) => ({ ranking: store.search(text), embed_ms: 0, search_ms: 0 }),
      sources: async (ids: readonly string[]) => ({ exchanges: store.sources(ids) }),
      clef: async (request: ClefRequest) => {
        clefRequest = request;
        if ('error' in c.judge) throw new Error(c.judge.error);
        return { ...c.judge, probabilities: {}, ms: 7 };
      },
    };
    const answer = answerer(c.script ?? {});
    const provider = {
      respond: async (input: { role: string; content: string }[], tools: { name: string }[], signal: AbortSignal) => {
        auxRequests.push({ tool: JSON.stringify(tools[0]), system: input[0]!.content, user: input[1]!.content });
        const data = JSON.parse(input[1]!.content);
        if (c.aux === 'hang') return new Promise((_, reject) => signal.addEventListener('abort', () => reject(signal.reason), { once: true }));
        const text = answer('tree_select', data)?.replace('{{pick}}', data.nodes.find((n: { title: string }) => n.title.includes('보고서'))?.id ?? '');
        return { output: text ? [{ type: 'function_call', name: 'tree_select', arguments: text }] : [] };
      },
    };
    const auxiliary = c.aux === 'none' ? null : { provider: provider as never, timeoutMs: c.aux === 'hang' ? 30 : 5000, release: async () => {} };
    const r = await retrieveTree({ client: client as never, query: c.query, messageId: id(7777), auxiliary, signal: new AbortController().signal, ...(c.maxBytes ? { maxBytes: c.maxBytes } : {}) });
    out.push({
      ...c,
      clef_request: clefRequest ?? null,
      aux_requests: auxRequests,
      result: r && { text: r.text, decided_by: r.timing.decided_by, clef_confidence: r.timing.clef_confidence, clef_error: r.timing.clef_error, candidates: r.timing.candidates, delivered: r.timing.delivered, bytes: r.timing.bytes },
    });
  }
  return { retrieval: { cases: out } };
}
