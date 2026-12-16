package client_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/kitex/client"
	kt "github.com/cloudwego/kitex/internal/mocks/thrift"
	"github.com/cloudwego/kitex/pkg/kerrors"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/server"
)

func TestReviewFinishAfterParentExpiresInPrepare(t *testing.T) {
	setFineGrainedTimeoutCodes(t, true)
	addr, server := startUnaryServer(t, &unaryHooks{})
	var prepared, finished atomic.Int32
	var parent context.Context
	hook := &unaryHooks{prepareOnCaller: true, prepare: func(ctx context.Context, c *remote.UnaryCall) error {
		prepared.Add(1)
		<-parent.Done()
		return nil
	}, finish: func(ctx context.Context, c *remote.UnaryCall) error {
		finished.Add(1)
		return nil
	}}
	cli := unaryClient(t, addr, hook)
	var cancel context.CancelFunc
	parent, cancel = context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	_, err := cli.EchoPingPong(parent, &kt.Request{Message: "edge"})
	t.Logf("prepare=%d finish=%d server_calls=%d err=%v", prepared.Load(), finished.Load(), server.calls.Load(), err)
	// The parent deadline (80 ms) is a business deadline before the 1 s
	// RPC budget, so the caller sees the fine-grained 124 instead of a raw
	// context error.
	if !errors.Is(err, kerrors.ErrTimeoutByBusiness) || prepared.Load() != 1 || finished.Load() != 1 || server.calls.Load() != 0 {
		t.Error("prepared attempt must finish exactly once")
	}
}

func TestReviewLateReplyFinishOutcome(t *testing.T) {
	setFineGrainedTimeoutCodes(t, true)
	addr, _ := startUnaryServer(t, &unaryHooks{begin: func(context.Context, *remote.UnaryCall) error {
		time.Sleep(240 * time.Millisecond)
		return nil
	}}, server.WithExitWaitTime(500*time.Millisecond))
	var finished atomic.Int32
	var finishErr, finishCtxErr error
	cli := unaryClient(t, addr, &unaryHooks{prepareOnCaller: true, finish: func(ctx context.Context, c *remote.UnaryCall) error {
		finished.Add(1)
		finishErr, finishCtxErr = c.Err, ctx.Err()
		return nil
	}})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := cli.EchoPingPong(ctx, &kt.Request{Message: "late"})
	t.Logf("duration=%v finish=%d finish.c.Err=%v finish.ctx.Err=%v caller=%v", time.Since(started), finished.Load(), finishErr, finishCtxErr, err)
	// The caller gets the fine-grained 124 while the lifecycle still
	// observes the raw attempt context error.
	if !errors.Is(err, kerrors.ErrTimeoutByBusiness) || finished.Load() != 1 || !errors.Is(finishErr, context.DeadlineExceeded) {
		t.Error("caller and finish disagree on attempt outcome")
	}
}

type reviewMarker struct{}
type reviewCtxMeta struct{ read any }

func (*reviewCtxMeta) WriteMeta(ctx context.Context, m remote.Message) (context.Context, error) {
	return context.WithValue(ctx, reviewMarker{}, "from-WriteMeta"), nil
}
func (h *reviewCtxMeta) ReadMeta(ctx context.Context, m remote.Message) (context.Context, error) {
	h.read = ctx.Value(reviewMarker{})
	return ctx, nil
}
func TestReviewPropagateMetaContext(t *testing.T) {
	addr, _ := startUnaryServer(t, &unaryHooks{})
	h := &reviewCtxMeta{}
	var prep, finish any
	cli := unaryClient(t, addr, &unaryHooks{prepareOnCaller: true, prepare: func(ctx context.Context, c *remote.UnaryCall) error {
		prep = ctx.Value(reviewMarker{})
		return nil
	}, finish: func(ctx context.Context, c *remote.UnaryCall) error {
		finish = ctx.Value(reviewMarker{})
		return nil
	}}, client.WithMetaHandler(h))
	_, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "context"})
	t.Logf("marker in prepare=%v finish=%v ReadMeta=%v caller=%v", prep, finish, h.read, err)
	if err != nil || prep != "from-WriteMeta" || finish != prep || h.read != prep {
		t.Error("metadata-derived context lost")
	}
}

func TestReviewPrepareObservesParentCancel(t *testing.T) {
	addr, _ := startUnaryServer(t, &unaryHooks{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var notified bool
	cli := unaryClient(t, addr, &unaryHooks{prepareOnCaller: true, prepare: func(attempt context.Context, c *remote.UnaryCall) error {
		cancel()
		select {
		case <-attempt.Done():
			notified = true
		case <-time.After(150 * time.Millisecond):
		}
		t.Logf("parent canceled, attempt.Err=%v attempt.Done signalled=%v", attempt.Err(), notified)
		return attempt.Err()
	}})
	_, err := cli.EchoPingPong(ctx, &kt.Request{Message: "cancel"})
	if !errors.Is(err, context.Canceled) || !notified {
		t.Errorf("prepare did not observe caller cancellation on Done: %v", err)
	}
}
