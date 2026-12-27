package lifecycle

import (
	"context"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/example/autostream-encoder-recorder/internal/archive"
)

func (m Manager) uploaderForJob(job PackageJob) archive.ArchiveUploader {
	if m.UploaderForJob != nil {
		return m.UploaderForJob(job)
	}
	if job.DryRun || job.ArchiveConfig.AuthMode == "" {
		return nil
	}
	cfg := googleDriveConfigFromArchiveConfig(job.ArchiveConfig)
	return archive.RetryUploader{
		Inner:  archive.GoogleDriveAPIUploader{Config: cfg},
		Policy: archive.RetryPolicy{MaxAttempts: 5, BaseDelay: 2 * time.Second},
	}
}

func googleDriveConfigFromArchiveConfig(cfg ArchiveConfig) archive.GoogleDriveConfig {
	return archive.GoogleDriveConfig{
		AuthMode:      cfg.AuthMode,
		FolderID:      cfg.FolderID,
		SharedDrive:   cfg.SharedDrive,
		SharedDriveID: cfg.SharedDriveID,
		ClientID:      cfg.ClientID,
		ClientSecret:  cfg.ClientSecret,
		RefreshToken:  cfg.RefreshToken,
	}
}

func uploadArchiveFiles(ctx context.Context, uploader archive.ArchiveUploader, streamName, streamID string, startedAtJST time.Time, files []archive.File, metadataPath string, metadata *Metadata) (archive.UploadResult, error) {
	outcome, err := uploadArchiveFilesDetailed(ctx, uploader, streamName, streamID, startedAtJST, files, metadataPath, metadata)
	return outcome.result, err
}

type archivePackageUpload struct {
	data, metadata, result           archive.UploadResult
	dataSucceeded, metadataSucceeded bool
}

func uploadArchiveFilesDetailed(ctx context.Context, uploader archive.ArchiveUploader, streamName, streamID string, startedAtJST time.Time, files []archive.File, metadataPath string, metadata *Metadata) (archivePackageUpload, error) {
	var outcome archivePackageUpload
	if uploader == nil {
		uploader = archive.DryRunUploader{}
	}
	metadataFile := archive.File{LocalPath: metadataPath, DrivePath: "metadata.json"}
	dataFiles := make([]archive.File, 0, len(files))
	for _, file := range files {
		if file.DrivePath == "metadata.json" {
			metadataFile = file
			continue
		}
		dataFiles = append(dataFiles, file)
	}

	upload := archive.UploadResult{FileIDs: map[string]string{}}
	if len(dataFiles) > 0 {
		var err error
		upload, err = uploader.Upload(ctx, streamName, streamID, startedAtJST, dataFiles)
		// Retain invocation-local acknowledged results without publishing
		// them as completed data, metadata or a catalog Receipt.
		outcome.data = upload
		if err != nil {
			outcome.result = upload
			return outcome, err
		}
		// A nil error is not itself a complete response. Keep the raw
		// observation separate if its scope or identities are inconsistent.
		if err := validateUploadResult(upload, dataFiles); err != nil {
			return outcome, err
		}
		outcome.result = upload
		outcome.dataSucceeded = true
	}
	metadata.Upload = upload
	if err := writeJSON(metadataPath, *metadata); err != nil {
		return outcome, err
	}
	if info, err := safeRegularFileInfo(metadataFile.LocalPath); err == nil {
		metadataFile.SizeBytes = info.Size()
	}
	metadataUpload, err := uploader.Upload(ctx, streamName, streamID, startedAtJST, []archive.File{metadataFile})
	outcome.metadata = metadataUpload
	if err != nil {
		return outcome, err
	}
	if err := validateUploadResult(metadataUpload, []archive.File{metadataFile}); err != nil {
		return outcome, err
	}
	if len(dataFiles) > 0 {
		if upload.FolderID != metadataUpload.FolderID || upload.DryRun != metadataUpload.DryRun {
			return outcome, errors.New("archive data and metadata upload folder or dry-run identities differ")
		}
		// Real data and metadata must identify different objects even
		// within the same folder. Repeated synthetic dry-run IDs remain
		// compatible and cannot be treated as real provider proof.
		if !upload.DryRun {
			for _, id := range upload.FileIDs {
				if id == metadataUpload.FileIDs[metadataFile.DrivePath] {
					return outcome, errors.New("archive metadata upload response reuses a data object identity")
				}
			}
		}
	}
	outcome.metadataSucceeded = true
	// Merge mutates the primary map; retain individual copies for diagnostics.
	primary := upload
	primary.FileIDs = maps.Clone(upload.FileIDs)
	merged := mergeUploadResults(primary, metadataUpload)
	outcome.result = merged
	metadata.Upload = merged
	if err := writeJSON(metadataPath, *metadata); err != nil {
		return outcome, err
	}
	return outcome, nil
}

