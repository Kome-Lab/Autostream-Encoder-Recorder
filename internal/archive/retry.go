package archive

import (
	"context"
	"errors"
	"time"
)

type RetryPolicy struct {
	MaxAttempts int
	BaseDelay   time.Duration
	Sleep       func(context.Context, time.Duration) error
}

type RetryUploader struct {
	Inner  ArchiveUploader
	Policy RetryPolicy
}

func (u RetryUploader) Upload(ctx context.Context, streamName, streamID string, startedAtJST time.Time, files []File) (UploadResult, error) {
	inner := u.Inner
	if inner == nil {
		inner = DryRunUploader{}
	}
	policy := u.Policy
	if policy.MaxAttempts <= 0 {
		policy.MaxAttempts = 1
	}
	if policy.BaseDelay <= 0 {
		policy.BaseDelay = time.Second
	}
	if policy.Sleep == nil {
		policy.Sleep = sleepContext
	}
	for attempt := 1; ; attempt++ {
		result, err := inner.Upload(ctx, streamName, streamID, startedAtJST, files)
		result.Attempts = attempt
		if err == nil {
			return result, nil
		}
		// Error, missing IDs or timeout alone cannot prove that nothing
		// was dispatched. Never repeat a batch with known or unknown effects.
		var unsent uploadNotDispatchedError
		var batchFailure fileBatchError
		if attempt == policy.MaxAttempts || ctx.Err() != nil ||
			result.FolderID != "" || len(result.FileIDs) != 0 ||
			errors.As(err, &batchFailure) || !errors.As(err, &unsent) || !unsent.retryable {
			return result, err
		}
		delay := policy.BaseDelay * time.Duration(1<<(attempt-1))
		if err := policy.Sleep(ctx, delay); err != nil {
			return result, err
		}
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
