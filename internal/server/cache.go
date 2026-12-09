package server

import (
	"context"
	"sync"
	"time"

	"github.com/asheswook/topictree/internal/tree"
)

// snapshotTTL is how long a cached snapshot is served without revalidation.
const snapshotTTL = 15 * time.Second

// snapshotCache serves question-time snapshots of one workspace (upstream
// SnapshotCache): a snapshot younger than snapshotTTL is returned at once; an
// older one is revalidated by tree version (one cheap query) and reused when
// the version did not move. Concurrent revalidations share one call. It is
// safe for concurrent use.
type snapshotCache struct {
	// version and snapshot read the workspace (TreeVersion, ReadSnapshot).
	version  func(context.Context) (string, error)
	snapshot func(context.Context) (tree.Snapshot, error)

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

// invalidate makes the next get revalidate.
func (c *snapshotCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.value != nil {
		c.value.at = time.Time{}
	}
}

// get returns the current snapshot. The caller gets a deep copy it may change.
// As upstream, a revalidation runs under the context of the caller that
// started it; a waiting caller whose ctx ends stops waiting.
func (c *snapshotCache) get(ctx context.Context) (tree.Snapshot, error) {
	c.mu.Lock()
	if v := c.value; v != nil && time.Since(v.at) < snapshotTTL {
		c.mu.Unlock()
		return v.snapshot.Clone(), nil
	}
	if f := c.inflight; f != nil {
		c.mu.Unlock()
		select {
		case <-f.done:
			return f.snapshot.Clone(), f.err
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
	return f.snapshot.Clone(), f.err
}

func (c *snapshotCache) revalidate(ctx context.Context, prior *cached) (tree.Snapshot, error) {
	version, err := c.version(ctx)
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
	s, err := c.snapshot(ctx)
	if err != nil {
		return tree.Snapshot{}, err
	}
	c.mu.Lock()
	c.value = &cached{version: version, snapshot: s, at: time.Now()}
	c.mu.Unlock()
	return s, nil
}

// warm revalidates a stale cache; errors are ignored (question time
// revalidates again).
func (c *snapshotCache) warm(ctx context.Context) {
	c.mu.Lock()
	fresh := c.value != nil && time.Since(c.value.at) < snapshotTTL
	c.mu.Unlock()
	if !fresh {
		_, _ = c.get(ctx) // best effort, see above
	}
}
