package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/ekilie/ekilied/internals/models"
)

// Acceptance test for ekilie/ekilied#37: Stop must return within the graceful
// window even when a worker ignores cancellation, and must still write the
// disconnected presence state.
func TestStopWithTimeoutReturnsWhenWorkerHangs(t *testing.T) {
	db := openIdentityDB(t)
	seedIdentity(t, db, "agt_stop")

	ctx, cancel := context.WithCancel(context.Background())
	e := &Ekilied{ctx: ctx, cancel: cancel, db: db}

	blocked := make(chan struct{})
	e.wg.Go(func() { <-blocked })
	defer close(blocked)

	started := time.Now()
	e.StopWithTimeout(100 * time.Millisecond)
	elapsed := time.Since(started)
	if elapsed > 2*time.Second {
		t.Fatalf("StopWithTimeout took %s, want about 100ms", elapsed)
	}

	var ident models.Identity
	if err := db.First(&ident).Error; err != nil {
		t.Fatalf("load identity: %v", err)
	}
	if ident.Connected {
		t.Fatal("presence still reports connected after Stop")
	}
}

func TestStopWithTimeoutWaitsForResponsiveWorkers(t *testing.T) {
	db := openIdentityDB(t)
	seedIdentity(t, db, "agt_stop_clean")

	ctx, cancel := context.WithCancel(context.Background())
	e := &Ekilied{ctx: ctx, cancel: cancel, db: db}
	e.wg.Go(func() { <-ctx.Done() })

	started := time.Now()
	e.StopWithTimeout(2 * time.Second)
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("StopWithTimeout waited %s for a responsive worker", elapsed)
	}

	var ident models.Identity
	if err := db.First(&ident).Error; err != nil {
		t.Fatalf("load identity: %v", err)
	}
	if ident.Connected {
		t.Fatal("presence still reports connected after Stop")
	}
}
