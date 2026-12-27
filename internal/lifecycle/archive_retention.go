package lifecycle

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/example/autostream-encoder-recorder/internal/archive"
)

func cleanupExpiredLocalArchives(rootDir, currentStreamID, currentArchiveRunID string, retentionDays int, now time.Time) error {
	// The existing cleanup callers do not provide authoritative hold evidence.
	// Keep the scan's path safety/error checks but never dispose of a recording.
	return scanArchiveRetentionObservations(rootDir, currentStreamID, currentArchiveRunID, retentionDays, now, nil)
}

func scanArchiveRetentionObservations(rootDir, currentStreamID, currentArchiveRunID string, retentionDays int, now time.Time, collect func(archiveRetentionIdentity, string, bool) error) error {
	if retentionDays <= 0 {
		return nil
	}
	rootAbs, err := filepath.Abs(rootDir)
	if err != nil {
		return err
	}
	finalRoot := filepath.Join(rootAbs, "final")
	if err := validateArchiveRetentionDir(rootAbs, finalRoot); err != nil {
		if os.IsNotExist(err) {
			// No managed archive tree yet: there is nothing to select or create.
			return nil
		}
		return err
	}
	entries, err := os.ReadDir(finalRoot)
	if err != nil {
		return err
	}
	cutoff := now.Add(-time.Duration(retentionDays) * 24 * time.Hour)
	for _, entry := range entries {
		streamID := entry.Name()
		if entry.Type()&os.ModeSymlink != 0 {
			return errors.New("archive stream directory must not be a symlink")
		}
		if !entry.IsDir() {
			continue
		}
		layout, err := archive.NewLayout(rootAbs, streamID)
		if err != nil {
			continue
		}
		finalDir := layout.FinalDir()
		if err := validateArchiveRetentionDir(rootAbs, finalDir); err != nil {
			return err
		}
		runEntries, err := os.ReadDir(finalDir)
		if err != nil {
			return err
		}
		for _, runEntry := range runEntries {
			if runEntry.Type()&os.ModeSymlink != 0 {
				return errors.New("archive run directory must not be a symlink")
			}
			if !runEntry.IsDir() {
				continue
			}
			runID := runEntry.Name()
			runLayout, err := archive.NewRunLayout(rootAbs, streamID, runID)
			if err != nil {
				continue
			}
			if streamID == currentStreamID && (currentArchiveRunID == "" || runID == currentArchiveRunID) {
				continue
			}
			runDir := runLayout.FinalDir()
			if err := validateArchiveRetentionDir(rootAbs, runDir); err != nil {
				return err
			}
			modifiedAt, err := archiveFinalDirLastModified(runDir)
			if err != nil {
				return err
			}
			if collect != nil {
				// Scanning establishes only layout and age, not eligibility.
				if err := collect(archiveRetentionIdentity{streamID: streamID, runID: runID}, runDir, modifiedAt.Before(cutoff)); err != nil {
					return err
				}
			}
		}
		// Runless final/<stream_id> files predate archive_run_id. They are
		// retained as migrated historical data and are no longer owned by the
		// runtime retention path. Only explicit run directories are eligible.
	}
	return nil
}

func validateArchiveRetentionDir(rootAbs, dir string) error {
	rel, err := filepath.Rel(rootAbs, dir)
	if err != nil {
		return err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return errors.New("archive directory must stay under archive root")
	}
	current := rootAbs
	parts := strings.Split(rel, string(os.PathSeparator))
	for i := -1; i < len(parts); i++ {
		if i >= 0 {
			current = filepath.Join(current, parts[i])
		}
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return errors.New("archive retention requires an existing non-symlink directory")
		}
	}
	return nil
}

func archiveFinalDirLastModified(dir string) (time.Time, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return time.Time{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return time.Time{}, errors.New("archive stream directory must not be a symlink")
	}
	if !info.IsDir() {
		return time.Time{}, errors.New("archive stream path must be a directory")
	}
	latest := info.ModTime()
	err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == dir {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("archive artifact path must not be a symlink")
		}
		if info.ModTime().After(latest) {
			latest = info.ModTime()
		}
		return nil
	})
	return latest, err
}

