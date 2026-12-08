// Scripted fakes shared by the growth and retrieval scenarios. The Go tests
// implement the same rules (internal/scenario) and read the scenario from the
// golden, so both sides see identical answers.
import { applyOps, embedText, linkKeyOf, opEvidence, sha256Hex } from '../reference/cracker/packages/knowledge-tree/core.ts';
import { Op, type ExchangeSource, type Link, type OpInput, type Snapshot } from '../reference/cracker/packages/knowledge-tree/schema.ts';

export const id = (n: number) => `00000000-0000-4000-8000-${String(n).padStart(12, '0')}`;
export const genId = (n: number) => `00000000-0000-4000-a000-${String(n).padStart(12, '0')}`;
export const WORKSPACE = id(9), CONVERSATION = id(1);

/** Deterministic embedder: 10 per vocabulary hit, 1 in the last dimension, 1 in a code-unit-sum bucket. Integers survive float32 storage exactly. */
export function fakeEmbed(vocab: readonly string[], text: string): number[] {
  const v = Array<number>(1024).fill(0);
  v[1023] = 1;
  const lower = text.toLowerCase();
  vocab.forEach((word, i) => {
    for (let at = lower.indexOf(word); at >= 0; at = lower.indexOf(word, at + word.length)) v[i] += 10;
  });
  let sum = 0;
  for (let i = 0; i < text.length; i++) sum += text.charCodeAt(i);
  v[900 + (sum % 97)] += 1;
  return v;
}

/** Answer key of a request: tool name plus the ids the decision is about. */
export function answerKey(tool: string, data: any): string {
  switch (tool) {
    case 'tree_attach': return `${tool}:${data.current_exchange[0].message_id}`;
    case 'tree_summary_patch': case 'tree_split_confirm': return `${tool}:${data.node.id}`;
    case 'tree_ancestor_summary': return `${tool}:${data.ancestor.id}`;
    case 'tree_same_topic': return `${tool}:${data.a.id}|${data.b.id}`;
    case 'tree_merge_summary': return `${tool}:${data.keep.id}|${data.absorb.id}`;
    case 'tree_parent_theme': return `${tool}:${data.nodes.map((n: any) => n.id).join('|')}`;
    case 'tree_link_confirm': return `${tool}:${data.current.id}`;
    case 'tree_select': return `${tool}:${data.query}`;
    default: return tool;
  }
}

export type Script = Record<string, string[]>;
/** Answers in order per key; `tool:*` is a default reused forever. No answer means the model replies with text only. */
export function answerer(script: Script) {
  const used = new Map<string, number>();
  return (tool: string, data: any): string | null => {
    const key = answerKey(tool, data), list = script[key], n = used.get(key) ?? 0;
    let answer: string | undefined;
    if (list && n < list.length) { used.set(key, n + 1); answer = list[n]; }
    else answer = script[`${tool}:*`]?.[0];
    return answer === undefined ? null : answer.replaceAll('{{new}}', data.new_node_id ?? '');
  };
}

export type Message = { id: string; role: 'user' | 'assistant'; sequence: number; text: string; exchange: string };

const bySeq = (seq: Record<string, number>) => (a: string, b: string) => (seq[a]! - seq[b]!) || (a < b ? -1 : a > b ? 1 : 0);
const cmp = (a: string, b: string) => (a < b ? -1 : a > b ? 1 : 0);

