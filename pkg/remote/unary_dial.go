package remote

import (
	"context"
	"net"
	"time"
)

// BoundConnectTimeout limits the pool lookup to the remaining RPC and parent
// budgets. A pool miss may take time, so DialTimeout clips the timeout again.
func (c *UnaryCall) BoundConnectTimeout(timeout time.Duration) (time.Duration, error) {
	if _, ok := c.Lifecycle.(UnaryConnectRetrier); !ok || c.Attempt == nil {
		return timeout, nil
	}
	if err := c.Attempt.Err(); err != nil {
		return 0, err
	}
	deadline, _ := c.Attempt.Deadline()
	return remainingConnectTimeout(deadline, timeout)
}

func remainingConnectTimeout(deadline time.Time, timeout time.Duration) (time.Duration, error) {
	if !deadline.IsZero() {
		left := time.Until(deadline)
		if left <= 0 {
			return 0, context.DeadlineExceeded
		}
		if timeout <= 0 || left < timeout {
			timeout = left
		}
	}
	return timeout, nil
}

func dialUnary(attempt *AttemptContext, d Dialer, network, address string, timeout time.Duration) (net.Conn, error) {
	if err := attempt.Err(); err != nil {
		return nil, err
	}
	deadline, _ := attempt.Deadline()
	done := attempt.Done()
	if done == nil {
		return dialBefore(deadline, d, network, address, timeout)
	}

	// Legacy DialTimeout has no cancellation argument. Only a pool miss
	// needs a worker. Never capture a pooled call, message or RPCInfo here:
	// the caller may have returned before the dialer observes its timeout.
	type result struct {
		conn       net.Conn
		err        error
		panicValue any
	}
	ch := make(chan result)
	go func() {
		select {
		case <-done:
			return
		default:
		}
		var r result
		defer func() {
			r.panicValue = recover()
			// The unbuffered handoff transfers ownership exactly once.
			select {
			case ch <- r:
			case <-done:
				// netpoll can return a typed nil *TCPConnection on
				// error. Only successful dials transfer a live socket.
				if r.err == nil && r.conn != nil {
					_ = r.conn.Close()
				}
			}
		}()
		r.conn, r.err = dialBefore(deadline, d, network, address, timeout)
	}()
	select {
	case <-done:
		return nil, attempt.Err()
	case r := <-ch:
		if r.panicValue != nil {
			panic(r.panicValue)
		}
		return r.conn, r.err
	}
}

func dialBefore(deadline time.Time, d Dialer, network, address string, timeout time.Duration) (net.Conn, error) {
	timeout, err := remainingConnectTimeout(deadline, timeout)
	if err != nil {
		return nil, err
	}
	return d.DialTimeout(network, address, timeout)
}
