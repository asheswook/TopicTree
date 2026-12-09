package worker

import (
	"context"
	"sync"
	"time"

	"github.com/asheswook/topictree/internal/tree"
)

// SnapshotTTL is how long a cached snapshot is served without revalidation.
const SnapshotTTL = 15 * time.Second

// snapshotSource is what SnapshotCache reads.
type snapshotSource interface {
	ReadSnapshot(ctx context.Context, workspace string) (tree.Snapshot, error)
	TreeVersion(ctx context.Context, workspace string) (string, error)
}

// SnapshotCache serves question-time snapshots of one workspace (upstream
// SnapshotCache): a snapshot younger than TTL is returned at once; an older
// one is revalidated by tree version (one cheap query) and reused when the
// version did not move. Concurrent revalidations share one call. It is safe
// for concurrent use. The zero value is not usable; set Store and Workspace.
type SnapshotCache struct {
	Store     snapshotSource
	Workspace string
	// TTL defaults to SnapshotTTL.
	TTL time.Duration

	// mu guards value and inflight.
	mu       sync.Mutex
	value    *cached
	inflight *call
}

type cached struct {
	version  string
	snapshot tree.Snapshot
	at       time.Time
}

type call struct {
	done     chan struct{}
	snapshot tree.Snapshot
	err      error
}

func (c *SnapshotCache) ttl() time.Duration {
	if c.TTL != 0 {
		return c.TTL
	}
	return SnapshotTTL
}

// Invalidate makes the next Get revalidate.
func (c *SnapshotCache) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.value != nil {
		c.value.at = time.Time{}
	}
}

// Get returns the current snapshot. The caller gets a deep copy it may change.
// As upstream, a revalidation runs under the context of the caller that
// started it; a waiting caller whose ctx ends stops waiting.
func (c *SnapshotCache) Get(ctx context.Context) (tree.Snapshot, error) {
	c.mu.Lock()
	if v := c.value; v != nil && time.Since(v.at) < c.ttl() {
		c.mu.Unlock()
		return tree.Clone(v.snapshot), nil
	}
	if f := c.inflight; f != nil {
		c.mu.Unlock()
		select {
		case <-f.done:
			return tree.Clone(f.snapshot), f.err
		case <-ctx.Done():
			return tree.Snapshot{}, ctx.Err()
		}
	}
	f := &call{done: make(chan struct{})}
	c.inflight = f
	prior := c.value
	c.mu.Unlock()

	f.snapshot, f.err = c.revalidate(ctx, prior)
	c.mu.Lock()
	c.inflight = nil
	c.mu.Unlock()
	close(f.done)
	return tree.Clone(f.snapshot), f.err
}

func (c *SnapshotCache) revalidate(ctx context.Context, prior *cached) (tree.Snapshot, error) {
	version, err := c.Store.TreeVersion(ctx, c.Workspace)
	if err != nil {
		return tree.Snapshot{}, err
	}
	if prior != nil && prior.version == version {
		c.mu.Lock()
		if c.value == prior {
			prior.at = time.Now()
		}
		c.mu.Unlock()
		return prior.snapshot, nil
	}
	// The version is read before the snapshot, so a concurrent write can only
	// make the stored version older than the snapshot, which costs one extra
	// read later, never a stale answer.
	s, err := c.Store.ReadSnapshot(ctx, c.Workspace)
	if err != nil {
		return tree.Snapshot{}, err
	}
	c.mu.Lock()
	c.value = &cached{version: version, snapshot: s, at: time.Now()}
	c.mu.Unlock()
	return s, nil
}

// Warm revalidates a stale cache; errors are ignored (question time
// revalidates again).
func (c *SnapshotCache) Warm(ctx context.Context) {
	c.mu.Lock()
	fresh := c.value != nil && time.Since(c.value.at) < c.ttl()
	c.mu.Unlock()
	if !fresh {
		_, _ = c.Get(ctx) // best effort, see above
	}
}
