package batch

import (
	"context"
	"sync"
	"time"
)

type batchStartGate struct {
	mu               sync.Mutex
	parallel         int
	delay            time.Duration
	active           int
	nextAllowedStart time.Time
	wake             chan struct{}
	priorityWaiters  []*batchStartWaiter
	normalWaiters    []*batchStartWaiter
	onWaiterQueued   func(bool)
	ordinaryStarts   uint64
	nextWaiterOrder  uint64
	now              func() time.Time
}

type batchStartWaiter struct {
	priority               bool
	ordinary               bool
	awaiting               bool
	lastChance             time.Time
	ordinaryStartsAtChance uint64
	order                  uint64
}

type awaitOpportunity struct {
	lastChance     time.Time
	ordinaryStarts uint64
}

const awaitingPriorityCooldown = 10 * time.Minute

// awaitedRowMayUsePriority applies the fairness rule at one gate observation.
// A recent waiting-row chance may bypass ordinary work only when no ordinary
// waiter remains or ordinary progress has occurred since that chance.
func awaitedRowMayUsePriority(lastChance time.Time, ordinaryStartsAtChance, ordinaryStarts uint64, ordinaryQueued bool, now time.Time) bool {
	if lastChance.IsZero() || now.Sub(lastChance) >= awaitingPriorityCooldown {
		return true
	}
	if !ordinaryQueued {
		return true
	}
	return ordinaryStarts > ordinaryStartsAtChance
}

func newBatchStartGate(parallel int, delay time.Duration, onWaiterQueued ...func(bool)) *batchStartGate {
	var callback func(bool)
	if len(onWaiterQueued) > 0 {
		callback = onWaiterQueued[0]
	}
	return &batchStartGate{
		parallel:       parallel,
		delay:          delay,
		wake:           make(chan struct{}),
		onWaiterQueued: callback,
		now:            time.Now,
	}
}

// effectiveParallelCap returns the effective parallel concurrency after applying
// the container pool capacity cap. In auto mode (maxContainers == 0) the pool
// creates containers on demand, so the cap never throttles below the requested
// parallel: each concurrent run gets its own container (each hosting up to
// containerCapacity AgentRuns). In explicit-cap mode the budget is
// containerCapacity * maxContainers, and parallel is capped to that total.
// The parallel == 0 (unlimited) semantics are preserved: an unlimited parallel
// request is never capped down to a finite number.
func effectiveParallelCap(parallel, containerCapacity, maxContainers int) int {
	if parallel == 0 {
		return 0
	}
	if containerCapacity <= 0 {
		return parallel
	}
	var totalSlots int
	if maxContainers == 0 {
		totalSlots = parallel * containerCapacity
	} else {
		totalSlots = containerCapacity * maxContainers
	}
	if totalSlots < parallel {
		return totalSlots
	}
	return parallel
}

// Acquire waits for an execution slot. A priority waiter is selected before
// ordinary waiters, but only after capacity and start delay permit a start.
// The optional argument keeps the existing ordinary-start call sites concise.
func (g *batchStartGate) Acquire(ctx context.Context, priority ...bool) error {
	isPriority := len(priority) > 0 && priority[0]
	_, err := g.acquire(ctx, &batchStartWaiter{priority: isPriority, ordinary: !isPriority})
	return err
}

func (g *batchStartGate) AcquireWithOpportunity(ctx context.Context, priority bool) (awaitOpportunity, error) {
	return g.acquire(ctx, &batchStartWaiter{priority: priority, ordinary: !priority})
}

// AcquireAwaiting re-enters a row that previously returned to external wait.
// Its returned opportunity is the timestamp and ordinary-start marker for the
// newly acquired chance.
func (g *batchStartGate) AcquireAwaiting(ctx context.Context, opportunity awaitOpportunity) (awaitOpportunity, error) {
	return g.acquire(ctx, &batchStartWaiter{
		awaiting:               true,
		lastChance:             opportunity.lastChance,
		ordinaryStartsAtChance: opportunity.ordinaryStarts,
	})
}

func (g *batchStartGate) acquire(ctx context.Context, waiter *batchStartWaiter) (awaitOpportunity, error) {
	opportunity, _, err := g.acquireObserved(ctx, waiter, nil, 0)
	return opportunity, err
}

// Keep the same queued waiter while observing lifecycle changes; observations
// never claim execution capacity and do not change fairness opportunities.
// A selected lifecycle action is returned as typed data, separate from gate
// operation errors; callers do not smuggle observations through sentinels.
func (g *batchStartGate) acquireObserved(ctx context.Context, waiter *batchStartWaiter, observe func() (rowObservationOutcome, error), interval time.Duration) (awaitOpportunity, rowObservationOutcome, error) {
	return g.acquireObservedWithBlocked(ctx, waiter, observe, interval, nil)
}

