package web

import (
	"context"
	"testing"
	"time"
)

// Every failover attempt of one request must inherit the request's deadline,
// otherwise a fully throttled pool costs N x ChatTimeoutSeconds of tail latency.
func TestFailoverContextSharesRequestDeadline(t *testing.T) {
	s := &Server{settings: &settingsStore{v: runtimeSettings{ChatTimeoutSeconds: 60}}}

	parent, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()

	ctx2, cancel2 := s.failoverContext(parent)
	defer cancel2()

	parentDeadline, ok := parent.Deadline()
	if !ok {
		t.Fatal("parent context must carry a deadline")
	}
	attemptDeadline, ok := ctx2.Deadline()
	if !ok {
		t.Fatal("failover context must carry a deadline")
	}
	if !attemptDeadline.Equal(parentDeadline) {
		t.Fatalf("failover attempt deadline %v must not exceed the request deadline %v", attemptDeadline, parentDeadline)
	}

	// A second attempt cannot buy extra time either.
	ctx3, cancel3 := s.failoverContext(parent)
	defer cancel3()
	if d, _ := ctx3.Deadline(); !d.Equal(parentDeadline) {
		t.Fatalf("second attempt deadline %v must equal the request deadline %v", d, parentDeadline)
	}
}

// A single attempt with a healthy parent budget still gets the full
// per-account chat timeout.
func TestFailoverContextKeepsPerAttemptTimeout(t *testing.T) {
	s := &Server{settings: &settingsStore{v: runtimeSettings{ChatTimeoutSeconds: 60}}}

	start := time.Now()
	ctx2, cancel2 := s.failoverContext(context.Background())
	defer cancel2()

	d, ok := ctx2.Deadline()
	if !ok {
		t.Fatal("failover context must carry a deadline")
	}
	if got := d.Sub(start); got < 55*time.Second || got > 65*time.Second {
		t.Fatalf("per-attempt timeout = %v, want about 60s", got)
	}
}

// Once the shared deadline expires, further attempts are cancelled immediately
// and the parent cancellation still propagates.
func TestFailoverContextCancelsWithParent(t *testing.T) {
	s := &Server{settings: &settingsStore{v: runtimeSettings{ChatTimeoutSeconds: 60}}}

	parent, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	ctx2, cancel2 := s.failoverContext(parent)
	defer cancel2()

	select {
	case <-ctx2.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("failover attempt must be cancelled when the request deadline expires")
	}
	if ctx2.Err() == nil {
		t.Fatal("cancelled failover attempt must report an error")
	}
}
