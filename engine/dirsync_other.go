//go:build !unix

package engine

// syncDirStrict is syncDir where a directory has no sync to fail: Windows
// refuses one on a directory handle, and js/wasm has none.
func syncDirStrict(path string) error { return fsyncDirBestEffort(path) }
