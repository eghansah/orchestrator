package systemservices

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestStopPersistsAcrossReconciliationAndRestart(t *testing.T) {
	dir := t.TempDir()
	c, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	starts, stops := 0, 0
	c.Register("ingressd", func(context.Context) error { starts++; return nil }, func(context.Context) error { stops++; return nil })
	ctx := context.Background()
	if err := c.Reconcile(ctx, "ingressd"); err != nil {
		t.Fatal(err)
	}
	if err := c.Stop(ctx, "ingressd"); err != nil {
		t.Fatal(err)
	}
	if err := c.Reconcile(ctx, "ingressd"); err != nil {
		t.Fatal(err)
	}
	if starts != 1 || stops != 2 {
		t.Fatalf("starts=%d stops=%d", starts, stops)
	}
	restored, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	restored.Register("ingressd", func(context.Context) error { starts++; return nil }, func(context.Context) error { stops++; return nil })
	if err := restored.Reconcile(ctx, "ingressd"); err != nil {
		t.Fatal(err)
	}
	if restored.Enabled("ingressd") || starts != 1 {
		t.Fatal("daemon restart forgot explicit Stop")
	}
	if err := restored.Start(ctx, "ingressd"); err != nil {
		t.Fatal(err)
	}
	if starts != 2 || !restored.Enabled("ingressd") {
		t.Fatal("explicit Start did not resume service")
	}
}

func TestFailedStopRemainsStoppedAndRetriesCleanup(t *testing.T) {
	c, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	starts, attempts := 0, 0
	c.Register("ingressd", func(context.Context) error { starts++; return nil }, func(context.Context) error {
		attempts++
		if attempts == 1 {
			return errors.New("cleanup failed")
		}
		return nil
	})
	if err := c.Stop(context.Background(), "ingressd"); err == nil {
		t.Fatal("stop failure hidden")
	}
	if c.Enabled("ingressd") {
		t.Fatal("failed cleanup enabled recovery")
	}
	if err := c.Reconcile(context.Background(), "ingressd"); err != nil {
		t.Fatal(err)
	}
	if starts != 0 || attempts != 2 {
		t.Fatalf("starts=%d cleanup attempts=%d", starts, attempts)
	}
}

func TestStopWaitsForInFlightStartAndWins(t *testing.T) {
	c, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	running := false
	c.Register("ingressd", func(context.Context) error { close(entered); <-release; running = true; return nil }, func(context.Context) error { running = false; return nil })
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := c.Start(context.Background(), "ingressd"); err != nil {
			t.Error(err)
		}
	}()
	<-entered
	go func() {
		defer wg.Done()
		if err := c.Stop(context.Background(), "ingressd"); err != nil {
			t.Error(err)
		}
	}()
	close(release)
	wg.Wait()
	if running || c.Enabled("ingressd") {
		t.Fatal("automatic start raced past explicit Stop")
	}
}

func TestPersistenceFailureDoesNotChangeRuntimeOrDesiredState(t *testing.T) {
	dir := t.TempDir()
	c, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	called := false
	c.Register("ingressd", func(context.Context) error { return nil }, func(context.Context) error { called = true; return nil })
	if err := os.WriteFile(filepath.Join(dir, "system"), []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := c.Stop(context.Background(), "ingressd"); err == nil {
		t.Fatal("persistence failure ignored")
	}
	if called || !c.Enabled("ingressd") {
		t.Fatal("runtime or desired state changed without persisting")
	}
}

func TestSuspendRestoresOnlyRunningServicesAndKeepsDesiredState(t *testing.T) {
	dir := t.TempDir()
	c, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	for _, name := range []string{"ingressd", "meshrouterd"} {
		c.Register(name, func(context.Context) error { events = append(events, "start "+name); return nil },
			func(context.Context) error { events = append(events, "stop "+name); return nil })
	}
	ctx := context.Background()
	if err := c.Stop(ctx, "ingressd"); err != nil { // intentional, persisted Stop
		t.Fatal(err)
	}
	events = nil
	if err := c.Suspend(ctx, []string{"meshrouterd", "ingressd"}, func() error { events = append(events, "fn"); return nil }); err != nil {
		t.Fatal(err)
	}
	want := []string{"stop ingressd", "stop meshrouterd", "fn", "start meshrouterd"}
	if len(events) != len(want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("events = %v, want %v", events, want)
		}
	}
	restored, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Enabled("ingressd") || !restored.Enabled("meshrouterd") {
		t.Fatal("Suspend changed persisted desired state")
	}
}

func TestSuspendDoesNotRunFnWhenStopFails(t *testing.T) {
	c, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c.Register("ingressd", func(context.Context) error { return nil }, func(context.Context) error { return errors.New("busy") })
	ran := false
	if err := c.Suspend(context.Background(), []string{"ingressd"}, func() error { ran = true; return nil }); err == nil || ran {
		t.Fatalf("err=%v ran=%v", err, ran)
	}
	// Locks were released: a later reconcile proceeds.
	if err := c.Reconcile(context.Background(), "ingressd"); err != nil {
		t.Fatal(err)
	}
}