type archiveRetentionIdentity struct {
	streamID, runID, edition, target string
}

// A zero-value or partial observation must never qualify. The revision is
// authoritative for all reasons below; caller-local timestamps are not versions.
type archiveRetentionEvidence struct {
	identity                                               archiveRetentionIdentity
	revision, protectedSetRevision, attempt                string
	protectedSetComplete, explicitlyUnprotected            bool
	reasonsKnown, hold, pinned, reserved, mandatoryPending bool
	packageInProgress, uploadInProgress                    bool
	saved, catalogRegistered                               bool
}

func selectArchiveRetentionCandidate(expired bool, target archiveRetentionIdentity, observed, current archiveRetentionEvidence) bool {
	if !expired || target.streamID == "" || target.runID == "" || target.edition == "" || target.target == "" {
		return false
	}
	if observed != current || current.identity != target || current.revision == "" || current.protectedSetRevision == "" || current.attempt == "" || !current.protectedSetComplete || !current.explicitlyUnprotected || !current.reasonsKnown {
		return false
	}
	return current.saved && current.catalogRegistered &&
		!current.hold && !current.pinned && !current.reserved && !current.mandatoryPending &&
		!current.packageInProgress && !current.uploadInProgress
}

/* Internal fixture/read boundary only. No production authority is registered. */
type archiveRetentionReader func(context.Context, string, string) (archiveRetentionEvidence, error)

// Independent local artifact evidence, never produced by the Owner reader.
// Production does not currently have a verified provider for this boundary.
type archiveRetentionLocalTarget func(context.Context, string, string) (archiveRetentionIdentity, string, error)

func readArchiveRetentionCandidates(ctx context.Context, root, stream, run string, days int, now time.Time, fixed archiveRetentionLocalTarget, read archiveRetentionReader) ([]archiveRetentionIdentity, error) {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	var candidates []archiveRetentionIdentity
	err = scanArchiveRetentionObservations(root, stream, run, days, now, func(target archiveRetentionIdentity, dir string, expired bool) error {
		if !expired || fixed == nil || read == nil {
			return nil
		}
		if err := validateArchiveRetentionDir(rootAbs, dir); err != nil {
			return err
		}
		prior, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		expected, attempt, err := fixed(ctx, target.streamID, target.runID)
		if err != nil {
			return err
		}
		if expected.streamID != target.streamID || expected.runID != target.runID || expected.edition == "" || expected.target == "" || attempt == "" {
			return nil
		}
		observed, err := read(ctx, target.streamID, target.runID)
		if err != nil {
			return err
		}
		current, err := read(ctx, target.streamID, target.runID)
		if err != nil {
			return err
		}
		if err := validateArchiveRetentionDir(rootAbs, dir); err != nil {
			return err
		}
		after, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if !os.SameFile(prior, after) || !prior.ModTime().Equal(after.ModTime()) {
			return errors.New("archive retention observation changed")
		}
		latest, err := archiveFinalDirLastModified(dir)
		if err != nil {
			return err
		}
		latestTarget, latestAttempt, err := fixed(ctx, target.streamID, target.runID)
		if err != nil {
			return err
		}
		if latestTarget != expected || latestAttempt != attempt || current.attempt != attempt || observed.attempt != attempt {
			return nil
		}
		if err := validateArchiveRetentionDir(rootAbs, dir); err != nil {
			return err
		}
		fresh, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if !os.SameFile(prior, fresh) || !prior.ModTime().Equal(fresh.ModTime()) {
			return errors.New("archive retention observation changed")
		}
		if selectArchiveRetentionCandidate(latest.Before(now.Add(-time.Duration(days)*24*time.Hour)), expected, observed, current) {
			candidates = append(candidates, expected)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return candidates, nil
}
