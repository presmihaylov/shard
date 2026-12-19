//go:build integration && linux

package diskimage_test

import (
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/presmihaylov/shard/pkg/diskimage"
	"github.com/presmihaylov/shard/pkg/mountinfo"
)

const (
	imageBytes = 256 << 20
	fillBytes  = 64 << 20
	// slack is what ext4 keeps for its journal and metadata, well under the fill, so a drop below fill-slack is the fill coming back.
	slack = 32 << 20
)

// TestADeleteGivesTheHostItsBlocksBack is the SHARD-816 acceptance criterion: what the guest deletes leaves the host file too.
func TestADeleteGivesTheHostItsBlocksBack(t *testing.T) {
	image, dir := newImage(t)
	if err := diskimage.Mount(image, dir); err != nil {
		t.Fatalf("mount: %v", err)
	}
	t.Cleanup(func() { diskimage.Unmount(image, dir) })

	fill(t, dir)
	if held := heldBytes(t, image); held < fillBytes {
		t.Fatalf("the host holds %d bytes after a %d byte write, want at least the write", held, fillBytes)
	}

	remove(t, dir)
	waitHeldBelow(t, image, fillBytes-slack)
}

// TestTrimGivesBackWhatAMountWithoutDiscardFreed is the upgrade path: a disk an older daemon mounted keeps its freed blocks until a trim.
func TestTrimGivesBackWhatAMountWithoutDiscardFreed(t *testing.T) {
	image, dir := newImage(t)
	// The mount every release before SHARD-816 made.
	if out, err := exec.Command("mount", "-t", "ext4", "-o", "loop,noinit_itable", image, dir).CombinedOutput(); err != nil {
		t.Fatalf("mount without discard: %v: %s", err, out)
	}
	t.Cleanup(func() { diskimage.Unmount(image, dir) })

	fill(t, dir)
	remove(t, dir)
	// Two journal commits, so a discard that was going to happen has.
	time.Sleep(11 * time.Second)
	if held := heldBytes(t, image); held < fillBytes {
		t.Fatalf("the host holds %d bytes after a delete on a mount without discard, want the %d it wrote: the test no longer shows the leak", held, fillBytes)
	}

	if err := diskimage.Trim(image, dir); err != nil {
		t.Fatalf("trim: %v", err)
	}
	if held := heldBytes(t, image); held >= fillBytes-slack {
		t.Errorf("the host holds %d bytes after the trim, want under %d", held, fillBytes-slack)
	}

	m, _, err := mountinfo.At(dir)
	if err != nil {
		t.Fatalf("read the mount back: %v", err)
	}
	if !strings.Contains(","+m.SuperOptions+",", ",discard,") {
		t.Errorf("the mount carries %q after the trim, want discard so the next delete needs no trim", m.SuperOptions)
	}

	fill(t, dir)
	remove(t, dir)
	waitHeldBelow(t, image, fillBytes-slack)
}

// TestTrimLeavesADiskThatIsNotMounted pins the stopped sandbox: a trim mounts nothing and answers nil.
func TestTrimLeavesADiskThatIsNotMounted(t *testing.T) {
	image, dir := newImage(t)

	if err := diskimage.Trim(image, dir); err != nil {
		t.Fatalf("trim of a disk that is not mounted: %v", err)
	}
	if _, found, err := mountinfo.At(dir); err != nil || found {
		t.Errorf("%s is mounted after a trim of a disk that was not (found %v, err %v)", dir, found, err)
	}
}

func newImage(t *testing.T) (string, string) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("a loop mount needs root")
	}
	if _, err := exec.LookPath("mkfs.ext4"); err != nil {
		t.Skip("mkfs.ext4 is not on PATH")
	}

	root := t.TempDir()
	image, dir := filepath.Join(root, "disk.img"), filepath.Join(root, "disk")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := diskimage.Create(image, imageBytes); err != nil {
		t.Fatalf("create: %v", err)
	}

	return image, dir
}

// fill writes random bytes, which no layer below can store as a hole or compress.
func fill(t *testing.T, dir string) {
	t.Helper()
	blob := make([]byte, fillBytes)
	if _, err := rand.Read(blob); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fill"), blob, 0o600); err != nil {
		t.Fatalf("fill: %v", err)
	}
	syscall.Sync()
}

func remove(t *testing.T, dir string) {
	t.Helper()
	if err := os.Remove(filepath.Join(dir, "fill")); err != nil {
		t.Fatalf("remove the fill: %v", err)
	}
	syscall.Sync()
}

// heldBytes is what the host spends on the image, which is its allocated blocks and never its apparent size.
func heldBytes(t *testing.T, image string) int64 {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Stat(image, &st); err != nil {
		t.Fatalf("stat %s: %v", image, err)
	}

	return st.Blocks * 512
}

// waitHeldBelow allows a few journal commits, since ext4 discards what a transaction freed only once it commits.
func waitHeldBelow(t *testing.T, image string, limit int64) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		held := heldBytes(t, image)
		if held < limit {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the host still holds %d bytes of the image 30s after the delete, want under %d", held, limit)
		}
		time.Sleep(time.Second)
	}
}
