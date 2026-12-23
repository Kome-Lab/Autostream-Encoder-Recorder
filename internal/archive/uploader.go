package archive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path"
	"strings"
	"time"
)

type File struct {
	LocalPath string
	DrivePath string
	SizeBytes int64
}

type UploadResult struct {
	DryRun   bool              `json:"dry_run"`
	FolderID string            `json:"-"`
	FileIDs  map[string]string `json:"-"`
	Attempts int               `json:"attempts"`
}

func (r UploadResult) UploadedFileCount() int {
	return len(r.FileIDs)
}

func (r UploadResult) HasFolderFingerprint() bool {
	return r.FolderID != ""
}

func (r UploadResult) HasFileFingerprint(drivePath string) bool {
	return r.FileIDs[drivePath] != ""
}

func (r UploadResult) MarshalJSON() ([]byte, error) {
	type publicUploadResult struct {
		DryRun              bool              `json:"dry_run"`
		FolderIDConfigured  bool              `json:"folder_id_configured,omitempty"`
		FolderIDFingerprint string            `json:"folder_id_fingerprint,omitempty"`
		FileCount           int               `json:"file_count"`
		FileFingerprints    map[string]string `json:"file_fingerprints,omitempty"`
		Attempts            int               `json:"attempts"`
	}
	out := publicUploadResult{
		DryRun:   r.DryRun,
		Attempts: r.Attempts,
	}
	if r.FolderID != "" {
		out.FolderIDConfigured = true
		out.FolderIDFingerprint = secretFingerprint(r.FolderID)
	}
	if len(r.FileIDs) > 0 {
		out.FileCount = len(r.FileIDs)
		out.FileFingerprints = make(map[string]string, len(r.FileIDs))
		for drivePath, fileID := range r.FileIDs {
			if fileID == "" {
				continue
			}
			out.FileFingerprints[drivePath] = secretFingerprint(fileID)
		}
	}
	return json.Marshal(out)
}

type ArchiveUploader interface {
	Upload(ctx context.Context, streamName, streamID string, startedAtJST time.Time, files []File) (UploadResult, error)
}

type DryRunUploader struct{}

func (DryRunUploader) Upload(ctx context.Context, streamName, streamID string, startedAtJST time.Time, files []File) (UploadResult, error) {
	if err := ctx.Err(); err != nil {
		return UploadResult{}, err
	}
	result := UploadResult{DryRun: true, FolderID: "dry-run-folder", FileIDs: map[string]string{}}
	for _, file := range files {
		result.FileIDs[file.DrivePath] = "dry-run-file"
	}
	return result, nil
}

type MockUploader struct{ Err error }

func (m MockUploader) Upload(ctx context.Context, streamName, streamID string, startedAtJST time.Time, files []File) (UploadResult, error) {
	if m.Err != nil {
		return UploadResult{}, m.Err
	}
	if len(files) == 0 {
		return UploadResult{}, errors.New("no files to upload")
	}
	return DryRunUploader{}.Upload(ctx, streamName, streamID, startedAtJST, files)
}

func secretFingerprint(value string) string {
	sum := sha256.Sum256([]byte(value))
	return "sha256:" + hex.EncodeToString(sum[:])[:12]
}

// uploadNotDispatchedError describes only the scope of the call that has not
// entered mutation. It is not durable evidence and cannot authorize another
// logical Effect. Retryable is reserved for a transient, proven-unsent batch.
type uploadNotDispatchedError struct {
	err       error
	retryable bool
}

func (e uploadNotDispatchedError) Error() string { return e.err.Error() }
func (e uploadNotDispatchedError) Unwrap() error { return e.err }

// fileBatchError records invocation-local knowledge. Earlier acknowledged
// file IDs are returned in UploadResult; only subsequent uncalled files (and
// a current file rejected before its mutation call) are known not dispatched.
// The current file is otherwise UNKNOWN, never proof of absence.
type fileBatchError struct {
	err         error
	unknownPath string
	unsentPaths []string
}

func (e fileBatchError) Error() string { return e.err.Error() }
func (e fileBatchError) Unwrap() error { return e.err }

func validateDriveFileSet(files []File) error {
	names := make(map[string]bool, len(files))
	for _, file := range files {
		name := path.Base(file.DrivePath)
		if name == "." || name == "/" || name == ".." || strings.TrimSpace(name) == "" || names[name] {
			return errors.New("archive upload contains an invalid or duplicate drive file name")
		}
		names[name] = true
	}
	return nil
}

// uploadFilesInFolder is one sequential batch in the already selected folder.
// It never resumes or retries an unknown effect and never reuses the result of
// a different invocation. The caller's folder/Effect identity is not proved
// durable by this in-memory result.
func uploadFilesInFolder(ctx context.Context, folderID string, files []File, dispatch func(context.Context, File) (string, error)) (UploadResult, error) {
	result := UploadResult{FolderID: folderID, FileIDs: map[string]string{}}
	if err := validateDriveFileSet(files); err != nil {
		return result, stopFileBatch(files, 0, err, true)
	}
	if folderID == "" {
		return result, stopFileBatch(files, 0, errors.New("archive upload folder ID not established"), true)
	}
	seenIDs := make(map[string]bool, len(files))
	for i, file := range files {
		if err := ctx.Err(); err != nil {
			return result, stopFileBatch(files, i, err, true)
		}
		fileID, err := dispatch(ctx, file)
		if err != nil {
			var notDispatched uploadNotDispatchedError
			return result, stopFileBatch(files, i, err, errors.As(err, &notDispatched))
		}
		if fileID == "" || seenIDs[fileID] {
			return result, stopFileBatch(files, i, errors.New("archive upload response identity unavailable or conflicting"), false)
		}
		seenIDs[fileID] = true
		result.FileIDs[file.DrivePath] = fileID
	}
	return result, nil
}

func stopFileBatch(files []File, index int, err error, currentUnsent bool) fileBatchError {
	failure := fileBatchError{err: err}
	if index < len(files) && !currentUnsent {
		failure.unknownPath = files[index].DrivePath
		index++
	}
	for _, file := range files[index:] {
		failure.unsentPaths = append(failure.unsentPaths, file.DrivePath)
	}
	return failure
}
