//go:build !unix

package engine

// syncDirStrict is syncDir where a directory has no sync to fail: Windows
// refuses one on a directory handle, and js/wasm has none.
func syncDirStrict(path string) error { return fsyncDirBestEffort(path) }

// dirSyncs says a directory's entries are made durable by syncing it.
const dirSyncs = false
