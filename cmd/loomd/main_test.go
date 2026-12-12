package main

import (
	"context"
	"testing"
	"time"
)

type blocked struct{ scan, work chan struct{} }

func (b blocked) Scan(ctx context.Context) (bool, error) {
	close(b.scan)
	<-ctx.Done()
	return false, ctx.Err()
}
func (b blocked) Work(ctx context.Context) error {
	<-b.scan
	close(b.work)
	<-ctx.Done()
	return ctx.Err()
}
func (b blocked) Reconcile(ctx context.Context) (any, error) { <-ctx.Done(); return nil, ctx.Err() }
func (b blocked) CoverageDue(context.Context) bool           { return false }
func (b blocked) Record(context.Context, string, any, error) {}

func TestIndependentWorkerShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b := blocked{make(chan struct{}), make(chan struct{})}
	done := make(chan struct{})
	go func() { worker(ctx, "live", b); close(done) }()
	select {
	case <-b.work:
		cancel()
	case <-time.After(2 * time.Second):
		t.Fatal("scan blocked work")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker failed to drain")
	}
}
