package main

import "fmt"

const defaultNFSIOSize = 128 << 10

// mountSettings controls native client mounts and what the NFS server promises
// them. A zero NFSIOSize uses the default. Without Sync, NFS stable writes and
// COMMIT sync nothing (serve --fsync). With DropAppleDouble, the NFS server
// keeps none of the ._ files macOS stores extended attributes in (serve's
// default; --nfs-xattrs keeps them).
type mountSettings struct {
	Atime           bool
	Sync            bool
	NFSIOSize       int
	NFSNoIntr       bool
	DropAppleDouble bool
}

func (s mountSettings) nfsIOSize() int {
	if s.NFSIOSize == 0 {
		return defaultNFSIOSize
	}
	return s.NFSIOSize
}

// syncWrites reports whether the macOS NFS client sends every write(2) before
// it returns ([darwinNFSOptions]). With Sync a stable write is a host fsync,
// so there the client keeps small writes back until close and COMMIT.
func (s mountSettings) syncWrites() bool { return !s.Sync }

func (s mountSettings) validate() error {
	n := s.nfsIOSize()
	if n < 4<<10 || n > 1<<20 || n&(n-1) != 0 {
		return fmt.Errorf("NFS I/O size must be a power of two from 4 KiB to 1 MiB, got %d bytes", n)
	}
	return nil
}
