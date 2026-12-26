//go:build windows

package lsmkvengine

// syncOSDir does nothing on Windows: a directory handle cannot be flushed through the standard
// library, and NTFS journals its own metadata. The durability of a just-created or just-renamed
// file across a power cut therefore rests on the filesystem and is not verified by this package.
func syncOSDir(string) error { return nil }
