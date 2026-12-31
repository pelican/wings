// Package work keeps track of everything that would be lost if Wings stopped now,
// so that Wings only restarts by itself while nothing is running.
package work

import "sync"

var (
	mu         sync.Mutex
	requests   int
	background int
	stopped    bool
)

// Begin marks work in the background as running until done is called, which may be
// called more than once. It returns false when Wings is about to restart and the
// work must not start.
//
// Call it before the request that asked for the work has been answered. It can't be
// refused then, because Stop fails while a request is being handled.
func Begin() (done func(), ok bool) {
	return begin(&background)
}

// BeginRequest is Begin for the time it takes to handle a request.
func BeginRequest() (done func(), ok bool) {
	return begin(&requests)
}

func begin(count *int) (func(), bool) {
	mu.Lock()
	defer mu.Unlock()
	if stopped {
		return func() {}, false
	}
	*count++
	return sync.OnceFunc(func() {
		mu.Lock()
		defer mu.Unlock()
		*count--
	}), true
}

// Go runs f in the background as work. It returns false, without running it, when
// Wings is about to restart.
func Go(f func()) bool {
	done, ok := Begin()
	if !ok {
		return false
	}
	go func() {
		defer done()
		f()
	}()
	return true
}

// InBackground reports whether work is running in the background.
func InBackground() bool {
	mu.Lock()
	defer mu.Unlock()
	return background > 0
}

// Stop refuses new work from now on. It does nothing and returns false while
// anything is running.
func Stop() bool {
	mu.Lock()
	defer mu.Unlock()
	if requests > 0 || background > 0 {
		return false
	}
	stopped = true
	return true
}

// Resume accepts new work again after Stop.
func Resume() {
	mu.Lock()
	defer mu.Unlock()
	stopped = false
}
