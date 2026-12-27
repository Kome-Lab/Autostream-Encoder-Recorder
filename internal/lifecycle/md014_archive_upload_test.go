package lifecycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/example/autostream-encoder-recorder/internal/archive"
	"github.com/example/autostream-encoder-recorder/internal/ffmpeg"
)

type md014PackageUploader struct {
	mode  string
	calls int
	err   error
}

func (u *md014PackageUploader) Upload(_ context.Context, _, _ string, _ time.Time, files []archive.File) (archive.UploadResult, error) {
	u.calls++
	result := archive.UploadResult{FolderID: "fixture-run-folder", FileIDs: map[string]string{}}
	if u.calls == 1 {
		if len(files) < 2 {
			return result, errors.New("test fixture requires multiple data files")
		}
		for _, f := range files {
			if f.DrivePath == "metadata.json" {
				return result, errors.New("metadata sent before data")
			}
			result.FileIDs[f.DrivePath] = "ack-" + f.DrivePath
			if u.mode == "partial" {
				return result, u.err
			}
		}
		if u.mode == "empty-data-id" {
			result.FileIDs[files[0].DrivePath] = ""
		}
		return result, nil
	}
	if len(files) != 1 || files[0].DrivePath != "metadata.json" {
		return result, errors.New("unexpected metadata fixture")
	}
	result.FileIDs["metadata.json"] = "ack-metadata"
	switch u.mode {
	case "wrong-folder":
		result.FolderID = "unrelated-folder"
	case "metadata-unknown":
		return result, u.err
	case "metadata-duplicate-id":
		result.FileIDs["metadata.json"] = "ack-final.mp4"
	}
	return result, nil
}

func TestMD014PackageUploadHandoff(t *testing.T) {
	for _, mode := range []string{"partial", "wrong-folder", "metadata-unknown", "empty-data-id", "metadata-duplicate-id"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			layout, err := archive.NewRunLayout(root, "stream-01", "run-01")
			if err != nil {
				t.Fatal(err)
			}
			old, err := archive.NewRunLayout(root, "stream-old", "run-old")
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range []string{layout.TmpDir(), layout.FinalDir(), old.FinalDir()} {
				if err := os.MkdirAll(d, 0750); err != nil {
					t.Fatal(err)
				}
			}
			for path, body := range map[string]string{layout.FinalMKV(): "mkv", layout.TmpLogs(): "{}\n", filepath.Join(old.FinalDir(), "saved-original.bin"): "preserve"} {
				if err := os.WriteFile(path, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			oldTime := time.Now().Add(-72 * time.Hour)
			if err := os.Chtimes(old.FinalDir(), oldTime, oldTime); err != nil {
				t.Fatal(err)
			}
			ackLost := errors.New("synthetic ACK lost")
			u := &md014PackageUploader{mode: mode, err: ackLost}
			sleeps, reads := 0, 0
			manager := Manager{ArchiveRoot: root, Runner: &ffmpeg.DryRunRunner{}, Uploader: archive.RetryUploader{Inner: u, Policy: archive.RetryPolicy{MaxAttempts: 3, Sleep: func(context.Context, time.Duration) error { sleeps++; return nil }}}, retentionTarget: func(context.Context, string, string) (archiveRetentionIdentity, string, error) {
				reads++
				return archiveRetentionIdentity{}, "", errors.New("unexpected retention read")
			}}
			got, err := manager.Package(context.Background(), PackageJob{StreamID: "stream-01", ArchiveRunID: "run-01", Name: "fixture", StartedAt: time.Now(), ArchiveConfig: ArchiveConfig{RetentionDays: 1}})
			if err == nil || ErrorPhase(err) != "upload" || reads != 0 || sleeps != 0 || got.packageUpload.metadataSucceeded || len(got.retentionCandidates) != 0 {
				t.Fatal("partial upload incorrectly completed or reached retention")
			}
			if body, err := os.ReadFile(filepath.Join(old.FinalDir(), "saved-original.bin")); err != nil || string(body) != "preserve" {
				t.Fatal("retention did not preserve original")
			}
			if _, err := os.Stat(layout.FinalMP4()); err != nil {
				t.Fatal("lost local finalized recording")
			}
			if mode == "partial" {
				if !errors.Is(err, ackLost) || u.calls != 1 || got.packageUpload.dataSucceeded || got.packageUpload.data.FileIDs["final.mp4"] != "ack-final.mp4" || got.packageUpload.result.FileIDs["final.mp4"] != "ack-final.mp4" || got.Metadata.Upload.UploadedFileCount() != 0 {
					t.Fatal("partial data result or false complete state")
				}
				if _, err := os.Stat(layout.FinalMetadata()); !os.IsNotExist(err) {
					t.Fatal("metadata written despite incomplete data")
				}
			} else if mode == "empty-data-id" {
				if u.calls != 1 || got.packageUpload.dataSucceeded || got.packageUpload.data.FileIDs["final.mp4"] != "" || got.packageUpload.result.UploadedFileCount() != 0 || got.Metadata.Upload.UploadedFileCount() != 0 {
					t.Fatal("invalid data response promoted or metadata dispatched")
				}
				if _, err := os.Stat(layout.FinalMetadata()); !os.IsNotExist(err) {
					t.Fatal("metadata written despite malformed data")
				}
			} else {
				expectedMetadataID := "ack-metadata"
				if mode == "metadata-duplicate-id" {
					expectedMetadataID = "ack-final.mp4"
				}
				if u.calls != 2 || !got.packageUpload.dataSucceeded || got.packageUpload.data.FileIDs["final.mp4"] != "ack-final.mp4" || got.packageUpload.metadata.FileIDs["metadata.json"] != expectedMetadataID || got.packageUpload.result.HasFileFingerprint("metadata.json") || got.Metadata.Upload.HasFileFingerprint("metadata.json") {
					t.Fatal("metadata result was lost or promoted to completion")
				}
				if mode == "metadata-unknown" && !errors.Is(err, ackLost) {
					t.Fatal("metadata original error lost")
				}
			}
		})
	}
}

