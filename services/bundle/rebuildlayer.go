package bundle

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	specs "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/store"
)

// The aside directory holds the old layers on the sandbox's own disk, so every move in and out of it is a rename.
const (
	asideName = "old"
	// asideDraft is an aside directory not whole yet, and asideDone one already given up: neither says a rebuild is under way.
	asideDraft = "old.tmp"
	asideDone  = "old.done"

	asideConfig = "config.json"
	asideKept   = "kept.json"
)

// unkeepable are the trees a rebuild cannot carry: mounts, and files shard or the new image owns.
var unkeepable = []string{
	"/proc", "/sys", "/dev", "/tmp", guestShardDir,
	"/etc/hosts", "/etc/hostname", "/etc/resolv.conf", "/etc/passwd", "/etc/group", "/etc/shadow", "/etc/gshadow",
	"/etc/ssl", "/etc/pki", "/etc/shard",
}

func refused(format string, args ...any) error {
	return &models.RebuildRefusedError{Reason: fmt.Sprintf(format, args...)}
}

// CheckKeep refuses a kept path by its name alone, before anything looks at the sandbox.
func CheckKeep(keep []string) error {
	for i, kept := range keep {
		if !path.IsAbs(kept) {
			return refused("keep path %q is not absolute", kept)
		}
		if path.Clean(kept) != kept {
			return refused("keep path %q is not clean; write it as %s", kept, path.Clean(kept))
		}
		if kept == "/" || kept == "/etc" {
			return refused("keep path %s would keep the old image's own files; name the folders under it", kept)
		}
		for _, tree := range unkeepable {
			if within(tree, kept) || within(kept, tree) {
				return refused("keep path %s cannot be kept: a rebuild makes %s anew", kept, tree)
			}
		}
		for _, other := range keep[:i] {
			if within(other, kept) || within(kept, other) {
				return refused("keep paths %s and %s overlap; name the outer one alone", other, kept)
			}
		}
	}

	return nil
}

// within reports whether guest path p is dir or lies under it.
func within(dir, p string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }

// CheckRebuild refuses what Rebuild could not carry over, and changes nothing, so the sandbox may run under it.
func (b Bundle) CheckRebuild(spec models.RebuildSpec) error {
	if err := CheckKeep(spec.Keep); err != nil {
		return err
	}
	if err := CheckImage(spec.RootFS); err != nil {
		return err
	}
	old, err := b.readSpec()
	if err != nil {
		return err
	}
	next, err := b.carried(spec)
	if err != nil {
		return err
	}

	return b.withDisk(func() error {
		layers := []string{b.Upper, old.Annotations[rootfsAnnotation]}
		if err := b.checkKept(layers, spec); err != nil {
			return err
		}
		if err := checkUsers(layers, old.Annotations[userAnnotation], next, spec); err != nil {
			return err
		}

		return checkRoots(next, spec.Keep)
	})
}

// checkRoots refuses an image with no CA bundle for the proxy CA to join, unless SSL_CERT_FILE names a kept one.
func checkRoots(next models.SandboxSpec, keep []string) error {
	if next.ProxyCA == nil {
		return nil
	}
	named := path.Clean(envValue(next.Env, "SSL_CERT_FILE"))
	if slices.ContainsFunc(keep, func(kept string) bool { return within(kept, named) }) {
		return nil
	}

	_, err := Trust(next.RootFS, "", next.Env, next.ProxyCA)

	return err
}

func (b Bundle) checkKept(layers []string, spec models.RebuildSpec) error {
	view, err := openLayers(layers)
	if err != nil {
		return err
	}
	defer view.close()
	image, err := openLayers([]string{spec.RootFS})
	if err != nil {
		return err
	}
	defer image.close()

	for _, kept := range spec.Keep {
		if _, err := view.lstat(kept, "the sandbox"); err != nil {
			return err
		}
		if err := image.checkParents(kept); err != nil {
			return err
		}
	}
	moved, err := movable(b.Upper, spec.Keep)
	if err != nil {
		return err
	}

	return refuseTied(b.Upper, moved)
}

// layerView is the merged view of overlay layers, top first.
type layerView []*os.Root