func (g *batchStartGate) acquireObservedWithBlocked(ctx context.Context, waiter *batchStartWaiter, observe func() (rowObservationOutcome, error), interval time.Duration, blocked func() (rowObservationOutcome, error)) (awaitOpportunity, rowObservationOutcome, error) {
	acquired := false
	defer func() {
		if !acquired {
			g.cancelWaiter(waiter)
		}
	}()
	for {
		if observe != nil {
			outcome, err := observe()
			if err != nil {
				return awaitOpportunity{}, rowObservationOutcome{}, err
			}
			if outcome.Kind != rowObservationNone {
				return awaitOpportunity{}, outcome, nil
			}
		}
		wake, wait, opportunity, ok, err := g.tryAcquire(ctx, waiter)
		if err != nil {
			return awaitOpportunity{}, rowObservationOutcome{}, err
		}
		if ok {
			acquired = true
			return opportunity, rowObservationOutcome{}, nil
		}
		if blocked != nil {
			outcome, err := blocked()
			if err != nil {
				return awaitOpportunity{}, rowObservationOutcome{}, err
			}
			if outcome.Kind != rowObservationNone {
				return awaitOpportunity{}, outcome, nil
			}
		}
		if observe != nil && (wait <= 0 || wait > interval) {
			wait = interval
		}
		if err := waitForStartGate(ctx, wake, wait); err != nil {
			return awaitOpportunity{}, rowObservationOutcome{}, err
		}
	}
}

func (g *batchStartGate) tryAcquire(ctx context.Context, waiter *batchStartWaiter) (chan struct{}, time.Duration, awaitOpportunity, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, awaitOpportunity{}, false, err
	}
	g.mu.Lock()
	if err := ctx.Err(); err != nil {
		g.mu.Unlock()
		return nil, 0, awaitOpportunity{}, false, err
	}
	now := g.currentTime()
	g.refreshAwaitingWaitersLocked(now)
	if waiter.awaiting && !g.isQueuedLocked(waiter) {
		waiter.priority = awaitedRowMayUsePriority(
			waiter.lastChance,
			waiter.ordinaryStartsAtChance,
			g.ordinaryStarts,
			g.hasOrdinaryWaiterLocked(),
			now,
		)
	}
	if g.canAcquireLocked(waiter, now) {
		opportunity := g.grantLocked(waiter, now)
		g.mu.Unlock()
		return nil, 0, opportunity, true, nil
	}
	queued := g.enqueueWaiterLocked(waiter)
	g.refreshAwaitingWaitersLocked(now)
	if g.canAcquireLocked(waiter, now) {
		opportunity := g.grantLocked(waiter, now)
		g.mu.Unlock()
		if queued && g.onWaiterQueued != nil {
			g.onWaiterQueued(waiter.priority)
		}
		return nil, 0, opportunity, true, nil
	}
	wake := g.wake
	wait := time.Duration(0)
	if g.delay > 0 && now.Before(g.nextAllowedStart) {
		wait = g.nextAllowedStart.Sub(now)
	}
	if waiter.awaiting && !waiter.priority {
		cooldownWait := waiter.lastChance.Add(awaitingPriorityCooldown).Sub(now)
		if cooldownWait > wait {
			wait = cooldownWait
		}
	}
	g.mu.Unlock()
	if queued && g.onWaiterQueued != nil {
		g.onWaiterQueued(waiter.priority)
	}
	return wake, wait, awaitOpportunity{}, false, nil
}

func (g *batchStartGate) grantLocked(waiter *batchStartWaiter, now time.Time) awaitOpportunity {
	if g.parallel > 0 {
		g.active++
	}
	if waiter.ordinary {
		g.ordinaryStarts++
	}
	opportunity := awaitOpportunity{lastChance: now, ordinaryStarts: g.ordinaryStarts}
	g.removeWaiterLocked(waiter)
	g.signalLocked()
	return opportunity
}

func (g *batchStartGate) enqueueWaiterLocked(waiter *batchStartWaiter) bool {
	if g.isQueuedLocked(waiter) {
		return false
	}
	if waiter.order == 0 {
		g.nextWaiterOrder++
		waiter.order = g.nextWaiterOrder
	}
	if waiter.priority {
		g.insertPriorityWaiterLocked(waiter)
	} else {
		g.insertNormalWaiterLocked(waiter)
	}
	return true
}

func (g *batchStartGate) insertPriorityWaiterLocked(waiter *batchStartWaiter) {
	index := len(g.priorityWaiters)
	for i, candidate := range g.priorityWaiters {
		if waiter.order < candidate.order {
			index = i
			break
		}
	}
	g.priorityWaiters = append(g.priorityWaiters, nil)
	copy(g.priorityWaiters[index+1:], g.priorityWaiters[index:])
	g.priorityWaiters[index] = waiter
}

