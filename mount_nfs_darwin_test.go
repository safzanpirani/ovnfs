package main

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/stencil-hq/ovnfs/api"
	"github.com/stencil-hq/ovnfs/checkout"
	"github.com/stencil-hq/ovnfs/export"
	"github.com/stencil-hq/ovnfs/overlay"
)

// mountTestNFS mounts a checkout of an empty folder through the system NFS
// client and returns the server's address, the mount and the checkout.
func mountTestNFS(t *testing.T, settings mountSettings) (net.Addr, string, string) {
	t.Helper()
	// A short path: a Unix socket path is limited to about 100 bytes.
	root, err := os.MkdirTemp("/tmp", "ovnfs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	state, mount, lower := filepath.Join(root, "state"), filepath.Join(root, "mnt"), filepath.Join(root, "lower")
	for _, dir := range []string{state, mount, lower} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	reg, err := checkout.Open(checkout.Config{State: state, Mount: mount, Memory: overlay.NewMemory(64<<20, 1<<20, 0), BlobCache: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	e := export.New(export.NewRouter(reg), state)
	if _, err := reg.New(t.Context(), api.NewArgs{Dir: lower, Name: "alpha"}); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", nfsSocket(state))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go serveNFS(l, e, nil, settings)
	if err := mountServer("nfs", l.Addr(), mount, "", "", settings); err != nil {
		t.Skipf("cannot mount NFS here: %v", err)
	}
	t.Cleanup(func() {
		if err := unmount(mount, true); err != nil {
			t.Error(err)
		}
	})
	return l.Addr(), mount, filepath.Join(mount, "alpha")
}

// TestNFSKeepsWritesOfDroppedPages writes files in pieces that end inside a
// page while the pages leave the client's cache, as memory pressure makes them
// do. A client that holds such a write back reads the page from the server
// again and sends zeros in place of the piece.
func TestNFSKeepsWritesOfDroppedPages(t *testing.T) {
	_, _, dir := mountTestNFS(t, mountSettings{DropAppleDouble: true})
	const (
		names  = 8
		rounds = 40
		piece  = 1246
	)
	want := bytes.Repeat([]byte("0123456789abcde\n"), 8000)
	name := func(i int) string { return filepath.Join(dir, fmt.Sprintf("f%d", i)) }

	var done atomic.Bool
	var droppers, writers sync.WaitGroup
	for d := range 3 * names {
		droppers.Go(func() {
			for i := d; !done.Load(); i++ {
				f, err := os.Open(name(i % names))
				if err != nil {
					continue
				}
				if info, err := f.Stat(); err == nil && info.Size() > 0 {
					if m, err := unix.Mmap(int(f.Fd()), 0, int(info.Size()), unix.PROT_READ, unix.MAP_SHARED); err == nil {
						_ = unix.Msync(m, unix.MS_SYNC|unix.MS_INVALIDATE)
						_ = unix.Munmap(m)
					}
				}
				f.Close()
			}
		})
	}
	var wrong atomic.Int64
	for i := range names {
		writers.Go(func() {
			for range rounds {
				os.Remove(name(i))
				f, err := os.OpenFile(name(i), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
				if err != nil {
					t.Error(err)
					return
				}
				for rest := want; len(rest) > 0; {
					n := min(piece, len(rest))
					if _, err := f.Write(rest[:n]); err != nil {
						t.Error(err)
						break
					}
					rest = rest[n:]
				}
				f.Close()
				got, err := os.ReadFile(name(i))
				if err != nil {
					t.Error(err)
				} else if !bytes.Equal(got, want) {
					wrong.Add(1)
				}
			}
		})
	}
	writers.Wait()
	done.Store(true)
	droppers.Wait()
	if n := wrong.Load(); n > 0 {
		t.Errorf("%d of %d files lost written bytes", n, names*rounds)
	}
}

// TestMatchMountUpdatesSyncInPlace switches a retained mount to synchronous
// writes, and back, without unmounting it: an open file stays usable.
func TestMatchMountUpdatesSyncInPlace(t *testing.T) {
	addr, mount, dir := mountTestNFS(t, mountSettings{Sync: true, DropAppleDouble: true})
	f, err := os.Create(filepath.Join(dir, "open"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, tc := range []struct {
		settings mountSettings
		sync     bool
	}{
		{mountSettings{}, true},
		{mountSettings{Sync: true}, false},
	} {
		if err := matchMount("nfs", addr, mount, tc.settings); err != nil {
			t.Fatal(err)
		}
		entry, found, err := mountRecord(mount)
		if err != nil || !found {
			t.Fatalf("mount record: found %v, %v", found, err)
		}
		if got := entry.Flags&unix.MNT_SYNCHRONOUS != 0; got != tc.sync {
			t.Errorf("%+v: synchronous %v, want %v", tc.settings, got, tc.sync)
		}
		if entry.Flags&unix.MNT_NOATIME == 0 || entry.Flags&unix.MNT_DONTBROWSE == 0 {
			t.Errorf("%+v: the update dropped noatime or nobrowse: flags %#x", tc.settings, entry.Flags)
		}
		if _, err := f.WriteString("x"); err != nil {
			t.Errorf("%+v: the open file no longer writes: %v", tc.settings, err)
		}
	}
}

// A failed or ineffective update must leave a retained mount serving its
// open files, even though it cannot yet protect writes with sync.
func TestMatchMountKeepsServingAfterFailedUpdate(t *testing.T) {
	addr, mount, dir := mountTestNFS(t, mountSettings{Sync: true, DropAppleDouble: true})
	f, err := os.Create(filepath.Join(dir, "held"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, command := range []string{"false", "true"} {
		t.Run(command, func(t *testing.T) {
			bin := t.TempDir()
			if err := os.Symlink("/usr/bin/"+command, filepath.Join(bin, "mount")); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)
			if err := matchMount("nfs", addr, mount, mountSettings{}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString(command); err != nil {
				t.Fatal(err)
			}
		})
	}
	if got, err := os.ReadFile(f.Name()); err != nil || string(got) != "falsetrue" {
		t.Fatalf("retained file: %q, %v", got, err)
	}
}

func TestNFSDotUnderscorePreventsDirectoryRemoval(t *testing.T) {
	_, _, root := mountTestNFS(t, mountSettings{DropAppleDouble: true})
	dir, src := filepath.Join(root, "dir"), filepath.Join(root, "src")
	for _, p := range []string{dir, src} {
		if err := os.Mkdir(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(dir, "._orphan")
	if err := os.WriteFile(file, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != "._orphan" {
		t.Fatalf("directory listing: %v, %v", entries, err)
	}
	if err := os.Rename(src, dir); err == nil {
		t.Fatal("replaced nonempty directory")
	}
	if err := os.Remove(dir); err == nil {
		t.Fatal("removed nonempty directory")
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != "data" {
		t.Fatalf("file after rename and remove: %q, %v", got, err)
	}
}
