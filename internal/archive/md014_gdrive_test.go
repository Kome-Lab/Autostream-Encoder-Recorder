package archive

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/api/drive/v3"
	"google.golang.org/api/option"
)

// All SDK requests terminate in this in-process synthetic transport. It
// never uses a socket, resolver, account, OAuth endpoint or real Drive.
type md014Transport func(*http.Request) (*http.Response, error)

func (f md014Transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func md014Response(r *http.Request, body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}
}

func TestMD014DriveBatchTransport(t *testing.T) {
	for _, name := range []string{"normal", "second-ack-lost", "second-unsent", "wrong-update-id"} {
		t.Run(name, func(t *testing.T) {
			d := t.TempDir()
			files := []File{{LocalPath: filepath.Join(d, "a.mp4"), DrivePath: "a.mp4"}, {LocalPath: filepath.Join(d, "b.json"), DrivePath: "b.json"}, {LocalPath: filepath.Join(d, "c.vtt"), DrivePath: "c.vtt"}}
			for i, f := range files {
				if name == "second-unsent" && i == 1 {
					continue
				}
				if err := os.WriteFile(f.LocalPath, []byte("synthetic"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			folderReads, fileReads, mutations, calls, sleeps := 0, 0, 0, 0, 0
			svc, err := drive.NewService(context.Background(), option.WithEndpoint("https://md014-fixture.invalid/"), option.WithHTTPClient(&http.Client{Transport: md014Transport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "md014-fixture.invalid" {
					t.Fatal("unexpected transport destination")
				}
				switch r.Method {
				case http.MethodGet:
					q := r.URL.Query().Get("q")
					if strings.Contains(q, "mimeType = 'application/vnd.google-apps.folder'") {
						folderReads++
						if folderReads == 1 {
							return md014Response(r, "{\"files\":[{\"id\":\"stream-folder\"}]}"), nil
						}
						if folderReads == 2 {
							return md014Response(r, "{\"files\":[{\"id\":\"run-folder\"}]}"), nil
						}
						t.Fatal("folder lookup replay")
					}
					fileReads++
					if name == "wrong-update-id" && fileReads == 2 {
						return md014Response(r, "{\"files\":[{\"id\":\"expected-b\"}]}"), nil
					}
					return md014Response(r, "{\"files\":[]}"), nil
				case http.MethodPost, http.MethodPatch:
					mutations++
					if r.Body != nil {
						if _, err := io.Copy(io.Discard, r.Body); err != nil {
							t.Fatal(err)
						}
					}
					if mutations == 1 {
						return md014Response(r, "{\"id\":\"confirmed-a\"}"), nil
					}
					if name == "second-ack-lost" && mutations == 2 {
						// Mutation observed at provider; the truncated response
						// makes the object identity unavailable to the caller.
						return md014Response(r, "{\"id\":"), nil
					}
					if name == "wrong-update-id" && mutations == 2 {
						if r.Method != http.MethodPatch || !strings.Contains(r.URL.Path, "expected-b") {
							t.Fatal("wrong update target")
						}
						return md014Response(r, "{\"id\":\"not-selected-b\"}"), nil
					}
					if mutations == 2 {
						return md014Response(r, "{\"id\":\"confirmed-b\"}"), nil
					}
					if mutations == 3 {
						return md014Response(r, "{\"id\":\"confirmed-c\"}"), nil
					}
					t.Fatal("unexpected file mutation")
				}
				return nil, errors.New("unexpected method")
			})}))
			if err != nil {
				t.Fatal(err)
			}
			driveUploader := GoogleDriveAPIUploader{Config: GoogleDriveConfig{FolderID: "root-folder"}}
			u := RetryUploader{Inner: md014UploadFunc(func(ctx context.Context, stream, id string, started time.Time, files []File) (UploadResult, error) {
				calls++
				return driveUploader.uploadWithDriveService(ctx, svc, stream, id, started, files)
			}), Policy: RetryPolicy{MaxAttempts: 3, Sleep: func(context.Context, time.Duration) error { sleeps++; return nil }}}
			got, err := u.Upload(context.Background(), "stream", "run", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), files)
			if calls != 1 || sleeps != 0 || got.Attempts != 1 || got.FolderID != "run-folder" || folderReads != 2 || got.FileIDs["a.mp4"] != "confirmed-a" {
				t.Fatal("lost first acknowledgement or retried invocation")
			}
			if name == "normal" {
				if err != nil || mutations != 3 || fileReads != 3 || !reflect.DeepEqual(got.FileIDs, map[string]string{"a.mp4": "confirmed-a", "b.json": "confirmed-b", "c.vtt": "confirmed-c"}) {
					t.Fatalf("expected 3 confirmed files; mutations=%d", mutations)
				}
				return
			}
			var stopped fileBatchError
			if !errors.As(err, &stopped) || len(got.FileIDs) != 1 {
				t.Fatal("partial or unknown result erased")
			}
			if name == "second-unsent" {
				if mutations != 1 || fileReads != 1 || stopped.unknownPath != "" || !reflect.DeepEqual(stopped.unsentPaths, []string{"b.json", "c.vtt"}) {
					t.Fatal("unsent local rejection was misclassified")
				}
			} else {
				if mutations != 2 || fileReads != 2 || stopped.unknownPath != "b.json" || !reflect.DeepEqual(stopped.unsentPaths, []string{"c.vtt"}) {
					t.Fatal("ack loss or wrong identity was not held")
				}
			}
		})
	}
}
