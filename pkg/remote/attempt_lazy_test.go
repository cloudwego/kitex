package remote

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestAttemptContextLazyDone(t *testing.T) {
	a := NewAttemptContext(context.Background(), nil, 0)
	if a.Done() != nil {
		t.Fatal("unexpected Done before Init")
	}
	a.Init()
	a.Init()
	if a.ch != nil {
		t.Fatal("unobserved channel was allocated")
	}
	a.Cancel(context.Canceled)
	a.Cancel(context.DeadlineExceeded)
	if a.Done() != alreadyCanceled || a.Err() != context.Canceled {
		t.Fatal("lost first cancellation")
	}
	select {
	case <-a.Done():
	default:
		t.Fatal("unobserved channel stayed open")
	}
	a.Close()

	b := NewAttemptContext(context.Background(), nil, 0)
	b.Init()
	ch := b.Done()
	if ch == nil || ch == a.Done() || ch != b.Done() {
		t.Fatal("live channel must be stable and private")
	}
	select {
	case <-ch:
		t.Fatal("early close")
	default:
	}
	b.Cancel(context.DeadlineExceeded)
	if ch != b.Done() || b.Err() != context.DeadlineExceeded {
		t.Fatal("private channel changed on cancel")
	}
	select {
	case <-ch:
	default:
		t.Fatal("missed close")
	}
	b.Close()
}

func TestAttemptContextLazyConcurrentObservers(t *testing.T) {
	for n := 0; n < 80; n++ {
		a := NewAttemptContext(context.Background(), nil, 0)
		a.Init()
		var wg sync.WaitGroup
		start := make(chan struct{})
		for j := 0; j < 8; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_ = a.Err()
				ch := a.Done()
				select {
				case <-ch:
					if ch != a.Done() || a.Err() != context.Canceled {
						t.Error("inconsistent cancellation")
					}
				case <-time.After(time.Second):
					t.Error("waiter stranded")
				}
			}()
		}
		close(start)
		a.Cancel(context.Canceled)
		wg.Wait()
		a.Close()
	}
}

func TestAttemptContextLazyUnobservedParent(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	a := NewAttemptContext(parent, nil, 0)
	defer a.Close()
	a.Init()
	ran := make(chan struct{})
	a.SetCancelHook(func() { close(ran) })
	cancel()
	select {
	case <-ran:
	case <-time.After(time.Second):
		t.Fatal("parent hook lost")
	}
	a.ClearCancelHook()
	if a.Done() != alreadyCanceled || a.Err() != context.Canceled {
		t.Fatal("parent failed to cancel child")
	}
}
