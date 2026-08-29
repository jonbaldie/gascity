package acp

import (
	"sync"
	"time"
)

// activityPublishInterval bounds durable activity-stamp write amplification.
// Activity remains exact in memory; the cross-process sidecar trails by at
// most this interval while updates continue.
const activityPublishInterval = 5 * time.Second

// activityPublishRetryInterval keeps a transient sidecar failure from
// suppressing publication for a full activity interval.
const activityPublishRetryInterval = time.Second

// activityPublisher serializes, coalesces, and throttles durable activity
// writes. offer never performs I/O and never waits for the worker.
type activityPublisher struct {
	interval time.Duration
	publish  func(time.Time) error
	onError  func(error)

	mu      sync.Mutex
	latest  time.Time
	pending bool
	stopped bool

	wake     chan struct{}
	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

func newActivityPublisher(
	interval time.Duration,
	lastWrite time.Time,
	publish func(time.Time) error,
	onError func(error),
) *activityPublisher {
	if interval <= 0 {
		interval = activityPublishInterval
	}
	ap := &activityPublisher{
		interval: interval,
		publish:  publish,
		onError:  onError,
		wake:     make(chan struct{}, 1),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	go ap.run(lastWrite)
	return ap
}

// offer records the newest observed timestamp and wakes the publisher without
// waiting for filesystem I/O. Older timestamps are ignored so the durable
// value cannot move backwards even if callers race.
func (ap *activityPublisher) offer(stamp time.Time) {
	ap.mu.Lock()
	if ap.stopped || (!ap.latest.IsZero() && !stamp.After(ap.latest)) {
		ap.mu.Unlock()
		return
	}
	ap.latest = stamp
	ap.pending = true
	ap.mu.Unlock()

	select {
	case ap.wake <- struct{}{}:
	default:
	}
}

// close stops the worker and waits until no publication can still be in
// flight. Stop uses this before removing sidecars, preventing a late write
// from recreating activity metadata for a removed session.
func (ap *activityPublisher) close() {
	ap.stopOnce.Do(func() {
		ap.mu.Lock()
		ap.stopped = true
		ap.mu.Unlock()
		close(ap.stop)
	})
	<-ap.done
}

func (ap *activityPublisher) run(lastWrite time.Time) {
	defer close(ap.done)

	retrying := false
	var retryAt time.Time
	reportedFailure := false
	for {
		switch ap.waitForWork(reportedFailure) {
		case publisherWake:
			continue
		case publisherStop:
			return
		}

		switch ap.waitForThrottle(lastWrite, retryAt, retrying, reportedFailure) {
		case publisherWake:
			continue
		case publisherStop:
			return
		}

		// Re-snapshot after the throttle wait so a burst becomes one write of
		// the newest timestamp rather than one write of the first timestamp.
		stamp, ok := ap.pendingStamp()
		if !ok {
			continue
		}
		lastWrite, retrying, retryAt, reportedFailure = ap.publishPending(
			stamp, lastWrite, retrying, retryAt, reportedFailure,
		)
	}
}

type publisherWaitResult uint8

const (
	publisherReady publisherWaitResult = iota
	publisherWake
	publisherStop
)

func (ap *activityPublisher) waitForWork(reportedFailure bool) publisherWaitResult {
	if _, ok := ap.pendingStamp(); ok {
		return publisherReady
	}
	select {
	case <-ap.wake:
		return publisherWake
	case <-ap.stop:
		ap.flushOnStop(reportedFailure)
		return publisherStop
	}
}

func (ap *activityPublisher) waitForThrottle(lastWrite, retryAt time.Time, retrying, reportedFailure bool) publisherWaitResult {
	delay := time.Until(lastWrite.Add(ap.interval))
	if retrying {
		delay = time.Until(retryAt)
	}
	if delay <= 0 {
		return publisherReady
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return publisherReady
	case <-ap.wake:
		return publisherWake
	case <-ap.stop:
		ap.flushOnStop(reportedFailure)
		return publisherStop
	}
}

func (ap *activityPublisher) publishPending(stamp, lastWrite time.Time, retrying bool, retryAt time.Time, reportedFailure bool) (time.Time, bool, time.Time, bool) {
	if err := ap.publish(stamp); err != nil {
		if !reportedFailure && ap.onError != nil {
			ap.onError(err)
			reportedFailure = true
		}
		retrying = true
		retryDelay := activityPublishRetryInterval
		if ap.interval < retryDelay {
			retryDelay = ap.interval
		}
		return lastWrite, retrying, time.Now().Add(retryDelay), reportedFailure
	}
	ap.markPublished(stamp)
	return time.Now(), false, retryAt, false
}

// flushOnStop makes one final best-effort attempt for a coalesced update that
// was still inside the throttle or retry window. close waits for this attempt,
// so no write can recreate metadata after lifecycle cleanup proceeds.
func (ap *activityPublisher) flushOnStop(failureAlreadyReported bool) {
	ap.mu.Lock()
	stamp, pending := ap.latest, ap.pending
	ap.mu.Unlock()
	if !pending {
		return
	}
	if err := ap.publish(stamp); err != nil {
		if !failureAlreadyReported && ap.onError != nil {
			ap.onError(err)
		}
		return
	}
	ap.markPublished(stamp)
}

func (ap *activityPublisher) pendingStamp() (time.Time, bool) {
	ap.mu.Lock()
	defer ap.mu.Unlock()
	if ap.stopped {
		return time.Time{}, false
	}
	return ap.latest, ap.pending
}

func (ap *activityPublisher) markPublished(stamp time.Time) {
	ap.mu.Lock()
	if !ap.latest.After(stamp) {
		ap.pending = false
	}
	ap.mu.Unlock()
}

// newActivityPublisherMethodAnchor keeps lifecycle methods whose callers live
// in conn.go visible to the file-scoped unused-code analysis.
func newActivityPublisherMethodAnchor() {
	var ap *activityPublisher
	_ = ap.offer
	_ = ap.close
}
