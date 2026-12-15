package master

import (
	"context"
	"sync"
	"time"
)

// queue is the controller's work queue of keys (Box names). A key waiting
// to be processed is held once however often it is added; a key is never
// handed to two workers at once (added while being processed, it is
// handed out again after Done); keys come out in the order they were added.
type queue struct {
	mu         sync.Mutex
	cond       *sync.Cond
	order      []string        // waiting keys, oldest first
	waiting    map[string]bool // keys in order
	processing map[string]bool
	again      map[string]bool // added while processing: re-queue on Done
	timers     map[string]*time.Timer
	failures   map[string]int
	closed     bool
}

func newQueue() *queue {
	q := &queue{waiting: map[string]bool{}, processing: map[string]bool{}, again: map[string]bool{},
		timers: map[string]*time.Timer{}, failures: map[string]int{}}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// Add queues key now. A pending delayed add of key is dropped: it is due.
func (q *queue) Add(key string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if t := q.timers[key]; t != nil {
		t.Stop()
		delete(q.timers, key)
	}
	q.addLocked(key)
}

func (q *queue) addLocked(key string) {
	switch {
	case q.closed || q.waiting[key]:
	case q.processing[key]:
		q.again[key] = true
	default:
		q.waiting[key] = true
		q.order = append(q.order, key)
		q.cond.Signal()
	}
}

// AddAfter queues key after d, unless it is queued (or due) sooner.
func (q *queue) AddAfter(key string, d time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.waiting[key] || q.timers[key] != nil {
		return
	}
	q.timers[key] = time.AfterFunc(d, func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		delete(q.timers, key)
		q.addLocked(key)
	})
}

// Get waits for a key and marks it processing; ok is false once the queue
// is closed.
func (q *queue) Get() (key string, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.order) == 0 && !q.closed {
		q.cond.Wait()
	}
	if q.closed {
		return "", false
	}
	key, q.order = q.order[0], q.order[1:]
	delete(q.waiting, key)
	q.processing[key] = true
	return key, true
}

// Done ends the processing of key; one added meanwhile is queued again.
func (q *queue) Done(key string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.processing, key)
	if q.again[key] {
		delete(q.again, key)
		q.addLocked(key)
	}
}

// Backoff is how long to wait before retrying key after its latest
// failure: doubling from base up to limit.
func (q *queue) Backoff(key string, base, limit time.Duration) time.Duration {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := q.failures[key]
	q.failures[key] = n + 1
	d := base
	for i := 0; i < n && d < limit; i++ {
		d *= 2
	}
	return min(d, limit)
}

// Forget clears key's failure count.
func (q *queue) Forget(key string) {
	q.mu.Lock()
	delete(q.failures, key)
	q.mu.Unlock()
}

// Len is the number of keys waiting.
func (q *queue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.order)
}

// Close wakes every Get with ok=false and drops delayed adds.
func (q *queue) Close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	for k, t := range q.timers {
		t.Stop()
		delete(q.timers, k)
	}
	q.cond.Broadcast()
}

// runWorkers processes keys with n goroutines until ctx ends.
func (q *queue) runWorkers(ctx context.Context, n int, process func(key string)) {
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				key, ok := q.Get()
				if !ok {
					return
				}
				process(key)
				q.Done(key)
			}
		}()
	}
	<-ctx.Done()
	q.Close()
	wg.Wait()
}
