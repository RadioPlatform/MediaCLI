package upload

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
)

// SyncFile is an audio file found in a synced folder.
type SyncFile struct {
	AbsolutePath string
	// RelativePath is the slash-separated path below the synced folder.
	RelativePath string
	Size         int64
	ModTime      int64
	Hash         string
}

// SyncProblem is a file or folder that could not be read.
type SyncProblem struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

// SyncOptions says where new files go.
type SyncOptions struct {
	StationUUID string
	StationName string
	// Folder is the station folder that mirrors the synced folder; empty is the media root.
	Folder     string
	Jingle     bool
	JingleType string
}

// SyncPlan is what a sync would upload, and why the other files are left out.
type SyncPlan struct {
	*UploadPlan
	// OnStation counts files the station already has.
	OnStation int
	// Duplicates counts files that are copies of another file in the folder.
	Duplicates int
}

// FolderScan is what ScanFolder found.
type FolderScan struct {
	Files []SyncFile
	// Videos are the slash-separated paths of files left out because they have a video track.
	Videos   []string
	Problems []SyncProblem
}

// ScanFolder lists the audio files below a folder. Hidden and empty files are
// ignored, and symlinks inside the folder are not followed. Entries that cannot
// be read are returned as problems so the rest can still be synced.
func ScanFolder(root string) (*FolderScan, error) {
	absoluteRoot, err := filepath.Abs(normalizeInputPath(root))
	if err != nil {
		return nil, err
	}
	// WalkDir does not descend into a root that is itself a symlink.
	if absoluteRoot, err = filepath.EvalSymlinks(absoluteRoot); err != nil {
		return nil, fmt.Errorf("cannot access %q: %w", root, err)
	}
	info, err := os.Stat(absoluteRoot)
	if err != nil {
		return nil, fmt.Errorf("cannot access %q: %w", root, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%q is not a folder", root)
	}

	scan := &FolderScan{}
	err = filepath.WalkDir(absoluteRoot, func(entryPath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if entryPath == absoluteRoot {
				return walkErr
			}
			scan.Problems = append(scan.Problems, SyncProblem{Path: entryPath, Error: walkErr.Error()})
			return nil
		}
		if entryPath != absoluteRoot && strings.HasPrefix(entry.Name(), ".") {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() || !isSupportedAudioFile(entryPath) {
			return nil
		}

		fileInfo, err := entry.Info()
		if err != nil {
			scan.Problems = append(scan.Problems, SyncProblem{Path: entryPath, Error: err.Error()})
			return nil
		}
		if fileInfo.Size() == 0 {
			return nil
		}
		relativePath, err := filepath.Rel(absoluteRoot, entryPath)
		if err != nil {
			return err
		}
		if isVideoFile(entryPath) {
			scan.Videos = append(scan.Videos, filepath.ToSlash(relativePath))
			return nil
		}
		scan.Files = append(scan.Files, SyncFile{
			AbsolutePath: entryPath,
			RelativePath: filepath.ToSlash(relativePath),
			Size:         fileInfo.Size(),
			ModTime:      fileInfo.ModTime().UnixNano(),
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("cannot read %q: %w", root, err)
	}

	return scan, nil
}

// HashFiles returns the files with their SHA-256 hash, reading only those the
// cache does not know. Files that cannot be read are returned as problems.
// onHashed is called, one call at a time, with the size of every finished file.
func HashFiles(ctx context.Context, files []SyncFile, cache *HashCache, workers int, onHashed func(size int64)) ([]SyncFile, []SyncProblem, error) {
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		failures = make([]error, len(files))
		hashed   = make([]SyncFile, len(files))
		indexes  = make(chan int)
	)

	for range max(workers, 1) {
		wg.Go(func() {
			for index := range indexes {
				file := files[index]
				hash, known := cache.Lookup(file)
				if !known {
					var err error
					if hash, err = hashFile(ctx, file.AbsolutePath); err != nil {
						failures[index] = err
					} else {
						cache.Store(file, hash)
					}
				}
				file.Hash = hash
				hashed[index] = file

				if onHashed != nil {
					mu.Lock()
					onHashed(file.Size)
					mu.Unlock()
				}
			}
		})
	}
	for index := range files {
		if ctx.Err() != nil {
			break
		}
		indexes <- index
	}
	close(indexes)
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	var problems []SyncProblem
	readable := make([]SyncFile, 0, len(files))
	for index, file := range hashed {
		if failures[index] != nil {
			problems = append(problems, SyncProblem{Path: file.AbsolutePath, Error: failures[index].Error()})
			continue
		}
		readable = append(readable, file)
	}
	return readable, problems, nil
}

// UniqueHashes returns every distinct hash, in file order.
func UniqueHashes(files []SyncFile) []string {
	seen := make(map[string]bool, len(files))
	hashes := make([]string, 0, len(files))
	for _, file := range files {
		if !seen[file.Hash] {
			seen[file.Hash] = true
			hashes = append(hashes, file.Hash)
		}
	}
	return hashes
}

// BuildSyncPlan plans an upload of every file the station does not have,
// keeping the local subfolders.
func BuildSyncPlan(files []SyncFile, existing map[string]bool, opts SyncOptions) *SyncPlan {
	plan := &SyncPlan{UploadPlan: &UploadPlan{
		StationUUID:    opts.StationUUID,
		StationName:    opts.StationName,
		GlobalJingle:   opts.Jingle,
		JingleType:     opts.JingleType,
		ExplicitFolder: opts.Folder,
	}}

	planned := make(map[string]bool)
	for _, file := range files {
		if existing[file.Hash] {
			plan.OnStation++
			continue
		}
		if planned[file.Hash] {
			plan.Duplicates++
			continue
		}
		planned[file.Hash] = true

		folder := path.Join(opts.Folder, path.Dir(file.RelativePath))
		if folder == "." {
			folder = ""
		}
		plan.Items = append(plan.Items, UploadItem{
			LocalPath:         file.AbsolutePath,
			RelativePath:      file.RelativePath,
			DestinationFolder: folder,
			DestinationName:   path.Base(file.RelativePath),
			IsJingle:          opts.Jingle,
			Size:              file.Size,
		})
		plan.TotalBytes += file.Size
	}
	return plan
}

func hashFile(ctx context.Context, filePath string) (string, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer file.Close()

	hasher := sha256.New()
	buffer := make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		read, err := file.Read(buffer)
		hasher.Write(buffer[:read])
		if err == io.EOF {
			return hex.EncodeToString(hasher.Sum(nil)), nil
		}
		if err != nil {
			return "", err
		}
	}
}
