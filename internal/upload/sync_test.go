package upload

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func writeSyncFile(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func scanAndHash(t *testing.T, root string, cache *HashCache) []SyncFile {
	t.Helper()
	scan, err := ScanFolder(root)
	if err != nil || len(scan.Problems) > 0 {
		t.Fatalf("scan failed: %v %+v", err, scan)
	}
	files, problems, err := HashFiles(context.Background(), scan.Files, cache, 2, nil)
	if err != nil || len(problems) > 0 {
		t.Fatalf("hashing failed: %v %v", err, problems)
	}
	return files
}

func relativePaths(files []SyncFile) []string {
	paths := make([]string, len(files))
	for i, file := range files {
		paths[i] = file.RelativePath
	}
	return paths
}

func TestScanFolderFindsOnlyVisibleSongs(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"one.mp3", "Afro/Hits/two.FLAC", "cover.jpg", "._one.mp3", ".hidden/three.mp3"} {
		writeSyncFile(t, root, name, name)
	}
	writeSyncFile(t, root, "empty.mp3", "")

	scan, err := ScanFolder(root)
	if err != nil || len(scan.Problems) > 0 {
		t.Fatalf("scan failed: %v %+v", err, scan)
	}
	if got, want := relativePaths(scan.Files), []string{"Afro/Hits/two.FLAC", "one.mp3"}; !slices.Equal(got, want) {
		t.Fatalf("found %v, want %v", got, want)
	}
}

func TestScanFolderFollowsASymlinkedRoot(t *testing.T) {
	root := t.TempDir()
	writeSyncFile(t, root, "one.mp3", "one")
	link := filepath.Join(t.TempDir(), "music")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}

	scan, err := ScanFolder(link)
	if err != nil || len(scan.Files) != 1 {
		t.Fatalf("expected one song, got %+v (%v)", scan, err)
	}
}

func TestScanFolderRejectsAFile(t *testing.T) {
	root := t.TempDir()
	writeSyncFile(t, root, "one.mp3", "one")
	if _, err := ScanFolder(filepath.Join(root, "one.mp3")); err == nil {
		t.Fatal("expected an error for a file")
	}
}

func TestSyncContinuesPastUnreadableEntries(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read everything")
	}
	root := t.TempDir()
	writeSyncFile(t, root, "good.mp3", "good")
	writeSyncFile(t, root, "locked.mp3", "locked")
	writeSyncFile(t, root, "Private/song.mp3", "private")
	if err := os.Chmod(filepath.Join(root, "locked.mp3"), 0); err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(root, "Private")
	if err := os.Chmod(private, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(private, 0o755) })

	scan, err := ScanFolder(root)
	if err != nil || len(scan.Problems) != 1 {
		t.Fatalf("expected one unreadable folder, got %+v (%v)", scan, err)
	}
	files, fileProblems, err := HashFiles(context.Background(), scan.Files, OpenHashCache(t.TempDir(), root), 2, nil)
	if err != nil || len(fileProblems) != 1 {
		t.Fatalf("expected one unreadable file, got %v (%v)", fileProblems, err)
	}
	if got := relativePaths(files); !slices.Equal(got, []string{"good.mp3"}) {
		t.Fatalf("unexpected songs: %v", got)
	}
}

func TestBuildSyncPlanUploadsOnlyMissingSongsAndKeepsFolders(t *testing.T) {
	root := t.TempDir()
	writeSyncFile(t, root, "a.mp3", "root song")
	writeSyncFile(t, root, "Afro/Hits/b.mp3", "nested song")
	writeSyncFile(t, root, "Afro/copy of a.mp3", "root song")
	writeSyncFile(t, root, "known.mp3", "known song")
	files := scanAndHash(t, root, OpenHashCache(t.TempDir(), root))

	existing := map[string]bool{}
	for _, file := range files {
		if file.RelativePath == "known.mp3" {
			existing[file.Hash] = true
		}
	}

	for folder, want := range map[string][]string{
		"Music": {"Music/Afro/Hits", "Music/Afro"},
		"":      {"Afro/Hits", "Afro"},
	} {
		plan := BuildSyncPlan(files, existing, SyncOptions{Folder: folder})
		got := make([]string, len(plan.Items))
		for i, item := range plan.Items {
			got[i] = item.DestinationFolder
		}
		if !slices.Equal(got, want) {
			t.Errorf("folder %q: destinations %v, want %v", folder, got, want)
		}
		if plan.OnStation != 1 || plan.Duplicates != 1 {
			t.Errorf("folder %q: on station %d, duplicates %d", folder, plan.OnStation, plan.Duplicates)
		}
		if plan.TotalBytes != int64(len("nested song")+len("root song")) {
			t.Errorf("folder %q: total bytes %d", folder, plan.TotalBytes)
		}
	}

	rootPlan := BuildSyncPlan([]SyncFile{{RelativePath: "a.mp3", Hash: "x"}}, nil, SyncOptions{})
	if rootPlan.Items[0].DestinationFolder != "" {
		t.Errorf("expected the media root, got %q", rootPlan.Items[0].DestinationFolder)
	}
}

func TestHashCacheSkipsUnchangedFilesOnly(t *testing.T) {
	root, cacheDir := t.TempDir(), t.TempDir()
	writeSyncFile(t, root, "same.mp3", "same")
	writeSyncFile(t, root, "edited.mp3", "before")
	writeSyncFile(t, root, "gone.mp3", "gone")

	cache := OpenHashCache(cacheDir, root)
	first := scanAndHash(t, root, cache)
	if err := cache.Save(true); err != nil {
		t.Fatal(err)
	}

	writeSyncFile(t, root, "edited.mp3", "after!")
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(root, "edited.mp3"), later, later); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "gone.mp3")); err != nil {
		t.Fatal(err)
	}

	cache = OpenHashCache(cacheDir, root)
	scan, err := ScanFolder(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range scan.Files {
		if _, known := cache.Lookup(file); known != (file.RelativePath == "same.mp3") {
			t.Errorf("%s: known = %v", file.RelativePath, known)
		}
	}
	second := scanAndHash(t, root, cache)
	if first[0].RelativePath != "edited.mp3" || first[0].Hash == second[0].Hash {
		t.Fatal("the edited song kept its old hash")
	}
	if err := cache.Save(true); err != nil {
		t.Fatal(err)
	}
	if entries := OpenHashCache(cacheDir, root).previous; len(entries) != 2 {
		t.Fatalf("expected the deleted song to be forgotten, got %v", entries)
	}
}

func TestInterruptedHashingKeepsEarlierHashes(t *testing.T) {
	root, cacheDir := t.TempDir(), t.TempDir()
	writeSyncFile(t, root, "one.mp3", "one")
	cache := OpenHashCache(cacheDir, root)
	files := scanAndHash(t, root, cache)
	if err := cache.Save(true); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cache = OpenHashCache(cacheDir, root)
	if _, _, err := HashFiles(ctx, files, cache, 2, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	if err := cache.Save(false); err != nil {
		t.Fatal(err)
	}
	if _, known := OpenHashCache(cacheDir, root).Lookup(files[0]); !known {
		t.Fatal("the earlier hash was lost")
	}
}

func TestDamagedHashCacheStartsEmpty(t *testing.T) {
	cacheDir := t.TempDir()
	cache := OpenHashCache(cacheDir, "/music")
	if err := os.WriteFile(cache.path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, known := OpenHashCache(cacheDir, "/music").Lookup(SyncFile{AbsolutePath: "/music/a.mp3"}); known {
		t.Fatal("unexpected hash from a damaged cache")
	}
}
