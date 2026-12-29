package batch

import (
	"context"
	"errors"
	"sync"

	"github.com/rafaelromao/sandman/internal/sandbox"
)

type containerLease struct {
	container   sandbox.Container
	credentials *credentialSync
	release     func()
}

func (l *containerLease) Release() {
	if l != nil && l.release != nil {
		l.release()
	}
}

type containerAllocator interface {
	Acquire(context.Context) (*containerLease, error)
}

type sandboxExecutionPolicy struct {
	mode           string
	sandboxFactory SandboxFactory
	containerAlloc containerAllocator
	close          func()
}

func (p *sandboxExecutionPolicy) Close() {
	if p != nil && p.close != nil {
		p.close()
	}
}

type pooledContainer struct {
	container sandbox.Container
	active    int
	ready     bool
	startErr  error
	dead      bool
	stopping  bool
}

type containerAliveChecker interface {
	Alive() (bool, error)
}

type containerContextAliveChecker interface {
	AliveContext(context.Context) (bool, error)
}

type containerPool struct {
	starter       sandbox.ContainerStarter
	image         string
	repoPath      string
	startOpts     sandbox.StartOptions
	capacity      int
	maxContainers int

	// credentials reconciles the snapshot's rotating agent credentials with
	// the host around each launch in any of the pool's containers.
	credentials *credentialSync

	mu         sync.Mutex
	cond       *sync.Cond
	shared     []*pooledContainer
	cleanupErr error
}

func newContainerPool(starter sandbox.ContainerStarter, image, repoPath string, startOpts sandbox.StartOptions, capacity, maxContainers int) *containerPool {
	p := &containerPool{
		starter:       starter,
		image:         image,
		repoPath:      repoPath,
		startOpts:     startOpts,
		capacity:      capacity,
		maxContainers: maxContainers,
	}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *containerPool) Acquire(ctx context.Context) (*containerLease, error) {
	stop := context.AfterFunc(ctx, func() {
		p.mu.Lock()
		p.cond.Broadcast()
		p.mu.Unlock()
	})
	defer stop()
	p.mu.Lock()

	for {
		if err := ctx.Err(); err != nil {
			p.mu.Unlock()
			return nil, err
		}
		if p.pruneDeadLocked(ctx) {
			continue
		}
		// Inspection is an external command. Cancellation observed during it
		// cannot grant a lease or invalidate a live sibling's container.
		if err := ctx.Err(); err != nil {
			p.mu.Unlock()
			return nil, err
		}

		if best := p.pickReadyLocked(); best != nil {
			best.active++
			container := best.container
			p.mu.Unlock()
			return &containerLease{container: container, credentials: p.credentials, release: func() { p.releaseShared(best) }}, nil
		}
		if p.cleanupErr != nil {
			err := p.cleanupErr
			p.mu.Unlock()
			return nil, err
		}

		if p.hasPendingCapacityLocked() {
			p.cond.Wait()
			continue
		}

		if p.maxContainers > 0 && len(p.shared) >= p.maxContainers {
			p.cond.Wait()
			continue
		}

		entry := &pooledContainer{active: 1}
		p.shared = append(p.shared, entry)
		p.mu.Unlock()

		container, err := p.starter.Start(ctx, p.image, p.repoPath, p.startOpts)
		if ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
		}
		// Startup owns this reservation until its command and cleanup finish.
		// It has not yet published the container to any other row.
		if err != nil && container != nil {
			err = errors.Join(err, container.Stop())
		}

		p.mu.Lock()
		if err == nil && ctx.Err() != nil {
			p.mu.Unlock()
			err = errors.Join(ctx.Err(), container.Stop())
			p.mu.Lock()
		}
		if err != nil {
			entry.startErr = err
			entry.active--
			var unresolved *sandbox.ContainerCleanupError
			if errors.As(err, &unresolved) {
				// The daemon may still create this identity. Retain its counted
				// reservation and fail further provisioning rather than replacing
				// it unsafely or leaving live waiters blocked indefinitely.
				p.cleanupErr = errors.Join(p.cleanupErr, err)
			} else if entry.active == 0 {
				p.removeShared(entry)
			}
			p.cond.Broadcast()
			p.mu.Unlock()
			return nil, err
		}
		entry.container = container
		entry.ready = true
		p.cond.Broadcast()
		p.mu.Unlock()
		return &containerLease{container: container, credentials: p.credentials, release: func() { p.releaseShared(entry) }}, nil
	}
}