func (g *batchStartGate) insertNormalWaiterLocked(waiter *batchStartWaiter) {
	if !waiter.ordinary {
		g.normalWaiters = append(g.normalWaiters, waiter)
		return
	}
	index := len(g.normalWaiters)
	for i, candidate := range g.normalWaiters {
		if !candidate.ordinary {
			index = i
			break
		}
	}
	g.normalWaiters = append(g.normalWaiters, nil)
	copy(g.normalWaiters[index+1:], g.normalWaiters[index:])
	g.normalWaiters[index] = waiter
}

func waitForStartGate(ctx context.Context, wake <-chan struct{}, wait time.Duration) error {
	if wait <= 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
			return nil
		}
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-wake:
		return nil
	case <-timer.C:
		return nil
	}
}

func (g *batchStartGate) currentTime() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

func (g *batchStartGate) hasOrdinaryWaiterLocked() bool {
	for _, waiter := range g.normalWaiters {
		if waiter.ordinary {
			return true
		}
	}
	return false
}

func (g *batchStartGate) refreshAwaitingWaitersLocked(now time.Time) {
	for index := 0; index < len(g.priorityWaiters); {
		waiter := g.priorityWaiters[index]
		if !waiter.awaiting || awaitedRowMayUsePriority(
			waiter.lastChance,
			waiter.ordinaryStartsAtChance,
			g.ordinaryStarts,
			g.hasOrdinaryWaiterLocked(),
			now,
		) {
			index++
			continue
		}
		g.priorityWaiters = append(g.priorityWaiters[:index], g.priorityWaiters[index+1:]...)
		waiter.priority = false
		g.insertNormalWaiterLocked(waiter)
	}
	for index := 0; index < len(g.normalWaiters); {
		waiter := g.normalWaiters[index]
		if !waiter.awaiting || !awaitedRowMayUsePriority(
			waiter.lastChance,
			waiter.ordinaryStartsAtChance,
			g.ordinaryStarts,
			g.hasOrdinaryWaiterLocked(),
			now,
		) {
			index++
			continue
		}
		g.normalWaiters = append(g.normalWaiters[:index], g.normalWaiters[index+1:]...)
		waiter.priority = true
		g.insertPriorityWaiterLocked(waiter)
	}
}

func (g *batchStartGate) canAcquireLocked(waiter *batchStartWaiter, now time.Time) bool {
	if g.parallel > 0 && g.active >= g.parallel {
		return false
	}
	if g.delay > 0 && now.Before(g.nextAllowedStart) {
		return false
	}
	if len(g.priorityWaiters) > 0 {
		return g.priorityWaiters[0] == waiter
	}
	if len(g.normalWaiters) > 0 {
		return g.normalWaiters[0] == waiter
	}
	return true
}

func (g *batchStartGate) isQueuedLocked(waiter *batchStartWaiter) bool {
	for _, candidate := range g.priorityWaiters {
		if candidate == waiter {
			return true
		}
	}
	for _, candidate := range g.normalWaiters {
		if candidate == waiter {
			return true
		}
	}
	return false
}

func (g *batchStartGate) removeWaiterLocked(waiter *batchStartWaiter) {
	for list := range [][]*batchStartWaiter{g.priorityWaiters, g.normalWaiters} {
		var waiters []*batchStartWaiter
		if list == 0 {
			waiters = g.priorityWaiters
		} else {
			waiters = g.normalWaiters
		}
		for index, candidate := range waiters {
			if candidate != waiter {
				continue
			}
			waiters = append(waiters[:index], waiters[index+1:]...)
			if list == 0 {
				g.priorityWaiters = waiters
			} else {
				g.normalWaiters = waiters
			}
			return
		}
	}
}

func (g *batchStartGate) cancelWaiter(waiter *batchStartWaiter) {
	g.mu.Lock()
	if g.isQueuedLocked(waiter) {
		g.removeWaiterLocked(waiter)
		g.refreshAwaitingWaitersLocked(g.currentTime())
		g.signalLocked()
	}
	g.mu.Unlock()
}

func (g *batchStartGate) signalLocked() {
	close(g.wake)
	g.wake = make(chan struct{})
}

func waitForAwaitPoll(ctx context.Context, interval time.Duration) error {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (g *batchStartGate) Release() { g.release(true) }

func (g *batchStartGate) ReleaseWithoutDelay() { g.release(false) }

func (g *batchStartGate) release(applyDelay bool) {
	g.mu.Lock()
	if g.parallel <= 0 {
		if applyDelay && g.delay > 0 {
			next := time.Now().Add(g.delay)
			if next.After(g.nextAllowedStart) {
				g.nextAllowedStart = next
			}
		}
		g.signalLocked()
		g.mu.Unlock()
		return
	}
	if applyDelay && g.delay > 0 {
		next := time.Now().Add(g.delay)
		if next.After(g.nextAllowedStart) {
			g.nextAllowedStart = next
		}
	}
	g.active--
	g.signalLocked()
	g.mu.Unlock()
}