// validateUploadResult confirms the response covers precisely this invocation's
// requested path set. It does not establish an immutable cross-invocation
// Effect, authoritative provider Receipt or catalog acknowledgement.
func validateUploadResult(result archive.UploadResult, files []archive.File) error {
	if len(result.FileIDs) != len(files) || strings.TrimSpace(result.FolderID) == "" {
		return errors.New("archive upload response has incomplete file set or folder identity")
	}
	paths := make(map[string]bool, len(files))
	identities := make(map[string]bool, len(files))
	for _, file := range files {
		id, exists := result.FileIDs[file.DrivePath]
		if !exists || strings.TrimSpace(id) == "" || paths[file.DrivePath] {
			return errors.New("archive upload response has missing or conflicting requested path")
		}
		paths[file.DrivePath] = true
		if !result.DryRun && (identities[id] || id == result.FolderID) {
			return errors.New("archive upload response reuses a file or folder object identity")
		}
		identities[id] = true
	}
	return nil
}

func mergeUploadResults(primary, metadata archive.UploadResult) archive.UploadResult {
	merged := primary
	if merged.FileIDs == nil {
		merged.FileIDs = map[string]string{}
	}
	if merged.FolderID == "" {
		merged.FolderID = metadata.FolderID
	}
	merged.DryRun = primary.DryRun || metadata.DryRun
	if metadata.Attempts > merged.Attempts {
		merged.Attempts = metadata.Attempts
	}
	for drivePath, fileID := range metadata.FileIDs {
		merged.FileIDs[drivePath] = fileID
	}
	return merged
}

func collectArchiveFiles(layout archive.Layout, cfg ArchiveConfig) ([]archive.File, error) {
	candidates := []struct {
		local    string
		drive    string
		required bool
	}{
		{layout.FinalMP4(), archiveUploadFileName(cfg, "final.mp4"), true},
		{layout.FinalCaptions(), "captions.vtt", false},
		{layout.FinalTranscript(), "transcript.json", false},
		{layout.FinalMetadata(), "metadata.json", false},
		{layout.FinalLogs(), "logs.jsonl", false},
	}
	files := make([]archive.File, 0, len(candidates))
	for _, candidate := range candidates {
		info, err := safeRegularFileInfo(candidate.local)
		if err != nil {
			if candidate.required {
				return nil, err
			}
			continue
		}
		files = append(files, archive.File{LocalPath: candidate.local, DrivePath: candidate.drive, SizeBytes: info.Size()})
	}
	return files, nil
}

func archiveUploadFileName(cfg ArchiveConfig, fallback string) string {
	value := strings.TrimSpace(cfg.ArchiveFileName)
	if value == "" {
		value = fallback
	}
	value = strings.ReplaceAll(value, "/", "_")
	value = strings.ReplaceAll(value, "\\", "_")
	value = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '_'
		}
		return r
	}, value)
	value = strings.Trim(value, " .")
	if value == "" {
		value = fallback
	}
	if !strings.HasSuffix(strings.ToLower(value), ".mp4") {
		value += ".mp4"
	}
	return value
}
