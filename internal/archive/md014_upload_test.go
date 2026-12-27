package archive

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"
)

type md014UploadFunc func(context.Context, string, string, time.Time, []File) (UploadResult, error)

func (f md014UploadFunc) Upload(ctx context.Context, name, id string, started time.Time, files []File) (UploadResult, error) {
	return f(ctx, name, id, started, files)
}

func TestMD014RetryPartialNoReplay(t *testing.T) {
	lost := errors.New("synthetic response lost")
	calls, sleeps := 0, 0
	u := RetryUploader{Inner: md014UploadFunc(func(context.Context, string, string, time.Time, []File) (UploadResult, error) {
		calls++
		return UploadResult{FolderID: "folder-A", FileIDs: map[string]string{"first.mp4": "confirmed-first"}}, lost
	}), Policy: RetryPolicy{MaxAttempts: 3, Sleep: func(context.Context, time.Duration) error { sleeps++; return nil }}}
	got, err := u.Upload(context.Background(), "stream", "run", time.Time{}, []File{{DrivePath: "first.mp4"}, {DrivePath: "second.mp4"}})
	if !errors.Is(err, lost) || calls != 1 || sleeps != 0 || got.Attempts != 1 || got.FolderID != "folder-A" || got.FileIDs["first.mp4"] != "confirmed-first" {
		t.Fatalf("partial result lost or replay: calls=%d sleeps=%d attempts=%d", calls, sleeps, got.Attempts)
	}
}

func TestMD014BatchObservations(t *testing.T) {
	files := []File{{DrivePath: "a.mp4"}, {DrivePath: "b.json"}, {DrivePath: "c.vtt"}}
	failure := errors.New("synthetic failure")
	for _, tc := range []struct {
		name    string
		at      int
		mode    string
		calls   int
		known   map[string]string
		unknown string
		unsent  []string
	}{
		{"normal", -1, "", 3, map[string]string{"a.mp4": "id-0", "b.json": "id-1", "c.vtt": "id-2"}, "", nil},
		{"second-ack-lost", 1, "unknown", 2, map[string]string{"a.mp4": "id-0"}, "b.json", []string{"c.vtt"}},
		{"first-ack-lost", 0, "unknown", 1, map[string]string{}, "a.mp4", []string{"b.json", "c.vtt"}},
		{"second-not-dispatched", 1, "unsent", 2, map[string]string{"a.mp4": "id-0"}, "", []string{"b.json", "c.vtt"}},
		{"duplicate-response-id", 1, "duplicate", 2, map[string]string{"a.mp4": "id-0"}, "b.json", []string{"c.vtt"}},
		{"missing-response-id", 1, "empty", 2, map[string]string{"a.mp4": "id-0"}, "b.json", []string{"c.vtt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			got, err := uploadFilesInFolder(context.Background(), "folder-A", files, func(_ context.Context, file File) (string, error) {
				i := calls
				calls++
				if file.DrivePath != files[i].DrivePath {
					t.Fatal("changed dispatch order")
				}
				if i == tc.at {
					switch tc.mode {
					case "unknown":
						return "unconfirmed-id", failure
					case "unsent":
						return "", uploadNotDispatchedError{err: failure}
					case "duplicate":
						return "id-0", nil
					case "empty":
						return "", nil
					}
				}
				return fmt.Sprintf("id-%d", i), nil
			})
			if calls != tc.calls || got.FolderID != "folder-A" || !reflect.DeepEqual(got.FileIDs, tc.known) {
				t.Fatalf("unexpected dispatch/result: calls=%d count=%d", calls, len(got.FileIDs))
			}
			if tc.at < 0 {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var stopped fileBatchError
			if !errors.As(err, &stopped) || stopped.unknownPath != tc.unknown || !reflect.DeepEqual(stopped.unsentPaths, tc.unsent) {
				t.Fatal("unknown/unsent boundary did not match the invocation")
			}
		})
	}
}

func TestMD014RejectsCollidingNamesBeforeDispatch(t *testing.T) {
	files := []File{{DrivePath: "a/same.mp4"}, {DrivePath: "b/same.mp4"}}
	calls := 0
	got, err := uploadFilesInFolder(context.Background(), "folder-A", files, func(context.Context, File) (string, error) { calls++; return "wrong", nil })
	var stopped fileBatchError
	if calls != 0 || len(got.FileIDs) != 0 || !errors.As(err, &stopped) || stopped.unknownPath != "" || !reflect.DeepEqual(stopped.unsentPaths, []string{"a/same.mp4", "b/same.mp4"}) {
		t.Fatal("colliding target reached dispatch")
	}
}

func TestMD014CancelStopsRemainingFiles(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	files := []File{{DrivePath: "a"}, {DrivePath: "b"}, {DrivePath: "c"}}
	calls := 0
	got, err := uploadFilesInFolder(ctx, "folder-A", files, func(context.Context, File) (string, error) { calls++; cancel(); return "id-a", nil })
	var stopped fileBatchError
	if calls != 1 || got.FileIDs["a"] != "id-a" || len(got.FileIDs) != 1 || !errors.Is(err, context.Canceled) || !errors.As(err, &stopped) || stopped.unknownPath != "" || !reflect.DeepEqual(stopped.unsentPaths, []string{"b", "c"}) {
		t.Fatal("cancel erased known result or dispatched remaining files")
	}
}

func TestMD014RetryRequiresProvenUnsent(t *testing.T) {
	cause := errors.New("synthetic transient")
	for _, tc := range []struct {
		name     string
		result   UploadResult
		err      error
		attempts int
	}{
		{"empty-unknown", UploadResult{}, cause, 1},
		{"folder-unknown", UploadResult{FolderID: "folder"}, cause, 1},
		{"unsent-transient", UploadResult{}, uploadNotDispatchedError{err: cause, retryable: true}, 3},
		{"unsent-nontransient", UploadResult{}, uploadNotDispatchedError{err: cause}, 1},
		{"claimed-unsent-with-folder", UploadResult{FolderID: "folder"}, uploadNotDispatchedError{err: cause, retryable: true}, 1},
		{"claimed-unsent-with-id", UploadResult{FileIDs: map[string]string{"a": "id-a"}}, uploadNotDispatchedError{err: cause, retryable: true}, 1},
		{"batch-unsent-is-not-whole-effect-proof", UploadResult{}, fileBatchError{err: uploadNotDispatchedError{err: cause, retryable: true}}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, sleeps := 0, 0
			u := RetryUploader{Inner: md014UploadFunc(func(context.Context, string, string, time.Time, []File) (UploadResult, error) {
				calls++
				return tc.result, tc.err
			}), Policy: RetryPolicy{MaxAttempts: 3, Sleep: func(context.Context, time.Duration) error { sleeps++; return nil }}}
			got, err := u.Upload(context.Background(), "stream", "run", time.Time{}, nil)
			if !errors.Is(err, cause) || calls != tc.attempts || sleeps != tc.attempts-1 || got.Attempts != tc.attempts || got.FolderID != tc.result.FolderID || !reflect.DeepEqual(got.FileIDs, tc.result.FileIDs) {
				t.Fatalf("incorrect retry boundary: calls=%d sleeps=%d attempts=%d", calls, sleeps, got.Attempts)
			}
		})
	}
}