type md014ResultFixture struct {
	data, metadata archive.UploadResult
	calls          int
}

func (u *md014ResultFixture) Upload(context.Context, string, string, time.Time, []archive.File) (archive.UploadResult, error) {
	u.calls++
	if u.calls == 1 {
		return u.data, nil
	}
	return u.metadata, nil
}

func TestMD014UploadResultValidation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		badStage string
	}{
		{"normal", ""},
		{"dry-run-repeated-synthetic-id", ""},
		{"data-empty-map", "data"},
		{"data-missing-path", "data"},
		{"data-wrong-path", "data"},
		{"data-extra-path", "data"},
		{"data-empty-id", "data"},
		{"data-duplicate-id", "data"},
		{"data-folder-id-as-file", "data"},
		{"data-missing-folder", "data"},
		{"metadata-empty-map", "metadata"},
		{"metadata-empty-id", "metadata"},
		{"metadata-wrong-path", "metadata"},
		{"metadata-extra-path", "metadata"},
		{"metadata-data-object-id", "metadata"},
		{"metadata-folder-id-as-file", "metadata"},
		{"metadata-wrong-folder", "metadata"},
		{"metadata-missing-folder", "metadata"},
		{"dry-run-mode-mismatch", "metadata"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &md014ResultFixture{
				data:     archive.UploadResult{FolderID: "run-folder", FileIDs: map[string]string{"a.mp4": "id-a", "b.vtt": "id-b"}},
				metadata: archive.UploadResult{FolderID: "run-folder", FileIDs: map[string]string{"metadata.json": "id-metadata"}},
			}
			switch tc.name {
			case "dry-run-repeated-synthetic-id":
				u.data.DryRun = true
				u.metadata.DryRun = true
				u.data.FileIDs["a.mp4"] = "synthetic"
				u.data.FileIDs["b.vtt"] = "synthetic"
				u.metadata.FileIDs["metadata.json"] = "synthetic"
			case "data-empty-map":
				u.data.FileIDs = nil
			case "data-missing-path":
				delete(u.data.FileIDs, "b.vtt")
			case "data-wrong-path":
				delete(u.data.FileIDs, "b.vtt")
				u.data.FileIDs["other.vtt"] = "id-b"
			case "data-extra-path":
				u.data.FileIDs["extra"] = "id-extra"
			case "data-empty-id":
				u.data.FileIDs["b.vtt"] = ""
			case "data-duplicate-id":
				u.data.FileIDs["b.vtt"] = "id-a"
			case "data-folder-id-as-file":
				u.data.FileIDs["b.vtt"] = "run-folder"
			case "data-missing-folder":
				u.data.FolderID = ""
			case "metadata-empty-map":
				u.metadata.FileIDs = nil
			case "metadata-empty-id":
				u.metadata.FileIDs["metadata.json"] = ""
			case "metadata-wrong-path":
				u.metadata.FileIDs = map[string]string{"other.json": "id-metadata"}
			case "metadata-extra-path":
				u.metadata.FileIDs["extra"] = "id-extra"
			case "metadata-data-object-id":
				u.metadata.FileIDs["metadata.json"] = "id-a"
			case "metadata-folder-id-as-file":
				u.metadata.FileIDs["metadata.json"] = "run-folder"
			case "metadata-wrong-folder":
				u.metadata.FolderID = "other-folder"
			case "metadata-missing-folder":
				u.metadata.FolderID = ""
			case "dry-run-mode-mismatch":
				u.metadata.DryRun = true
			}
			path := filepath.Join(t.TempDir(), "metadata.json")
			m := &Metadata{}
			got, err := uploadArchiveFilesDetailed(context.Background(), u, "fixture", "stream", time.Time{}, []archive.File{{DrivePath: "a.mp4"}, {DrivePath: "b.vtt"}}, path, m)
			if !reflect.DeepEqual(got.data, u.data) {
				t.Fatal("raw data observation was lost")
			}
			switch tc.badStage {
			case "":
				if err != nil || u.calls != 2 || !got.dataSucceeded || !got.metadataSucceeded || got.result.UploadedFileCount() != 3 || !reflect.DeepEqual(got.metadata, u.metadata) || got.result.DryRun != u.data.DryRun || !m.Upload.HasFileFingerprint("metadata.json") {
					t.Fatal("normal or synthetic response rejected")
				}
			case "data":
				if err == nil || u.calls != 1 || got.dataSucceeded || got.metadataSucceeded || got.result.UploadedFileCount() != 0 || m.Upload.UploadedFileCount() != 0 {
					t.Fatal("malformed data promoted or metadata dispatched")
				}
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatal("metadata written before complete data")
				}
			case "metadata":
				if err == nil || u.calls != 2 || !got.dataSucceeded || got.metadataSucceeded || !reflect.DeepEqual(got.result, u.data) || !reflect.DeepEqual(got.metadata, u.metadata) || m.Upload.HasFileFingerprint("metadata.json") {
					t.Fatal("malformed metadata promoted or valid data lost")
				}
			}
		})
	}
}
