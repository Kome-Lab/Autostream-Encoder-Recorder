package lifecycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/example/autostream-encoder-recorder/internal/archive"
	"github.com/example/autostream-encoder-recorder/internal/ffmpeg"
)

func TestCleanupExpiredLocalArchivesPreservesMigratedRunlessData(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 7, 9, 12, 0, 0, 0, time.UTC)
	oldDir := writeFinalArchiveForTest(t, root, "stream-old", now.Add(-45*24*time.Hour))
	recentDir := writeFinalArchiveForTest(t, root, "stream-recent", now.Add(-10*24*time.Hour))
	currentDir := writeFinalArchiveForTest(t, root, "stream-current", now.Add(-90*24*time.Hour))

	if err := cleanupExpiredLocalArchives(root, "stream-current", "", 30, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(oldDir); err != nil {
		t.Fatalf("expected migrated runless archive to remain: %v", err)
	}
	if _, err := os.Stat(recentDir); err != nil {
		t.Fatalf("expected recent archive to remain: %v", err)
	}
	if _, err := os.Stat(currentDir); err != nil {
		t.Fatalf("expected current archive to remain: %v", err)
	}
}

func TestCleanupExpiredLocalArchivesPreservesOldRunWithoutAuthority(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
	writeRun := func(runID string, modifiedAt time.Time) archive.Layout {
		t.Helper()
		layout, err := archive.NewRunLayout(root, "stream-current", runID)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(layout.FinalDir(), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(layout.FinalMP4(), []byte("mp4"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(layout.FinalMP4(), modifiedAt, modifiedAt); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(layout.FinalDir(), modifiedAt, modifiedAt); err != nil {
			t.Fatal(err)
		}
		return layout
	}
	oldRun := writeRun("run-old", now.Add(-45*24*time.Hour))
	currentRun := writeRun("run-current", now.Add(-90*24*time.Hour))
	if err := cleanupExpiredLocalArchives(root, "stream-current", "run-current", 30, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(oldRun.FinalDir()); err != nil {
		t.Fatalf("expired prior run should be preserved, err=%v", err)
	}
	if _, err := os.Stat(currentRun.FinalDir()); err != nil {
		t.Fatalf("current run should remain: %v", err)
	}
}

func TestPackageRetentionStageIsolation(t *testing.T) {
	for _, name := range []string{"post-upload-scan-error", "metadata-failed", "positive", "catalog-unconfirmed", "new-hold", "wrong-run", "wrong-edition", "wrong-target", "wrong-attempt", "incomplete-set", "missing-local-target", "local-target-changed", "unknown", "path-substitution"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			oldLayout, err := archive.NewRunLayout(root, "stream-old", "run-old")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(oldLayout.FinalDir(), 0o750); err != nil {
				t.Fatal(err)
			}
			oldTime := time.Now().Add(-72 * time.Hour)
			if err := os.Chtimes(oldLayout.FinalDir(), oldTime, oldTime); err != nil {
				t.Fatal(err)
			}
			layout, err := archive.NewRunLayout(root, "stream-01", "run-01")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(layout.TmpDir(), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(layout.FinalDir(), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(layout.FinalMKV(), []byte("mkv"), 0o640); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(layout.TmpLogs(), []byte("{}\n"), 0o640); err != nil {
				t.Fatal(err)
			}
			operationErr := errors.New("synthetic stage failure")
			u := &retentionFixtureUploader{}
			if name == "metadata-failed" {
				u.metadataErr = operationErr
			}
			reads := 0
			reader := func(_ context.Context, stream, run string) (archiveRetentionEvidence, error) {
				reads++
				if stream != "stream-old" || run != "run-old" {
					t.Fatal("read outside the observed old run")
				}
				e := archiveRetentionEvidence{identity: archiveRetentionIdentity{stream, run, "edition-1", "target-1"}, revision: "owner-1", protectedSetRevision: "protected-set-1", attempt: "attempt-1", protectedSetComplete: true, explicitlyUnprotected: true, reasonsKnown: true, saved: true, catalogRegistered: true}
				switch name {
				case "post-upload-scan-error":
					return e, operationErr
				case "catalog-unconfirmed":
					e.catalogRegistered = false
				case "new-hold":
					e.hold = reads == 2
				case "wrong-run":
					e.identity.runID = "same-name-other-run"
				case "wrong-edition":
					e.identity.edition = "wrong-edition"
				case "wrong-target":
					e.identity.target = "wrong-target"
				case "wrong-attempt":
					e.attempt = "wrong-attempt"
				case "incomplete-set":
					e.protectedSetComplete = false
				case "unknown":
					e = archiveRetentionEvidence{}
				case "path-substitution":
					if reads == 1 {
						dir := oldLayout.FinalDir()
						if err := os.Rename(dir, dir+"-moved"); err != nil {
							t.Fatal(err)
						}
						if err := os.Mkdir(dir, 0o750); err != nil {
							t.Fatal(err)
						}
					}
				}
				return e, nil
			}
			localReads := 0
			var fixed archiveRetentionLocalTarget = func(_ context.Context, stream, run string) (archiveRetentionIdentity, string, error) {
				localReads++
				target := archiveRetentionIdentity{stream, run, "edition-1", "target-1"}
				if name == "local-target-changed" && localReads == 2 {
					target.edition = "edition-changed"
				}
				return target, "attempt-1", nil
			}
			if name == "missing-local-target" {
				fixed = nil
			}
			manager := Manager{ArchiveRoot: root, FFmpegBin: "ffmpeg", Runner: &ffmpeg.DryRunRunner{}, Uploader: u, retentionTarget: fixed, retentionEvidence: reader}
			result, err := manager.Package(context.Background(), PackageJob{StreamID: "stream-01", ArchiveRunID: "run-01", Name: "Morning Stream", StartedAt: time.Date(2026, 6, 11, 1, 2, 3, 0, time.UTC), ArchiveConfig: ArchiveConfig{RetentionDays: 1}})
			if u.dataCalls != 1 || u.metadataCalls != 1 || !result.packageUpload.dataSucceeded || result.packageUpload.data.FileIDs["final.mp4"] == "" {
				t.Fatalf("wrong upload result or invocation counts: %d/%d", u.dataCalls, u.metadataCalls)
			}
			if name == "metadata-failed" {
				if !errors.Is(err, operationErr) || result.packageUpload.metadataSucceeded || reads != 0 {
					t.Fatal("metadata error or partial result lost")
				}
			} else {
				if !result.packageUpload.metadataSucceeded || result.Metadata.Upload.FileIDs["metadata.json"] == "" {
					t.Fatal("successful upload was lost")
				}
				if name == "post-upload-scan-error" || name == "path-substitution" {
					if err == nil || ErrorPhase(err) != "retention" || !errors.Is(err, result.retentionScanErr) {
						t.Fatal("typed retention failure was lost")
					}
				} else if err != nil {
					t.Fatal(err)
				}
			}
			switch name {
			case "post-upload-scan-error":
				if !errors.Is(result.retentionScanErr, operationErr) {
					t.Fatal("original retention error lost")
				}
			case "path-substitution":
				if result.retentionScanErr == nil {
					t.Fatal("replacement path not rejected")
				}
			case "positive":
				if len(result.retentionCandidates) != 1 {
					t.Fatal("exact known archive not selected")
				}
			}
			if name != "positive" && len(result.retentionCandidates) != 0 {
				t.Fatal("unexpected candidate")
			}
			if name == "missing-local-target" && reads != 0 {
				t.Fatal("Owner queried without local identity")
			}
			if _, err := os.Stat(oldLayout.FinalDir()); err != nil {
				t.Fatalf("expected package retention cleanup to preserve expired archive, err=%v", err)
			}
			if _, err := os.Stat(layout.FinalDir()); err != nil {
				t.Fatalf("expected current package archive to remain: %v", err)
			}
		})
	}
}

type retentionFixtureUploader struct {
	dataCalls, metadataCalls int
	metadataErr              error
}

func (u *retentionFixtureUploader) Upload(_ context.Context, _, _ string, _ time.Time, files []archive.File) (archive.UploadResult, error) {
	if len(files) == 1 && files[0].DrivePath == "metadata.json" {
		u.metadataCalls++
		if u.metadataErr != nil {
			return archive.UploadResult{}, u.metadataErr
		}
		return archive.UploadResult{FolderID: "fixture-folder", FileIDs: map[string]string{"metadata.json": "fake-metadata"}}, nil
	}
	u.dataCalls++
	result := archive.UploadResult{FolderID: "fixture-folder", FileIDs: map[string]string{}}
	for _, file := range files {
		result.FileIDs[file.DrivePath] = "fake-data-" + file.DrivePath
	}
	return result, nil
}

func TestSelectArchiveRetentionCandidate(t *testing.T) {
	target := archiveRetentionIdentity{"stream-A", "run-A", "edition-A", "target-A"}
	valid := archiveRetentionEvidence{identity: target, revision: "rev-1", protectedSetRevision: "set-1", attempt: "attempt-1", protectedSetComplete: true, explicitlyUnprotected: true, reasonsKnown: true, saved: true, catalogRegistered: true}
	if !selectArchiveRetentionCandidate(true, target, valid, valid) {
		t.Fatal("eligible unprotected archive must be an advisory candidate")
	}
	if selectArchiveRetentionCandidate(false, target, valid, valid) {
		t.Fatal("unexpired archive qualified")
	}
	for name, change := range map[string]func(*archiveRetentionEvidence){
		"hold":                  func(e *archiveRetentionEvidence) { e.hold = true },
		"pin":                   func(e *archiveRetentionEvidence) { e.pinned = true },
		"reservation":           func(e *archiveRetentionEvidence) { e.reserved = true },
		"mandatory-pending":     func(e *archiveRetentionEvidence) { e.mandatoryPending = true },
		"package":               func(e *archiveRetentionEvidence) { e.packageInProgress = true },
		"upload":                func(e *archiveRetentionEvidence) { e.uploadInProgress = true },
		"save-not-confirmed":    func(e *archiveRetentionEvidence) { e.saved = false },
		"catalog-not-confirmed": func(e *archiveRetentionEvidence) { e.catalogRegistered = false },
		"reasons-missing":       func(e *archiveRetentionEvidence) { e.reasonsKnown = false },
		"revision-missing":      func(e *archiveRetentionEvidence) { e.revision = "" },
		"same-name-new-run":     func(e *archiveRetentionEvidence) { e.identity.runID = "run-new" },
		"edition-replaced":      func(e *archiveRetentionEvidence) { e.identity.edition = "edition-new" },
		"target-replaced":       func(e *archiveRetentionEvidence) { e.identity.target = "target-new" },
	} {
		t.Run(name, func(t *testing.T) {
			e := valid
			change(&e)
			if selectArchiveRetentionCandidate(true, target, e, e) || selectArchiveRetentionCandidate(true, target, valid, e) {
				t.Fatal("protected, unknown or conflicting archive qualified")
			}
		})
	}
	t.Run("delayed-cleanup", func(t *testing.T) {
		current := valid
		current.revision = "rev-2"
		if selectArchiveRetentionCandidate(true, target, valid, current) {
			t.Fatal("old observation survived a revision change")
		}
	})
	t.Run("age-alone", func(t *testing.T) {
		if selectArchiveRetentionCandidate(true, target, archiveRetentionEvidence{}, archiveRetentionEvidence{}) {
			t.Fatal("age alone qualified archive")
		}
	})
}

func TestValidateArchiveRetentionDirReadOnly(t *testing.T) {
	root := filepath.Join(t.TempDir(), "archive")
	present := filepath.Join(root, "final", "run-present")
	vanished := filepath.Join(root, "final", "run-vanished")
	missingRoot := filepath.Join(root, "never-created")
	if err := os.MkdirAll(present, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(vanished, 0o750); err != nil {
		t.Fatal(err)
	}
	// Rename an empty synthetic fixture to model disappearance before validation.
	if err := os.Rename(vanished, vanished+"-elsewhere"); err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(present, "recording.synthetic")
	const payload = "unchanged"
	if err := os.WriteFile(artifact, []byte(payload), 0o640); err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2026, 1, 3, 4, 5, 6, 0, time.UTC)
	for _, path := range []string{artifact, present, filepath.Dir(present), root} {
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{present, root} {
		if err := validateArchiveRetentionDir(root, path); err != nil {
			t.Fatal(err)
		}
	}
	if err := validateArchiveRetentionDir(root, vanished); !os.IsNotExist(err) {
		t.Fatalf("vanished directory: %v", err)
	}
	if err := validateArchiveRetentionDir(missingRoot, filepath.Join(missingRoot, "final")); !os.IsNotExist(err) {
		t.Fatalf("missing root: %v", err)
	}
	for _, path := range []string{vanished, missingRoot} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("unexpected recreation: %v", err)
		}
	}
	for _, path := range []string{artifact, filepath.Join(root, "..", "outside")} {
		if err := validateArchiveRetentionDir(root, path); err == nil {
			t.Fatal("invalid directory accepted")
		}
	}
	for _, path := range []string{artifact, present, filepath.Dir(present), root} {
		info, err := os.Lstat(path)
		if err != nil || !info.ModTime().Equal(stamp) {
			t.Fatalf("mtime or existence changed: %v", err)
		}
	}
	if b, err := os.ReadFile(artifact); err != nil || string(b) != payload {
		t.Fatalf("fixture bytes changed: %v", err)
	}
}

func TestValidateArchiveRetentionDirRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(root, "linked-dir")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Skipf("symlink fixture not available: %v", err)
	}
	if err := validateArchiveRetentionDir(root, link); err == nil {
		t.Fatal("linked directory accepted")
	}
}
