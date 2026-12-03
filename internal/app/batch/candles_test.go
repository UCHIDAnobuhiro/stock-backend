package batch

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeCandleCacheReinvalidator struct {
	calls       int
	hasDeadline bool
	err         error
}

func (f *fakeCandleCacheReinvalidator) ReinvalidateAll(ctx context.Context) error {
	f.calls++
	_, f.hasDeadline = ctx.Deadline()
	return f.err
}

// TestReinvalidateCandleCache は二回目のキャッシュ削除が待機後にタイムアウト付きctxで1回呼ばれ、
// 失敗しても panic などで処理を止めないことを検証します。
func TestReinvalidateCandleCache(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
	}{
		{name: "success"},
		{name: "error is logged only", err: errors.New("redis unavailable")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := &fakeCandleCacheReinvalidator{err: tt.err}
			const delay = 20 * time.Millisecond
			start := time.Now()

			reinvalidateCandleCache(f, delay)

			if elapsed := time.Since(start); elapsed < delay {
				t.Errorf("expected to wait at least %v, waited %v", delay, elapsed)
			}
			if f.calls != 1 {
				t.Errorf("expected ReinvalidateAll to be called once, got %d", f.calls)
			}
			if !f.hasDeadline {
				t.Error("expected ctx with deadline")
			}
		})
	}
}