func openLayers(layers []string) (layerView, error) {
	var view layerView
	for _, layer := range layers {
		root, err := os.OpenRoot(layer)
		if err != nil {
			view.close()

			return nil, fmt.Errorf("open the layer %s: %w", layer, err)
		}
		view = append(view, root)
	}

	return view, nil
}

func (v layerView) close() {
	for _, root := range v {
		root.Close() //nolint:errcheck,gosec // a directory handle has nothing left to flush
	}
}

// walk calls fn on each level of a guest path as the merged view shows it, and stops where nothing is.
func (v layerView) walk(guest string, fn func(rel string, info fs.FileInfo) error) error {
	if relative(guest) == "" {
		return nil
	}

	dirs := []*os.Root(v)
	rel := ""
	for part := range strings.SplitSeq(relative(guest), "/") {
		rel = filepath.Join(rel, part)
		info, _, below, err := lookupLayers(dirs, rel)
		if err != nil {
			return err
		}
		if err := fn(rel, info); err != nil {
			return err
		}
		dirs = below
	}

	return nil
}

// lstat finds a kept path in tree and refuses one a link leads to, as the link's target is what holds the files.
func (v layerView) lstat(guest, tree string) (fs.FileInfo, error) {
	var found fs.FileInfo
	err := v.walk(guest, func(rel string, info fs.FileInfo) error {
		if info.Mode()&fs.ModeSymlink != 0 {
			return refused("keep path %s goes through the symlink /%s in %s; name the folder it leads to", guest, rel, tree)
		}
		if rel != relative(guest) && !info.IsDir() {
			return refused("keep path %s is not in %s: /%s is no folder", guest, tree, rel)
		}
		found = info

		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, refused("keep path %s is not in %s", guest, tree)
	}

	return found, err
}

// checkParents refuses a new image whose own files stand where the folders above a kept path go.
func (v layerView) checkParents(guest string) error {
	err := v.walk(path.Dir(guest), func(rel string, info fs.FileInfo) error {
		if info.IsDir() {
			return nil
		}

		return refused("keep path %s cannot move into the new image, where /%s is no folder", guest, rel)
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return err
}

// checkUsers refuses an image that gives a user of the sandbox other ids, as the kept files belong to the old ones.
func checkUsers(layers []string, was string, next models.SandboxSpec, spec models.RebuildSpec) error {
	ids := rootIdentity
	if next.User != "" {
		identity, err := ResolveUser(spec.RootFS, next.User)
		if err != nil {
			return noUser(next.User, err)
		}
		ids = identity.String()
	}
	if was == "" {
		was = rootIdentity
	}
	if len(spec.Keep) != 0 && ids != was {
		return refused("the sandbox runs as %s and would run as %s on the new image, so the kept files would belong to someone else; use an image whose user has the same ids", was, ids)
	}
	if len(spec.Users) == 0 {
		return nil
	}

	tree, err := layeredTree(layers, userDatabases)
	if err != nil {
		return err
	}

	return errors.Join(checkProcessUsers(tree, spec), os.RemoveAll(tree))
}

func checkProcessUsers(tree string, spec models.RebuildSpec) error {
	for _, user := range spec.Users {
		now, err := ResolveUser(spec.RootFS, user)
		if err != nil {
			return noUser(user, err)
		}
		was, err := ResolveUser(tree, user)
		var unknown *UnknownUserError
		// A user the old image lost already owns no kept file under that name.
		if errors.As(err, &unknown) || len(spec.Keep) == 0 {
			continue
		}
		if err != nil {
			return err
		}
		if now.String() != was.String() {
			return refused("a process runs as %s, which is %s now and %s in the new image, so the kept files would belong to someone else; use an image whose user has the same ids", user, was, now)
		}
	}

	return nil
}

func noUser(user string, err error) error {
	var unknown *UnknownUserError
	if !errors.As(err, &unknown) {
		return err
	}

	return refused("the sandbox runs as %s, which the new image does not have: %v", user, err)
}

// movable are the kept paths the upper layer holds; the others are the old image's own, which the new image replaces.
func movable(upper string, keep []string) ([]string, error) {
	root, err := os.OpenRoot(upper)
	if err != nil {
		return nil, fmt.Errorf("open the writable layer %s: %w", upper, err)
	}
	defer root.Close() //nolint:errcheck // a directory handle has nothing left to flush

	moved := []string{}
	for _, kept := range keep {
		there, err := holds(root, relative(kept))
		if err != nil {
			return nil, err
		}
		if there {
			moved = append(moved, relative(kept))
		}
	}

	return moved, nil
}

func holds(root *os.Root, rel string) (bool, error) {
	_, err := root.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat %s in %s: %w", rel, root.Name(), err)
	}

	return true, nil
}

func (b Bundle) aside(parts ...string) string {
	return filepath.Join(append([]string{b.Disk}, parts...)...)
}

// Rebuild sets the layers of a stopped sandbox aside, moves the kept paths into fresh ones and configures them over the new image.
func (s *Service) Rebuild(b Bundle, spec models.RebuildSpec) error {
	next, err := b.carried(spec)
	if err != nil {
		return err
	}
	if err := validate(next); err != nil {
		return err
	}
	old, err := b.readSpec()
	if err != nil {
		return err
	}

	return b.withDisk(func() error {
		if err := b.clearAside(); err != nil {
			return err
		}
		// Checked again now that nothing runs, as the sandbox could swap a folder for a link since the first check.
		if err := b.checkKept([]string{b.Upper, old.Annotations[rootfsAnnotation]}, spec); err != nil {
			return err
		}
		if err := b.unshiftLayer(); err != nil {
			return err
		}
		moved, err := movable(b.Upper, spec.Keep)
		if err != nil {
			return err
		}
		if err := b.setAside(old, moved); err != nil {
			return err
		}
		if err := layout(b); err != nil {
			return err
		}
		if err := b.moveKept(old.Annotations[rootfsAnnotation], spec.RootFS, moved); err != nil {
			return err
		}
		if err := s.configure(b, next, "the kept paths"); err != nil {
			return err
		}

		return syncDisk(b.Disk)
	})
}

// setAside writes what a rollback needs before it moves a layer, so an aside directory that stands is always enough to go back.
func (b Bundle) setAside(old *specs.Spec, moved []string) error {
	standing, err := exists(b.aside(asideName))
	if err != nil {
		return err
	}
	if standing {
		return fmt.Errorf("%s holds the layer of an earlier rebuild, which must be settled first", b.aside(asideName))
	}

	if err := os.Mkdir(b.aside(asideDraft), 0o700); err != nil {
		return fmt.Errorf("make the folder for the old layer: %w", err)
	}
	for name, value := range map[string]any{asideConfig: old, asideKept: moved} {
		data, err := json.Marshal(value)
		if err != nil {
			return fmt.Errorf("encode %s: %w", name, err)
		}
		if err := store.WriteFile(b.aside(asideDraft, name), data, 0o600); err != nil {
			return err
		}
	}
	if err := os.Rename(b.aside(asideDraft), b.aside(asideName)); err != nil {
		return fmt.Errorf("begin the rebuild: %w", err)
	}
	if err := syncDisk(b.Disk); err != nil {
		return err
	}

	for name, layer := range b.asideLayers() {
		if err := os.Rename(layer, b.aside(asideName, name)); err != nil {
			return fmt.Errorf("set the old %s aside: %w", name, err)
		}
	}
	if err := os.RemoveAll(b.Work); err != nil {
		return fmt.Errorf("clear the overlay work folder: %w", err)
	}

	return nil
}

func (b Bundle) asideLayers() map[string]string {
	return map[string]string{"upper": b.Upper, "tmp": b.Tmp}
}

// moveKept moves the kept paths out of the old upper layer into the fresh one.
func (b Bundle) moveKept(oldImage, newImage string, moved []string) error {
	view, err := openLayers([]string{b.aside(asideName, "upper"), oldImage})
	if err != nil {
		return err
	}
	defer view.close()
	image, err := openLayers([]string{newImage})
	if err != nil {
		return err
	}
	defer image.close()
	fresh, err := os.OpenRoot(b.Upper)
	if err != nil {
		return fmt.Errorf("open the writable layer %s: %w", b.Upper, err)
	}
	defer fresh.Close() //nolint:errcheck // a directory handle has nothing left to flush

	for _, rel := range moved {
		if err := mirrorParents(fresh, rel, image, view); err != nil {
			return err
		}
		if err := os.Rename(b.aside(asideName, "upper", rel), filepath.Join(b.Upper, rel)); err != nil {
			return fmt.Errorf("move the kept /%s: %w", rel, err)
		}
		if err := mergeKept(fresh, view[1], rel); err != nil {
			return err
		}
	}

	return nil
}

// parentsOf lists the folders above a path relative to a layer, outermost first.
func parentsOf(rel string) []string {
	var dirs []string
	for dir := filepath.Dir(rel); dir != "."; dir = filepath.Dir(dir) {
		dirs = append(dirs, dir)
	}
	slices.Reverse(dirs)

	return dirs
}

// mirrorParents makes each folder above a kept path as the new image has it, or as the sandbox had it when the image has none.
func mirrorParents(fresh *os.Root, rel string, image, view layerView) error {
	if filepath.Dir(rel) == "." {
		return nil
	}

	like := map[string]fs.FileInfo{}
	note := func(rel string, info fs.FileInfo) error {
		like[rel] = info

		return nil
	}
	// The new image is walked last, so its own folders win.
	for _, tree := range []layerView{view, image} {
		if err := tree.walk(filepath.Dir(rel), note); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}

	for _, level := range parentsOf(rel) {
		there, err := holds(fresh, level)
		if err != nil {
			return err
		}
		if there {
			continue
		}
		info := like[level]
		if info == nil || !info.IsDir() {
			return fmt.Errorf("nothing shows how to make /%s for a kept path", level)
		}
		uid, gid, err := owner(info)
		if err != nil {
			return err
		}
		if err := fresh.Mkdir(level, 0o700); err != nil {
			return fmt.Errorf("make /%s for a kept path: %w", level, err)
		}
		// The chown goes first, as it drops the setgid bit the mode may carry.
		if err := errors.Join(fresh.Lchown(level, int(uid), int(gid)), fresh.Chmod(level, info.Mode())); err != nil {
			return fmt.Errorf("give /%s its owner and mode: %w", level, err)
		}
	}

	return nil
}

// mergeKept lets the new image's entries show in a kept folder the old image did not have, which overlayfs marked opaque for want of one.
func mergeKept(fresh, oldImage *os.Root, rel string) error {
	info, err := fresh.Lstat(rel)
	if err != nil {
		return fmt.Errorf("stat the kept /%s: %w", rel, err)
	}
	if !info.IsDir() {
		return nil
	}
	was, err := oldImage.Lstat(rel)
	if err == nil && was.IsDir() {
		return nil
	}
	if err != nil && !unreachable(err) {
		return fmt.Errorf("stat /%s in the old image: %w", rel, err)
	}

	return clearOpaque(fresh, rel)
}

// RollbackRebuild puts the layers set aside back, with the kept paths; with none set aside it only sweeps leftovers.
func (b Bundle) RollbackRebuild() error {
	return b.withDisk(func() error {
		standing, err := exists(b.aside(asideName))
		if err != nil {
			return err
		}
		if !standing {
			return b.clearAside()
		}

		var old specs.Spec
		if err := readJSON(b.aside(asideName, asideConfig), &old); err != nil {
			return err
		}
		var moved []string
		if err := readJSON(b.aside(asideName, asideKept), &moved); err != nil {
			return err
		}
		if err := b.returnKept(moved); err != nil {
			return err
		}
		for name, layer := range b.asideLayers() {
			if err := putBack(b.aside(asideName, name), layer); err != nil {
				return err
			}
		}
		if err := os.RemoveAll(b.Work); err != nil {
			return fmt.Errorf("clear the overlay work folder: %w", err)
		}
		if err := layout(b); err != nil {
			return err
		}
		if err := b.writeSpec(&old); err != nil {
			return err
		}

		return b.dropAside()
	})
}

// returnKept moves the kept paths back into the old upper layer; one already there was never moved, or came back before a crash.
func (b Bundle) returnKept(moved []string) error {
	for _, layer := range []string{b.aside(asideName, "upper"), b.Upper} {
		there, err := exists(layer)
		if err != nil {
			return err
		}
		// Without either layer the old one is back whole or was never moved.
		if !there {
			return nil
		}
	}
	if err := b.unshiftLayer(); err != nil {
		return err
	}

	// Through one root, as the rebuilt sandbox may have run and swapped a folder for a link off the disk.
	disk, err := os.OpenRoot(b.Disk)
	if err != nil {
		return fmt.Errorf("open the sandbox disk %s: %w", b.Disk, err)
	}
	defer disk.Close() //nolint:errcheck // a directory handle has nothing left to flush
	for _, rel := range moved {
		if err := returnOne(disk, filepath.Join(asideName, "upper", rel), "upper", rel); err != nil {
			return err
		}
	}

	// The next step deletes the fresh layer, so the kept paths must be out of it on disk first.
	return syncDisk(b.Disk)
}

func returnOne(disk *os.Root, back, layer, rel string) error {
	there, err := holds(disk, back)
	if err != nil || there {
		return err
	}
	// A folder the rebuilt sandbox deleted or led elsewhere is its own doing, and must not block the way back.
	for _, dir := range parentsOf(rel) {
		level := filepath.Join(layer, dir)
		info, err := disk.Lstat(level)
		if errors.Is(err, fs.ErrNotExist) || err == nil && !info.IsDir() {
			return nil
		}
		if err != nil {
			return fmt.Errorf("stat %s: %w", level, err)
		}
	}
	there, err = holds(disk, filepath.Join(layer, rel))
	if err != nil || !there {
		return err
	}
	if err := disk.Rename(filepath.Join(layer, rel), back); err != nil {
		return fmt.Errorf("move the kept /%s back: %w", rel, err)
	}

	return nil
}

func putBack(aside, layer string) error {
	there, err := exists(aside)
	if err != nil || !there {
		return err
	}
	if err := os.RemoveAll(layer); err != nil {
		return fmt.Errorf("clear the rebuilt layer %s: %w", layer, err)
	}
	if err := os.Rename(aside, layer); err != nil {
		return fmt.Errorf("put the old layer back: %w", err)
	}

	return nil
}

// SettleRebuild deletes the layers set aside and gives their space back to the host.
func (b Bundle) SettleRebuild() error {
	if err := b.withDisk(b.dropAside); err != nil {
		return err
	}

	return b.TrimDisk()
}

// dropAside ends the rebuild with one rename, so a cut delete never leaves half a layer to roll back to.
func (b Bundle) dropAside() error {
	standing, err := exists(b.aside(asideName))
	if err != nil {
		return err
	}
	if !standing {
		return b.clearAside()
	}
	if err := b.clearAside(); err != nil {
		return err
	}
	if err := syncDisk(b.Disk); err != nil {
		return err
	}
	if err := os.Rename(b.aside(asideName), b.aside(asideDone)); err != nil {
		return fmt.Errorf("end the rebuild: %w", err)
	}
	if err := syncDisk(b.Disk); err != nil {
		return err
	}
	if err := b.clearAside(); err != nil {
		return err
	}

	// ext4 frees the deleted blocks only once its journal commits, and the trim that follows passes over the rest.
	return syncDisk(b.Disk)
}

func (b Bundle) clearAside() error {
	for _, name := range []string{asideDraft, asideDone} {
		if err := os.RemoveAll(b.aside(name)); err != nil {
			return fmt.Errorf("clear %s: %w", b.aside(name), err)
		}
	}

	return nil
}

func exists(name string) (bool, error) {
	_, err := os.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat %s: %w", name, err)
	}

	return true, nil
}

func readJSON(name string, into any) error {
	data, err := os.ReadFile(name)
	if err != nil {
		return fmt.Errorf("read %s: %w", name, err)
	}
	if err := json.Unmarshal(data, into); err != nil {
		return fmt.Errorf("decode %s: %w", name, err)
	}

	return nil
}
