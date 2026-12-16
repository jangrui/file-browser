package core_test

import (
	"context"
	"testing"
	"time"

	"filebrowser/internal/core/coretest"
)

func TestStopCancelsWorkersBeforeWaitingInHooks(t *testing.T) {
	a := coretest.New(t)
	finished := make(chan struct{})
	a.OnStart(func(context.Context) error {
		a.Go("wait-for-cancel", func(ctx context.Context) { <-ctx.Done(); close(finished) })
		return nil
	})
	a.OnStop(func(ctx context.Context) error {
		select {
		case <-finished:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := a.Stop(ctx); err != nil {
		t.Fatalf("停止钩子等待未取消的后台任务: %v", err)
	}
}
