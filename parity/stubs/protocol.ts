// Stand-in for packages/protocol (not vendored): the DomainError shape ai.ts throws.
export class DomainError extends Error {
  constructor(readonly code: string, message: string, readonly status: number) { super(message); this.name = 'DomainError'; }
}
