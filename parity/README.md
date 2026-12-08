# Phase 1 parity fixtures

Install Zod in this directory (`npm ci --prefix parity`, or add `--offline` if the dependency is cached). From the repository root, run `bun parity/gen.ts` to regenerate the goldens and `go vet ./... && go test ./...` to check the port. The generator bundles the read-only TypeScript reference with the harness dependency, without writing under `reference/`.

Expected strings, IDs, array order, tree errors, and delivery and Clef JSON bytes are exact. Calculated scores use absolute tolerance `1e-12`. Delivery timing is not compared. Snapshot dictionaries are compared in sorted-key order; their Go representation does not retain insertion order. Invalid operations are checked for acceptance/rejection, not Zod's native diagnostic formatting.