/** In-memory store with the SQLite store's observable behaviour (row order, embeddings, apply checks). */
export class FakeStore {
  s: Snapshot = { nodes: [], links: [], processed: [], sequence: {}, noise: [], entities: {} };
  emb = new Map<string, { sha256: string; vector: number[] }>();
  applies: unknown[] = [];
  constructor(readonly messages: Message[], readonly vocab: readonly string[]) {}
  private seqOf() { return Object.fromEntries(this.messages.map(m => [m.id, m.sequence])); }
  read(): Snapshot {
    const s = structuredClone(this.s);
    for (const n of s.nodes) n.embedded_sha256 = this.emb.get(n.id)?.sha256 ?? null;
    return s;
  }
  sources(ids: readonly string[]): ExchangeSource[] {
    return ids.map(uid => {
      const head = this.messages.find(m => m.id === uid && m.role === 'user');
      if (!head) return { user_message_id: uid, conversation_id: null, sequence: null, allowed: false, messages: [] };
      const ms = this.messages.filter(m => m.exchange === uid).toSorted((a, b) => a.sequence - b.sequence);
      return { user_message_id: uid, conversation_id: CONVERSATION, sequence: head.sequence, allowed: true, messages: ms.map(m => ({ message_id: m.id, role: m.role, sequence: m.sequence, text: m.text })) };
    });
  }
  vectors() {
    return this.s.nodes.filter(n => n.status !== 'merged' && this.emb.has(n.id)).map(n => n.id).toSorted(cmp)
      .map(nid => ({ id: nid, sha256: this.emb.get(nid)!.sha256, vector: this.emb.get(nid)!.vector }));
  }
  async embed(items: readonly { node_id: string; text: string; sha256: string }[]) {
    const stored: string[] = [], stale: string[] = [];
    for (const it of items) {
      const n = this.s.nodes.find(x => x.id === it.node_id);
      if (!n || n.status === 'merged' || await sha256Hex(embedText(n)) !== it.sha256) { stale.push(it.node_id); continue; }
      this.emb.set(n.id, { sha256: it.sha256, vector: fakeEmbed(this.vocab, it.text) });
      stored.push(n.id);
    }
    return { stored, stale, embed_ms: 0 };
  }
  search(text: string, limit = 48) {
    const q = fakeEmbed(this.vocab, text);
    const cos = (a: number[], b: number[]) => { let d = 0, x = 0, y = 0; for (let i = 0; i < a.length; i++) { d += a[i]! * b[i]!; x += a[i]! * a[i]!; y += b[i]! * b[i]!; } return d / Math.sqrt(x * y); };
    return this.vectors().map(v => ({ id: v.id, score: cos(q, v.vector) })).sort((a, b) => b.score - a.score || cmp(a.id, b.id)).slice(0, limit);
  }
  apply(user: string, ops: readonly OpInput[], expected: Record<string, number>) {
    this.applies.push({ user_message_id: user, ops: ops.map(o => Op.parse(o)), expected: Object.fromEntries(Object.entries(expected).toSorted(([a], [b]) => cmp(a, b))) });
    const current = this.read();
    for (const [nid, rev] of Object.entries(expected)) {
      const n = current.nodes.find(x => x.id === nid);
      if (!n || n.revision !== rev) throw Object.assign(new Error('stale_revision'), { code: 'stale_revision' });
    }
    const head = this.messages.find(m => m.id === user && m.role === 'user');
    if (!head) throw new Error('invalid_source');
    const parsed = ops.map(o => Op.parse(o)), texts = new Map<string, string>();
    for (const e of opEvidence(parsed)) {
      const m = this.messages.find(x => x.id === e.message_id && x.exchange === e.user_message_id);
      if (!m) throw new Error('invalid_evidence');
      texts.set(e.message_id, m.text);
    }
    const applied = applyOps(current, parsed, { user_message_id: user, sequence: head.sequence, texts });
    this.s = this.canonical(current, applied.state);
    return { revisions: Object.fromEntries(applied.state.nodes.filter(n => applied.touched.includes(n.id)).map(n => [n.id, n.revision])), touched: applied.touched, logged: applied.log.length };
  }
  /** Row order of readSnapshot after a write (storetest.Canonical). */
  private canonical(prev: Snapshot, s: Snapshot): Snapshot {
    s = structuredClone(s);
    const seq = this.seqOf(), order = bySeq(seq);
    s.nodes.sort((a, b) => (a.created_sequence - b.created_sequence) || cmp(a.id, b.id));
    for (const n of s.nodes) { n.owners.sort(order); n.mentions.sort(order); }
    s.processed.sort(order); s.noise.sort(order);
    const prior = new Map(prev.links.map((l, i) => [linkKeyOf(l), { image: JSON.stringify(l), i }]));
    const kept: Link[] = [], fresh: Link[] = [];
    for (const l of s.links) (prior.get(linkKeyOf(l))?.image === JSON.stringify(l) ? kept : fresh).push(l);
    kept.sort((a, b) => prior.get(linkKeyOf(a))!.i - prior.get(linkKeyOf(b))!.i);
    fresh.sort((a, b) => cmp(a.from, b.from) || cmp(a.to, b.to) || cmp(a.kind, b.kind));
    s.links = [...kept, ...fresh];
    return s;
  }
}

/** Snapshot with record keys sorted, as Go's maps encode. */
export function sortedSnapshot(s: Snapshot) {
  const sort = <T>(r: Record<string, T>) => Object.fromEntries(Object.entries(r).toSorted(([a], [b]) => cmp(a, b)));
  return { ...s, sequence: sort(s.sequence), entities: sort(s.entities) };
}
