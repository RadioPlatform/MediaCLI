package upload

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

type cachedHash struct {
	Size    int64  `json:"size"`
	ModTime int64  `json:"mtime"`
	Hash    string `json:"sha256"`
}

// HashCache remembers file hashes between syncs of one folder, so files that
// did not change are not read again.
type HashCache struct {
	path     string
	mu       sync.Mutex
	previous map[string]cachedHash
	current  map[string]cachedHash
}

// OpenHashCache loads the cache for a folder from cacheDir. A missing or
// damaged cache starts empty.
func OpenHashCache(cacheDir, folder string) *HashCache {
	name := sha256.Sum256([]byte(folder))
	cache := &HashCache{
		path:    filepath.Join(cacheDir, "hashes-"+hex.EncodeToString(name[:8])+".json"),
		current: make(map[string]cachedHash),
	}
	if data, err := os.ReadFile(cache.path); err == nil {
		if json.Unmarshal(data, &cache.previous) != nil {
			cache.previous = nil
		}
	}
	return cache
}

// Lookup returns the remembered hash of a file whose size and modification time are unchanged.
func (c *HashCache) Lookup(file SyncFile) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, found := c.previous[file.AbsolutePath]
	if !found || entry.Size != file.Size || entry.ModTime != file.ModTime {
		return "", false
	}
	c.current[file.AbsolutePath] = entry
	return entry.Hash, true
}

// Store remembers the hash of a file.
func (c *HashCache) Store(file SyncFile, hash string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.current[file.AbsolutePath] = cachedHash{Size: file.Size, ModTime: file.ModTime, Hash: hash}
}

// Save writes the cache. After a complete pass, files that are gone are
// forgotten; after an interrupted one, earlier entries are kept.
func (c *HashCache) Save(complete bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !complete {
		for path, entry := range c.previous {
			if _, found := c.current[path]; !found {
				c.current[path] = entry
			}
		}
	}

	data, err := json.Marshal(c.current)
	if err != nil {
		return err
	}
	directory := filepath.Dir(c.path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(directory, "hashes-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())

	if _, err := temporary.Write(data); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), c.path)
}