func (p *containerPool) pickReadyLocked() *pooledContainer {
	var best *pooledContainer
	for _, entry := range p.shared {
		if !entry.ready || entry.dead || entry.startErr != nil {
			continue
		}
		if p.capacity > 0 && entry.active >= p.capacity {
			continue
		}
		if best == nil || entry.active < best.active {
			best = entry
		}
	}
	return best
}

func (p *containerPool) hasPendingCapacityLocked() bool {
	for _, entry := range p.shared {
		if !entry.ready && !entry.dead && entry.startErr == nil && (p.capacity <= 0 || entry.active < p.capacity) {
			return true
		}
	}
	return false
}

func (p *containerPool) releaseShared(entry *pooledContainer) {
	p.mu.Lock()
	entry.active--
	if entry.dead && entry.active == 0 && !entry.stopping {
		p.stopDeadLocked(entry)
	}
	p.cond.Broadcast()
	p.mu.Unlock()
}

func (p *containerPool) pruneDeadLocked(ctx context.Context) bool {
	changed := false
	// Commands never hold the pool mutex: a caller must be able to cancel
	// independently of another row's inspection or cleanup. Entries remain
	// counted while cleanup runs, and dead is monotonic under the mutex.
	entries := append([]*pooledContainer(nil), p.shared...)
	for _, entry := range entries {
		if entry.ready && !entry.dead {
			p.mu.Unlock()
			alive := containerAliveContext(ctx, entry.container)
			p.mu.Lock()
			if ctx.Err() != nil {
				return changed
			}
			if !alive && !entry.dead {
				entry.dead = true
				changed = true
			}
		}
		if entry.dead && entry.active == 0 && !entry.stopping {
			p.stopDeadLocked(entry)
			changed = true
		}
	}
	if changed {
		p.cond.Broadcast()
	}
	return changed
}

// stopDeadLocked retains the counted entry until cleanup finishes. Exactly
// one caller owns Stop; callers enter and leave with the mutex held.
func (p *containerPool) stopDeadLocked(entry *pooledContainer) {
	entry.stopping = true
	p.mu.Unlock()
	var err error
	if entry.container != nil {
		err = entry.container.Stop()
	}
	p.mu.Lock()
	var unresolved *sandbox.ContainerCleanupError
	if errors.As(err, &unresolved) {
		// A failed inspection does not establish daemon-side removal. Keep
		// this reservation counted just like unresolved startup cleanup.
		p.cleanupErr = errors.Join(p.cleanupErr, err)
	} else {
		p.removeShared(entry)
	}
	p.cond.Broadcast()
}

func containerAlive(container sandbox.Container) bool {
	return containerAliveContext(context.Background(), container)
}

func containerAliveContext(ctx context.Context, container sandbox.Container) bool {
	if checker, ok := container.(containerContextAliveChecker); ok {
		alive, err := checker.AliveContext(ctx)
		return err == nil && alive
	}
	checker, ok := container.(containerAliveChecker)
	if !ok {
		return true
	}
	alive, err := checker.Alive()
	return err == nil && alive
}

func (p *containerPool) removeShared(entry *pooledContainer) {
	for i, candidate := range p.shared {
		if candidate == entry {
			p.shared = append(p.shared[:i], p.shared[i+1:]...)
			return
		}
	}
}

func (p *containerPool) Close() error {
	p.mu.Lock()
	containers := make([]sandbox.Container, 0, len(p.shared))
	for _, entry := range p.shared {
		if entry.container != nil {
			containers = append(containers, entry.container)
		}
	}
	p.shared = nil
	p.mu.Unlock()

	var err error
	for _, container := range containers {
		err = errors.Join(err, container.Stop())
	}
	return err
}
